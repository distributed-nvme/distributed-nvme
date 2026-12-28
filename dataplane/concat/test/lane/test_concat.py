#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_concat lane tests (concat/design/DESIGN.md section 11), suite "concat".

One dnv_tgt ("mod" of python/dnv_lane.py's layout) per case, with the CN settings: auto-examine
off (dnv_lane) and zero-on-allocate on (bdev_lvol_set_options before any store). Members are
one-leg dnv_mirrors with 8 MiB regions on AIO files (fallocate, so that the legs have native Unmap
and Write Zeroes) in the case's folder; a leg file holds LEG_ROOM bytes more than its mirror's data
(superblocks and saved-map area before the data offset). The concat's alignment is 8 MiB, a
multiple of the cluster (1 MiB) and of the mirror region. Stores are created as the lab creates
them: cluster 1 MiB, clear method none, md_size = the size of member 0 (the fork's md_size option,
fork changes 32 to 34). Cases, in order:

  layout               status, no write cache, a pattern across the M0/M1 end on each member
  md_on_member0        metadata only on member 0, data only off it (iostat, mirror and concat
                       counters, the leg files, bsinspect.py on member 0's data area)
  grow_under_load      append + bdev_lvol_grow_lvstore under a journaled load; the load moves
                       into clusters only the new member can hold
  member_error_status  a member's NVMe status reaches the concat's consumer unchanged; the lvol
                       above sees a failure (DESIGN 13, point 3); the concat stays online
  write_zeroes_unmap   Write Zeroes and Unmap are cut at the member end and passed as the same
                       commands: never written as zeros
  member_removed       a member deleted under a store: a hole that fails IO, the concat stays;
                       delete refused while the store is on it, then abandon unload and delete
  refusals             the refusals of DESIGN 8 on real bdevs; nothing left registered or
                       claimed

The concat's acceptance cases are md_on_member0, grow_under_load, member_error_status and
write_zeroes_unmap (DESIGN 11).

The four cases with a store need the fork's md_size option of bdev_lvol_create_lvstore (and
"md_size" in bdev_lvol_get_lvstores); without it they fail at the store's creation.

Usage (on a test VM, from a dnv stage; scripts/vm-run.sh concat runs it):
    python3 -B dnv/concat/test/lane/test_concat.py [--only NAME[,NAME...]] [--repeat K] [--list]
"""

import sys
sys.dont_write_bytecode = True

import base64
import errno
import mmap
import os
import struct
import subprocess

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                                'python'))
import dnv_lane                           # noqa: E402
from dnv_lane import check, log           # noqa: E402
import common                             # noqa: E402  (mirror/test/harness, via dnv_lane)
from common import MiB, TestFail, wait_until  # noqa: E402
import checker                            # noqa: E402
from checker import SEEDS, Load           # noqa: E402
import sbdecode                           # noqa: E402
import spdk_proc                          # noqa: E402

S = dnv_lane.Suite('concat', __doc__)

BS = 4096                 # block size of every leg, mirror and concat (a mirror rule)
REGION = 8 * MiB          # mirror region (decision row 19)
CLUSTER = 1 * MiB         # store cluster (decision row 19)
ALIGN = 8 * MiB           # concat alignment: a multiple of the cluster and of the region
LEG_ROOM = 8 * MiB        # leg bytes beyond the mirror's data (its data offset is far below)
TERM = 1
GROUP = 'g1'
CONCAT = 'c0'
LVS = 'lvs0'
IO_BLOCKS = 8             # blocks per load IO
LOAD_QD = 16
WRITE_PCT = 70

PATTERN_MAGIC = b'DNVTSTBK'   # first bytes of a block dnvtest wrote (app/dnv_tgt/dnvtest.h)
SUPER_MAGIC = b'SPDKBLOB'     # first bytes of a blobstore super block

# NVMe statuses (NVMe base specification; include/spdk/nvme_spec.h)
SCT_GENERIC = 0x0
SC_INTERNAL_DEVICE_ERROR = 0x06
SC_CAPACITY_EXCEEDED = 0x81
SCT_MEDIA = 0x2
SC_UNRECOVERED_READ_ERROR = 0x81

IO_KEYS = ('num_write_ops', 'bytes_written', 'num_unmap_ops')   # bdev_get_iostat
MIRROR_KEYS = ('writes', 'write_zeroes', 'unmaps')               # dnv_mirror_get counters
MEMBER_KEYS = ('write_zeroes', 'unmaps', 'errors', 'refused')    # dnv_concat_get, per member


# ---------------------------------------------------------------------------
# The world of one case: one dnv_tgt, mirrors on AIO files
# ---------------------------------------------------------------------------

class World:
    def __init__(self, ctx):
        self.ctx = ctx
        self.c = ctx.start('mod')
        # The CN settings: zero-on-allocate is a process switch, set before any store exists.
        check(self.c.call('bdev_lvol_set_options', {'zero_on_allocate': True}) is True,
              'bdev_lvol_set_options zero_on_allocate did not answer true')
        # dnvtest_verify reads a whole range in one call (checker.verify_journal)
        self.slow = ctx.proc('mod').client(timeout=700)
        self.mirrors = {}

    def file(self, name, size):
        path = os.path.join(self.ctx.tdir, name)
        with open(path, 'wb') as f:
            f.truncate(size)
        return path

    def aio(self, name, size, fallocate=True):
        path = self.file('%s.img' % name, size)
        params = {'name': name, 'filename': path, 'block_size': BS}
        if fallocate:
            params['fallocate'] = True
        self.c.call('bdev_aio_create', params)
        return path

    def mirror(self, name, size):
        """A one-leg mirror of `size` data bytes on an AIO file; returns its description."""
        leg = name + '_leg'
        path = self.aio(leg, size + LEG_ROOM)
        st = self.c.dnv_mirror_create(name, [leg], REGION, TERM, GROUP, size=size)
        if not isinstance(st, dict) or 'data_offset' not in st:
            st = common.mirror_status(self.c, name)
        check(int(st['size']) == size and int(st['block_size']) == BS,
              'mirror %s: size %s, block size %s; asked for %d bytes of %d-byte blocks'
              % (name, st.get('size'), st.get('block_size'), size, BS))
        m = {'name': name, 'leg': leg, 'path': path, 'size': size,
             'data_offset': int(st['data_offset'])}
        check(m['data_offset'] + size <= size + LEG_ROOM,
              'mirror %s: data offset %d leaves no room for %d bytes in its leg file'
              % (name, m['data_offset'], size))
        self.mirrors[name] = m
        log('mirror %s on %s: %d MiB of data at leg byte %d', name, leg, size // MiB,
            m['data_offset'])
        return m


# ---------------------------------------------------------------------------
# Status and counters
# ---------------------------------------------------------------------------

def concat_st(c, name=CONCAT):
    res = c.dnv_concat_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_concat_get %s returned %r' % (name, res))
    return res[0]


def concat_names(c):
    return sorted(st.get('name') for st in (c.dnv_concat_get() or []))


def bdev_info(c, name):
    """bdev_get_bdevs of one bdev, or None if it does not exist."""
    try:
        res = c.call('bdev_get_bdevs', {'name': name})
    except Exception as e:  # noqa: BLE001
        if common.is_rpc_error(e):
            return None
        raise
    return res[0] if res else None


def bdev_names(c):
    return set(b.get('name') for b in c.call('bdev_get_bdevs'))


def claimed(c, name):
    info = bdev_info(c, name)
    check(info is not None, 'bdev %s does not exist' % name)
    return bool(info.get('claimed'))


def member_by_bdev(st, bdev):
    for m in st.get('members', []):
        if m.get('bdev') == bdev:
            return m
    raise TestFail('concat %s has no member %s: %r' % (st.get('name'), bdev, st.get('members')))


def describe_concat(st):
    return ('%s %s size %s op %s | %s' % (
        st.get('name'), st.get('state'), st.get('size'), st.get('operation'),
        '; '.join('%s %s %s @%s+%s err %s ref %s wz %s un %s last %s' % (
            m.get('index'), m.get('bdev'), m.get('state'), m.get('offset'), m.get('size'),
            m.get('errors'), m.get('refused'), m.get('write_zeroes'), m.get('unmaps'),
            m.get('last_error')) for m in st.get('members', []))))


def iostat(c, names):
    res = c.call('bdev_get_iostat', {'names': list(names)})
    return {b['name']: b for b in res.get('bdevs', [])}


def snapshot(c, mirrors, concat=CONCAT):
    """{(kind, name, key): count}: bdev_get_iostat of the mirrors and the concat ('io'), the
    mirrors' own counters ('mirror'), the concat's per-member counters ('member')."""
    out = {}
    names = list(mirrors) + ([concat] if concat else [])
    for name, b in iostat(c, names).items():
        for k in IO_KEYS:
            out[('io', name, k)] = int(b.get(k, 0) or 0)
    for m in mirrors:
        cnt = common.mirror_status(c, m).get('counters', {})
        for k in MIRROR_KEYS:
            out[('mirror', m, k)] = int(cnt.get(k, 0) or 0)
    if concat:
        for mem in concat_st(c, concat).get('members', []):
            for k in MEMBER_KEYS:
                out[('member', mem['bdev'], k)] = int(mem.get(k, 0) or 0)
    return out


def delta(before, after):
    return dict((k, v - before.get(k, 0)) for k, v in after.items())


def show(d, what):
    log('%s: %s', what, ', '.join('%s %s %s %+d' % (k[0], k[1], k[2], v)
                                  for k, v in sorted(d.items()) if v))


def expect_counts(d, want, what):
    """Every key of want has exactly that change in d."""
    bad = ['%s %s %s changed by %+d, expected %+d' % (k[0], k[1], k[2], d.get(k, 0), v)
           for k, v in sorted(want.items()) if d.get(k, 0) != v]
    check(not bad, '%s: %s' % (what, '; '.join(bad)))


# ---------------------------------------------------------------------------
# Refusals
# ---------------------------------------------------------------------------

def expect_error(err, what, fn, *args, **kw):
    """fn must fail with the JSON-RPC error code -err; returns the message."""
    try:
        res = fn(*args, **kw)
    except Exception as e:  # noqa: BLE001
        if not common.is_rpc_error(e):
            raise
        check(e.code == -err, '%s: refused with code %s (%s), expected %d (-%s)'
              % (what, e.code, e.message, -err, errno.errorcode.get(err, '?')))
        log('%s: refused as expected, code %d: %s', what, e.code, e.message)
        return e.message
    raise TestFail('%s: answered %r, expected the error %d (-%s)'
                   % (what, res, -err, errno.errorcode.get(err, '?')))


# ---------------------------------------------------------------------------
# Data
# ---------------------------------------------------------------------------

def io_ok(c, bdev, op, offset, num, seed=None):
    res = checker.io(c, bdev, op, offset, num, seed)
    check(checker.status_ok(res), '%s of %d blocks at %d on %s failed: %s'
          % (op, num, offset, bdev, checker.describe_io(res)))
    return res


def expect_seeds(c, bdev, offset, num, seed, what):
    got = checker.seeds_of(checker.read_blocks(c, bdev, offset, num))
    check(got == [seed] * num, '%s: blocks %d+%d of %s read %s, expected seed %s'
          % (what, offset, num, bdev, checker.summarize_seeds(got), seed))


def raw_blocks(c, bdev, offset, num):
    """The raw blocks offset..offset+num-1 of bdev (dnvtest_read_raw, 16 blocks per call)."""
    out = []
    done = 0
    while done < num:
        n = min(16, num - done)
        res = c.call('dnvtest_read_raw', {'bdev': bdev, 'offset_blocks': offset + done,
                                          'num_blocks': n})
        check(res.get('status') == 'success', 'raw read of %d blocks at %d on %s failed: %s'
              % (n, offset + done, bdev, checker.describe_io(res)))
        data = base64.b64decode(res.get('data', ''))
        check(len(data) == n * BS, 'raw read of %d blocks at %d on %s returned %d bytes'
              % (n, offset + done, bdev, len(data)))
        out.extend(data[i * BS:(i + 1) * BS] for i in range(n))
        done += n
    return out


def pattern_header(block):
    """(lba, seed) of a block dnvtest wrote (magic and CRC32C match), else None. The LBA is the
    one the block was written at, within the bdev it was written to (dnvtest.h)."""
    if block[:8] != PATTERN_MAGIC:
        return None
    lba, seed = struct.unpack_from('<QQ', block, 8)
    crc, = struct.unpack_from('<I', block, 24)
    if sbdecode.crc32c(block[:24] + b'\0\0\0\0' + block[28:]) != crc:
        return None
    return lba, seed


def expect_on_member(c, member, offset, concat_lba, num, seed, what):
    """Blocks offset.. of member hold the pattern written through the concat at concat_lba.."""
    got = [pattern_header(b) for b in raw_blocks(c, member, offset, num)]
    want = [(concat_lba + i, seed) for i in range(num)]
    check(got == want, '%s: %s blocks %d+%d hold %r, expected the concat pattern %r'
          % (what, member, offset, num, got[:4], want[:4]))


def read_file(path, offset, length, chunk=MiB):
    """length bytes of a leg file at offset, read with O_DIRECT (SPDK's AIO bdev writes with
    O_DIRECT; a buffered read would also see them, so it is the fallback)."""
    flags = os.O_RDONLY | getattr(os, 'O_DIRECT', 0)
    try:
        fd = os.open(path, flags)
    except OSError as e:
        if e.errno != errno.EINVAL:
            raise
        fd = os.open(path, os.O_RDONLY)
    buf = mmap.mmap(-1, chunk)      # page aligned, as O_DIRECT needs
    out = bytearray()
    try:
        pos = 0
        while pos < length:
            n = min(chunk, length - pos)
            with memoryview(buf) as mv:
                got = os.preadv(fd, [mv[:n]], offset + pos)
            check(got == n, '%s: short read at %d: %d of %d bytes' % (path, offset + pos, got, n))
            out += buf[:n]
            pos += n
    finally:
        buf.close()
        os.close(fd)
    return bytes(out)


def data_area(m):
    """A mirror's data as its leg file holds it (mirror block x at data offset + x * 4096)."""
    return read_file(m['path'], m['data_offset'], m['size'])


def blocks_starting_with(data, magic):
    return [i for i in range(len(data) // BS) if data[i * BS:i * BS + len(magic)] == magic]


def bsinspect(*args):
    """Run the fork's bsinspect.py; returns (exit code, {key: value}, stderr)."""
    cmd = [sys.executable, '-B', dnv_lane.bsinspect_path()] + list(args)
    p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                       universal_newlines=True, timeout=300)
    kv = {}
    for ln in p.stdout.splitlines():
        if '=' in ln:
            k, v = ln.split('=', 1)
            kv[k.strip()] = v.strip()
    log('bsinspect %s: exit %d%s', ' '.join(common.display_path(a) for a in args), p.returncode,
        (', stderr: %s' % p.stderr.strip()[-300:]) if p.stderr.strip() else '')
    return p.returncode, kv, p.stderr


# ---------------------------------------------------------------------------
# Stores
# ---------------------------------------------------------------------------

def create_store(c, md_size, max_growable_size=None, bdev=CONCAT):
    """The lab's store on the concat: cluster 1 MiB, clear method none, md_size = member 0."""
    params = {'bdev_name': bdev, 'lvs_name': LVS, 'cluster_sz': CLUSTER, 'clear_method': 'none',
              'md_size': md_size}
    if max_growable_size:
        params['max_growable_size'] = max_growable_size
    uuid = c.call('bdev_lvol_create_lvstore', params)
    lvs = lvs_info(c)
    log('store %s (%s) on %s: %s', LVS, uuid, bdev, lvs)
    size = int(concat_st(c, bdev)['size'])
    check(int(lvs.get('cluster_size', 0)) == CLUSTER, 'store cluster size %s, expected %d'
          % (lvs.get('cluster_size'), CLUSTER))
    check('md_size' in lvs, 'bdev_lvol_get_lvstores reports no md_size (the fork lacks F2?): %r'
          % lvs)
    check(int(lvs['md_size']) == md_size, 'store md_size %s, expected member 0\'s size %d'
          % (lvs['md_size'], md_size))
    check(int(lvs.get('total_data_clusters', -1)) == (size - md_size) // CLUSTER,
          'store has %s data clusters; the concat (%d bytes) less md_size (%d) holds %d'
          % (lvs.get('total_data_clusters'), size, md_size, (size - md_size) // CLUSTER))
    return lvs


def lvs_info(c):
    res = c.call('bdev_lvol_get_lvstores', {'lvs_name': LVS})
    check(isinstance(res, list) and len(res) == 1, 'bdev_lvol_get_lvstores %s returned %r'
          % (LVS, res))
    return res[0]


def free_clusters(c):
    return int(lvs_info(c)['free_clusters'])


def create_lvol(c, name, size_mib):
    """A thin lvol; returns its bdev name (the UUID)."""
    bdev = c.call('bdev_lvol_create', {'lvs_name': LVS, 'lvol_name': name,
                                       'size_in_mib': size_mib, 'thin_provision': True})
    log('thin lvol %s/%s = %s, %d MiB', LVS, name, bdev, size_mib)
    check(lvol_allocated(c, bdev) == 0, 'new thin lvol %s owns clusters' % name)
    return bdev


def lvol_allocated(c, bdev):
    info = bdev_info(c, bdev)
    check(info is not None, 'lvol bdev %s does not exist' % bdev)
    lv = (info.get('driver_specific') or {}).get('lvol') or {}
    return int(lv.get('num_allocated_clusters', -1))


def load_bytes(stats):
    """Bytes the load's writes put on the device (no Write Zeroes or Unmap in its mix)."""
    return int(stats.get('writes', 0)) * IO_BLOCKS * BS


def journal(ctx, name):
    return os.path.join(ctx.tdir, '%s.journal' % name)


def verify(w, bdev, offset, num, jpath):
    res = checker.verify_journal(w.slow, bdev, offset, num, jpath)
    checker.assert_verify_clean(res)


# ---------------------------------------------------------------------------
# 1. layout
# ---------------------------------------------------------------------------

@S.case('layout')
def layout(ctx):
    """Concat [M0 8 MiB, M1 16 MiB]: members in order with offsets and sizes in the status and in
    bdev_get_bdevs; no flush; a pattern written through the concat across the M0/M1 end, and at
    the concat's last blocks, reads back from each member at its mapped offset; no write cache
    (an error bdev over the concat is taken as a concat member, one over AIO is refused)."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    m1 = w.mirror('M1', 16 * MiB)
    total = m0['size'] + m1['size']

    st = c.dnv_concat_create(CONCAT, ['M0', 'M1'], ALIGN)
    log('created: %s', describe_concat(st))
    for where, s in (('create answer', st), ('dnv_concat_get', concat_st(c))):
        check(s.get('state') == 'online' and s.get('operation') is None,
              '%s: state %s, operation %s' % (where, s.get('state'), s.get('operation')))
        check(int(s.get('block_size', 0)) == BS and int(s.get('size', 0)) == total
              and int(s.get('alignment', 0)) == ALIGN,
              '%s: block size %s, size %s, alignment %s; expected %d, %d, %d'
              % (where, s.get('block_size'), s.get('size'), s.get('alignment'), BS, total, ALIGN))
        got = [(m.get('index'), m.get('bdev'), m.get('state'), int(m.get('offset', -1)),
                int(m.get('size', -1))) for m in s.get('members', [])]
        want = [(0, 'M0', 'present', 0, m0['size']),
                (1, 'M1', 'present', m0['size'], m1['size'])]
        check(got == want, '%s: members %r, expected %r' % (where, got, want))
        for m in s['members']:
            check(int(m.get('errors', -1)) == 0 and int(m.get('refused', -1)) == 0
                  and m.get('last_error') is None,
                  '%s: member %s reports errors: %r' % (where, m.get('bdev'), m))

    info = bdev_info(c, CONCAT)
    check(info is not None, 'bdev_get_bdevs does not list %s' % CONCAT)
    check(int(info.get('block_size', 0)) == BS and int(info.get('num_blocks', 0)) * BS == total,
          'bdev_get_bdevs %s: block size %s, %s blocks; expected %d-byte blocks, %d bytes'
          % (CONCAT, info.get('block_size'), info.get('num_blocks'), BS, total))
    types = info.get('supported_io_types') or {}
    for t in ('read', 'write', 'unmap', 'write_zeroes'):
        check(types.get(t) is True, '%s does not report %s: %r' % (CONCAT, t, types))
    # DESIGN 1.8, 4.1: no write cache, so no flush
    check(types.get('flush') is False, '%s reports flush (a write cache): %r' % (CONCAT, types))
    if 'write_cache' in info:
        check(not info['write_cache'], '%s reports a write cache: %r' % (CONCAT, info))
    ds = (info.get('driver_specific') or {}).get('dnv_concat') or {}
    check([m.get('bdev') for m in ds.get('members', [])] == ['M0', 'M1']
          and int(ds.get('size', 0)) == total,
          'bdev_get_bdevs %s: driver_specific.dnv_concat %r' % (CONCAT, ds))
    check(claimed(c, 'M0') and claimed(c, 'M1'), 'the concat does not claim its members')

    # A pattern across the M0/M1 end: the concat's blocks end-16 .. end+15.
    end = m0['size'] // BS
    k = 16
    seed = SEEDS.one()
    checker.write_blocks(c, CONCAT, end - k, 2 * k, seed)
    expect_seeds(c, CONCAT, end - k, 2 * k, seed, 'pattern across the M0/M1 end, read back')
    expect_on_member(c, 'M0', end - k, end - k, k, seed, 'the end of M0')
    expect_on_member(c, 'M1', 0, end, k, seed, 'the start of M1')
    for member, blk in (('M0', end - k - 1), ('M1', k)):
        hdr = pattern_header(raw_blocks(c, member, blk, 1)[0])
        check(hdr is None, '%s block %d, outside the write, holds a pattern %r'
              % (member, blk, hdr))

    # The concat's last blocks are M1's last blocks.
    last = total // BS
    seed2 = SEEDS.one()
    checker.write_blocks(c, CONCAT, last - 4, 4, seed2)
    expect_on_member(c, 'M1', m1['size'] // BS - 4, last - 4, 4, seed2, 'the end of M1')

    # No write cache. bdev_get_bdevs of v26.09 has no write_cache field (the check above never
    # runs there), so the flag is read through the concat's own refusal (DESIGN 4.1): an error
    # bdev copies its base's flag (spdk-26.09/lib/bdev/part.c:581). One over an AIO bdev (a
    # volatile write cache) is refused as a member for its cache; one over the concat is taken.
    # A tidy-up only: the case does no more IO on the concat. The error bdev's claim does not need
    # it: it is a v1 claim (spdk-26.09/lib/bdev/part.c:649), which checks only for another claim
    # (spdk-26.09/lib/bdev/bdev.c:9495-9515); the open-writer check is of v2 read-many-write-one
    # claims.
    c.call('dnvtest_close', {'bdev': CONCAT})
    w.aio('aw', 8 * MiB)
    c.call('bdev_error_create', {'base_name': 'aw'})
    msg = expect_error(errno.EINVAL, 'a concat of an error bdev over AIO', c.dnv_concat_create,
                       'cw', ['EE_aw'], ALIGN)
    check('write cache' in msg, 'the error bdev over AIO was refused, but not for its write '
          'cache: %s' % msg)
    ee = 'EE_' + CONCAT
    c.call('bdev_error_create', {'base_name': CONCAT})
    st = c.dnv_concat_create('cw', [ee], ALIGN)
    check(st.get('state') == 'online' and int(st.get('size', 0)) == total,
          'a concat of an error bdev over %s: %s (refused or wrong: %s reports a write cache?)'
          % (CONCAT, describe_concat(st), CONCAT))
    check(c.dnv_concat_delete('cw') is True, 'dnv_concat_delete cw did not answer true')
    for b in (ee, 'EE_aw'):
        c.call('bdev_error_delete', {'name': b})
    log('layout: [M0 @0, M1 @%d] as the status says; each block landed on its member; no write '
        'cache (an error bdev over %s is taken as a member, one over AIO refused)', m0['size'],
        CONCAT)


# ---------------------------------------------------------------------------
# 2. md_on_member0
# ---------------------------------------------------------------------------

@S.case('md_on_member0')
def md_on_member0(ctx):
    """Store on [M0 8 MiB, M1 32 MiB] with md_size = |M0|: creating it and two thin lvols writes
    nothing to M1 (no write, Write Zeroes or Unmap); after journaled loads on both lvols M1's
    bytes_written equals the loads' bytes and M0's leg holds none of their pattern; after a clean
    unload, bsinspect.py on M0's data area cut from its leg file finds the super block, every
    metadata page within |M0|, the first data cluster at |M0| / cluster and the lvols' root
    pages."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    m1 = w.mirror('M1', 32 * MiB)
    c.dnv_concat_create(CONCAT, ['M0', 'M1'], ALIGN)
    mirrors = ['M0', 'M1']

    s0 = snapshot(c, mirrors)
    create_store(c, m0['size'])
    lv_mib = 12
    names = ('lv0', 'lv1')
    lvols = dict((n, create_lvol(c, n, lv_mib)) for n in names)
    s1 = snapshot(c, mirrors)
    d = delta(s0, s1)
    show(d, 'creating the store and two thin lvols')
    expect_counts(d, dict([(('io', 'M1', k), 0) for k in IO_KEYS]
                          + [(('mirror', 'M1', k), 0) for k in MIRROR_KEYS]
                          + [(('member', 'M1', k), 0) for k in ('write_zeroes', 'unmaps')]),
                  'creating the store and two thin lvols must write nothing to M1')
    check(d[('io', 'M0', 'bytes_written')] > 0,
          'creating the store wrote nothing to M0, so its metadata went elsewhere')

    # Journaled loads on both lvols, until every cluster of both is allocated.
    lv_blocks = lv_mib * MiB // BS
    lv_clusters = lv_mib * MiB // CLUSTER
    loads = [Load(c, 'md_%s' % n, lvols[n], 0, lv_blocks, journal(ctx, n), qd=LOAD_QD,
                  write_pct=WRITE_PCT, io_blocks=IO_BLOCKS, assume_zero=True).start()
             for n in names]
    try:
        wait_until(lambda: all(lvol_allocated(c, lvols[n]) == lv_clusters for n in names)
                   and all(ld.ios() >= 2000 for ld in loads), 120, 0.2,
                   'both loads to allocate every cluster of their lvol and do 2000 IOs')
    finally:
        stats = [ld.stop() for ld in loads]
    for st in stats:
        checker.assert_load_clean(st)
    written = sum(load_bytes(st) for st in stats)
    s2 = snapshot(c, mirrors)
    d = delta(s1, s2)
    show(d, 'the loads')
    check(d[('io', 'M1', 'bytes_written')] == written,
          'M1 got %d bytes of writes; the loads wrote %d: metadata on M1, or data elsewhere'
          % (d[('io', 'M1', 'bytes_written')], written))
    check(d[('io', 'M1', 'num_unmap_ops')] == 0 and d[('mirror', 'M1', 'unmaps')] == 0,
          'M1 got Unmaps during the loads')
    # zero-on-allocate: one Write Zeroes per new cluster, passed to M1 as Write Zeroes (not
    # counted in bytes_written, DESIGN 11.5)
    allocated = len(names) * lv_clusters
    check(d[('member', 'M1', 'write_zeroes')] >= allocated,
          'the concat sent %d Write Zeroes to M1 for %d newly allocated clusters (zero-on-'
          'allocate)' % (d[('member', 'M1', 'write_zeroes')], allocated))
    check(d[('io', 'M0', 'bytes_written')] > 0,
          'allocating %d clusters wrote no metadata to M0' % allocated)

    for n in names:
        verify(w, lvols[n], 0, lv_blocks, journal(ctx, n))
        c.call('dnvtest_close', {'bdev': lvols[n]})
    check(c.call('bdev_lvol_unload_lvstore', {'lvs_name': LVS}) is True,
          'bdev_lvol_unload_lvstore did not answer true')
    s3 = snapshot(c, mirrors)
    d = delta(s2, s3)
    show(d, 'verify and clean unload')
    expect_counts(d, dict([(('io', 'M1', k), 0) for k in IO_KEYS]
                          + [(('mirror', 'M1', k), 0) for k in MIRROR_KEYS]),
                  'the clean unload must write nothing to M1')
    check(d[('io', 'M0', 'bytes_written')] > 0, 'the clean unload wrote nothing to M0')

    # The leg files: the loads' pattern only on M1, the store's super block only on M0.
    a0 = data_area(m0)
    a1 = data_area(m1)
    p0 = blocks_starting_with(a0, PATTERN_MAGIC)
    p1 = blocks_starting_with(a1, PATTERN_MAGIC)
    log('leg files: %d pattern blocks in M0\'s data, %d in M1\'s', len(p0), len(p1))
    check(not p0, 'M0 holds %d blocks of the loads\' pattern (first at M0 block %d)'
          % (len(p0), p0[0] if p0 else -1))
    check(p1, 'M1 holds none of the loads\' pattern (the scan sees nothing?)')
    check(a0[:len(SUPER_MAGIC)] == SUPER_MAGIC, 'M0 block 0 holds no blobstore super block')
    sb1 = blocks_starting_with(a1, SUPER_MAGIC)
    check(not sb1, 'M1 holds a blobstore super block at block %r' % sb1[:4])

    # bsinspect.py on M0's data area alone: the store must be complete there.
    img = os.path.join(ctx.tdir, 'M0_data.img')
    with open(img, 'wb') as f:
        f.write(a0)
        f.flush()
        os.fsync(f.fileno())
    rc, sb, err = bsinspect('super', '--img', img)
    check(rc == 0, 'bsinspect super on M0\'s data area: exit %d: %s' % (rc, err.strip()[-300:]))
    log('super block on M0: %s', ' '.join('%s=%s' % kv for kv in sorted(sb.items())))
    check(sb.get('signature') == 'SPDKBLOB' and sb.get('crc_ok') == '1' and sb.get('clean') == '1',
          'super block on M0: signature %s, crc_ok %s, clean %s'
          % (sb.get('signature'), sb.get('crc_ok'), sb.get('clean')))
    mps = int(sb['md_page_size_effective'])
    md_start = int(sb['md_start'])
    md_end = int(sb['md_end'])
    check(int(sb['cluster_size']) == CLUSTER and CLUSTER % mps == 0,
          'super block: cluster size %s, md page size %d' % (sb.get('cluster_size'), mps))
    ppc = CLUSTER // mps
    check(int(sb['size']) == m0['size'] + m1['size'],
          'super block: device size %s, the concat has %d' % (sb.get('size'),
                                                               m0['size'] + m1['size']))
    for mask in ('used_page_mask', 'used_cluster_mask', 'used_blobid_mask'):
        start = int(sb['%s_start' % mask])
        check(1 <= start and start + int(sb['%s_len' % mask]) <= md_start,
              'super block: %s at page %d, %s pages, md pages from %d'
              % (mask, start, sb.get('%s_len' % mask), md_start))
    check(md_end * mps <= m0['size'],
          'metadata ends at byte %d, beyond M0 (%d bytes)' % (md_end * mps, m0['size']))
    first_data = (md_end + ppc - 1) // ppc
    check(first_data == m0['size'] // CLUSTER,
          'the first data cluster is %d (md pages end at page %d, %d pages per cluster); M0 '
          'holds %d clusters' % (first_data, md_end, ppc, m0['size'] // CLUSTER))
    rc, _kv, err = bsinspect('md0', '--img', img)
    check(rc == 0, 'bsinspect md0 on M0\'s data area: exit %d: %s' % (rc, err.strip()[-300:]))
    for n in names:
        rc, kv, err = bsinspect('find', '--img', img, '--name', n)
        check(rc == 0, 'bsinspect find %s on M0\'s data area: exit %d: %s'
              % (n, rc, err.strip()[-300:]))
        log('lvol %s: root md page on M0: %s', n, kv)
    log('md_on_member0: metadata within M0 (%d pages of %d bytes, up to page %d), data from '
        'cluster %d, %d bytes of load data all on M1', md_end, mps, md_end, first_data, written)


# ---------------------------------------------------------------------------
# 3. grow_under_load
# ---------------------------------------------------------------------------

@S.case('grow_under_load')
def grow_under_load(ctx):
    """Store on [M0 8 MiB, M1 16 MiB], max_growable_size 64 MiB, one 32 MiB thin lvol. Load A
    fills M1's clusters (first half of the lvol); during it M2 (16 MiB) is created, appended and
    the store grown; load B then runs on the second half, whose clusters only M2 can hold. Both
    journals verify; M1 got exactly A's bytes and M2 exactly B's; the store's data clusters grew
    by |M2| / cluster; no member reports an error."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    m1 = w.mirror('M1', 16 * MiB)
    c.dnv_concat_create(CONCAT, ['M0', 'M1'], ALIGN)
    m2_size = 16 * MiB
    # A live grow stops at the used-cluster mask reserved at creation (max_growable_size).
    lvs = create_store(c, m0['size'], max_growable_size=64 * MiB)
    data0 = int(lvs['total_data_clusters'])
    check(data0 == m1['size'] // CLUSTER, 'store has %d data clusters, M1 holds %d'
          % (data0, m1['size'] // CLUSTER))
    check(int(lvs.get('max_growable_size', 0)) >= m0['size'] + m1['size'] + m2_size,
          'store can grow to %s bytes only' % lvs.get('max_growable_size'))
    lv = create_lvol(c, 'lv', (m1['size'] + m2_size) // MiB)
    half = m1['size'] // BS
    s0 = snapshot(c, ['M0', 'M1'])

    load_a = Load(c, 'grow_a', lv, 0, half, journal(ctx, 'grow_a'), qd=LOAD_QD,
                  write_pct=WRITE_PCT, io_blocks=IO_BLOCKS, assume_zero=True).start()
    load_b = None
    try:
        wait_until(lambda: free_clusters(c) == 0, 60, 0.1,
                   'load A to allocate every data cluster of the store (all of M1)')
        check(lvol_allocated(c, lv) == data0, 'the lvol owns %d clusters, expected %d'
              % (lvol_allocated(c, lv), data0))
        log('M1 is full; growing under load A (%d IOs so far)', load_a.ios())

        w.mirror('M2', m2_size)
        st = c.dnv_concat_append(CONCAT, 'M2')
        log('appended: %s', describe_concat(st))
        total = m0['size'] + m1['size'] + m2_size
        check(int(st.get('size', 0)) == total, 'concat size %s after the append, expected %d'
              % (st.get('size'), total))
        got = [(m.get('bdev'), m.get('state'), int(m.get('offset', -1)), int(m.get('size', -1)))
               for m in st.get('members', [])]
        want = [('M0', 'present', 0, m0['size']), ('M1', 'present', m0['size'], m1['size']),
                ('M2', 'present', m0['size'] + m1['size'], m2_size)]
        check(got == want, 'members after the append %r, expected %r' % (got, want))
        info = bdev_info(c, CONCAT)
        check(int(info.get('num_blocks', 0)) * BS == total,
              'bdev_get_bdevs %s: %s blocks after the append, expected %d bytes'
              % (CONCAT, info.get('num_blocks'), total))
        check(c.call('bdev_lvol_grow_lvstore', {'lvs_name': LVS}) is True,
              'bdev_lvol_grow_lvstore did not answer true')
        lvs = lvs_info(c)
        log('grown: %s', lvs)
        check(int(lvs['total_data_clusters']) == data0 + m2_size // CLUSTER
              and int(lvs['free_clusters']) == m2_size // CLUSTER,
              'after the grow the store has %s data clusters, %s free; expected %d and %d'
              % (lvs.get('total_data_clusters'), lvs.get('free_clusters'),
                 data0 + m2_size // CLUSTER, m2_size // CLUSTER))
        sa = load_a.status()
        check(int(sa.get('violations', 0)) == 0 and int(sa.get('write_failures', 0)) == 0
              and int(sa.get('read_failures', 0)) == 0,
              'load A during the append and grow: %r' % sa)

        ios_at_grow = load_a.ios()
        load_b = Load(c, 'grow_b', lv, half, half, journal(ctx, 'grow_b'), qd=LOAD_QD,
                      write_pct=WRITE_PCT, io_blocks=IO_BLOCKS, assume_zero=True).start()
        wait_until(lambda: free_clusters(c) == 0 and load_a.ios() >= ios_at_grow + 1000
                   and load_b.ios() >= 1000, 120, 0.1,
                   'load B to allocate every cluster of M2, with both loads running')
    finally:
        stats_a = load_a.stop()
        stats_b = load_b.stop() if load_b else None
    checker.assert_load_clean(stats_a)
    checker.assert_load_clean(stats_b)

    s1 = snapshot(c, ['M0', 'M1', 'M2'])
    d = delta(s0, s1)
    show(d, 'loads A and B, the append and the grow')
    bytes_a, bytes_b = load_bytes(stats_a), load_bytes(stats_b)
    check(d[('io', 'M1', 'bytes_written')] == bytes_a,
          'M1 got %d bytes of writes; load A (whose clusters are all on M1) wrote %d'
          % (d[('io', 'M1', 'bytes_written')], bytes_a))
    check(d[('io', 'M2', 'bytes_written')] == bytes_b,
          'M2 got %d bytes of writes; load B (whose clusters only M2 can hold) wrote %d'
          % (d[('io', 'M2', 'bytes_written')], bytes_b))
    check(d[('mirror', 'M2', 'writes')] > 0, 'M2 has no writes')
    check(lvol_allocated(c, lv) == data0 + m2_size // CLUSTER,
          'the lvol owns %d clusters, expected %d' % (lvol_allocated(c, lv),
                                                      data0 + m2_size // CLUSTER))

    verify(w, lv, 0, half, journal(ctx, 'grow_a'))
    verify(w, lv, half, half, journal(ctx, 'grow_b'))

    st = concat_st(c)
    log('after the loads: %s', describe_concat(st))
    check(st.get('state') == 'online' and st.get('operation') is None,
          'concat state %s, operation %s' % (st.get('state'), st.get('operation')))
    for m in st['members']:
        check(m.get('state') == 'present' and int(m.get('errors', -1)) == 0
              and int(m.get('refused', -1)) == 0 and m.get('last_error') is None,
              'member %s: %r' % (m.get('bdev'), m))
    log('grow_under_load: %d data clusters grew to %d; load A %d bytes on M1, load B %d on M2',
        data0, data0 + m2_size // CLUSTER, bytes_a, bytes_b)


# ---------------------------------------------------------------------------
# 4. member_error_status
# ---------------------------------------------------------------------------

def inject(c, bdev, io_type, error_type, sct=None, sc=None, num=1):
    params = {'name': bdev, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    if sct is not None:
        params['nvme_sct'] = int(sct)
        params['nvme_sc'] = int(sc)
    c.call('bdev_error_inject_error', params)
    log('inject on %s: %s %s x%d%s', bdev, io_type, error_type, num,
        '' if sct is None else ' sct %#x sc %#x' % (sct, sc))


def clear_injection(c, bdev):
    c.call('bdev_error_inject_error', {'name': bdev, 'io_type': 'clear', 'error_type': 'failure',
                                       'num': 0})


def expect_last_error(c, bdev, errors_before, status, sct=None, sc=None):
    """Member bdev of the concat counted one more error and recorded this status; the member
    stays present and the concat online (DESIGN 1.6)."""
    st = concat_st(c)
    m = member_by_bdev(st, bdev)
    check(st.get('state') == 'online', 'concat went %s after a member error' % st.get('state'))
    check(m.get('state') == 'present', 'member %s went %s after an IO error'
          % (bdev, m.get('state')))
    check(int(m.get('errors', 0)) == errors_before + 1, 'member %s counts %s errors, expected %d'
          % (bdev, m.get('errors'), errors_before + 1))
    le = m.get('last_error') or {}
    want = {'status': status}
    if sct is not None:
        want.update({'nvme_sct': sct, 'nvme_sc': sc})
    got = dict((k, le.get(k)) for k in want)
    check(got == want, 'member %s last_error %r, expected %r' % (bdev, le, want))
    return m


def member_errors(c, bdev):
    return int(member_by_bdev(concat_st(c), bdev).get('errors', 0))


@S.case('member_error_status')
def member_error_status(ctx):
    """Concat [M0, E], E an error bdev over a one-leg mirror. Injected on E: Capacity Exceeded
    on a write, Unrecovered Read Error on a read, a plain failure on a write; dnvtest_io on the
    concat gets exactly that status, M0's range works meanwhile, the concat stays online with
    last_error set, and the IO works again once the injection is used up. With a store on the
    concat, lvol IO to E's range fails (DESIGN 13, point 3) and works again afterwards."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    w.mirror('M1', 16 * MiB)
    # Over a mirror: an error bdev copies its base's write cache flag, so one over malloc or AIO
    # would be refused (DESIGN 4.1).
    c.call('bdev_error_create', {'base_name': 'M1'})
    err = 'EE_M1'
    c.dnv_concat_create(CONCAT, ['M0', err], ALIGN)
    e0 = m0['size'] // BS          # the concat's first block on E
    lba = e0 + 8
    n = 4
    content = SEEDS.one()
    io_ok(c, CONCAT, 'write', lba, n, content)

    steps = (('write', 'nvme_failure', SCT_GENERIC, SC_CAPACITY_EXCEEDED, 'Capacity Exceeded'),
             ('read', 'nvme_failure', SCT_MEDIA, SC_UNRECOVERED_READ_ERROR,
              'Unrecovered Read Error'),
             ('write', 'failure', None, None, 'a plain failure'))
    for op, etype, sct, sc, label in steps:
        inject(c, err, op, etype, sct, sc)
        # M0's range is not affected while the injection waits on E.
        s = SEEDS.one()
        io_ok(c, CONCAT, 'write', 8, n, s)
        expect_seeds(c, CONCAT, 8, n, s, 'M0\'s range during an injection on E')
        before = member_errors(c, err)
        seed = SEEDS.one() if op == 'write' else None
        res = checker.io(c, CONCAT, op, lba, n, seed)
        log('%s on the concat with %s injected on E: %s', op, label, checker.describe_io(res))
        check(res.get('status') == 'failed', '%s with %s injected: %s'
              % (op, label, checker.describe_io(res)))
        if sct is not None:
            want = (sct, sc)
            expect_last_error(c, err, before, 'nvme_error', sct, sc)
        else:
            # A plain FAILED reads as Internal Device Error through spdk_bdev_io_get_nvme_status.
            want = (SCT_GENERIC, SC_INTERNAL_DEVICE_ERROR)
            expect_last_error(c, err, before, 'failed')
        got = (res.get('nvme_sct'), res.get('nvme_sc'))
        check(got == want, '%s on the concat with %s injected on E: sct/sc %r, expected %r'
              % (op, label, got, want))
        # The injection is used up: the same IO works.
        if op == 'write':
            content = SEEDS.one()
            io_ok(c, CONCAT, 'write', lba, n, content)
        expect_seeds(c, CONCAT, lba, n, content, 'E\'s range after the injection')
        log('%s: the concat\'s consumer got sct %#x sc %#x, as E completed it', label, *want)

    # With a store on the concat (the store's claim needs no other writer: close dnvtest's).
    clear_injection(c, err)
    c.call('dnvtest_close', {'bdev': CONCAT})
    create_store(c, m0['size'])
    lv = create_lvol(c, 'lv', 8)
    content = SEEDS.one()
    io_ok(c, lv, 'write', 0, 8, content)
    check(lvol_allocated(c, lv) == 1, 'the lvol owns %d clusters after one write'
          % lvol_allocated(c, lv))    # on E: every data cluster is
    for op, sct, sc, label in (('read', SCT_MEDIA, SC_UNRECOVERED_READ_ERROR,
                                'Unrecovered Read Error'),
                               ('write', SCT_GENERIC, SC_CAPACITY_EXCEEDED, 'Capacity Exceeded')):
        inject(c, err, op, 'nvme_failure', sct, sc)
        before = member_errors(c, err)
        seed = SEEDS.one() if op == 'write' else None
        res = checker.io(c, lv, op, 0, 8, seed)
        log('%s on the lvol with %s injected on E: %s (the concat passed sct %#x sc %#x up; the '
            'blob bdev turns any failure into -EIO, DESIGN 13 point 3)', op, label,
            checker.describe_io(res), sct, sc)
        check(res.get('status') == 'failed', 'lvol %s with %s injected on E: %s'
              % (op, label, checker.describe_io(res)))
        expect_last_error(c, err, before, 'nvme_error', sct, sc)
        lvs_info(c)
        check(bdev_info(c, lv) is not None, 'the lvol went away after an IO error')
        if op == 'write':
            content = SEEDS.one()
            io_ok(c, lv, 'write', 0, 8, content)
        expect_seeds(c, lv, 0, 8, content, 'the lvol after the injection')
    log('member_error_status: exact statuses at the concat, failures at the lvol, concat online')


# ---------------------------------------------------------------------------
# 5. write_zeroes_unmap
# ---------------------------------------------------------------------------

@S.case('write_zeroes_unmap')
def write_zeroes_unmap(ctx):
    """Concat [M0 8 MiB, M1 16 MiB]. A Write Zeroes across the M0/M1 end: each mirror's
    write_zeroes counter and the concat's per-member write_zeroes rise by 1, no mirror counts a
    write, and no bytes_written rises (the concat's, the mirrors'), and the range reads zeros.
    One within M1: only M1's counters rise. An Unmap across the end: each mirror's unmaps and the
    concat's per-member unmaps rise by 1, nothing is written."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    w.mirror('M1', 16 * MiB)
    c.dnv_concat_create(CONCAT, ['M0', 'M1'], ALIGN)
    mirrors = ['M0', 'M1']
    end = m0['size'] // BS
    k = 16

    def no_write(names):
        out = {('io', CONCAT, 'num_write_ops'): 0, ('io', CONCAT, 'bytes_written'): 0}
        for m in names:
            out[('io', m, 'num_write_ops')] = 0
            out[('io', m, 'bytes_written')] = 0
            out[('mirror', m, 'writes')] = 0
        return out

    # Write Zeroes across the end, over a pattern.
    checker.write_blocks(c, CONCAT, end - k, 2 * k, SEEDS.one())
    s0 = snapshot(c, mirrors)
    io_ok(c, CONCAT, 'write_zeroes', end - k, 2 * k)
    d = delta(s0, snapshot(c, mirrors))
    show(d, 'Write Zeroes across the M0/M1 end')
    want = no_write(mirrors)
    want.update({('mirror', 'M0', 'write_zeroes'): 1, ('mirror', 'M1', 'write_zeroes'): 1,
                 ('member', 'M0', 'write_zeroes'): 1, ('member', 'M1', 'write_zeroes'): 1,
                 ('mirror', 'M0', 'unmaps'): 0, ('mirror', 'M1', 'unmaps'): 0,
                 ('member', 'M0', 'unmaps'): 0, ('member', 'M1', 'unmaps'): 0})
    expect_counts(d, want, 'Write Zeroes across the M0/M1 end')
    expect_seeds(c, CONCAT, end - k, 2 * k, 0, 'the range after Write Zeroes')

    # Write Zeroes within M1: one piece.
    checker.write_blocks(c, CONCAT, end + 64, 8, SEEDS.one())
    s1 = snapshot(c, mirrors)
    io_ok(c, CONCAT, 'write_zeroes', end + 64, 8)
    d = delta(s1, snapshot(c, mirrors))
    show(d, 'Write Zeroes within M1')
    want = no_write(mirrors)
    want.update({('mirror', 'M0', 'write_zeroes'): 0, ('mirror', 'M1', 'write_zeroes'): 1,
                 ('member', 'M0', 'write_zeroes'): 0, ('member', 'M1', 'write_zeroes'): 1})
    expect_counts(d, want, 'Write Zeroes within M1')
    expect_seeds(c, CONCAT, end + 64, 8, 0, 'M1\'s range after Write Zeroes')

    # Unmap across the end.
    s2 = snapshot(c, mirrors)
    io_ok(c, CONCAT, 'unmap', end - k, 2 * k)
    d = delta(s2, snapshot(c, mirrors))
    show(d, 'Unmap across the M0/M1 end')
    want = no_write(mirrors)
    want.update({('mirror', 'M0', 'unmaps'): 1, ('mirror', 'M1', 'unmaps'): 1,
                 ('member', 'M0', 'unmaps'): 1, ('member', 'M1', 'unmaps'): 1,
                 ('io', 'M0', 'num_unmap_ops'): 1, ('io', 'M1', 'num_unmap_ops'): 1,
                 ('io', CONCAT, 'num_unmap_ops'): 1,
                 ('mirror', 'M0', 'write_zeroes'): 0, ('mirror', 'M1', 'write_zeroes'): 0,
                 ('member', 'M0', 'write_zeroes'): 0, ('member', 'M1', 'write_zeroes'): 0})
    expect_counts(d, want, 'Unmap across the M0/M1 end')
    log('write_zeroes_unmap: one Write Zeroes or Unmap per member touched, never a write')


# ---------------------------------------------------------------------------
# 6. member_removed
# ---------------------------------------------------------------------------

@S.case('member_removed')
def member_removed(ctx):
    """Store on [M0 8 MiB, M1 16 MiB], a thin lvol under a journaled load; dnv_mirror_delete
    M1: the concat stays online in bdev_get_bdevs with its size, M1 ends closed (through removed,
    which only unit test 12 sees: the lane polls after the delete has answered, when M1 is
    already closed), IO to M1's range fails (load, lvol, concat) while M0's works (the super
    block reads);
    dnv_concat_delete is refused with -EBUSY; bdev_lvol_unload_lvstore with abandon, then
    dnv_concat_delete, succeed; M0 is then free and can be deleted."""
    w = World(ctx)
    c = w.c
    m0 = w.mirror('M0', 8 * MiB)
    m1 = w.mirror('M1', 16 * MiB)
    c.dnv_concat_create(CONCAT, ['M0', 'M1'], ALIGN)
    size = int(concat_st(c)['size'])
    create_store(c, m0['size'])
    lv_mib = 8
    lv = create_lvol(c, 'lv', lv_mib)
    content = SEEDS.one()
    io_ok(c, lv, 'write', 0, 8, content)
    cb = CLUSTER // BS
    lv_blocks = lv_mib * MiB // BS
    # The load keeps off the lvol's first cluster, which holds the write above.
    load = Load(c, 'removed', lv, cb, lv_blocks - cb, journal(ctx, 'removed'), qd=8,
                write_pct=WRITE_PCT, io_blocks=IO_BLOCKS, assume_zero=True).start()
    stats = None
    try:
        wait_until(lambda: load.ios() >= 1000, 60, 0.1, 'the load to do 1000 IOs')

        log('deleting M1 under the concat (the deposed primary\'s case)')
        c.dnv_mirror_delete('M1')
        common.wait_mirror_gone(c, 'M1')
        seen = []

        def closed():
            s = member_by_bdev(concat_st(c), 'M1').get('state')
            if not seen or seen[-1] != s:
                seen.append(s)
            return s == 'closed'
        # The first poll always sees "closed", by construction: dnv_mirror_delete answers from
        # the mirror's unregister callback (dnv_delete_unreg_done), which SPDK calls only after
        # the last descriptor of M1 is closed (lib/bdev/bdev.c: bdev_close, bdev_destroy_cb), and
        # the concat sets "closed" where it closes M1 (dnv_concat_detached). The lane checks the
        # end state and that no other state shows; the order removed -> closed is unit test 12's
        # (DESIGN 10, 11 point 6).
        wait_until(closed, 30, 0.05, 'member M1 to be closed')
        log('member M1 states seen: %s', ' -> '.join(seen))
        check(set(seen) <= {'removed', 'closed'}, 'member M1 went through %r' % seen)

        def failures(st):
            return sum(int(st.get(k, 0) or 0) for k in ('write_failures', 'read_failures',
                                                         'submit_failures'))
        wait_until(lambda: failures(load.status()) > 0, 30, 0.1,
                   'the load to see IO to M1\'s range fail')
    finally:
        stats = load.stop()
    checker.assert_load_clean(stats, allow_write_failures=True, allow_read_failures=True)

    st = concat_st(c)
    log('after the removal: %s', describe_concat(st))
    check(st.get('state') == 'online' and int(st.get('size', 0)) == size,
          'concat state %s, size %s after a member was removed; expected online, %d'
          % (st.get('state'), st.get('size'), size))
    got = [(m.get('bdev'), m.get('state'), int(m.get('offset', -1)), int(m.get('size', -1)))
           for m in st.get('members', [])]
    want = [('M0', 'present', 0, m0['size']), ('M1', 'closed', m0['size'], m1['size'])]
    check(got == want, 'members after the removal %r, expected %r' % (got, want))
    info = bdev_info(c, CONCAT)
    check(info is not None and int(info.get('num_blocks', 0)) * BS == size,
          'bdev_get_bdevs %s after the removal: %r' % (CONCAT, info))
    check(lvs_info(c) is not None, 'the store went away')

    # IO to M1's range fails, M0's works.
    res = checker.io(c, lv, 'read', 0, 8)
    check(res.get('status') == 'failed', 'lvol read of a cluster on M1 after M1 was removed: %s'
          % checker.describe_io(res))
    raw = c.call('dnvtest_read_raw', {'bdev': CONCAT, 'offset_blocks': 0, 'num_blocks': 1})
    check(raw.get('status') == 'success'
          and base64.b64decode(raw.get('data', ''))[:len(SUPER_MAGIC)] == SUPER_MAGIC,
          'the store\'s super block (concat block 0, on M0) does not read: %s'
          % checker.describe_io(raw))
    end = m0['size'] // BS
    raw = c.call('dnvtest_read_raw', {'bdev': CONCAT, 'offset_blocks': end, 'num_blocks': 1})
    check(raw.get('status') == 'failed', 'concat block %d (M1\'s first) read after M1 was '
          'removed: %s' % (end, checker.describe_io(raw)))
    m = member_by_bdev(concat_st(c), 'M1')
    check(int(m.get('refused', 0)) > 0, 'the concat counts no piece it failed itself for the '
          'removed member: %r' % m)

    # Delete is refused while the store is on the concat (DESIGN 13, point 1).
    expect_error(errno.EBUSY, 'dnv_concat_delete with a store on the concat',
                 c.dnv_concat_delete, CONCAT)
    check(concat_st(c).get('state') == 'online', 'the refused delete changed the concat')
    lvs_info(c)

    for b in (lv, CONCAT):
        c.call('dnvtest_close', {'bdev': b})
    check(c.call('bdev_lvol_unload_lvstore', {'lvs_name': LVS, 'abandon': True}) is True,
          'bdev_lvol_unload_lvstore with abandon did not answer true')
    check(c.call('bdev_lvol_get_lvstores') == [], 'a store is still listed after the unload')
    check(c.dnv_concat_delete(CONCAT) is True, 'dnv_concat_delete did not answer true')
    check(CONCAT not in concat_names(c) and CONCAT not in bdev_names(c),
          'the concat is still there after its delete')
    check(not claimed(c, 'M0'), 'M0 is still claimed after the concat was deleted')
    c.dnv_mirror_delete('M0')
    common.wait_mirror_gone(c, 'M0')
    log('member_removed: a hole that fails IO; the concat stayed until the store was let go')


# ---------------------------------------------------------------------------
# 7. refusals
# ---------------------------------------------------------------------------

@S.case('refusals')
def refusals(ctx):
    """The refusals of DESIGN 8 on real bdevs, at create, append and delete: the error codes,
    and afterwards no concat registered and no member left claimed. A refused append leaves
    the concat as it was, and a later good append works."""
    w = World(ctx)
    c = w.c
    for name in ('R0', 'R1', 'R2'):
        w.mirror(name, 8 * MiB)
    w.mirror('R16', 16 * MiB)
    w.aio('aw', 8 * MiB)                            # AIO: a volatile write cache
    c.call('bdev_malloc_create', {'name': 'mw', 'num_blocks': 8 * MiB // BS, 'block_size': BS})
    c.call('bdev_malloc_create', {'name': 'm512', 'num_blocks': 8 * MiB // 512,
                                  'block_size': 512})
    c.call('bdev_malloc_create', {'name': 'mmd', 'num_blocks': 8 * MiB // BS, 'block_size': BS,
                                  'md_size': 8})
    # A bdev without a write cache and without native Write Zeroes: SPDK's raid0 (DESIGN 1)
    raid = None
    if 'bdev_raid_create' in spdk_proc.rpc_methods(c):
        w.mirror('RA', 8 * MiB)
        w.mirror('RB', 8 * MiB)
        c.call('bdev_raid_create', {'name': 'r0', 'raid_level': 'raid0', 'strip_size_kb': 64,
                                    'base_bdevs': ['RA', 'RB']})
        raid = 'r0'
    else:
        log('WARNING: this dnv_tgt has no bdev_raid_create; the -ENOTSUP refusal (a member '
            'without native Write Zeroes) is left to the unit tests')
    free = ['R0', 'R1', 'R2', 'R16', 'aw', 'mw', 'm512', 'mmd'] + ([raid] if raid else [])
    good = {}                                      # concat name -> its members

    def nothing_left(what):
        check(concat_names(c) == sorted(good), '%s: concats %r, expected %r'
              % (what, concat_names(c), sorted(good)))
        held = set(m for ms in good.values() for m in ms)
        bad = [b for b in free if b not in held and claimed(c, b)]
        check(not bad, '%s: left claimed: %r' % (what, bad))

    def create_refused(err, what, members, alignment=ALIGN, name='cx'):
        existed = bdev_info(c, name) is not None
        expect_error(err, 'create: ' + what, c.dnv_concat_create, name, members, alignment)
        check(existed or bdev_info(c, name) is None,
              'create: %s: a bdev %s is registered' % (what, name))
        nothing_left('create: ' + what)

    create_refused(errno.EINVAL, 'no member', [])
    create_refused(errno.EINVAL, 'alignment 0', ['R0'], alignment=0)
    create_refused(errno.EINVAL, 'alignment not a multiple of the block size', ['R0'],
                   alignment=ALIGN + 512)
    create_refused(errno.EINVAL, 'alignment of 2^32 blocks', ['R0'], alignment=BS << 32)
    create_refused(errno.E2BIG, '257 members', ['x%d' % i for i in range(257)])
    create_refused(errno.EEXIST, 'the name of an existing bdev', ['R1'], name='R0')
    create_refused(errno.ENODEV, 'a missing member', ['nobdev'])
    create_refused(errno.ENODEV, 'a missing second member', ['R0', 'nobdev'])
    create_refused(errno.EPERM, 'a member claimed elsewhere (a mirror\'s leg)', ['R0_leg'])
    io_ok(c, 'R1', 'write', 0, 1, SEEDS.one())    # dnvtest now holds R1 open for writing
    create_refused(errno.EPERM, 'a member open for writing elsewhere', ['R0', 'R1'])
    check(c.call('dnvtest_close', {'bdev': 'R1'}) is True, 'dnvtest had no descriptor of R1')
    create_refused(errno.EINVAL, 'a member with 512-byte blocks', ['R0', 'm512'])
    create_refused(errno.EINVAL, 'a member with per-block metadata', ['R0', 'mmd'])
    create_refused(errno.EINVAL, 'a malloc member (volatile write cache)', ['mw'])
    create_refused(errno.EINVAL, 'an AIO member (volatile write cache)', ['R0', 'aw'])
    create_refused(errno.EINVAL, 'a member not a multiple of the alignment', ['R0'],
                   alignment=16 * MiB)
    create_refused(errno.EINVAL, 'a duplicate member', ['R0', 'R0'])
    if raid:
        create_refused(errno.ENOTSUP, 'a member without native Write Zeroes (raid0)', [raid])

    # Good concats: cg (8 MiB alignment) on R2, ch (16 MiB alignment) on R16.
    c.dnv_concat_create('cg', ['R2'], ALIGN)
    good['cg'] = ['R2']
    c.dnv_concat_create('ch', ['R16'], 16 * MiB)
    good['ch'] = ['R16']
    create_refused(errno.EINVAL, 'a dnv_concat member', ['cg'])
    nothing_left('two good concats')
    cg_before = concat_st(c, 'cg')

    def append_refused(err, what, member, name='cg'):
        expect_error(err, 'append: ' + what, c.dnv_concat_append, name, member)
        nothing_left('append: ' + what)
        for cn in good:
            st = concat_st(c, cn)
            check(st.get('state') == 'online' and st.get('operation') is None
                  and [m.get('bdev') for m in st.get('members', [])] == good[cn],
                  'append: %s: concat %s is now %s' % (what, cn, describe_concat(st)))
        check(int(concat_st(c, 'cg')['size']) == int(cg_before['size']),
              'append: %s: the size of cg changed' % what)

    append_refused(errno.ENODEV, 'to a missing concat', 'R0', name='nocat')
    append_refused(errno.ENODEV, 'a missing member', 'nobdev')
    append_refused(errno.EINVAL, 'a member already in it', 'R2')
    append_refused(errno.EINVAL, 'the concat itself', 'cg')
    append_refused(errno.EINVAL, 'another concat', 'ch')
    append_refused(errno.EINVAL, 'a member not a multiple of the alignment', 'R0', name='ch')
    append_refused(errno.EINVAL, 'a member with 512-byte blocks', 'm512')
    append_refused(errno.EINVAL, 'a malloc member (volatile write cache)', 'mw')
    append_refused(errno.EPERM, 'a member claimed elsewhere (a mirror\'s leg)', 'R0_leg')
    if raid:
        append_refused(errno.ENOTSUP, 'a member without native Write Zeroes (raid0)', raid)

    # After the refusals a good append still works.
    st = c.dnv_concat_append('cg', 'R0')
    good['cg'] = ['R2', 'R0']
    check(int(st.get('size', 0)) == 16 * MiB
          and [(m.get('bdev'), int(m.get('offset', -1))) for m in st.get('members', [])]
          == [('R2', 0), ('R0', 8 * MiB)],
          'the append after the refusals: %s' % describe_concat(st))
    nothing_left('a good append')

    expect_error(errno.ENODEV, 'delete: a missing concat', c.dnv_concat_delete, 'nocat')
    for cn in ('cg', 'ch'):
        check(c.dnv_concat_delete(cn) is True, 'dnv_concat_delete %s did not answer true' % cn)
        del good[cn]
    nothing_left('after deleting every concat')
    names = bdev_names(c)
    check('cg' not in names and 'ch' not in names, 'a deleted concat is still registered')
    log('refusals: every refusal answered its code and left nothing claimed or registered')


if __name__ == '__main__':
    sys.exit(S.main())
