# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Inspection for the failover cases: what reached the legs, read on the DNs.
Test tools (reads only, actor "test"), run only on the lane; the pure parts (the counter and
hash comparisons, the leg ranges, the superblock pick of the resync source, bsinspect's output)
are tested in lab/tests/unit/test_inspect.py. The package imports it as dnvlab.inspect, never
as a top-level module, so Python's own inspect is not shadowed.

The write-silence meter. side_iostat(w, pool): per side of the pool, its DN's
bdev_get_iostat {name: <side alias>} write counters (WRITE_KEYS: num_write_ops, bytes_written,
num_unmap_ops, bytes_unmapped, num_copy_ops, bytes_copied) and the time read.
silence_problems(s0, s1) names every counter that changed: a deposed primary's "writes nothing
to a leg" is that list empty from a fence confirmation (or a freeze) to the new primary's first
attach (or the deposed node's last detach). rose(s0, s1) is the positive control (the same
counters moved under the load before).

The meter does not see Write Zeroes. SPDK 26.09's iostat counts reads, writes (zcopy writes
among them), unmaps and copies only (spdk-26.09/lib/bdev/bdev.c bdev_io_update_io_stat;
spdk_bdev_dump_io_stat_json prints no Write Zeroes field), and a CN store with
zero_on_allocate sends a Write Zeroes for every cluster it allocates. Such a write shows only in
the leg's bytes: where it zeroes data, in the hashed ranges below (deposed_primary (b) also
hashes the store's next free clusters, next_free(), the ones an allocation takes first); over a
range that already reads zeros it changes nothing a reader can see.

Leg bytes. leg_hashes(w, pool, leg, ranges): sha256 of byte ranges of a leg's side on its DN
(dnvtest_read_raw, 16 blocks per call, read-only): the superblock and saved-map area [0,
data_offset), the metadata mirror's data [data_offset, data_offset + md_size), and sampled data
clusters of the store (its used clusters, bitmap.used_clusters, mapped through the concat
layout with sizes.leg_offset_of_cluster; and, as extra clusters, any others such as the next
free ones).
hash_problems(h0, h1) names the ranges whose bytes changed.

The metadata image. md_source_leg(w, pool) reads both superblock slots of every metadata leg
(sbdecode) and picks the newest superblock S and its resync source, the lowest healthy slot of
S (the leg a dirty load reads through the resync's equalize-before-read). md_image(w, pool,
leg, path) writes that leg's metadata mirror data to a file; bsinspect(path, volumes) runs
the fork's blobstore/spdk/test/lvol/dnv/bsinspect.py (stage: test/lvol/dnv/bsinspect.py)
"super", "md0" and "chain --name c3-<td>" per volume, and bsinspect_problems() reads their
key=value lines and exit codes (0 is clean). crafted_super(cluster_size) is the other way round:
a super block the tool's "craft" builds with a chosen cluster size and a valid CRC, which a
case writes where a store's super block would be read (flows_go.crafted_store_image).

RPC answers and process logs. A node's RpcLog keeps results only in its file
(<case>/rpc-<node>.jsonl): rpc_records(w, node, since) reads them back (the lab's own calls;
the agents' calls are their logs' "tgt rpc" records, failover.rpc_records). log_since(w, name,
offset) is a dnv_tgt's log after an offset (log_size): "Performing recovery on blobstore" says
a store load was dirty.
"""

import collections
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, names
from . import rpc as lrpc
from . import sizes as sz
import sbdecode  # noqa: E402  (mirror/test/harness)

BLOCK = sz.BLOCK_SIZE
RAW_MAX = sbdecode.MAX_RAW_BLOCKS
WRITE_KEYS = ('num_write_ops', 'bytes_written', 'num_unmap_ops', 'bytes_unmapped',
              'num_copy_ops', 'bytes_copied')    # iostat has no Write Zeroes counter
SAMPLE_CLUSTERS = 32
RECOVERY_TEXT = 'Performing recovery on blobstore'
BSINSPECT_REPO = os.path.join('blobstore', 'spdk', 'test', 'lvol', 'dnv', 'bsinspect.py')
BSINSPECT_STAGE = os.path.join('test', 'lvol', 'dnv', 'bsinspect.py')
BSINSPECT_TIMEOUT_S = 120.0
BS_SIGNATURE = b'SPDKBLOB'      # a blobstore super block's first bytes

LegRange = collections.namedtuple('LegRange', 'label offset length')
LegRange.__doc__ = 'A byte range of a leg (its side on the DN): label, offset, length.'


# -- the write-silence meter (pure parts) --------------------------------------------------------

def iostat_entry(res, name=None):
    """The bdev's entry of a bdev_get_iostat answer ({"bdevs": [...]} or a list), or {}."""
    items = res.get('bdevs') if isinstance(res, dict) else res
    for b in items or ():
        if name is None or b.get('name') == name or name in (b.get('aliases') or ()):
            return b
    if items and name is not None and len(items) == 1:
        return items[0]
    return {}


def write_counters(entry, keys=WRITE_KEYS):
    """{key: int} of the write-class counters present in an iostat entry."""
    return {k: int(entry[k]) for k in keys if k in entry and entry[k] is not None}


def silence_problems(s0, s1, keys=WRITE_KEYS):
    """Texts naming every write counter of every side in s0 that differs in s1 (or a side
    missing in s1). s0, s1: {side: {counter: value, ...}}."""
    out = []
    for side in sorted(s0):
        if side not in s1:
            out.append('%s: not read the second time' % side)
            continue
        a, b = s0[side], s1[side]
        for k in keys:
            if k in a and a.get(k) != b.get(k):
                out.append('%s: %s %s -> %s' % (side, k, a.get(k), b.get(k)))
    return out


def rose(s0, s1, key='num_write_ops'):
    """The sides whose counter key rose from s0 to s1 (the positive control)."""
    return sorted(x for x in s0 if x in s1 and int(s1[x].get(key) or 0) > int(s0[x].get(key)
                                                                               or 0))


def side_list(r, pool, dn_names=None):
    """[(DN name, side alias, leg, group)] of the pool's sides (on dn_names only if given)."""
    p = r.pool(pool)
    out = []
    for _s, g, lg in r.legs(p):
        d = r.dn(lg.side.dn)
        if dn_names is not None and d.name not in dn_names:
            continue
        out.append((d.name, names.side_alias(r.cluster, d.id, p.id, lg.side.id), lg, g))
    return out


def side_iostat(w, pool, dns=None, clients=None):
    """{side alias: write counters, plus 'dn', 'leg', 'mono'} of every side of the pool on its DN
    (of the DNs dns only, if given). clients(dn name) gives a client (default: a new one per
    call, actor test)."""
    out = {}
    for dname, alias, lg, _g in side_list(w.record, pool, dns):
        own = clients is None
        c = w.client(dname, actor=lrpc.TEST) if own else clients(dname)
        try:
            res = c.bdev_get_iostat(alias)
        finally:
            if own:
                c.close()
        d = write_counters(iostat_entry(res, alias))
        d.update(dn=dname, leg=names.hex16(lg.id), mono=round(time.monotonic(), 6))
        out[alias] = d
    return out


def nvme_error_counts(entry):
    """The nvme_error object of a host bdev's iostat entry (bdev_nvme with nvme_error_stat), and
    the count of its ANA Inaccessible completions: (status_code dict, inaccessible count).
    bdev_get_iostat prints a module's own counters under driver_specific
    (spdk-26.09/lib/bdev/bdev_rpc.c, dump_device_stat_json), the status names in lower case
    with underscores ("asymmetric_access_inaccessible", bdev_nvme_format_nvme_status)."""
    entry = entry or {}
    ne = (entry.get('driver_specific') or {}).get('nvme_error') or entry.get('nvme_error') or {}
    codes = ne.get('status_code') or {}
    n = sum(int(v) for k, v in codes.items() if 'inaccessible' in k.lower())
    return codes, n


# -- leg ranges (pure) ---------------------------------------------------------------------------

def data_offset_of(data_size, region_size=sz.REGION_SIZE):
    """A mirror's data offset on its legs (the end of its superblock and saved-map area)."""
    return sz.mirror_data_offset(sz.mirror_region_count(data_size, region_size))


def head_range(data_offset):
    """The superblock and saved-map area of a leg."""
    return LegRange('head', 0, int(data_offset))


def md_range(data_offset, md_size):
    """The metadata mirror's whole data on one of its legs."""
    return LegRange('md', int(data_offset), int(md_size))


def sample(items, n=SAMPLE_CLUSTERS):
    """At most n of the sorted items, evenly spread, first and last included."""
    items = sorted(set(items))
    if len(items) <= n:
        return items
    if n <= 1:
        return items[:max(0, n)]
    step = (len(items) - 1) / float(n - 1)
    return sorted({items[int(round(i * step))] for i in range(n)})


def next_free(ranges, num_clusters, n):
    """The n lowest clusters of a store of num_clusters that are not in its used [first, count]
    ranges: the ones its next allocations take (the blobstore claims the lowest free cluster,
    spdk_bit_pool_allocate_bit)."""
    out = []
    c = 0
    for first, count in bitmap.normalize_ranges(ranges):
        while c < int(first) and len(out) < n:
            out.append(c)
            c += 1
        c = max(c, int(first) + int(count))
        if len(out) >= n:
            return out
    while c < int(num_clusters) and len(out) < n:
        out.append(c)
        c += 1
    return out


def cluster_ranges(clusters, layout, data_offsets, cluster_size=sz.CLUSTER_SIZE):
    """{member bdev: [LegRange('c<cluster>', leg offset, cluster_size)]} of store clusters,
    each on the concat member (bitmap.Member) that holds it; data_offsets {member bdev: that
    mirror's data offset}. Clusters in no member are left out."""
    out = {}
    for c in sorted(set(clusters)):
        b = c * cluster_size
        m = next((x for x in layout if x.offset <= b < x.offset + x.size), None)
        if m is None or m.bdev not in data_offsets:
            continue
        off = sz.leg_offset_of_cluster(c, m.offset, m.size, data_offsets[m.bdev], cluster_size)
        out.setdefault(m.bdev, []).append(LegRange('c%d' % c, off, cluster_size))
    return out


def hash_range(read_fn, offset, length, chunk_blocks=RAW_MAX, block=BLOCK):
    """sha256 (hex) of [offset, offset + length) bytes, read by read_fn(lba, blocks) in pieces of
    at most chunk_blocks blocks; offset and length whole blocks."""
    if offset % block or length % block:
        raise ValueError('range %d+%d is not whole blocks' % (offset, length))
    h = hashlib.sha256()
    lba, left = offset // block, length // block
    while left > 0:
        n = min(chunk_blocks, left)
        data = read_fn(lba, n)
        if len(data) != n * block:
            raise ValueError('read of %d blocks at %d returned %d bytes' % (n, lba, len(data)))
        h.update(data)
        lba += n
        left -= n
    return h.hexdigest()


def hash_problems(h0, h1):
    """Texts naming every (side, range) whose hash differs between h0 and h1 ({side: {label:
    hex}})."""
    out = []
    for side in sorted(h0):
        b = h1.get(side)
        if b is None:
            out.append('%s: not read the second time' % side)
            continue
        for label in sorted(h0[side]):
            if h0[side][label] != b.get(label):
                out.append('%s: bytes of %s changed' % (side, label))
    return out


# -- leg bytes (lane) ------------------------------------------------------------------------------

def _close(c, bdev):
    try:
        c.call('dnvtest_close', {'bdev': bdev})
    except lrpc.RpcError:
        pass


def side_hashes(w, dname, alias, ranges):
    """{label: sha256} of ranges (LegRange) of side alias on DN dname (dnvtest_read_raw)."""
    c = w.client(dname, actor=lrpc.TEST, log_reads=False)
    try:
        def read(lba, n):
            return sbdecode.read_raw(c, alias, lba, n)
        out = {x.label: hash_range(read, x.offset, x.length) for x in ranges}
        _close(c, alias)
        return out
    finally:
        c.close()


def leg_ranges(w, pool, clusters=None, layout=None, cn_name=None, n=SAMPLE_CLUSTERS, extra=(),
               per_slice=None):
    """{leg id: [LegRange]} of every leg of the pool: its head area; for a metadata leg its
    whole metadata data; for a data leg the sampled store clusters (of clusters, mapped through
    layout, the concat's bitmap.concat_layout on the CN that made it) and the extra clusters
    (all of them, not sampled) its mirror holds. per_slice (a pool of several slices):
    [(clusters, layout, extra)] of each slice's store and concat, in place of the three."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    cnid = r.cn(cn_name).id if cn_name else (r.cn(r.primary(p).cn).id if r.primary(p) else None)
    offs = {}
    by_bdev = {}
    for _s, g in r.groups(p):
        offs[g.id] = data_offset_of(g.data_size, p.region_size)
        if cnid is not None:
            by_bdev[names.group_mirror(c, cnid, p.id, g.id)] = g
    per_member = {}
    for cl_, lay_, ex_ in (per_slice if per_slice is not None else [(clusters, layout, extra)]):
        if (cl_ or ex_) and lay_:
            per_member.update(cluster_ranges(sorted(set(sample(cl_ or (), n)) | set(ex_ or ())),
                                             lay_, {b: offs[g.id] for b, g in by_bdev.items()},
                                             p.cluster_size))
    out = {}
    for _s, g, lg in r.legs(p):
        rs = [head_range(offs[g.id])]
        if g.kind == 'meta':
            rs.append(md_range(offs[g.id], g.data_size))
        else:
            for b, gg in by_bdev.items():
                if gg.id == g.id:
                    rs.extend(per_member.get(b, []))
        out[lg.id] = rs
    return out


def leg_hashes(w, pool, ranges_by_leg, dns=None):
    """{side alias: {label: sha256}} of every leg of the pool in ranges_by_leg (leg_ranges), on
    the DNs dns only if given."""
    out = {}
    for dname, alias, lg, _g in side_list(w.record, pool, dns):
        rs = ranges_by_leg.get(lg.id)
        if rs:
            out[alias] = side_hashes(w, dname, alias, rs)
    return out


def store_clusters(client, lvs):
    """The used clusters of store lvs (bitmap.used_clusters), as a sorted list (reads only)."""
    used = bitmap.used_clusters(client, lvs)
    return sorted(bitmap.clusters_of(used.ranges))


def store_next_free(client, lvs, n):
    """The n clusters store lvs allocates next (next_free of its used clusters, read now)."""
    used = bitmap.used_clusters(client, lvs)
    return next_free(used.ranges, used.num_clusters, n)


# -- the metadata source leg and its image -------------------------------------------------------

def source_slot(picks):
    """(leg id, newest superblock) of the resync source among {leg id: sbdecode.Pick}: the
    newest valid superblock S (largest key) and, of the legs whose own copy is at that key, the
    one in the lowest healthy slot of S. (None, S) if no leg is that slot; (None, None) if no
    leg has a superblock."""
    sbs = [(lid, pk.sb) for lid, pk in picks.items() if pk is not None and pk.sb is not None]
    if not sbs:
        return None, None
    newest = max(sbs, key=lambda x: x[1].key)[1]
    healthy = sorted(newest.healthy_slots())
    if healthy:
        for lid, sb in sbs:
            if sb.key == newest.key and sb.own_slot() == healthy[0]:
                return lid, newest
    return None, newest


def md_source_leg(w, pool, slc=0):
    """The metadata mirror's resync source leg (a model Leg) by its legs' superblocks read on
    the DNs, and {side alias: superblock description}; the mirror of the slice of index slc
    (slice 0 by default)."""
    r = w.record
    p = r.pool(pool)
    md = p.slices[slc].md_group
    picks, desc = {}, {}
    for dname, alias, lg, g in side_list(r, p):
        if g.id != md.id:
            continue
        c = w.client(dname, actor=lrpc.TEST, log_reads=False)
        try:
            pk = sbdecode.pick(sbdecode.read_leg_slots(c, alias))
            _close(c, alias)
        finally:
            c.close()
        picks[lg.id] = pk
        desc[alias] = pk.describe()
    lid, _s = source_slot(picks)
    leg = r.leg(p, lid) if lid is not None else md.legs[0]
    return leg, desc


def md_image(w, pool, leg, path):
    """Write the metadata mirror's data [data_offset, data_offset + md_size) of leg's side to
    path (the store's metadata, as the dirty load reads it); the bytes written."""
    r = w.record
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    g = next(g for _s, g, x in r.legs(p) if x.id == lg.id)
    d = r.dn(lg.side.dn)
    alias = names.side_alias(r.cluster, d.id, p.id, lg.side.id)
    off = data_offset_of(g.data_size, p.region_size)
    c = w.client(d.name, actor=lrpc.TEST, log_reads=False)
    n = 0
    try:
        with open(path, 'wb') as f:
            lba, left = off // BLOCK, g.data_size // BLOCK
            while left > 0:
                k = min(RAW_MAX, left)
                f.write(sbdecode.read_raw(c, alias, lba, k))
                n += k * BLOCK
                lba += k
                left -= k
            f.flush()
            os.fsync(f.fileno())
        _close(c, alias)
    finally:
        c.close()
    return n


# -- bsinspect.py ----------------------------------------------------------------------------------

def parse_kv(text):
    """{key: value} of bsinspect's key=value lines (later keys win; other lines ignored)."""
    out = {}
    for ln in (text or '').splitlines():
        k, sep, v = ln.partition('=')
        if sep and k.strip() and ' ' not in k.strip():
            out[k.strip()] = v.strip()
    return out


def bsinspect_path():
    """bsinspect.py in a stage (<stage>/test/lvol/dnv/) or in the repository (the fork's
    test/lvol/dnv/), or None."""
    import common  # the harness's: STAGE_DIR, DNV_ROOT
    for base, rel in ((common.STAGE_DIR, BSINSPECT_STAGE), (common.DNV_ROOT, BSINSPECT_REPO)):
        if base:
            p = os.path.join(base, rel)
            if os.path.isfile(p):
                return p
    return None


def _run_bsinspect(tool, args):
    r = subprocess.run([sys.executable, tool] + list(args), stdout=subprocess.PIPE,
                       stderr=subprocess.PIPE, text=True, timeout=BSINSPECT_TIMEOUT_S)
    return {'rc': r.returncode, 'kv': parse_kv(r.stdout), 'stderr': r.stderr.strip()[-2000:]}


def bsinspect(path, volumes=()):
    """bsinspect.py super, md0 and chain --name <volume lvol> per volume on image path:
    {"super": {rc, kv, stderr}, "md0": ..., "chain": {name: ...}, "tool": path}."""
    tool = bsinspect_path()
    if tool is None:
        return {'tool': None, 'error': 'bsinspect.py not found in the stage or the tree'}
    out = {'tool': tool, 'super': _run_bsinspect(tool, ['super', '--img', path]),
           'md0': _run_bsinspect(tool, ['md0', '--img', path]), 'chain': {}}
    for v in volumes:
        out['chain'][v] = _run_bsinspect(tool, ['chain', '--img', path, '--name', v])
    return out


def crafted_super(cluster_size=0):
    """A blobstore super block built by bsinspect.py craft (--out, into a temporary file read
    back): 4096 bytes of a version 3 LVOLSTORE super block with a valid signature and CRC,
    cluster_size as given (0: a size a load must never divide by) and the tool's consistent
    defaults for every other field. RuntimeError when the tool is missing, fails or writes
    something else."""
    tool = bsinspect_path()
    if tool is None:
        raise RuntimeError('bsinspect.py not found in the stage or the tree')
    with tempfile.TemporaryDirectory(prefix='dnvlab-craft-') as d:
        path = os.path.join(d, 'super.bin')
        r = subprocess.run([sys.executable, tool, 'craft', '--out', path, '--cluster-size',
                            str(int(cluster_size))], stdout=subprocess.PIPE,
                           stderr=subprocess.PIPE, text=True, timeout=BSINSPECT_TIMEOUT_S)
        if r.returncode != 0:
            raise RuntimeError('bsinspect.py craft --cluster-size %d: exit %d (%s)'
                               % (cluster_size, r.returncode, r.stderr.strip()[-2000:]))
        with open(path, 'rb') as f:
            block = f.read()
    if len(block) != BLOCK or block[:len(BS_SIGNATURE)] != BS_SIGNATURE:
        raise RuntimeError('bsinspect.py craft wrote %d bytes beginning %r, want a %d-byte super '
                           'block beginning %r' % (len(block), block[:8], BLOCK, BS_SIGNATURE))
    return block


def bsinspect_problems(res, clean=None):
    """Texts of what bsinspect found wrong: no tool, super not exit 0, a bad signature or CRC,
    the clean flag not as wanted (clean: None, 0 or 1), md0 or a chain not exit 0."""
    if res.get('tool') is None:
        return [res.get('error') or 'bsinspect.py not run']
    out = []
    sup = res.get('super') or {}
    kv = sup.get('kv') or {}
    if sup.get('rc') != 0:
        out.append('super: exit %s (%s)' % (sup.get('rc'), sup.get('stderr')))
    if kv.get('signature') != 'SPDKBLOB':
        out.append('super: signature %r' % kv.get('signature'))
    if kv.get('crc_ok') != '1':
        out.append('super: crc_ok %r' % kv.get('crc_ok'))
    if clean is not None and kv.get('clean') != str(int(clean)):
        out.append('super: clean %r, want %d' % (kv.get('clean'), int(clean)))
    md0 = res.get('md0') or {}
    if md0.get('rc') != 0:
        out.append('md0: exit %s (%s)' % (md0.get('rc'), md0.get('stderr')))
    for name, ch in sorted((res.get('chain') or {}).items()):
        if ch.get('rc') != 0:
            out.append('chain %s: exit %s (%s)' % (name, ch.get('rc'), ch.get('stderr')))
    return out


# -- RPC answers and process logs ------------------------------------------------------------------

def parse_rpc_lines(lines, since=0, methods=None, actor=None):
    """The records of an RpcLog file's lines with seq above since (of methods and actor if
    given), in order, with their results."""
    out = []
    for ln in lines:
        ln = ln.strip()
        if not ln:
            continue
        try:
            rec = json.loads(ln)
        except ValueError:
            continue
        if int(rec.get('seq') or 0) <= since:
            continue
        if methods is not None and rec.get('method') not in methods:
            continue
        if actor is not None and rec.get('actor') != actor:
            continue
        out.append(rec)
    return out


def rpc_records(w, node, since=0, methods=None, actor=None):
    """The node's RPC records after mark since, with their results, read from its file."""
    path = w.rpc_log(node).path
    if not path or not os.path.exists(path):
        return []
    with open(path) as f:
        return parse_rpc_lines(f, since, methods, actor)


def log_path(w, name):
    p = w.proc(name)
    return getattr(p, 'log_path', None) or os.path.join(w.dir, '%s.log' % name)


def log_size(w, name):
    """The current size of process name's log (an offset for log_since)."""
    try:
        return os.path.getsize(log_path(w, name))
    except OSError:
        return 0


def log_since(w, name, offset):
    """The text of process name's log after offset."""
    try:
        with open(log_path(w, name), 'rb') as f:
            f.seek(offset)
            return f.read().decode('utf-8', 'replace')
    except OSError:
        return ''


def count_lines(text, needle):
    return sum(1 for ln in (text or '').splitlines() if needle in ln)
