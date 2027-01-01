#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_stripe lane tests (stripe/design/DESIGN.md section 13.1), suite "stripe".

One dnv_tgt ("mod" of python/dnv_lane.py's layout) per case, with the CN settings: auto-examine
off (dnv_lane) and zero-on-allocate on (bdev_lvol_set_options before any store). Members are thin
lvols in four lvol stores lvs0..lvs3, each on its own AIO file (fallocate) in the case's folder,
made as the lab makes a slice's store: cluster 1 MiB, clear method none, and a metadata region of
one cluster (the fork's md_size), so that a store of D MiB of data has exactly D data clusters.
A member is given by its alias, lvs<i>/<name>, as the lab gives it; an lvol reports no write cache
whatever its store's device does, so the stripe takes it. dnvtest's cached write handles are
closed (dnvtest_close) before a claim that they would make fail: a view on a source, a gate on a
stripe.

dnvtest stamps a block with the LBA it was written at, within the bdev it was written to, and
dnvtest_io decodes a block read at any other LBA as garbage. A member block m holds stripe block
x >= m, and a view block m shows source block x >= m, so the member and view checks read raw
blocks (dnvtest_read_raw) and decode the stamped LBA here (bytes 8-15 of the pattern, CRC32C
checked), against this file's copy of the maps of DESIGN 2.2, 2.3 and 2.5, which is checked
against brute force before the first case.

Cases, in order (DESIGN 13.1):

  layout               status, bdev_get_bdevs, claims; a pattern over three rows and a part of a
                       fourth lands on each member at the map's offsets, one member write per piece
                       the bdev layer cuts (unit ends, 32 blocks)
  refusals             the refusals of DESIGN 9 that real bdevs produce; nothing left registered or
                       claimed
  unmap_whole_ranges   a discard frees whole clusters in every member's lvol (U 512 KiB, cluster
                       1 MiB); the discard checks of the lab's discard case at 2 and 4 members
  write_zeroes         Write Zeroes over partial units at both ends: one piece per member, never a
                       write; zeros inside, the pattern outside, unallocated clusters stay so
  nvme_status          an error bdev's NVMe statuses, then a real full store: Capacity Exceeded
                       reaches dnvtest_io on the stripe unchanged, the other members serve
  member_removed       bdev_lvol_delete of a member under a load: a hole that fails IO, the stripe
                       stays; then its delete
  delete_claimed       a gate on the stripe: delete refused (-EBUSY); the gate's release; delete
  reset                an idle reset is skipped by the layer; one that does not drain ends FAILED
                       and reaches no member (a write pending below stays pending)
  view_read_only       four views of one malloc source: refusals, UUIDs, sizes, READ only, each
                       view shows the source blocks of 2.5, the source cannot be written
  view_clone           an esnap clone per store over the views; a stripe over the clones reads the
                       source; a takeover's order: views before the store loads (and the other
                       order: a degraded clone until its store is loaded again)
  view_source_removed  the source deleted under four views: they let it go, fail reads, stay

Capacity Exceeded from one full slice reaching the host is the lab's case stripe_no_space;
nvme_status is its in-process check (DESIGN 13.2).

Needs the fork's md_size option of bdev_lvol_create_lvstore, bdev_lvol_get_allocated_clusters and
bdev_lvol_load_lvstore, and dnvtest_io's op "reset"; and SPDK's error, null and malloc bdevs, which
dnv_tgt links.

Usage (on a test VM, from a dnv stage; scripts/vm-run.sh stripe runs it):
    python3 -B dnv/stripe/test/lane/test_stripe.py [--only NAME[,NAME...]] [--repeat K] [--list]
"""

import sys
sys.dont_write_bytecode = True

import base64
import errno
import os
import struct
import time
import uuid

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                                'python'))
import dnv_lane                           # noqa: E402
from dnv_lane import check, log           # noqa: E402
import common                             # noqa: E402  (mirror/test/harness, via dnv_lane)
from common import MiB, TestFail, wait_until  # noqa: E402
import checker                            # noqa: E402
from checker import SEEDS, Load           # noqa: E402
import sbdecode                           # noqa: E402

S = dnv_lane.Suite('stripe', __doc__)

BS = 4096                 # block size of every member, stripe and view (volumes use 4096)
CLUSTER = 1 * MiB         # store cluster (decision row 19)
CB = CLUSTER // BS        # blocks per cluster
MD_SIZE = 1 * MiB         # each store's metadata region (md_size): one cluster
UNIT = 1 * MiB            # the default stripe unit (decision row 19)
U = UNIT // BS            # blocks per 1 MiB unit
N = 4                     # members of a stripe here unless a case says otherwise (the 4-slice pass)
STORE_MIB = 64            # data of each store unless a case says otherwise
MAX_IO = checker.MAX_IO_BLOCKS   # blocks per dnvtest_io (1024)
RAW_MAX = 16              # blocks per dnvtest_read_raw
# The bdev layer caps a read or write of a bdev with 4 KiB buffer alignment at the iobuf large
# buffer, (132 KiB - 4095) / 4096 = 32 blocks (DESIGN 5.2): the stripe takes its members' alignment,
# an lvol its store's, and an AIO bdev 4 KiB.
MAX_RW = 32
STRIPE = 's0'
GATE = 'g0'
SRC = 'src'               # a view's source: a malloc bdev (a bdev_nvme bdev in the lab)
SRC_SIZE = 16 * MiB
NULL_UUID = '00000000-0000-0000-0000-000000000000'

PATTERN_MAGIC = b'DNVTSTBK'   # first bytes of a block dnvtest wrote (app/dnv_tgt/dnvtest.h)

# NVMe statuses (sct, sc): NVMe base specification; include/spdk/nvme_spec.h
CAPACITY_EXCEEDED = (0, 0x81)
UNRECOVERED_READ_ERROR = (2, 0x81)
INTERNAL_DEVICE_ERROR = (0, 0x06)     # also what a plain FAILED reads as
ANA_INACCESSIBLE = (3, 0x02)
JSONRPC_INVALID_PARAMS = -32602

IO_KEYS = ('num_read_ops', 'bytes_read', 'num_write_ops', 'bytes_written', 'num_unmap_ops')
MEMBER_KEYS = ('errors', 'refused', 'unmaps', 'write_zeroes')   # dnv_stripe_get, per member


def st_text(st):
    return '%d/0x%02x' % tuple(st)


# ---------------------------------------------------------------------------
# The maps (DESIGN 2.2, 2.3, 2.5), u in blocks (the lab has its own copy, DESIGN 13.3)
# ---------------------------------------------------------------------------

def map_member(x, n, u):
    """DESIGN 2.2: (member i, member block m) of stripe block x."""
    s, r = divmod(x, u)
    q, i = divmod(s, n)
    return i, q * u + r


def map_stripe(i, m, n, u):
    """DESIGN 2.2: the stripe block that holds block m of member i (the inverse)."""
    q, r = divmod(m, u)
    return (q * n + i) * u + r


def below(x, i, n, u):
    """DESIGN 2.3: F_i(x), the number of member i's blocks below stripe block x."""
    row = n * u
    return (x // row) * u + min(max(x % row - i * u, 0), u)


def share(a, b, i, n, u):
    """DESIGN 2.3: member i's share of the stripe range [a, b), as the member range (lo, hi)."""
    return below(a, i, n, u), below(b, i, n, u)


def view_source(m, i, n, u):
    """DESIGN 2.5: the source block that block m of view i of a stripe (n, u) shows."""
    return map_stripe(i, m, n, u)


def rw_pieces(offset, num, n, u, cap=MAX_RW):
    """The member IOs of one read or write of num blocks at offset, as the bdev layer cuts it for
    the stripe (DESIGN 5.2): a piece ends at a unit end or after cap blocks, counted from the IO's
    start and from each unit start. Returns [(member, member block, blocks)]."""
    out = []
    x, end = offset, offset + num
    while x < end:
        k = min(end - x, u - x % u, cap)
        i, m = map_member(x, n, u)
        out.append((i, m, k))
        x += k
    return out


def write_pieces(offset, num, n, u):
    """Pieces per member of checker.write_blocks(offset, num): dnvtest IOs of at most MAX_IO
    blocks, each cut by rw_pieces."""
    count = [0] * n
    done = 0
    while done < num:
        k = min(MAX_IO, num - done)
        for i, _m, _k in rw_pieces(offset + done, k, n, u):
            count[i] += 1
        done += k
    return count


def whole_clusters(lo, hi):
    """The clusters that the member range [lo, hi) covers whole (DESIGN 2.4)."""
    return set(range((lo + CB - 1) // CB, hi // CB)) if hi > lo else set()


_MAPS_CHECKED = []


def self_check_maps():
    """This file's maps against brute force, once per run: every block of 3 rows maps to one
    member block and back; every range's shares are the brute-force sets, contiguous, adding up
    to the range; the stripe over the n view maps is the identity; the examples of DESIGN 2.3."""
    if _MAPS_CHECKED:
        return
    for n in (2, 3, 4):
        for u in (1, 2, 4):
            total = 3 * n * u
            where = [map_member(x, n, u) for x in range(total)]
            check(len(set(where)) == total, 'maps (n %d, u %d): two blocks on one member block'
                  % (n, u))
            for x, (i, m) in enumerate(where):
                check(0 <= i < n and 0 <= m < 3 * u and map_stripe(i, m, n, u) == x,
                      'maps (n %d, u %d): block %d -> (%d, %d) -> %d'
                      % (n, u, x, i, m, map_stripe(i, m, n, u)))
            for a in range(total + 1):
                for b in range(a, total + 1):
                    got = 0
                    for i in range(n):
                        lo, hi = share(a, b, i, n, u)
                        want = [m for (j, m) in where[a:b] if j == i]
                        check(want == list(range(lo, hi)),
                              'maps (n %d, u %d): member %d\'s share of [%d, %d) is [%d, %d), '
                              'brute force %r' % (n, u, i, a, b, lo, hi, want))
                        got += hi - lo
                    check(got == b - a, 'maps (n %d, u %d): the shares of [%d, %d) add up to %d'
                          % (n, u, a, b, got))
            seen = sorted(view_source(m, i, n, u) for i in range(n) for m in range(3 * u))
            check(seen == list(range(total)), 'maps (n %d, u %d): the views do not cover the '
                  'source once' % (n, u))
    for (a, b), want in (((0, 4 * U), {0: (0, U), 1: (0, U), 2: (0, U), 3: (0, U)}),
                         ((0, 3 * U), {0: (0, U), 1: (0, U), 2: (0, U)}),
                         ((5 * U, 6 * U), {1: (U, 2 * U)}),
                         ((7 * U // 2, 9 * U // 2), {3: (U // 2, U), 0: (U, 3 * U // 2)})):
        got = dict((i, share(a, b, i, 4, U)) for i in range(4))
        got = dict((i, r) for i, r in got.items() if r[1] > r[0])
        check(got == want, 'maps: the example [%d, %d) of DESIGN 2.3 gives %r, expected %r'
              % (a, b, got, want))
    _MAPS_CHECKED.append(True)
    log('maps: this file\'s copy agrees with brute force and with the examples of DESIGN 2.3')


# ---------------------------------------------------------------------------
# The world of one case: one dnv_tgt, four stores on AIO files
# ---------------------------------------------------------------------------

class World:
    def __init__(self, ctx, stores=(STORE_MIB,) * N):
        """stores: the data MiB of each store lvs0, lvs1, ... (none for the view cases)."""
        self_check_maps()
        self.ctx = ctx
        self.c = ctx.start('mod')
        # The CN settings: zero-on-allocate is a process switch, set before any store exists.
        check(self.c.call('bdev_lvol_set_options', {'zero_on_allocate': True}) is True,
              'bdev_lvol_set_options zero_on_allocate did not answer true')
        self.uuid = {}            # lvol alias -> the lvol's bdev name (its UUID)
        for i, mib in enumerate(stores):
            self.store(i, mib)

    def aio(self, name, size):
        path = os.path.join(self.ctx.tdir, '%s.img' % name)
        with open(path, 'wb') as f:
            f.truncate(size)
        self.c.call('bdev_aio_create', {'name': name, 'filename': path, 'block_size': BS,
                                        'fallocate': True})
        return path

    def store(self, i, data_mib):
        """Store lvs<i> on AIO bdev aio<i>: md_size + data_mib MiB, data_mib data clusters."""
        aio, lvs = 'aio%d' % i, 'lvs%d' % i
        self.aio(aio, MD_SIZE + data_mib * MiB)
        uid = self.c.call('bdev_lvol_create_lvstore', {
            'bdev_name': aio, 'lvs_name': lvs, 'cluster_sz': CLUSTER, 'clear_method': 'none',
            'md_size': MD_SIZE})
        info = lvs_info(self.c, lvs)
        check('md_size' in info, 'bdev_lvol_get_lvstores reports no md_size (the fork lacks F2?): '
              '%r' % info)
        check(int(info.get('cluster_size', 0)) == CLUSTER and int(info['md_size']) == MD_SIZE
              and int(info.get('total_data_clusters', -1)) == data_mib * MiB // CLUSTER,
              'store %s: %r; expected cluster %d, md_size %d, %d data clusters'
              % (lvs, info, CLUSTER, MD_SIZE, data_mib * MiB // CLUSTER))
        log('store %s (%s) on %s: %d data clusters', lvs, uid, aio, data_mib * MiB // CLUSTER)

    def lvol(self, i, name, size_mib):
        """A thin lvol in store lvs<i>; returns its alias lvs<i>/<name>."""
        alias = 'lvs%d/%s' % (i, name)
        bdev = self.c.call('bdev_lvol_create', {'lvs_name': 'lvs%d' % i, 'lvol_name': name,
                                                'size_in_mib': size_mib, 'thin_provision': True})
        self.uuid[alias] = bdev
        info = bdev_info(self.c, alias)
        check(info is not None and info.get('name') == bdev
              and int(info.get('num_blocks', 0)) * BS == size_mib * MiB,
              'thin lvol %s: bdev_get_bdevs %r' % (alias, info))
        check(not allocated(self.c, alias)[0], 'new thin lvol %s owns clusters' % alias)
        log('thin lvol %s = %s, %d MiB', alias, bdev, size_mib)
        return alias

    def members(self, name, size_mib, n=N):
        """One thin lvol <name> of size_mib in each of the stores lvs0..lvs<n-1>, in that order."""
        return [self.lvol(i, name, size_mib) for i in range(n)]

    def error_bdev(self, alias):
        """An error bdev over the lvol's bdev (named EE_<its UUID>): it copies the lvol's write
        cache flag (none) and forwards the lvol's IO types, so a stripe takes it."""
        base = self.uuid[alias]
        self.c.call('bdev_error_create', {'base_name': base})
        name = 'EE_' + base
        check(bdev_info(self.c, name) is not None, 'bdev_error_create made no %s' % name)
        log('error bdev %s over %s', name, alias)
        return name

    def stripe(self, members, unit=UNIT, name=STRIPE, uid=None):
        """dnv_stripe_create, and the checks of its answer; returns the status."""
        st = self.c.dnv_stripe_create(name, members, unit, uid)
        log('stripe created: %s', describe_stripe(st))
        msize = int(bdev_info(self.c, members[0])['num_blocks']) * BS
        got = [(m.get('index'), m.get('bdev'), m.get('state'), int(m.get('size', -1)))
               for m in st.get('members', [])]
        want = [(i, b, 'present', msize) for i, b in enumerate(members)]
        check(st.get('name') == name and st.get('state') == 'online'
              and st.get('operation') is None and int(st.get('unit', 0)) == unit
              and int(st.get('block_size', 0)) == BS
              and int(st.get('size', 0)) == len(members) * msize and got == want,
              'dnv_stripe_create %s answered %s; expected members %r, unit %d, size %d'
              % (name, describe_stripe(st), want, unit, len(members) * msize))
        if uid is not None:
            check(st.get('uuid') == uid, 'stripe %s has the UUID %s, given %s'
                  % (name, st.get('uuid'), uid))
        return st


# ---------------------------------------------------------------------------
# Status, bdevs, stores
# ---------------------------------------------------------------------------

def stripe_st(c, name=STRIPE):
    res = c.dnv_stripe_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_stripe_get %s returned %r' % (name, res))
    return res[0]


def view_st(c, name):
    res = c.dnv_stripe_view_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_stripe_view_get %s returned %r' % (name, res))
    return res[0]


def stripe_names(c):
    return sorted(st.get('name') for st in (c.dnv_stripe_get() or []))


def view_names(c):
    return sorted(st.get('name') for st in (c.dnv_stripe_view_get() or []))


def slot_text(m):
    return '%s %s err %s ref %s un %s wz %s last %s' % (
        m.get('bdev'), m.get('state'), m.get('errors'), m.get('refused'), m.get('unmaps'),
        m.get('write_zeroes'), m.get('last_error'))


def describe_stripe(st):
    return '%s %s size %s unit %s op %s | %s' % (
        st.get('name'), st.get('state'), st.get('size'), st.get('unit'), st.get('operation'),
        '; '.join('%s %s' % (m.get('index'), slot_text(m)) for m in st.get('members', [])))


def describe_view(st):
    return '%s %s size %s count %s index %s unit %s op %s | source %s' % (
        st.get('name'), st.get('state'), st.get('size'), st.get('count'), st.get('index'),
        st.get('unit'), st.get('operation'), slot_text(st.get('source') or {}))


def member_of(st, index):
    ms = st.get('members', [])
    check(0 <= index < len(ms) and ms[index].get('index') == index,
          'stripe %s has no member %d: %s' % (st.get('name'), index, describe_stripe(st)))
    return ms[index]


def bdev_info(c, name):
    """bdev_get_bdevs of one bdev (by name or alias), or None if it does not exist."""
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


def claim_type(c, name):
    info = bdev_info(c, name)
    check(info is not None, 'bdev %s does not exist' % name)
    return info.get('claim_type') if info.get('claimed') else None


def lvs_info(c, lvs):
    res = c.call('bdev_lvol_get_lvstores', {'lvs_name': lvs})
    check(isinstance(res, list) and len(res) == 1, 'bdev_lvol_get_lvstores %s returned %r'
          % (lvs, res))
    return res[0]


def free_clusters(c, lvs):
    return int(lvs_info(c, lvs)['free_clusters'])


def allocated(c, lvol):
    """bdev_lvol_get_allocated_clusters (a fork RPC) of an lvol by alias, all pages: (the set of
    its allocated cluster indexes, the last page's answer)."""
    clusters = set()
    start = 0
    while True:
        res = c.call('bdev_lvol_get_allocated_clusters', {'name': lvol, 'start_cluster': start})
        for first, count in res.get('ranges', []):
            clusters.update(range(int(first), int(first) + int(count)))
        if not res.get('more'):
            return clusters, res
        start = int(res['next_cluster'])


def iostat(c, names):
    res = c.call('bdev_get_iostat', {'names': list(names)})
    return dict((b['name'], b) for b in res.get('bdevs', []))


def snapshot(c, bdevs, stripe=STRIPE):
    """{(kind, name, key): count}: bdev_get_iostat of bdevs ('io', by bdev name: an lvol's is its
    UUID) and the stripe's per-member counters ('member', by the member's name as given)."""
    out = {}
    for name, b in iostat(c, bdevs).items():
        for k in IO_KEYS:
            out[('io', name, k)] = int(b.get(k, 0) or 0)
    if stripe:
        for m in stripe_st(c, stripe).get('members', []):
            for k in MEMBER_KEYS:
                out[('member', m['bdev'], k)] = int(m.get(k, 0) or 0)
    return out


def delta(before, after):
    return dict((k, v - before.get(k, 0)) for k, v in after.items())


def show(d, what):
    log('%s: %s', what, ', '.join('%s %s %s %+d' % (k[0], k[1], k[2], v)
                                  for k, v in sorted(d.items()) if v) or 'no change')


def expect_counts(d, want, what):
    """Every key of want has exactly that change in d."""
    bad = ['%s %s %s changed by %+d, expected %+d' % (k[0], k[1], k[2], d.get(k, 0), v)
           for k, v in sorted(want.items()) if d.get(k, 0) != v]
    check(not bad, '%s: %s' % (what, '; '.join(bad)))


# ---------------------------------------------------------------------------
# Refusals
# ---------------------------------------------------------------------------

def expect_code(code, what, fn, *args, **kw):
    """fn must fail with the JSON-RPC error code `code`, its message holding every word of
    words=(...); returns the message."""
    words = kw.pop('words', ())
    try:
        res = fn(*args, **kw)
    except Exception as e:  # noqa: BLE001
        if not common.is_rpc_error(e):
            raise
        check(e.code == code, '%s: refused with code %s (%s), expected %d (%s)'
              % (what, e.code, e.message, code, errno.errorcode.get(-code, 'invalid params')))
        msg = e.message or ''
        missing = [x for x in words if x not in msg]
        check(not missing, '%s: the message %r does not say %r' % (what, msg, missing))
        log('%s: refused as expected, code %d: %s', what, e.code, msg)
        return msg
    raise TestFail('%s: answered %r, expected the error %d (%s)'
                   % (what, res, code, errno.errorcode.get(-code, 'invalid params')))


def expect_error(err, what, fn, *args, **kw):
    """fn must fail with -err (a negative errno as the JSON-RPC code)."""
    return expect_code(-err, what, fn, *args, **kw)


# ---------------------------------------------------------------------------
# Data
# ---------------------------------------------------------------------------

def io_ok(c, bdev, op, offset, num, seed=None):
    res = checker.io(c, bdev, op, offset, num, seed)
    check(checker.status_ok(res), '%s of %d blocks at %d on %s failed: %s'
          % (op, num, offset, bdev, checker.describe_io(res)))
    return res


def expect_io(c, bdev, op, offset, num, want, what, seed=None, timeout_ms=30000):
    """One sync dnvtest_io: want None is success, else a failure with exactly (sct, sc) want."""
    if op == 'write' and seed is None:
        seed = SEEDS.one()
    res = checker.io(c, bdev, op, offset, num, seed, timeout_ms)
    where = '%s %d+%d on %s (%s)' % (op, offset, num, bdev, what)
    if want is None:
        check(checker.status_ok(res), '%s: %s, expected success'
              % (where, checker.describe_io(res)))
    else:
        got = (res.get('nvme_sct'), res.get('nvme_sc'))
        check(res.get('status') == 'failed' and got == tuple(want),
              '%s: %s, expected a failure with %s' % (where, checker.describe_io(res),
                                                      st_text(want)))
    log('%s: %s', where, checker.describe_io(res))
    return seed


def expect_not_done(c, bdev, op, offset, num, what, seed=None):
    """An IO that must not succeed: refused at submission (an RPC error, as for a write open of a
    bdev claimed read-many-write-none) or ended with a failure."""
    try:
        res = checker.io(c, bdev, op, offset, num, seed)
    except Exception as e:  # noqa: BLE001
        if not common.is_rpc_error(e):
            raise
        log('%s: refused, code %s: %s', what, e.code, e.message)
        return
    check(res.get('status') == 'failed', '%s: %s, expected a failure'
          % (what, checker.describe_io(res)))
    log('%s: %s', what, checker.describe_io(res))


def expect_seed_list(c, bdev, offset, want, what):
    """Blocks offset.. of bdev read (dnvtest_io, decoded at their own LBA) as the seeds of want
    (0: zeros)."""
    got = checker.seeds_of(checker.read_blocks(c, bdev, offset, len(want)))
    bad = [k for k in range(len(want)) if got[k] != want[k]]
    if bad:
        raise TestFail('%s: %d of %d blocks of %s from %d read wrong; first block %d read %s, '
                       'expected %s (all: %s)' % (what, len(bad), len(want), bdev, offset,
                                                  offset + bad[0], got[bad[0]], want[bad[0]],
                                                  checker.summarize_seeds(got)))


def expect_seeds(c, bdev, offset, num, seed, what):
    expect_seed_list(c, bdev, offset, [seed] * num, what)


def raw_blocks(c, bdev, offset, num):
    """The raw blocks offset..offset+num-1 of bdev (dnvtest_read_raw, 16 blocks per call)."""
    out = []
    done = 0
    while done < num:
        n = min(RAW_MAX, num - done)
        res = c.call('dnvtest_read_raw', {'bdev': bdev, 'offset_blocks': offset + done,
                                          'num_blocks': n})
        check(res.get('status') == 'success', 'raw read of %d blocks at %d on %s failed: %s'
              % (n, offset + done, bdev, checker.describe_io(res)))
        data = base64.b64decode(res.get('data', ''))
        check(len(data) == n * BS, 'raw read of %d blocks at %d on %s returned %d bytes'
              % (n, offset + done, bdev, len(data)))
        out.extend(data[k * BS:(k + 1) * BS] for k in range(n))
        done += n
    return out


def decode(block):
    """A raw block: None if it is all zeros; (lba, seed) if dnvtest wrote it (magic and CRC32C
    match; the LBA is the one it was written at, within the bdev it was written to); else
    'garbage'."""
    if not any(block):
        return None
    if block[:8] != PATTERN_MAGIC:
        return 'garbage'
    lba, seed = struct.unpack_from('<QQ', block, 8)
    crc, = struct.unpack_from('<I', block, 24)
    if sbdecode.crc32c(block[:24] + b'\0\0\0\0' + block[28:]) != crc:
        return 'garbage'
    return lba, seed


def expect_raw(c, bdev, offset, want, what):
    """Raw blocks offset.. of bdev decode as want: per block (lba, seed), or None for zeros."""
    got = [decode(b) for b in raw_blocks(c, bdev, offset, len(want))]
    bad = [k for k in range(len(want)) if got[k] != want[k]]
    if bad:
        k = bad[0]
        raise TestFail('%s: %d of %d raw blocks of %s from %d differ; first block %d holds %r, '
                       'expected %r' % (what, len(bad), len(want), bdev, offset, offset + k,
                                        got[k], want[k]))


def journal(ctx, name):
    return os.path.join(ctx.tdir, '%s.journal' % name)


# ---------------------------------------------------------------------------
# Error injection, gates, views
# ---------------------------------------------------------------------------

def inject(c, bdev, io_type, error_type, st=None, num=1):
    params = {'name': bdev, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    if st is not None:
        params['nvme_sct'], params['nvme_sc'] = int(st[0]), int(st[1])
    c.call('bdev_error_inject_error', params)
    log('inject on %s: %s %s x%d%s', bdev, io_type, error_type, num,
        '' if st is None else ' ' + st_text(st))


def clear_injection(c, bdev):
    c.call('bdev_error_inject_error', {'name': bdev, 'io_type': 'clear', 'error_type': 'failure',
                                       'num': 0})


def gate_st(c, name=GATE):
    res = c.dnv_gate_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_gate_get %s returned %r' % (name, res))
    return res[0]


def view_uuid(i):
    """The UUID of view i: fixed, as the lab derives its views' UUIDs (a takeover re-creates a view
    with the UUID its clone keeps)."""
    return str(uuid.uuid5(uuid.NAMESPACE_URL, 'dnv-lane-stripe-view-%d' % i))


def make_source(c, size=SRC_SIZE):
    """The views' source: a malloc bdev filled with one seed's pattern; dnvtest's write handle on
    it is closed afterwards (it would make a view's claim fail). Returns the seed."""
    c.call('bdev_malloc_create', {'name': SRC, 'num_blocks': size // BS, 'block_size': BS})
    seed = SEEDS.one()
    checker.write_blocks(c, SRC, 0, size // BS, seed)
    check(c.call('dnvtest_close', {'bdev': SRC}) is True, 'dnvtest had no descriptor of %s' % SRC)
    log('source %s: %d MiB of seed %d', SRC, size // MiB, seed)
    return seed


def make_view(c, i, n=N, unit=UNIT, source=SRC, source_size=SRC_SIZE):
    """View v<i> (member i of a stripe (n, unit) over source) with UUID view_uuid(i), and the
    checks of its answer, its status and bdev_get_bdevs."""
    name, uid = 'v%d' % i, view_uuid(i)
    ans = c.dnv_stripe_view_create(name, source, n, i, uid, unit)
    size = source_size // n
    for where, st in (('create answer', ans), ('dnv_stripe_view_get', view_st(c, name))):
        src = st.get('source') or {}
        check(st.get('name') == name and st.get('uuid') == uid and st.get('state') == 'online'
              and st.get('operation') is None and int(st.get('block_size', 0)) == BS
              and int(st.get('size', 0)) == size and int(st.get('count', 0)) == n
              and int(st.get('index', -1)) == i and int(st.get('unit', 0)) == unit,
              'view %s, %s: %s; expected uuid %s, %d bytes, member %d of %d, unit %d'
              % (name, where, describe_view(st), uid, size, i, n, unit))
        check(src.get('bdev') == source and src.get('state') == 'present'
              and int(src.get('size', 0)) == source_size and int(src.get('errors', -1)) == 0
              and int(src.get('refused', -1)) == 0 and src.get('last_error') is None
              and 'unmaps' not in src and 'index' not in src,
              'view %s, %s: source %r' % (name, where, src))
    info = bdev_info(c, name)
    check(info is not None and info.get('uuid') == uid and int(info.get('block_size', 0)) == BS
          and int(info.get('num_blocks', 0)) * BS == size
          and info.get('product_name') == 'dnv_stripe_view',
          'bdev_get_bdevs %s: %r; expected uuid %s, %d bytes' % (name, info, uid, size))
    types = info.get('supported_io_types') or {}
    check(types.get('read') is True and not any(types.get(t) for t in (
        'write', 'unmap', 'write_zeroes', 'flush', 'reset', 'compare', 'copy', 'nvme_io')),
        'view %s: supported_io_types %r; expected read only' % (name, types))
    ds = (info.get('driver_specific') or {}).get('dnv_stripe_view') or {}
    check(int(ds.get('index', -1)) == i and (ds.get('source') or {}).get('bdev') == source,
          'bdev_get_bdevs %s: driver_specific.dnv_stripe_view %r' % (name, ds))
    log('view %s: member %d of %d over %s, uuid %s', name, i, n, source, uid)
    return name


# ---------------------------------------------------------------------------
# 1. layout
# ---------------------------------------------------------------------------

@S.case('layout')
def layout(ctx):
    """A stripe over four 8 MiB lvols, U = 1 MiB: status, bdev_get_bdevs (no write cache, no flush,
    no reset, driver_specific) and READ_MANY_WRITE_ONE claims; a pattern written through the stripe
    from block 40 over three rows and a part of a fourth reads back, raises each member's write
    count by the pieces the layer cuts (unit ends, 32 blocks) and its bytes by its share, and is
    found on each member at the map's offsets with zeros around; the stripe's last blocks are
    member 3's last blocks."""
    w = World(ctx)
    c = w.c
    msize = 8 * MiB
    members = w.members('m', msize // MiB)
    total = N * msize
    st = w.stripe(members)
    for where, s in (('create answer', st), ('dnv_stripe_get', stripe_st(c))):
        for m in s['members']:
            check(all(int(m.get(k, -1)) == 0 for k in MEMBER_KEYS) and m.get('last_error') is None,
                  '%s: member %s reports counts: %s' % (where, m.get('bdev'), slot_text(m)))
        check(s.get('uuid'), '%s: no UUID: %s' % (where, describe_stripe(s)))

    info = bdev_info(c, STRIPE)
    check(info is not None, 'bdev_get_bdevs does not list %s' % STRIPE)
    check(int(info.get('block_size', 0)) == BS and int(info.get('num_blocks', 0)) * BS == total
          and info.get('uuid') == st.get('uuid') and info.get('product_name') == 'dnv_stripe',
          'bdev_get_bdevs %s: %r; expected %d-byte blocks, %d bytes, uuid %s'
          % (STRIPE, info, BS, total, st.get('uuid')))
    types = info.get('supported_io_types') or {}
    for t in ('read', 'write', 'unmap', 'write_zeroes'):
        check(types.get(t) is True, '%s does not report %s: %r' % (STRIPE, t, types))
    # DESIGN 1 point 7, 5.1: no write cache, so no flush; no reset, no copy
    for t in ('flush', 'reset', 'copy', 'compare', 'nvme_io', 'abort'):
        check(not types.get(t), '%s reports %s: %r' % (STRIPE, t, types))
    if 'write_cache' in info:
        check(not info['write_cache'], '%s reports a write cache: %r' % (STRIPE, info))
    ds = (info.get('driver_specific') or {}).get('dnv_stripe') or {}
    check([m.get('bdev') for m in ds.get('members', [])] == members
          and int(ds.get('size', 0)) == total and int(ds.get('unit', 0)) == UNIT,
          'bdev_get_bdevs %s: driver_specific.dnv_stripe %r' % (STRIPE, ds))
    for m in members:
        check(claim_type(c, m) == 'read_many_write_one', 'member %s: claim %r, expected '
              'read_many_write_one' % (m, claim_type(c, m)))
    check(not claimed(c, STRIPE), 'the stripe is claimed')

    # A pattern from a block that is not a multiple of 32, over three rows and a part of a fourth.
    x0 = 40
    num = 3 * N * U + 300
    uuids = [w.uuid[m] for m in members]
    pieces = write_pieces(x0, num, N, U)
    s0 = snapshot(c, uuids, stripe=None)
    seed = SEEDS.one()
    checker.write_blocks(c, STRIPE, x0, num, seed)
    d = delta(s0, snapshot(c, uuids, stripe=None))
    show(d, 'the pattern\'s writes')
    want = {}
    for i, b in enumerate(uuids):
        lo, hi = share(x0, x0 + num, i, N, U)
        want[('io', b, 'num_write_ops')] = pieces[i]
        want[('io', b, 'bytes_written')] = (hi - lo) * BS
    expect_counts(d, want, 'member writes of a pattern over [%d, %d): pieces %r'
                  % (x0, x0 + num, pieces))
    expect_seeds(c, STRIPE, x0, num, seed, 'the pattern read back through the stripe')

    # Each member at the map's offsets, with two blocks of zeros beyond each end of its share.
    mblocks = msize // BS
    for i, m in enumerate(members):
        lo, hi = share(x0, x0 + num, i, N, U)
        a, b = max(lo - 2, 0), min(hi + 2, mblocks)
        wanted = []
        for mb in range(a, b):
            x = map_stripe(i, mb, N, U)
            wanted.append((x, seed) if x0 <= x < x0 + num else None)
        expect_raw(c, m, a, wanted, 'member %d (%s), blocks %d to %d' % (i, m, a, b - 1))
        log('member %d: blocks %d to %d hold stripe blocks %d.. as the map says', i, lo, hi - 1,
            map_stripe(i, lo, N, U))

    # The stripe's last blocks are the last member's last blocks.
    last = total // BS
    check(map_member(last - 4, N, U) == (N - 1, mblocks - 4), 'map: block %d is not member %d '
          'block %d' % (last - 4, N - 1, mblocks - 4))
    seed2 = SEEDS.one()
    io_ok(c, STRIPE, 'write', last - 4, 4, seed2)
    expect_raw(c, members[N - 1], mblocks - 4, [(last - 4 + k, seed2) for k in range(4)],
               'the end of member %d' % (N - 1))
    log('layout: each block landed on the member and at the offset of DESIGN 2.2; member writes '
        'per piece %r', pieces)


# ---------------------------------------------------------------------------
# 2. refusals
# ---------------------------------------------------------------------------

@S.case('refusals')
def refusals(ctx):
    """The refusals of DESIGN 9 on real bdevs, with their codes and reasons: geometry (no member,
    N 1, N 33, U x N above 4 MiB, units not a power of two or out of range), names and UUIDs in
    use, a bad UUID, a missing or duplicate member (an alias and its UUID too), sizes that differ,
    a size not a whole number of units (a null bdev), 512-byte blocks, per-block metadata, a
    volatile write cache (a spare AIO bdev), no native Unmap (a null bdev), a member claimed by a
    gate or held by a test's write handle (-EPERM), a member of another stripe. After each, no
    stripe registered and no member left claimed; two good stripes, then deletes (a missing name,
    a stripe through the view delete) and nothing left."""
    w = World(ctx)
    c = w.c
    a = [w.lvol(i, 'a', 8) for i in range(N)]       # lvs0/a .. lvs3/a, 8 MiB each
    big = w.lvol(0, 'big', 16)
    held = w.lvol(1, 'held', 8)                     # dnvtest will hold it open for writing
    gated = w.lvol(2, 'gated', 8)                   # a gate will claim it
    w.aio('aw', 8 * MiB)                            # a spare AIO bdev: a volatile write cache
    c.call('bdev_null_create', {'name': 'n8', 'num_blocks': 8 * MiB // BS, 'block_size': BS})
    c.call('bdev_null_create', {'name': 'n300', 'num_blocks': 300, 'block_size': BS})
    c.call('bdev_malloc_create', {'name': 'm512', 'num_blocks': 8 * MiB // 512,
                                  'block_size': 512})
    c.call('bdev_malloc_create', {'name': 'mmd', 'num_blocks': 8 * MiB // BS, 'block_size': BS,
                                  'md_size': 8})
    check(c.dnv_gate_create(GATE, 8 * MiB // BS, block_size=BS, base=gated) == GATE,
          'the gate %s was not made' % GATE)
    check(claim_type(c, gated) == 'read_many_write_shared', 'the gate does not claim %s' % gated)
    free = a + [big, held, 'aw', 'n8', 'n300', 'm512', 'mmd']
    good = {}                                       # stripe name -> its members

    def nothing_left(what):
        check(stripe_names(c) == sorted(good), '%s: stripes %r, expected %r'
              % (what, stripe_names(c), sorted(good)))
        holding = set(m for ms in good.values() for m in ms)
        bad = [b for b in free if b not in holding and claimed(c, b)]
        check(not bad, '%s: left claimed: %r' % (what, bad))
        check(claim_type(c, gated) == 'read_many_write_shared', '%s: the gate lost %s'
              % (what, gated))

    def refused(code, what, members, unit=UNIT, name='sx', uid=None, words=()):
        existed = bdev_info(c, name) is not None
        expect_code(code, 'create: ' + what, c.dnv_stripe_create, name, members, unit, uid,
                    words=words)
        check(existed or bdev_info(c, name) is None, 'create: %s: a bdev %s is registered'
              % (what, name))
        nothing_left('create: ' + what)

    refused(-errno.EINVAL, 'no member', [], words=['members'])
    refused(-errno.EINVAL, 'one member (at one slice the gate sits on the lvol)', a[:1],
            words=['gate\'s base is the lvol'])
    refused(-errno.E2BIG, '33 members', ['x%d' % k for k in range(33)], words=['at most'])
    refused(-errno.EINVAL, '5 members of the default 1 MiB unit (above 4 MiB)', a + [big],
            words=['narrow the unit'])
    refused(-errno.EINVAL, 'unit 2 MiB x 2 members', a[:2], unit=2 * MiB, words=['power of two'])
    refused(-errno.EINVAL, 'unit 2 KiB', a[:2], unit=2048, words=['power of two'])
    refused(-errno.EINVAL, 'unit 768 KiB, not a power of two', a[:2], unit=768 * 1024,
            words=['power of two'])
    refused(-errno.EINVAL, 'unit 0', a[:2], unit=0, words=['power of two'])
    refused(-errno.EEXIST, 'the name of an existing bdev (an lvol\'s alias)', a[:2], name=held,
            words=['exists'])
    refused(JSONRPC_INVALID_PARAMS, 'a uuid that is not a UUID', a[:2], uid='not-a-uuid',
            words=['UUID'])
    refused(-errno.EEXIST, 'the UUID of an existing bdev (an lvol\'s)', a[:2], uid=w.uuid[big],
            words=['cannot register'])
    refused(-errno.ENODEV, 'a missing member', [a[0], 'nobdev'], words=['no bdev named'])
    refused(-errno.EINVAL, 'a member given twice', [a[0], a[1], a[0]], unit=UNIT,
            words=['same bdev'])
    refused(-errno.EINVAL, 'a member given by its alias and by its UUID', [a[0], w.uuid[a[0]]],
            words=['same bdev'])
    refused(-errno.EINVAL, 'members of different sizes', [a[0], big], words=['differs'])
    refused(-errno.EINVAL, 'a size not a whole number of units (a 300-block null bdev)',
            ['n300', a[0]], words=['multiple of the unit'])
    refused(-errno.EINVAL, 'a member with 512-byte blocks', [a[0], 'm512'], words=['512-byte'])
    refused(-errno.EINVAL, 'a member with per-block metadata', [a[0], 'mmd'],
            words=['metadata'])
    refused(-errno.EINVAL, 'a spare AIO bdev of the members\' size (a volatile write cache)',
            [a[0], 'aw'], words=['write cache'])
    refused(-errno.ENOTSUP, 'a member without native Unmap (a null bdev)', [a[0], 'n8'],
            words=['native'])
    refused(-errno.EPERM, 'a member claimed by a gate', [a[0], gated], words=['cannot open'])
    io_ok(c, held, 'write', 0, 1, SEEDS.one())    # dnvtest now holds it open for writing
    refused(-errno.EPERM, 'a member open for writing elsewhere (a test handle)', [a[0], held],
            words=['cannot claim'])
    check(c.call('dnvtest_close', {'bdev': held}) is True, 'dnvtest had no descriptor of %s' % held)

    # Good stripes: sg (two members, a given UUID), sh (unit 4 KiB, the smallest).
    sg_uuid = str(uuid.uuid5(uuid.NAMESPACE_URL, 'dnv-lane-stripe-sg'))
    w.stripe(a[:2], name='sg', uid=sg_uuid)
    good['sg'] = a[:2]
    check(bdev_info(c, 'sg').get('uuid') == sg_uuid, 'bdev_get_bdevs sg: not the given UUID')
    refused(-errno.EPERM, 'a member of another stripe', [a[2], a[0]], words=['cannot open'])
    refused(-errno.EEXIST, 'the name of an existing stripe', a[2:], name='sg', words=['exists'])
    refused(-errno.EEXIST, 'the UUID of an existing stripe', a[2:], uid=sg_uuid,
            words=['cannot register'])
    w.stripe(a[2:], unit=4096, name='sh')
    good['sh'] = a[2:]
    refused(-errno.EPERM, 'a member of another stripe, again', [held, a[3]],
            words=['cannot open'])
    nothing_left('two good stripes')

    expect_error(errno.ENODEV, 'delete: a missing stripe', c.dnv_stripe_delete, 'nostripe')
    expect_error(errno.ENODEV, 'view delete: a stripe is not a view', c.dnv_stripe_view_delete,
                 'sg')
    expect_error(errno.ENODEV, 'get: a missing stripe', c.dnv_stripe_get, 'nostripe')
    expect_error(errno.ENODEV, 'view get: a stripe is not a view', c.dnv_stripe_view_get, 'sg')
    for name in ('sg', 'sh'):
        check(c.dnv_stripe_delete(name) is True, 'dnv_stripe_delete %s did not answer true' % name)
        del good[name]
    nothing_left('after deleting both stripes')
    names = bdev_names(c)
    check('sg' not in names and 'sh' not in names, 'a deleted stripe is still registered')
    log('refusals: every refusal answered its code and reason and left nothing claimed')


# ---------------------------------------------------------------------------
# 3. unmap_whole_ranges
# ---------------------------------------------------------------------------

@S.case('unmap_whole_ranges')
def unmap_whole_ranges(ctx):
    """N = 4, U = 512 KiB, cluster 1 MiB: one block in each member's clusters 0 and 1; a discard
    of [0, 4 MiB) frees exactly cluster 0 of every member (bdev_lvol_get_allocated_clusters), each
    member's num_unmap_ops and the stripe's unmaps per member rise by exactly 1, each store gets one
    cluster back. Then U = 1 MiB at N = 2 and N = 4 (DESIGN 13.4): N x 1 MiB aligned frees
    one cluster per member; one unit short frees on all but the last member; an aligned 1 MiB
    frees one cluster on one member; 512 KiB frees nothing."""
    w = World(ctx)
    c = w.c

    # U = 512 KiB: a member's cluster is two of its units, so pieces of one unit would free none.
    u = 512 * 1024 // BS
    members = w.members('a', 8)
    uuids = [w.uuid[m] for m in members]
    w.stripe(members, unit=u * BS)
    seeds = {}
    for i in range(N):
        for cl in (0, 1):
            x = map_stripe(i, cl * CB, N, u)
            seeds[(i, cl)] = SEEDS.one()
            io_ok(c, STRIPE, 'write', x, 1, seeds[(i, cl)])
    for i, m in enumerate(members):
        got = allocated(c, m)[0]
        check(got == {0, 1}, 'member %d (%s) owns clusters %r after the writes, expected {0, 1}'
              % (i, m, sorted(got)))
    free0 = [free_clusters(c, 'lvs%d' % i) for i in range(N)]
    a, b = 0, 4 * MiB // BS
    for i in range(N):
        lo, hi = share(a, b, i, N, u)
        check((lo, hi) == (0, CB) and whole_clusters(lo, hi) == {0},
              'map: member %d\'s share of [%d, %d) is [%d, %d)' % (i, a, b, lo, hi))
    s0 = snapshot(c, uuids + [STRIPE])
    io_ok(c, STRIPE, 'unmap', a, b - a)
    d = delta(s0, snapshot(c, uuids + [STRIPE]))
    show(d, 'a discard of [0, 4 MiB) at U 512 KiB')
    want = {('io', STRIPE, 'num_unmap_ops'): 1, ('io', STRIPE, 'num_write_ops'): 0}
    for i, m in enumerate(members):
        want[('io', uuids[i], 'num_unmap_ops')] = 1
        want[('io', uuids[i], 'num_write_ops')] = 0
        want[('member', m, 'unmaps')] = 1
        want[('member', m, 'write_zeroes')] = 0
    expect_counts(d, want, 'a discard of [0, 4 MiB) at U 512 KiB: one whole piece per member')
    for i, m in enumerate(members):
        got = allocated(c, m)[0]
        check(got == {1}, 'member %d (%s) owns clusters %r after the discard, expected {1}: '
              'cluster 0 must be freed whole' % (i, m, sorted(got)))
        check(free_clusters(c, 'lvs%d' % i) == free0[i] + 1, 'store lvs%d has %d free clusters, '
              'had %d before the discard' % (i, free_clusters(c, 'lvs%d' % i), free0[i]))
        expect_seeds(c, STRIPE, map_stripe(i, 0, N, u), 1, 0, 'member %d cluster 0, discarded' % i)
        expect_seeds(c, STRIPE, map_stripe(i, CB, N, u), 1, seeds[(i, 1)],
                     'member %d cluster 1, kept' % i)
    check(c.dnv_stripe_delete(STRIPE) is True, 'dnv_stripe_delete did not answer true')
    log('unmap_whole_ranges: U 512 KiB: one piece per member freed its cluster 0 whole')

    # the lab's discard checks at U = 1 MiB = C, at 2 and 4 members.
    for n in (2, N):
        name = 'p%d' % n
        ms = w.members(name, 8, n)
        us = [w.uuid[m] for m in ms]
        w.stripe(ms, name=name)
        for s in range(4 * n):                    # clusters 0..3 of every member
            io_ok(c, name, 'write', s * U, 1, SEEDS.one())
        alloc = [set(range(4)) for _ in range(n)]
        for i, m in enumerate(ms):
            check(allocated(c, m)[0] == alloc[i], '%s member %d owns %r, expected %r'
                  % (name, i, sorted(allocated(c, m)[0]), sorted(alloc[i])))
        r = n * U
        steps = (('an aligned discard of %d x 1 MiB (row 0)' % n, 0, r,
                  dict((i, {0}) for i in range(n))),
                 ('one unit short of a row (row 1)', r, 2 * r - U,
                  dict((i, {1}) for i in range(n - 1))),
                 ('an aligned 1 MiB (row 2, member 1)', 2 * r + U, 2 * r + 2 * U, {1: {2}}),
                 ('512 KiB (row 3, member 0)', 3 * r, 3 * r + U // 2, {}))
        for what, lo_x, hi_x, freed in steps:
            touched = [i for i in range(n) if share(lo_x, hi_x, i, n, U)[1]
                       > share(lo_x, hi_x, i, n, U)[0]]
            calc = dict((i, whole_clusters(*share(lo_x, hi_x, i, n, U))) for i in range(n))
            calc = dict((i, cl) for i, cl in calc.items() if cl)
            check(calc == freed, '%s %s: the map frees %r, the plan says %r'
                  % (name, what, calc, freed))
            s0 = snapshot(c, us, stripe=name)
            io_ok(c, name, 'unmap', lo_x, hi_x - lo_x)
            d = delta(s0, snapshot(c, us, stripe=name))
            show(d, '%s: %s' % (name, what))
            want = {}
            for i, m in enumerate(ms):
                want[('io', us[i], 'num_unmap_ops')] = 1 if i in touched else 0
                want[('member', m, 'unmaps')] = 1 if i in touched else 0
            expect_counts(d, want, '%s: %s: one piece per member touched' % (name, what))
            for i, m in enumerate(ms):
                alloc[i] -= freed.get(i, set())
                got = allocated(c, m)[0]
                check(got == alloc[i], '%s: %s: member %d (%s) owns clusters %r, expected %r'
                      % (name, what, i, m, sorted(got), sorted(alloc[i])))
            log('%s: %s: freed %r', name, what, freed)
        check(c.dnv_stripe_delete(name) is True, 'dnv_stripe_delete %s did not answer true' % name)
    log('unmap_whole_ranges: the discards free the predicted clusters at 2 and 4 members')


# ---------------------------------------------------------------------------
# 4. write_zeroes
# ---------------------------------------------------------------------------

@S.case('write_zeroes')
def write_zeroes(ctx):
    """N = 4, U = 1 MiB. A pattern in units 0, 2 and 4 (both partial ends of the range and a unit
    inside it), units 1 and 3 left unallocated; Write Zeroes over [0.5 MiB, 4.5 MiB) (1024 blocks,
    dnvtest_io's most): each member's write_zeroes counter rises by 1 (member 0's one piece spans
    two of its clusters), no write and no bytes_written anywhere (members, stripe); the range reads
    zeros, blocks 127 and 1152 just outside it keep their pattern; units 1 and 3 stay
    unallocated."""
    w = World(ctx)
    c = w.c
    members = w.members('m', 8)
    uuids = [w.uuid[m] for m in members]
    w.stripe(members)
    seeds = {}
    for s in (0, 2, 4):
        seeds[s] = SEEDS.one()
        checker.write_blocks(c, STRIPE, s * U, U, seeds[s])
    alloc = [allocated(c, m)[0] for m in members]
    check(alloc == [{0, 1}, set(), {0}, set()], 'clusters owned after the pattern: %r, expected '
          'member 0 {0, 1}, member 2 {0}, members 1 and 3 none' % [sorted(x) for x in alloc])
    a, b = U // 2, 4 * U + U // 2
    check(b - a == MAX_IO, 'the range must fit one dnvtest_io')
    shares = [share(a, b, i, N, U) for i in range(N)]
    check(shares == [(U // 2, U + U // 2), (0, U), (0, U), (0, U)],
          'map: the shares of [%d, %d) are %r' % (a, b, shares))

    s0 = snapshot(c, uuids + [STRIPE])
    io_ok(c, STRIPE, 'write_zeroes', a, b - a)
    d = delta(s0, snapshot(c, uuids + [STRIPE]))
    show(d, 'Write Zeroes over [0.5 MiB, 4.5 MiB)')
    want = {('io', STRIPE, 'num_write_ops'): 0, ('io', STRIPE, 'bytes_written'): 0}
    for i, m in enumerate(members):
        want[('member', m, 'write_zeroes')] = 1
        want[('member', m, 'unmaps')] = 0
        want[('io', uuids[i], 'num_write_ops')] = 0
        want[('io', uuids[i], 'bytes_written')] = 0
        want[('io', uuids[i], 'num_unmap_ops')] = 0
    expect_counts(d, want, 'Write Zeroes over [0.5 MiB, 4.5 MiB): one piece per member, never a '
                  'write')
    expect_seeds(c, STRIPE, a, b - a, 0, 'the range after Write Zeroes')
    expect_seeds(c, STRIPE, 0, a, seeds[0], 'unit 0 before the range (block 127 is its last)')
    expect_seeds(c, STRIPE, b, 5 * U - b, seeds[4], 'unit 4 after the range (block 1152 is its '
                 'first)')
    for i in (1, 3):
        got = allocated(c, members[i])[0]
        check(not got, 'member %d (%s) owns clusters %r after Write Zeroes over its unallocated '
              'unit: it must stay unallocated' % (i, members[i], sorted(got)))
    log('write_zeroes: one Write Zeroes per member, no write, zeros inside, the pattern outside')


# ---------------------------------------------------------------------------
# 5. nvme_status
# ---------------------------------------------------------------------------

def expect_member_error(c, index, errors_before, status, st=None):
    """Member index counted one more error with this last status; it stays present and the stripe
    online. Returns its status."""
    s = stripe_st(c)
    m = member_of(s, index)
    check(s.get('state') == 'online' and m.get('state') == 'present',
          'after a member error: %s' % describe_stripe(s))
    check(int(m.get('errors', -1)) == errors_before + 1, 'member %d counts %s errors, expected %d'
          % (index, m.get('errors'), errors_before + 1))
    le = m.get('last_error') or {}
    want = {'status': status}
    if st is not None:
        want.update({'nvme_sct': st[0], 'nvme_sc': st[1]})
    got = dict((k, le.get(k)) for k in want)
    check(got == want, 'member %d last_error %r, expected %r' % (index, le, want))
    return m


@S.case('nvme_status')
def nvme_status(ctx):
    """N = 4, U = 1 MiB; member 2 is an error bdev over its lvol. Injected on its writes, one at a
    time: NVMe 0/0x81, 2/0x81, 0/0x06 and a plain failure (0/0x06 at the consumer): dnvtest_io on
    the stripe gets that status exactly, member 0's units work meanwhile, member 2 counts the error
    with its last_error, and the write works once the injection is used up. Then a real full store:
    store 1 holds 8 clusters and is filled through the stripe; a write into a new cluster of member
    1 gets 0/0x81; new clusters of the other members and an overwrite on member 1 succeed; a 128 KiB
    write across the unit end from member 1 into member 2 gets 0/0x81."""
    w = World(ctx, stores=(32, 8, 32, 32))
    c = w.c
    lvols = w.members('m', 16)
    err = w.error_bdev(lvols[2])
    members = [lvols[0], lvols[1], err, lvols[3]]
    w.stripe(members)
    on2 = map_stripe(2, 8, N, U)          # a block of member 2's unit 0 (stripe unit 2)
    n = 8
    content = SEEDS.one()
    io_ok(c, STRIPE, 'write', on2, n, content)
    for st, etype, label in ((CAPACITY_EXCEEDED, 'nvme_failure', 'Capacity Exceeded'),
                             (UNRECOVERED_READ_ERROR, 'nvme_failure', 'Unrecovered Read Error'),
                             (INTERNAL_DEVICE_ERROR, 'nvme_failure', 'Internal Device Error'),
                             (None, 'failure', 'a plain failure')):
        inject(c, err, 'write', etype, st)
        s = expect_io(c, STRIPE, 'write', 8, n, None, 'member 0 while an injection waits on 2')
        expect_seeds(c, STRIPE, 8, n, s, 'member 0 while an injection waits on member 2')
        before = int(member_of(stripe_st(c), 2).get('errors', 0))
        want = st if st is not None else INTERNAL_DEVICE_ERROR
        expect_io(c, STRIPE, 'write', on2, n, want, '%s injected on member 2' % label)
        if st is not None:
            expect_member_error(c, 2, before, 'nvme_error', st)
        else:
            expect_member_error(c, 2, before, 'failed')
        content = expect_io(c, STRIPE, 'write', on2, n, None, 'the injection used up')
        expect_seeds(c, STRIPE, on2, n, content, 'member 2 after the injection')
        log('%s: the stripe\'s consumer got %s, as member 2 completed it', label, st_text(want))
    clear_injection(c, err)
    for i in range(N):
        check(int(member_of(stripe_st(c), i).get('errors', -1)) == (4 if i == 2 else 0),
              'member %d errors: %s' % (i, describe_stripe(stripe_st(c))))

    # A real full store: store 1 holds 8 data clusters; fill them through the stripe.
    check(not allocated(c, lvols[1])[0], 'member 1 owns clusters before the fill')
    for cl in range(8):
        io_ok(c, STRIPE, 'write', map_stripe(1, cl * CB, N, U), 1, SEEDS.one())
    check(allocated(c, lvols[1])[0] == set(range(8)) and free_clusters(c, 'lvs1') == 0,
          'after the fill: member 1 owns %r, store lvs1 has %d free clusters'
          % (sorted(allocated(c, lvols[1])[0]), free_clusters(c, 'lvs1')))
    log('store lvs1 is full: member 1 owns clusters 0 to 7')
    before = int(member_of(stripe_st(c), 1).get('errors', 0))
    expect_io(c, STRIPE, 'write', map_stripe(1, 8 * CB, N, U), n, CAPACITY_EXCEEDED,
              'a new cluster of member 1, its store full')
    expect_member_error(c, 1, before, 'nvme_error', CAPACITY_EXCEEDED)
    for i in (0, 2, 3):
        x = map_stripe(i, 8 * CB, N, U)
        s = expect_io(c, STRIPE, 'write', x, n, None, 'a new cluster of member %d' % i)
        expect_seeds(c, STRIPE, x, n, s, 'a new cluster of member %d' % i)
    x = map_stripe(1, 3 * CB + 16, N, U)
    s = expect_io(c, STRIPE, 'write', x, n, None, 'an overwrite in member 1\'s cluster 3')
    expect_seeds(c, STRIPE, x, n, s, 'an overwrite in member 1\'s cluster 3')
    # 128 KiB across the end of member 1's unit in row 9 into member 2's: two pieces of 16 blocks.
    end = map_stripe(2, 9 * CB, N, U)
    check(map_member(end - 1, N, U) == (1, 10 * CB - 1), 'map: block %d' % (end - 1))
    before = int(member_of(stripe_st(c), 1).get('errors', 0))
    expect_io(c, STRIPE, 'write', end - 16, 32, CAPACITY_EXCEEDED,
              '128 KiB across the unit end from member 1 (full) into member 2')
    expect_member_error(c, 1, before, 'nvme_error', CAPACITY_EXCEEDED)
    check(free_clusters(c, 'lvs1') == 0 and allocated(c, lvols[1])[0] == set(range(8)),
          'store lvs1 changed under the refused writes')
    st = stripe_st(c)
    check(st.get('state') == 'online' and all(m.get('state') == 'present' for m in st['members']),
          'after the full store: %s' % describe_stripe(st))
    log('nvme_status: every status reached the stripe\'s consumer unchanged; Capacity Exceeded '
        'from the one full member, the others served')


# ---------------------------------------------------------------------------
# 6. member_removed
# ---------------------------------------------------------------------------

@S.case('member_removed')
def member_removed(ctx):
    """N = 4, U = 1 MiB, 16 MiB members, a journaled dnvtest load on the stripe; bdev_lvol_delete
    of member 2 finishes (the stripe let it go); member 2 ends closed (only removed between), the
    stripe stays online in bdev_get_bdevs with its size; the load sees failures but no violation;
    IO to member 2's units fails (0/0x06, FAILED) and the stripe counts it as refused, IO to the
    others succeeds; dnv_stripe_delete succeeds and leaves the other lvols unclaimed."""
    w = World(ctx)
    c = w.c
    members = w.members('m', 16)
    st = w.stripe(members)
    size = int(st['size'])
    nblk = size // BS
    load = Load(c, 'removed', STRIPE, 0, nblk // 2, journal(ctx, 'removed'), qd=8, write_pct=70,
                io_blocks=8, assume_zero=True).start()
    stats = None
    try:
        wait_until(lambda: load.ios() >= 1000, 60, 0.1, 'the load to do 1000 IOs')
        t0 = time.monotonic()
        check(c.call('bdev_lvol_delete', {'name': members[2]}) is True,
              'bdev_lvol_delete %s did not answer true' % members[2])
        log('bdev_lvol_delete %s answered after %.3f s (the stripe let it go)', members[2],
            time.monotonic() - t0)
        check(bdev_info(c, members[2]) is None, '%s still exists after its delete' % members[2])
        seen = []

        def closed():
            s = member_of(stripe_st(c), 2).get('state')
            if not seen or seen[-1] != s:
                seen.append(s)
            return s == 'closed'
        wait_until(closed, 30, 0.05, 'member 2 to be closed')
        log('member 2 states seen: %s', ' -> '.join(seen))
        check(set(seen) <= {'removed', 'closed'}, 'member 2 went through %r' % seen)

        def failures(s):
            return sum(int(s.get(k, 0) or 0) for k in ('write_failures', 'read_failures',
                                                      'submit_failures'))
        wait_until(lambda: failures(load.status()) > 0, 30, 0.1,
                   'the load to see IO to member 2\'s units fail')
    finally:
        stats = load.stop()
    checker.assert_load_clean(stats, allow_write_failures=True, allow_read_failures=True)

    wait_until(lambda: stripe_st(c).get('operation') is None, 10, 0.05,
               'the detach of member 2 to end')
    st = stripe_st(c)
    log('after the removal: %s', describe_stripe(st))
    check(st.get('state') == 'online' and int(st.get('size', 0)) == size,
          'stripe state %s, size %s after a member was removed; expected online, %d'
          % (st.get('state'), st.get('size'), size))
    got = [(m.get('bdev'), m.get('state')) for m in st['members']]
    want = [(members[0], 'present'), (members[1], 'present'), (members[2], 'closed'),
            (members[3], 'present')]
    check(got == want, 'members after the removal %r, expected %r' % (got, want))
    info = bdev_info(c, STRIPE)
    check(info is not None and int(info.get('num_blocks', 0)) == nblk,
          'bdev_get_bdevs %s after the removal: %r' % (STRIPE, info))

    refused_before = int(member_of(st, 2).get('refused', 0))
    for i in range(N):
        x = map_stripe(i, 2 * CB + 8, N, U)
        want_st = INTERNAL_DEVICE_ERROR if i == 2 else None
        expect_io(c, STRIPE, 'write', x, 8, want_st, 'member %d after member 2 was removed' % i)
        expect_io(c, STRIPE, 'read', x, 8, want_st, 'member %d after member 2 was removed' % i)
    m2 = member_of(stripe_st(c), 2)
    check(int(m2.get('refused', 0)) >= refused_before + 2, 'the stripe counts %s pieces it failed '
          'itself for the removed member (%d before two IOs)' % (m2.get('refused'), refused_before))

    check(c.dnv_stripe_delete(STRIPE) is True, 'dnv_stripe_delete did not answer true')
    check(STRIPE not in stripe_names(c) and STRIPE not in bdev_names(c),
          'the stripe is still there after its delete')
    for i in (0, 1, 3):
        check(not claimed(c, members[i]), '%s is still claimed after the stripe\'s delete'
              % members[i])
    log('member_removed: a hole that fails IO; the stripe stayed until deleted')


# ---------------------------------------------------------------------------
# 7. delete_claimed
# ---------------------------------------------------------------------------

@S.case('delete_claimed')
def delete_claimed(ctx):
    """A gate attached on the stripe (dnvtest's write handle closed first): the gate reads what the
    stripe holds and writes through it; dnv_stripe_delete gets -EBUSY and nothing changes (stripe,
    members, claims, IO through the gate); the gate's release as the lab's teardown does it
    (set_mode fail_all, then a suspend with a fail action) drops the claim; the delete then
    succeeds, the members are free and the gate fails IO 3/0x02 without a base."""
    w = World(ctx)
    c = w.c
    members = w.members('m', 8)
    st = w.stripe(members)
    nblk = int(st['size']) // BS
    seed = SEEDS.one()
    checker.write_blocks(c, STRIPE, 0, 2 * U, seed)
    check(c.call('dnvtest_close', {'bdev': STRIPE}) is True, 'dnvtest had no descriptor of %s'
          % STRIPE)
    check(c.dnv_gate_create(GATE, nblk, block_size=BS, base=STRIPE) == GATE,
          'dnv_gate_create %s did not answer its name' % GATE)
    g = gate_st(c)
    check(g.get('state') == 'active' and (g.get('base') or {}).get('name') == STRIPE,
          'the gate over the stripe: %r' % g)
    check(claim_type(c, STRIPE) == 'read_many_write_shared', 'the gate\'s claim on the stripe: %r'
          % claim_type(c, STRIPE))
    expect_seeds(c, GATE, 0, 2 * U, seed, 'the stripe\'s data read through the gate')
    s2 = expect_io(c, GATE, 'write', U - 8, 16, None, 'a write through the gate across a unit end')
    expect_seeds(c, GATE, U - 8, 16, s2, 'a write through the gate across a unit end')

    expect_error(errno.EBUSY, 'dnv_stripe_delete with a gate on the stripe', c.dnv_stripe_delete,
                 STRIPE, words=['claimed'])
    st = stripe_st(c)
    check(st.get('state') == 'online' and st.get('operation') is None
          and all(m.get('state') == 'present' for m in st['members']),
          'after the refused delete: %s' % describe_stripe(st))
    check(claim_type(c, STRIPE) == 'read_many_write_shared' and gate_st(c).get('state') == 'active',
          'the refused delete changed the gate or its claim')
    for m in members:
        check(claim_type(c, m) == 'read_many_write_one', 'member %s lost its claim' % m)
    expect_seeds(c, GATE, U - 8, 16, s2, 'IO through the gate after the refused delete')

    # The release (the lab's teardown, DESIGN 11): the mode first, then a suspend with a fail
    # action, which closes the base and drops the claim.
    check(c.dnv_gate_set_mode(GATE, 'fail_all', *ANA_INACCESSIBLE) is True,
          'dnv_gate_set_mode fail_all did not answer true')
    ans = c.dnv_gate_suspend(GATE, 1000, 'fail', *ANA_INACCESSIBLE)
    check(isinstance(ans, dict) and 'queued' in ans, 'dnv_gate_suspend answered %r' % (ans,))
    log('the gate released the stripe: %r', ans)
    check(not claimed(c, STRIPE), 'the stripe is still claimed after the gate\'s suspend')
    check(c.dnv_stripe_delete(STRIPE) is True, 'dnv_stripe_delete did not answer true')
    check(STRIPE not in stripe_names(c) and STRIPE not in bdev_names(c),
          'the stripe is still there after its delete')
    for m in members:
        check(not claimed(c, m), '%s is still claimed after the stripe\'s delete' % m)
    expect_io(c, GATE, 'read', 0, 8, ANA_INACCESSIBLE, 'the gate after its base was deleted')
    log('delete_claimed: -EBUSY under the gate; deleted once the gate let go')


# ---------------------------------------------------------------------------
# 8. reset
# ---------------------------------------------------------------------------

@S.case('reset')
def reset(ctx):
    """N = 4, U = 1 MiB, member 2 an error bdev over its lvol. A reset of the idle stripe
    (dnvtest_io op reset) succeeds at once: the layer skips it, no member's iostat moves. Then a
    write to member 2's unit made pending in the error bdev; a reset of the stripe ends FAILED after
    the 5 s drain time, and the write is still pending (a reset passed to the error bdev would have
    aborted it); bdev_error_resume_pending lets the write end with success."""
    w = World(ctx)
    c = w.c
    lvols = w.members('m', 8)
    err = w.error_bdev(lvols[2])
    members = [lvols[0], lvols[1], err, lvols[3]]
    w.stripe(members)
    names = [w.uuid[lvols[0]], w.uuid[lvols[1]], err, w.uuid[lvols[3]]]
    for i in range(N):
        io_ok(c, STRIPE, 'write', i * U, 8, SEEDS.one())

    s0 = snapshot(c, names)
    t0 = time.monotonic()
    res = checker.io(c, STRIPE, 'reset', 0, 1, timeout_ms=20000)
    el = time.monotonic() - t0
    log('reset of the idle stripe: %s after %.3f s', checker.describe_io(res), el)
    check(checker.status_ok(res), 'a reset of the idle stripe: %s' % checker.describe_io(res))
    check(el < 4.0, 'a reset of the idle stripe took %.1f s: it waited for IO that was not there'
          % el)
    d = delta(s0, snapshot(c, names))
    show(d, 'the idle reset')
    check(not any(d.values()), 'a member or the stripe counted something at an idle reset: %r'
          % dict((k, v) for k, v in d.items() if v))

    x = map_stripe(2, 16, N, U)
    seed = SEEDS.one()
    inject(c, err, 'write', 'pending')
    released = False
    io_id = None
    try:
        io_id = checker.io_async(c, STRIPE, 'write', x, 8, seed)
        time.sleep(0.5)
        check(checker.io_poll(c, io_id) is None, 'the write meant to be pending in %s ended' % err)
        s1 = snapshot(c, names)
        t0 = time.monotonic()
        res = checker.io(c, STRIPE, 'reset', 0, 1, timeout_ms=30000)
        el = time.monotonic() - t0
        log('reset of the stripe with a write pending below: %s after %.3f s',
            checker.describe_io(res), el)
        check(res.get('status') == 'failed', 'a reset that did not drain: %s, expected a failure'
              % checker.describe_io(res))
        check(el >= 4.0, 'the reset ended after %.1f s, before the 5 s drain time' % el)
        check(checker.io_poll(c, io_id) is None, 'the pending write ended at the reset: a reset '
              'reached the error bdev (which aborts its pending IO)')
        d = delta(s1, snapshot(c, names))
        show(d, 'the reset that did not drain')
        check(not any(v for k, v in d.items() if k[0] == 'io' and k[1] != STRIPE),
              'a member counted IO at the reset: %r' % dict((k, v) for k, v in d.items() if v))
        c.call('bdev_error_resume_pending', {'name': err})
        released = True
        log('released the pending write in %s', err)
    finally:
        if not released:
            try:
                c.call('bdev_error_resume_pending', {'name': err})
            except Exception as e:  # noqa: BLE001 - best effort after a failure
                log('could not release the pending write: %s', common.err_text(e))
    res = checker.io_wait(c, io_id, 15)
    check(checker.status_ok(res), 'the write released after the reset: %s'
          % checker.describe_io(res))
    expect_seeds(c, STRIPE, x, 8, seed, 'the write released after the reset')
    st = stripe_st(c)
    check(st.get('state') == 'online' and all(m.get('state') == 'present' for m in st['members']),
          'after the resets: %s' % describe_stripe(st))
    log('reset: skipped when idle; FAILED and passed to no member when IO did not drain')


# ---------------------------------------------------------------------------
# 9. view_read_only
# ---------------------------------------------------------------------------

@S.case('view_read_only')
def view_read_only(ctx):
    """A 16 MiB malloc source filled with a pattern. While the test's write handle on it is open a
    view create fails (-EPERM); the handle closed, the other view refusals (N 1 and 33, U x N above
    4 MiB, a unit not a power of two, index >= N, no UUID, the null UUID, a bad UUID, a missing
    source, a source with metadata or not a whole number of rows, a name in use) leave no view and
    the source unclaimed. Four views (N 4, U 1 MiB): their UUIDs, 4 MiB each, READ only, the source
    claimed read_many_write_none; each view's blocks are the source's blocks of DESIGN 2.5; a write
    open of the source and a write, Unmap or Write Zeroes to a view fail and change nothing; a view
    with a UUID in use fails (-EEXIST); the views' deletes free the source."""
    w = World(ctx, stores=())
    c = w.c
    c.call('bdev_malloc_create', {'name': SRC, 'num_blocks': SRC_SIZE // BS, 'block_size': BS})
    seed = SEEDS.one()
    checker.write_blocks(c, SRC, 0, SRC_SIZE // BS, seed)   # dnvtest holds src open for writing
    c.call('bdev_malloc_create', {'name': 'src6', 'num_blocks': 6 * MiB // BS, 'block_size': BS})
    c.call('bdev_malloc_create', {'name': 'srcmd', 'num_blocks': SRC_SIZE // BS,
                                  'block_size': BS, 'md_size': 8})
    views = []

    def refused(code, what, source=SRC, count=N, index=0, uid=view_uuid(9), unit=UNIT,
                name='vx', words=()):
        existed = bdev_info(c, name) is not None
        expect_code(code, 'view create: ' + what, c.dnv_stripe_view_create, name, source, count,
                    index, uid, unit, words=words)
        check(existed or bdev_info(c, name) is None, 'view create: %s: a bdev %s is registered'
              % (what, name))
        check(view_names(c) == sorted(views), 'view create: %s: views %r, expected %r'
              % (what, view_names(c), sorted(views)))
        check(claimed(c, SRC) == bool(views), 'view create: %s: the source is %sclaimed'
              % (what, '' if claimed(c, SRC) else 'not '))
        for b in ('src6', 'srcmd'):
            check(not claimed(c, b), 'view create: %s: %s is claimed' % (what, b))

    # First: once a view holds its claim, no write handle on the source can be opened (DESIGN 6).
    refused(-errno.EPERM, 'the source open for writing elsewhere (a test handle)',
            words=['cannot claim'])
    check(c.call('dnvtest_close', {'bdev': SRC}) is True, 'dnvtest had no descriptor of %s' % SRC)
    refused(-errno.EINVAL, 'count 1', count=1, words=['members'])
    refused(-errno.E2BIG, 'count 33', count=33, words=['at most'])
    refused(-errno.EINVAL, 'unit 1 MiB x count 8, above 4 MiB', count=8, words=['narrow the unit'])
    refused(-errno.EINVAL, 'unit 3 KiB', unit=3072, words=['power of two'])
    refused(-errno.EINVAL, 'index 4 of 4', index=4, words=['index'])
    refused(-errno.EINVAL, 'no UUID', uid=None, words=['UUID'])
    refused(-errno.EINVAL, 'the null UUID', uid=NULL_UUID, words=['UUID'])
    refused(JSONRPC_INVALID_PARAMS, 'a uuid that is not a UUID', uid='not-a-uuid', words=['UUID'])
    refused(-errno.ENODEV, 'a missing source', source='nobdev', words=['no bdev named'])
    refused(-errno.EINVAL, 'a source with per-block metadata', source='srcmd',
            words=['metadata'])
    refused(-errno.EINVAL, 'a source not a whole number of rows (6 MiB, rows of 4 MiB)',
            source='src6', words=['row'])
    refused(-errno.EEXIST, 'the name of an existing bdev', name='src6', words=['exists'])

    for i in range(N):
        views.append(make_view(c, i))
    check(claim_type(c, SRC) == 'read_many_write_none', 'the views\' claim on the source: %r'
          % claim_type(c, SRC))
    for v in views:
        check(not claimed(c, v), 'view %s is claimed' % v)

    # Each view's blocks are the source's blocks of DESIGN 2.5.
    vblocks = SRC_SIZE // BS // N
    for i, v in enumerate(views):
        expect_raw(c, v, 0, [(view_source(m, i, N, U), seed) for m in range(vblocks)],
                   'view %s (member %d of %d over %s)' % (v, i, N, SRC))
        log('view %s: its %d blocks are the source\'s blocks of DESIGN 2.5', v, vblocks)
    res = checker.io(c, views[1], 'read', U - 4, 8)
    check(checker.status_ok(res), 'a read across a unit end of view %s: %s'
          % (views[1], checker.describe_io(res)))

    # Read-only: the source cannot be opened for writing, a view takes no write.
    expect_error(errno.EPERM, 'a write to the source while views hold it', checker.io, c, SRC,
                 'write', 0, 1, SEEDS.one(), words=['cannot open'])
    for op in ('write', 'unmap', 'write_zeroes'):
        expect_not_done(c, views[0], op, 0, 8, '%s to view %s' % (op, views[0]),
                        seed=SEEDS.one() if op == 'write' else None)
    for v in views:
        c.call('dnvtest_close', {'bdev': v})
    expect_seeds(c, SRC, 0, U, seed, 'the source after the refused writes')
    expect_raw(c, views[0], 0, [(view_source(m, 0, N, U), seed) for m in range(8)],
               'view %s after the refused writes' % views[0])
    for i, v in enumerate(views):
        s = view_st(c, v)
        check((s.get('source') or {}).get('errors') == 0, 'view %s counts source errors: %s'
              % (v, describe_view(s)))

    refused(-errno.EEXIST, 'the UUID of view 0', uid=view_uuid(0), name='v4',
            words=['cannot register'])

    for v in views:
        check(c.dnv_stripe_view_delete(v) is True, 'dnv_stripe_view_delete %s did not answer true'
              % v)
    views[:] = []
    check(view_names(c) == [] and not claimed(c, SRC), 'after the deletes: views %r, source '
          'claimed %s' % (view_names(c), claimed(c, SRC)))
    io_ok(c, SRC, 'write', 0, 1, SEEDS.one())
    log('view_read_only: four views shared the source read-only and showed the map\'s blocks')


# ---------------------------------------------------------------------------
# 10. view_clone
# ---------------------------------------------------------------------------

def expect_clone(c, i, present, what):
    """Clone lvs<i>/clone: its bdev present (open) or not (degraded, waiting for view i)."""
    alias = 'lvs%d/clone' % i
    info = bdev_info(c, alias)
    clusters, page = allocated(c, alias)
    log('%s: clone %s bdev %s, degraded %s, external snapshot %s, %d clusters', what, alias,
        info.get('name') if info else None, page.get('is_degraded'), page.get('external_snapshot'),
        len(clusters))
    check(page.get('external_snapshot') == view_uuid(i), '%s: clone %s has the external snapshot '
          '%r, expected view %d\'s UUID %s' % (what, alias, page.get('external_snapshot'), i,
                                              view_uuid(i)))
    if present:
        check(info is not None and int(info.get('num_blocks', 0)) * BS == SRC_SIZE // N
              and not page.get('is_degraded'), '%s: clone %s: bdev %r, degraded %s'
              % (what, alias, info, page.get('is_degraded')))
        check(claim_type(c, 'v%d' % i) == 'read_many_write_none', '%s: view v%d: claim %r'
              % (what, i, claim_type(c, 'v%d' % i)))
    else:
        check(info is None and page.get('is_degraded') is True, '%s: clone %s: bdev %r, '
              'degraded %s; expected no bdev, degraded' % (what, alias, info,
                                                          page.get('is_degraded')))
    return alias


def load_store(c, i):
    res = c.call('bdev_lvol_load_lvstore', {'bdev_name': 'aio%d' % i})
    log('bdev_lvol_load_lvstore aio%d: %r', i, res)
    check(isinstance(res, dict) and res.get('name') == 'lvs%d' % i
          and int(res.get('lvols_found', -1)) == 1 and int(res.get('lvols_opened', -1)) == 1,
          'the load of store lvs%d answered %r; expected one lvol found and opened (or deferred)'
          % (i, res))
    return res


@S.case('view_clone')
def view_clone(ctx):
    """A 16 MiB malloc source with a pattern, views v0..v3 (N 4, U 1 MiB), in each store i an
    esnap clone of view i (bdev_lvol_clone_bdev); a stripe over the four clones reads the source
    exactly; writes to it (across a unit end, and inside a unit) leave the source unchanged; a
    view's delete gets -EBUSY while its clone holds it. Then a takeover's order: the stripe
    deleted, the stores unloaded, the views deleted (now accepted); views 0 to 2 created again with
    their UUIDs before stores 0 to 2 load: their clones open. Store 3 loads before view 3 exists:
    its clone is degraded with no bdev, and creating view 3 afterwards does not change that
    (auto-examine off); after an unload and a load of store 3 it opens. The stripe over the four
    clones, created again, reads what it read before."""
    w = World(ctx)
    c = w.c
    seed = make_source(c)
    nblk = SRC_SIZE // BS
    for i in range(N):
        make_view(c, i)
    clones = []
    for i in range(N):
        uid = c.call('bdev_lvol_clone_bdev', {'bdev': 'v%d' % i, 'lvs_name': 'lvs%d' % i,
                                              'clone_name': 'clone'})
        alias = 'lvs%d/clone' % i
        w.uuid[alias] = uid
        clones.append(expect_clone(c, i, True, 'the clone of view %d' % i))
        check(not allocated(c, alias)[0], 'the new clone %s owns clusters' % alias)
    w.stripe(clones)
    expect_seeds(c, STRIPE, 0, nblk, seed, 'the stripe over the four clones, as the source')

    want = [seed] * nblk
    for lo, num in ((U - 8, 16), (3000, 16)):
        s = SEEDS.one()
        io_ok(c, STRIPE, 'write', lo, num, s)
        want[lo:lo + num] = [s] * num
    expect_seed_list(c, STRIPE, 0, want, 'the stripe over the clones after its writes')
    expect_seeds(c, SRC, 0, nblk, seed, 'the source after writes to the stripe over its clones')
    for i in range(N):
        expect_error(errno.EBUSY, 'dnv_stripe_view_delete v%d while its clone uses it' % i,
                     c.dnv_stripe_view_delete, 'v%d' % i, words=['claimed'])
        check(view_st(c, 'v%d' % i).get('state') == 'online', 'the refused delete changed v%d' % i)

    # A takeover's order (DESIGN 6, 11): top down, then the views before the stores load.
    check(c.dnv_stripe_delete(STRIPE) is True, 'dnv_stripe_delete did not answer true')
    for i in range(N):
        check(c.call('bdev_lvol_unload_lvstore', {'lvs_name': 'lvs%d' % i}) is True,
              'bdev_lvol_unload_lvstore lvs%d did not answer true' % i)
    for i in range(N):
        check(c.dnv_stripe_view_delete('v%d' % i) is True, 'dnv_stripe_view_delete v%d did not '
              'answer true once its clone was unloaded' % i)
    check(view_names(c) == [] and not claimed(c, SRC), 'after the views\' deletes: views %r, '
          'source claimed %s' % (view_names(c), claimed(c, SRC)))
    for i in range(N - 1):
        make_view(c, i)
    for i in range(N - 1):
        load_store(c, i)
        expect_clone(c, i, True, 'store lvs%d loaded after view %d' % (i, i))

    # The other order: store 3 before view 3.
    load_store(c, N - 1)
    expect_clone(c, N - 1, False, 'store lvs3 loaded before view 3 exists')
    make_view(c, N - 1)
    time.sleep(1.0)
    expect_clone(c, N - 1, False, 'view 3 created after its store loaded (auto-examine off)')
    check(not claimed(c, 'v%d' % (N - 1)), 'view 3 is claimed while its clone is degraded')
    check(c.call('bdev_lvol_unload_lvstore', {'lvs_name': 'lvs%d' % (N - 1)}) is True,
          'the unload of store lvs3 with a degraded clone did not answer true')
    load_store(c, N - 1)
    expect_clone(c, N - 1, True, 'store lvs3 loaded again, view 3 present')

    w.stripe(clones)
    expect_seed_list(c, STRIPE, 0, want, 'the stripe over the reloaded clones')
    log('view_clone: the clones read the source through the views; views before the store load')


# ---------------------------------------------------------------------------
# 11. view_source_removed
# ---------------------------------------------------------------------------

@S.case('view_source_removed')
def view_source_removed(ctx):
    """Four views (N 4, U 1 MiB) of a malloc source, no clone; bdev_malloc_delete of the source
    finishes (each view let it go); each view's source ends closed (only removed between), the view
    stays registered with its size and fails reads (0/0x06), counting them as refused; the views'
    deletes then succeed."""
    w = World(ctx, stores=())
    c = w.c
    seed = make_source(c)
    views = [make_view(c, i) for i in range(N)]
    for i, v in enumerate(views):
        expect_raw(c, v, U - 2, [(view_source(m, i, N, U), seed) for m in range(U - 2, U + 2)],
                   'view %s before the source goes' % v)

    t0 = time.monotonic()
    check(c.call('bdev_malloc_delete', {'name': SRC}) is True, 'bdev_malloc_delete did not '
          'answer true')
    log('bdev_malloc_delete %s answered after %.3f s (the views let it go)', SRC,
        time.monotonic() - t0)
    check(bdev_info(c, SRC) is None, 'the source still exists after its delete')
    for i, v in enumerate(views):
        seen = []

        def closed():
            s = view_st(c, v)
            state = (s.get('source') or {}).get('state')
            if not seen or seen[-1] != state:
                seen.append(state)
            return state == 'closed' and s.get('operation') is None
        wait_until(closed, 30, 0.05, 'view %s to close its source' % v)
        log('view %s: source states seen %s', v, ' -> '.join(str(x) for x in seen))
        check(set(seen) <= {'removed', 'closed'}, 'view %s\'s source went through %r' % (v, seen))
        s = view_st(c, v)
        check(s.get('state') == 'online' and int(s.get('size', 0)) == SRC_SIZE // N,
              'view %s after the source went: %s' % (v, describe_view(s)))
        info = bdev_info(c, v)
        check(info is not None and int(info.get('num_blocks', 0)) * BS == SRC_SIZE // N,
              'bdev_get_bdevs %s after the source went: %r' % (v, info))
        expect_io(c, v, 'read', 0, 8, INTERNAL_DEVICE_ERROR, 'a read of view %s without its '
                  'source' % v)
        src = view_st(c, v).get('source') or {}
        check(int(src.get('refused', 0)) >= 1, 'view %s counts no read it failed itself: %r'
              % (v, src))
    for v in views:
        check(c.dnv_stripe_view_delete(v) is True, 'dnv_stripe_view_delete %s did not answer true'
              % v)
    names = bdev_names(c)
    check(view_names(c) == [] and not any(v in names for v in views),
          'views left after their deletes: %r' % view_names(c))
    log('view_source_removed: the views let the source go, failed reads, stayed until deleted')


if __name__ == '__main__':
    sys.exit(S.main())
