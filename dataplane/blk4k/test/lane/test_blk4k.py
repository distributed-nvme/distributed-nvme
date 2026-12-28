#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_blk4k lane tests (blk4k/design/DESIGN.md section 11), suite "blk4k".

One dnv_tgt ("mod" of python/dnv_lane.py's layout) per case, auto-examine off; the mirror case adds
a second one ("dn1", the DN start-up). The base is an AIO bdev with 512-byte blocks on an image file
in the case's folder; the file holds a few 512-byte blocks more than a multiple of 4096, so the
adapter has a tail. The base side is read and written through the image file with O_DIRECT (SPDK's
AIO bdev keeps no cache; dnvtest handles only 4096-byte bdevs). Cases, in order:

  pattern_io         patterns through the adapter found in the file byte for byte at 4096 x block,
                     sectors written into the file read back through the adapter; large IOs split
                     above the adapter and a load verify; the base's operation and byte counts
                     equal the adapter's (one IO out per IO in); status and bdev_get_bdevs fields
  unmap_end          Unmap and Write Zeroes reach the base natively at 8 x the range; the last
                     block; an IO at the block count refused (by dnvtest, against the adapter's
                     block count); the tail never written
  lacking_types      a base without native Unmap and Write Zeroes: the adapter advertises what the
                     base does; Write Zeroes is emulated above it (writes only reach the base)
  error_status       an error bdev between the base and the adapter: NVMe statuses and a plain
                     failure reach dnvtest on the adapter unchanged; errors counted
  mirror_on_adapter  the DN's shape (adapter, lvol store, thick lvols exported over NVMe/TCP) on dn1;
                     a dnv_mirror on mod accepts the 4096-byte legs and IO through it works; a raw
                     512-byte leg is refused
  delete_under_io    dnv_blk4k_delete during a load: answered, the IO completes or fails cleanly,
                     the base is free and its data intact; delete refused while a store is on it
  base_removed       bdev_aio_delete of the base under a store, an lvol and a load: everything goes
  refusals           the create refusals that can be made on real bdevs; nothing left claimed
  lab_dn_role        the lab's DN role end to end (lab/dnvlab/flows.py dn_role) in a lab World
                     whose DNs' disks are images of 512-byte blocks under the disk option blk4k,
                     on the Go DN agents (dnv-agent-test dn --blk4k beside each DN's dnv_tgt):
                     the refusal probe (512 without the option, the option over 4096), the
                     pool, the DN killed and started again with and without its local store (a
                     dirty load through the re-made adapter), the fence, the sweep, the end;
                     then each DN's store on its adapter over its 512-byte disk, and every load
                     and format of a store through the adapter, made first (the agent's log)
  kit_stale_store    the kit's clear of a store an earlier run left on a DN's drive
                     (perf/dnvperf/stacks/common.py clear_store_on) on an image of 512-byte
                     blocks: unclean_load.py's leftover loaded through the DN's adapter and
                     deleted, the DN agent's first converge then formats its own store over it;
                     the DN's own store left; a base of 4096-byte blocks left alone

Usage (on a test VM, from a dnv stage; scripts/vm-run.sh blk4k runs it):
    python3 -B dnv/blk4k/test/lane/test_blk4k.py [--only NAME[,NAME...]] [--repeat K] [--list]
"""

import sys
sys.dont_write_bytecode = True

import base64
import errno
import mmap
import os
import struct
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                                'python'))
import dnv_lane                           # noqa: E402
from dnv_lane import check, log           # noqa: E402
import common                             # noqa: E402  (mirror/test/harness, via dnv_lane)
from common import MiB, TestFail, wait_until  # noqa: E402
import checker                            # noqa: E402
from checker import SEEDS, Load           # noqa: E402
import sbdecode                           # noqa: E402

S = dnv_lane.Suite('blk4k', __doc__)

BS = 4096                 # the adapter's block size
BBS = 512                 # the base's block size
FACTOR = BS // BBS
TAIL = 5                  # base blocks past the last adapter block
ADAPTER = 'dk4k'
BASE = 'dk'
LOCALHOST = dnv_lane.LOCALHOST

PATTERN_MAGIC = b'DNVTSTBK'   # first bytes of a block dnvtest wrote (app/dnv_tgt/dnvtest.h)

# NVMe statuses (NVMe base specification; include/spdk/nvme_spec.h)
SCT_GENERIC = 0x0
SC_INTERNAL_DEVICE_ERROR = 0x06
SC_CAPACITY_EXCEEDED = 0x81
SCT_MEDIA = 0x2
SC_UNRECOVERED_READ_ERROR = 0x81

IO_KEYS = ('num_read_ops', 'bytes_read', 'num_write_ops', 'bytes_written', 'num_unmap_ops',
           'bytes_unmapped')
TYPES = ('read', 'write', 'unmap', 'write_zeroes', 'flush', 'reset')


# ---------------------------------------------------------------------------
# The world of one case: dnv_tgt, a 512-byte AIO base on an image file
# ---------------------------------------------------------------------------

class World:
    def __init__(self, ctx, name='mod', dn=False):
        self.ctx = ctx
        self.name = name
        self.c = ctx.start(name, dn=dn)
        self.paths = {}

    def image(self, name, size):
        path = os.path.join(self.ctx.tdir, '%s.img' % name)
        with open(path, 'wb') as f:
            f.truncate(size)
        return path

    def base(self, name=BASE, blocks=None, fallocate=True, path=None):
        """An AIO bdev of 512-byte blocks on an image file of `blocks` blocks (default: 2048
        adapter blocks and TAIL); returns the file's path."""
        if blocks is None:
            blocks = 2048 * FACTOR + TAIL
        if path is None:
            path = self.image(name, blocks * BBS)
        params = {'name': name, 'filename': path, 'block_size': BBS}
        if fallocate:
            params['fallocate'] = True
        self.c.call('bdev_aio_create', params)
        b = bdev_info(self.c, name)
        check(b is not None and int(b['block_size']) == BBS and int(b['num_blocks']) == blocks,
              'AIO base %s: %r; asked for %d blocks of %d bytes' % (name, b, blocks, BBS))
        self.paths[name] = path
        return path

    def adapter(self, name=ADAPTER, base=BASE):
        st = self.c.dnv_blk4k_create(name, base)
        log('adapter %s over %s: %s', name, base, st)
        return st


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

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


def adapter_st(c, name=ADAPTER):
    res = c.dnv_blk4k_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_blk4k_get %s returned %r' % (name, res))
    return res[0]


def adapter_names(c):
    return sorted(st.get('name') for st in (c.dnv_blk4k_get() or []))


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


def iostat(c, names):
    res = c.call('bdev_get_iostat', {'names': list(names)})
    out = {}
    for b in res.get('bdevs', []):
        out[b['name']] = dict((k, int(b.get(k, 0) or 0)) for k in IO_KEYS)
    return out


def counts_delta(before, after, name):
    return dict((k, after[name][k] - before[name][k]) for k in IO_KEYS)


def expect_one_for_one(c, before, adapter=ADAPTER, base=BASE, what=''):
    """Since `before`, the base completed exactly the IOs and bytes the adapter did (DESIGN 3.3:
    one IO out per IO in; the iostat counts what each module completes)."""
    after = iostat(c, [adapter, base])
    da = counts_delta(before, after, adapter)
    db = counts_delta(before, after, base)
    log('%s: adapter %s, base %s', what, da, db)
    check(da == db, '%s: the base completed %r, the adapter %r: not one IO out per IO in'
          % (what, db, da))
    return da


def io_ok(c, bdev, op, offset, num, seed=None):
    res = checker.io(c, bdev, op, offset, num, seed)
    check(checker.status_ok(res), '%s of %d blocks at %d on %s failed: %s'
          % (op, num, offset, bdev, checker.describe_io(res)))
    return res


def raw_blocks(c, bdev, offset, num):
    """The raw blocks offset..offset+num-1 of a 4096-byte bdev (dnvtest_read_raw)."""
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


def _open_direct(path, write):
    flags = (os.O_RDWR if write else os.O_RDONLY) | getattr(os, 'O_DIRECT', 0)
    try:
        return os.open(path, flags)
    except OSError as e:
        if e.errno != errno.EINVAL:
            raise
        return os.open(path, os.O_RDWR if write else os.O_RDONLY)


def read_file(path, offset, length):
    """length bytes of an image file at offset (both multiples of 512), read with O_DIRECT."""
    fd = _open_direct(path, False)
    size = (length + mmap.PAGESIZE - 1) // mmap.PAGESIZE * mmap.PAGESIZE
    buf = mmap.mmap(-1, max(size, mmap.PAGESIZE))       # page aligned, as O_DIRECT needs
    try:
        with memoryview(buf) as mv:
            got = os.preadv(fd, [mv[:length]], offset)
        check(got == length, '%s: short read at %d: %d of %d bytes' % (path, offset, got, length))
        return bytes(buf[:length])
    finally:
        buf.close()
        os.close(fd)


def write_file(path, offset, data):
    """Write data (a multiple of 512 bytes) into an image file at offset with O_DIRECT."""
    fd = _open_direct(path, True)
    size = (len(data) + mmap.PAGESIZE - 1) // mmap.PAGESIZE * mmap.PAGESIZE
    buf = mmap.mmap(-1, max(size, mmap.PAGESIZE))
    try:
        buf[:len(data)] = data
        with memoryview(buf) as mv:
            got = os.pwritev(fd, [mv[:len(data)]], offset)
        check(got == len(data), '%s: short write at %d: %d of %d bytes'
              % (path, offset, got, len(data)))
        os.fsync(fd)
    finally:
        buf.close()
        os.close(fd)


def sector_pattern(tag, lba):
    """512 bytes that name a base sector."""
    head = b'BLK4KSEC' + struct.pack('<QQ', tag, lba)
    return (head * (BBS // len(head) + 1))[:BBS]


def journal(ctx, name):
    return os.path.join(ctx.tdir, '%s.journal' % name)


def verify(c, bdev, offset, num, jpath):
    res = checker.verify_journal(c, bdev, offset, num, jpath)
    checker.assert_verify_clean(res)


def check_status(st, base_blocks, name=ADAPTER, base=BASE):
    """The status object of DESIGN 8 for an adapter over a base of base_blocks blocks."""
    want = {'name': name, 'state': 'online', 'base': base, 'base_removed': False,
            'base_block_size': BBS, 'base_num_blocks': base_blocks, 'factor': FACTOR,
            'block_size': BS, 'num_blocks': base_blocks // FACTOR,
            'unused_bytes': (base_blocks % FACTOR) * BBS}
    bad = ['%s %r, expected %r' % (k, st.get(k), v) for k, v in want.items() if st.get(k) != v]
    check(not bad, 'adapter status: %s (%r)' % ('; '.join(bad), st))
    check(st.get('uuid'), 'adapter status has no uuid: %r' % st)


# ---------------------------------------------------------------------------
# 1. pattern_io
# ---------------------------------------------------------------------------

@S.case('pattern_io')
def pattern_io(ctx):
    """Patterns through the adapter at blocks 0, 1, the middle and the last are found in the image
    file byte for byte at 4096 x block; sectors written into the file read back through the adapter
    at the expected bytes; large IOs split above the adapter and a load verify; the base's operation
    and byte counts equal the adapter's; status and bdev_get_bdevs show the fields of DESIGN 8."""
    w = World(ctx)
    blocks = 2048 * FACTOR + TAIL
    path = w.base(blocks=blocks)
    st = w.adapter()
    check_status(st, blocks)
    n = blocks // FACTOR
    info = bdev_info(w.c, ADAPTER)
    check(int(info['block_size']) == BS and int(info['num_blocks']) == n,
          'bdev_get_bdevs %s: block size %s, %s blocks; expected %d, %d'
          % (ADAPTER, info.get('block_size'), info.get('num_blocks'), BS, n))
    ds = (info.get('driver_specific') or {}).get('dnv_blk4k')
    check(ds is not None, 'bdev_get_bdevs %s has no driver_specific.dnv_blk4k: %r' % (ADAPTER, info))
    check_status(ds, blocks)
    check(claimed(w.c, BASE), 'the base %s is not claimed by the adapter' % BASE)
    sup_a = info.get('supported_io_types') or {}
    sup_b = bdev_info(w.c, BASE).get('supported_io_types') or {}
    for t in TYPES:
        check(bool(sup_a.get(t)) == bool(sup_b.get(t)), 'supported_io_types %s: adapter %s, base '
              '%s' % (t, sup_a.get(t), sup_b.get(t)))

    before = iostat(w.c, [ADAPTER, BASE])
    # Through the adapter, found in the file at 4096 x block (adapter block b = base 8b..8b+7).
    for lba in (0, 1, n // 2, n - 1):
        seed = SEEDS.one()
        io_ok(w.c, ADAPTER, 'write', lba, 1, seed)
        raw = raw_blocks(w.c, ADAPTER, lba, 1)[0]
        check(pattern_header(raw) == (lba, seed), 'adapter block %d reads %r, expected the '
              'pattern (lba %d, seed %d)' % (lba, pattern_header(raw), lba, seed))
        f = read_file(path, lba * BS, BS)
        check(f == raw, 'the image file at byte %d (base block %d) differs from adapter block %d'
              % (lba * BS, lba * FACTOR, lba))
        if lba > 0:
            prev = read_file(path, lba * BS - BBS, BBS)
            check(prev != raw[:BBS], 'base block %d before adapter block %d holds its first sector'
                  % (lba * FACTOR - 1, lba))
    # A large write and read: the layer splits them above the adapter (32-block limit).
    seed = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', 100, 300, seed)
    got = checker.seeds_of(checker.read_blocks(w.c, ADAPTER, 100, 300))
    check(got == [seed] * 300, 'blocks 100+300 read %s' % checker.summarize_seeds(got))
    data = read_file(path, 100 * BS, 300 * BS)
    hdrs = [pattern_header(data[i * BS:(i + 1) * BS]) for i in range(300)]
    check(hdrs == [(100 + i, seed) for i in range(300)], 'the image file over blocks 100+300 holds '
          '%r..., expected the pattern' % hdrs[:3])
    da = expect_one_for_one(w.c, before, what='single and large IOs')
    check(da['num_write_ops'] > 5, 'the 300-block write was not split above the adapter: %r' % da)

    # The reverse: sectors written into the file (base blocks) read back through the adapter.
    tag = SEEDS.one()
    for lba in (2, 1600, n - 1):
        for sec in (0, 3, 7):
            write_file(path, lba * BS + sec * BBS, sector_pattern(tag, lba * FACTOR + sec))
        raw = raw_blocks(w.c, ADAPTER, lba, 1)[0]
        for sec in (0, 3, 7):
            check(raw[sec * BBS:(sec + 1) * BBS] == sector_pattern(tag, lba * FACTOR + sec),
                  'adapter block %d, bytes %d..%d, do not hold base block %d as written into the '
                  'file' % (lba, sec * BBS, (sec + 1) * BBS, lba * FACTOR + sec))
        check(raw == read_file(path, lba * BS, BS), 'adapter block %d differs from the file' % lba)

    # A load of 32-block IOs at any block, then a verify of its journal.
    before = iostat(w.c, [ADAPTER, BASE])
    jp = journal(ctx, 'load')
    ld = Load(w.c, 'l1', ADAPTER, 1024, 512, jp, qd=16, write_pct=70, io_blocks=32).start()
    time.sleep(3)
    stats = ld.stop()
    checker.assert_load_clean(stats)
    verify(w.c, ADAPTER, 1024, 512, jp)
    expect_one_for_one(w.c, before, what='the load and its verify')
    st = adapter_st(w.c)
    check(int(st['errors']) == 0 and int(st['refused']) == 0, 'adapter counted %s errors, %s '
          'refused' % (st['errors'], st['refused']))
    check(w.c.dnv_blk4k_delete(ADAPTER) is True, 'dnv_blk4k_delete did not answer true')
    check(not claimed(w.c, BASE), 'the base is still claimed after the delete')
    log('pattern_io: adapter blocks are base bytes 4096 x block on, both ways; one base IO per '
        'adapter IO')


# ---------------------------------------------------------------------------
# 2. unmap_end
# ---------------------------------------------------------------------------

@S.case('unmap_end')
def unmap_end(ctx):
    """Unmap and Write Zeroes through the adapter reach the base natively (AIO with fallocate) at
    8 x the range and read back zeros; the last block reads and writes; an IO at the block count is
    refused by dnvtest against the adapter's block count (the layer's and the module's refusals are
    unit tests); the tail's bytes, set before the adapter existed, are never written."""
    w = World(ctx)
    blocks = 1024 * FACTOR + 7
    path = w.base(blocks=blocks)
    n = blocks // FACTOR
    tail = b''.join(sector_pattern(0x7a11, n * FACTOR + i) for i in range(7))
    write_file(path, n * BS, tail)
    w.adapter()
    sup = bdev_info(w.c, ADAPTER).get('supported_io_types') or {}
    check(sup.get('unmap') and sup.get('write_zeroes'), 'the adapter over an AIO base with '
          'fallocate does not advertise Unmap and Write Zeroes: %r' % sup)

    seed = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', 0, n, seed)
    before = iostat(w.c, [ADAPTER, BASE])
    io_ok(w.c, ADAPTER, 'unmap', 10, 20)
    da = expect_one_for_one(w.c, before, what='an Unmap of 20 blocks')
    check(da['num_unmap_ops'] == 1 and da['bytes_unmapped'] == 20 * BS and
          da['bytes_written'] == 0, 'the Unmap reached the base as %r' % da)
    check(read_file(path, 10 * BS, 20 * BS) == bytes(20 * BS), 'the unmapped range does not read '
          'zeros in the file')
    before = iostat(w.c, [ADAPTER, BASE])
    io_ok(w.c, ADAPTER, 'write_zeroes', 40, 16)
    da = expect_one_for_one(w.c, before, what='a Write Zeroes of 16 blocks')
    check(da['bytes_written'] == 0, 'a native Write Zeroes was turned into writes: %r' % da)
    check(read_file(path, 40 * BS, 16 * BS) == bytes(16 * BS), 'the zeroed range does not read '
          'zeros in the file')
    got = checker.seeds_of(checker.read_blocks(w.c, ADAPTER, 30, 30))
    check(got == [seed] * 10 + [0] * 16 + [seed] * 4,
          'blocks 30+30 read %s; expected the pattern, 16 zero blocks, the pattern'
          % checker.summarize_seeds(got))

    # The last block; one past it is outside the adapter. dnvtest refuses such an IO itself
    # (-ERANGE) against the block count it reads from the adapter, before the bdev layer: this
    # checks the adapter's block count as an opener sees it. The layer's refusal and the
    # module's own guard are unit tests 19 and 3 (DESIGN.md 10).
    seed = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', n - 1, 1, seed)
    check(pattern_header(read_file(path, (n - 1) * BS, BS)) == (n - 1, seed),
          'the last adapter block is not at file byte %d' % ((n - 1) * BS))
    for op, seed in (('write', SEEDS.one()), ('read', None), ('unmap', None),
                     ('write_zeroes', None)):
        expect_error(errno.ERANGE, '%s at block %d (the block count)' % (op, n), checker.io, w.c,
                     ADAPTER, op, n, 1, seed)
    expect_error(errno.ERANGE, 'a write of 2 blocks at the last block', checker.io, w.c, ADAPTER,
                 'write', n - 1, 2, SEEDS.one())

    # The whole device written, zeroed and unmapped: the tail stays as it was.
    for off in range(0, n, 1024):
        io_ok(w.c, ADAPTER, 'write_zeroes', off, min(1024, n - off))
        io_ok(w.c, ADAPTER, 'unmap', off, min(1024, n - off))
    check(read_file(path, n * BS, 7 * BBS) == tail, 'the tail of the base (%d bytes at %d) was '
          'written' % (7 * BBS, n * BS))
    st = adapter_st(w.c)
    check(int(st['refused']) == 0 and int(st['errors']) == 0, 'adapter status: %r' % st)
    log('unmap_end: Unmap and Write Zeroes passed natively at 8 x the range; the tail untouched')


# ---------------------------------------------------------------------------
# 3. lacking_types
# ---------------------------------------------------------------------------

@S.case('lacking_types')
def lacking_types(ctx):
    """A base without fallocate has no native Unmap or Write Zeroes: the adapter advertises what
    the base does; Write Zeroes through it is emulated above it (the base receives writes only, as
    many as the adapter) and zeros land; Unmap is refused as on the bare base."""
    w = World(ctx)
    blocks = 1024 * FACTOR + 3
    path = w.base(blocks=blocks, fallocate=False)
    w.adapter()
    sup_a = bdev_info(w.c, ADAPTER).get('supported_io_types') or {}
    sup_b = bdev_info(w.c, BASE).get('supported_io_types') or {}
    for t in TYPES:
        check(bool(sup_a.get(t)) == bool(sup_b.get(t)), 'supported_io_types %s: adapter %s, base '
              '%s' % (t, sup_a.get(t), sup_b.get(t)))
    check(not sup_a.get('unmap'), 'the adapter advertises Unmap over a base without it: %r' % sup_a)
    # write_zeroes reads true on both: the bdev layer's emulation (DESIGN 4.1).
    check(sup_a.get('write_zeroes'), 'the adapter reports no Write Zeroes at all: %r' % sup_a)

    seed = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', 0, 200, seed)
    before = iostat(w.c, [ADAPTER, BASE])
    io_ok(w.c, ADAPTER, 'write_zeroes', 20, 150)
    da = expect_one_for_one(w.c, before, what='an emulated Write Zeroes of 150 blocks')
    check(da['bytes_written'] == 150 * BS and da['num_write_ops'] >= 1,
          'the emulated Write Zeroes reached the base as %r, expected writes of %d bytes'
          % (da, 150 * BS))
    check(read_file(path, 20 * BS, 150 * BS) == bytes(150 * BS), 'the zeroed range does not read '
          'zeros in the file')
    got = checker.seeds_of(checker.read_blocks(w.c, ADAPTER, 0, 200))
    check(got == [seed] * 20 + [0] * 150 + [seed] * 30, 'blocks 0+200 read %s'
          % checker.summarize_seeds(got))
    # dnvtest refuses an Unmap the bdev does not advertise, as it would on the bare base.
    expect_error(errno.ENOTSUP, 'an Unmap through the adapter over a base without it', checker.io,
                 w.c, ADAPTER, 'unmap', 0, 8)
    st = adapter_st(w.c)
    check(int(st['refused']) == 0 and int(st['errors']) == 0, 'adapter status: %r' % st)
    log('lacking_types: Write Zeroes emulated above the adapter, %d write(s) at the base',
        da['num_write_ops'])


# ---------------------------------------------------------------------------
# 4. error_status
# ---------------------------------------------------------------------------

def inject(c, bdev, io_type, error_type, sct=None, sc=None, num=1):
    params = {'name': bdev, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    if sct is not None:
        params['nvme_sct'] = int(sct)
        params['nvme_sc'] = int(sc)
    c.call('bdev_error_inject_error', params)
    log('inject on %s: %s %s x%d%s', bdev, io_type, error_type, num,
        '' if sct is None else ' sct %#x sc %#x' % (sct, sc))


@S.case('error_status')
def error_status(ctx):
    """An error bdev between the AIO base and the adapter: injected NVMe statuses (Capacity
    Exceeded, Unrecovered Read Error) and a plain failure reach dnvtest on the adapter with the same
    status type and code; the adapter counts them and stays online; IO works again afterwards."""
    w = World(ctx)
    w.base(blocks=256 * FACTOR)
    w.c.call('bdev_error_create', {'base_name': BASE})
    err = 'EE_' + BASE
    check(int(bdev_info(w.c, err)['block_size']) == BBS, 'the error bdev has not 512-byte blocks')
    w.adapter(base=err)
    lba, n = 9, 3
    content = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', lba, n, content)
    steps = (('write', 'nvme_failure', SCT_GENERIC, SC_CAPACITY_EXCEEDED, 'Capacity Exceeded'),
             ('read', 'nvme_failure', SCT_MEDIA, SC_UNRECOVERED_READ_ERROR,
              'Unrecovered Read Error'),
             ('write', 'failure', None, None, 'a plain failure'))
    for op, etype, sct, sc, label in steps:
        inject(w.c, err, op, etype, sct, sc)
        before = int(adapter_st(w.c)['errors'])
        seed = SEEDS.one() if op == 'write' else None
        res = checker.io(w.c, ADAPTER, op, lba, n, seed)
        log('%s on the adapter with %s injected below it: %s', op, label, checker.describe_io(res))
        check(res.get('status') == 'failed', '%s with %s injected: %s'
              % (op, label, checker.describe_io(res)))
        # A plain FAILED reads as Internal Device Error through spdk_bdev_io_get_nvme_status.
        want = (sct, sc) if sct is not None else (SCT_GENERIC, SC_INTERNAL_DEVICE_ERROR)
        got = (res.get('nvme_sct'), res.get('nvme_sc'))
        check(got == want, '%s with %s injected: sct/sc %r, expected %r' % (op, label, got, want))
        st = adapter_st(w.c)
        check(int(st['errors']) == before + 1 and st['state'] == 'online',
              'adapter after the error: %r' % st)
        # The injection is used up: the same IO works.
        if op == 'write':
            content = SEEDS.one()
            io_ok(w.c, ADAPTER, 'write', lba, n, content)
        got = checker.seeds_of(checker.read_blocks(w.c, ADAPTER, lba, n))
        check(got == [content] * n, 'after the injection blocks %d+%d read %s'
              % (lba, n, checker.summarize_seeds(got)))
    check(int(adapter_st(w.c)['refused']) == 0, 'the adapter refused IO itself')
    log('error_status: the NVMe status of the bdev below reached the adapter\'s caller unchanged')


# ---------------------------------------------------------------------------
# 5. mirror_on_adapter
# ---------------------------------------------------------------------------

REGION = 8 * MiB
SIDE_MIB = 40
LEG_DATA = 32 * MiB
CLUSTER = 1 * MiB
NQN_BASE = 'nqn.2026-12.io.dnv:blk4k-side'
HOSTNQN = 'nqn.2026-12.io.dnv:blk4k-cn'


@S.case('mirror_on_adapter')
def mirror_on_adapter(ctx):
    """The DN's shape on dn1 (AIO base of 512-byte blocks, the adapter, an lvol store, two thick
    lvols, each exported over NVMe/TCP); mod attaches both and starts a dnv_mirror on them: the
    mirror accepts the 4096-byte legs, a load through it verifies clean and both legs hold the
    data; a mirror on a raw 512-byte AIO leg is refused; on dn1 the base's counts equal the
    adapter's."""
    dn = World(ctx, 'dn1', dn=True)
    blocks = 128 * MiB // BBS + TAIL
    dn.base(blocks=blocks, fallocate=False)
    dn.adapter()
    lvs = dn.c.call('bdev_lvol_create_lvstore', {'bdev_name': ADAPTER, 'lvs_name': 'lvs_dn',
                                                 'cluster_sz': CLUSTER, 'clear_method': 'none'})
    log('store lvs_dn (%s) on %s', lvs, ADAPTER)
    stores = dn.c.call('bdev_lvol_get_lvstores', {'lvs_name': 'lvs_dn'})
    check(stores and stores[0].get('base_bdev') == ADAPTER and
          int(stores[0].get('block_size', 0)) == BS,
          'the store is not on the adapter with 4096-byte blocks: %r' % stores)
    port = dnv_lane.Ctx.port('dn1')
    dn.c.call('nvmf_create_transport', {'trtype': 'TCP'})
    sides = []
    for i in (1, 2):
        side = dn.c.call('bdev_lvol_create', {'lvs_name': 'lvs_dn', 'lvol_name': 'side%d' % i,
                                              'size_in_mib': SIDE_MIB, 'thin_provision': False,
                                              'clear_method': 'none'})
        check(int(bdev_info(dn.c, side)['block_size']) == BS, 'side %s is not 4096-byte' % side)
        nqn = '%s%d' % (NQN_BASE, i)
        dn.c.call('nvmf_create_subsystem', {'nqn': nqn, 'allow_any_host': True,
                                            'serial_number': 'DNVBLK4K%d' % i,
                                            'model_number': 'dnv blk4k lane'})
        dn.c.call('nvmf_subsystem_add_ns', {'nqn': nqn, 'namespace': {'bdev_name': side}})
        dn.c.call('nvmf_subsystem_add_listener', {'nqn': nqn, 'listen_address': {
            'trtype': 'tcp', 'adrfam': 'ipv4', 'traddr': LOCALHOST, 'trsvcid': str(port)}})
        sides.append((side, nqn))
    log('dn1 exports %s on %s:%d', sides, LOCALHOST, port)

    cn = World(ctx)
    legs = []
    for i, (side, nqn) in enumerate(sides, 1):
        res = cn.c.call('bdev_nvme_attach_controller', {
            'name': 'leg%d' % i, 'trtype': 'tcp', 'adrfam': 'ipv4', 'traddr': LOCALHOST,
            'trsvcid': str(port), 'subnqn': nqn, 'hostnqn': HOSTNQN})
        check(isinstance(res, list) and res, 'attach of %s returned %r' % (nqn, res))
        info = bdev_info(cn.c, res[0])
        check(int(info['block_size']) == BS, 'leg %s has %s-byte blocks' % (res[0],
                                                                           info['block_size']))
        legs.append(res[0])
    st = cn.c.dnv_mirror_create('m0', legs, REGION, 1, 'g1', size=LEG_DATA)
    if not isinstance(st, dict) or 'data_offset' not in st:
        st = common.mirror_status(cn.c, 'm0')
    check(int(st['block_size']) == BS and int(st['size']) == LEG_DATA,
          'mirror m0: %s' % common.describe_status(st))
    check(sorted(common.healthy_bdevs(st)) == sorted(legs), 'mirror m0 legs: %s'
          % common.describe_legs(st))
    log('mirror m0 accepted legs %s (sides on the adapter over a 512-byte base)', legs)

    # Data through the mirror lands on both legs at the mirror's data offset.
    dn_before = iostat(dn.c, [ADAPTER, BASE])
    seed = SEEDS.one()
    io_ok(cn.c, 'm0', 'write', 0, 16, seed)
    off = int(st['data_offset']) // BS
    for leg in legs:
        hdrs = [pattern_header(b) for b in raw_blocks(cn.c, leg, off, 16)]
        check(hdrs == [(i, seed) for i in range(16)], 'leg %s at block %d holds %r..., expected '
              'the mirror\'s pattern' % (leg, off, hdrs[:3]))
    jp = journal(ctx, 'mload')
    ld = Load(cn.c, 'ml', 'm0', 64, 2048, jp, qd=16, write_pct=70, io_blocks=8).start()
    time.sleep(3)
    stats = ld.stop()
    checker.assert_load_clean(stats)
    verify(cn.c, 'm0', 64, 2048, jp)
    st = common.mirror_status(cn.c, 'm0')
    check(sorted(common.healthy_bdevs(st)) == sorted(legs), 'mirror m0 legs after the load: %s'
          % common.describe_legs(st))
    expect_one_for_one(dn.c, dn_before, what='the DN under the mirror\'s IO')
    check(int(adapter_st(dn.c)['errors']) == 0 and int(adapter_st(dn.c)['refused']) == 0,
          'the adapter on dn1: %r' % adapter_st(dn.c))

    # A leg of 512-byte blocks is refused by the mirror (DESIGN_ISSUES 4).
    cn.base('raw512', blocks=SIDE_MIB * MiB // BBS)
    try:
        res = cn.c.dnv_mirror_create('m1', ['raw512'], REGION, 1, 'g1', size=LEG_DATA)
    except Exception as e:  # noqa: BLE001
        if not common.is_rpc_error(e):
            raise
        log('a mirror on a raw 512-byte leg: refused, code %s: %s', e.code, e.message)
    else:
        raise TestFail('a mirror on a raw 512-byte AIO leg was created: %r' % res)
    check(not claimed(cn.c, 'raw512'), 'the refused 512-byte leg stays claimed')
    log('mirror_on_adapter: the mirror took 4096-byte legs resting on the adapter, and IO through '
        'it reached the base one IO for one')


# ---------------------------------------------------------------------------
# 6. delete_under_io
# ---------------------------------------------------------------------------

@S.case('delete_under_io')
def delete_under_io(ctx):
    """dnv_blk4k_delete while a load runs on the adapter: the delete answers true, the load's IO
    completes or fails cleanly, the process lives, the base is unclaimed and a new adapter over it
    reads the data written before; delete is refused (-EBUSY) while a store is on the adapter."""
    w = World(ctx)
    w.base(blocks=2048 * FACTOR + TAIL)
    w.adapter()
    seed = SEEDS.one()
    io_ok(w.c, ADAPTER, 'write', 0, 32, seed)
    jp = journal(ctx, 'dload')
    ld = Load(w.c, 'dl', ADAPTER, 64, 1024, jp, qd=16, write_pct=70, io_blocks=8).start()
    wait_until(lambda: ld.ios() > 200, 30, 0.1, 'the load to get going')
    t0 = time.monotonic()
    check(w.c.dnv_blk4k_delete(ADAPTER) is True, 'dnv_blk4k_delete under IO did not answer true')
    log('dnv_blk4k_delete under IO answered after %.3f s', time.monotonic() - t0)
    check(ADAPTER not in bdev_names(w.c) and adapter_names(w.c) == [],
          'the adapter is still listed after its delete')
    stats = ld.stop()
    log('the load after the delete: %r', stats)
    check(not stats.get('stuck'), 'the load\'s IO did not end: %r' % stats)
    check(int(stats.get('violations', 0)) == 0, 'the load saw read violations: %r' % stats)
    check(not claimed(w.c, BASE), 'the base is still claimed after the delete')
    # A new adapter over the same base reads what was written before and during.
    w.adapter()
    got = checker.seeds_of(checker.read_blocks(w.c, ADAPTER, 0, 32))
    check(got == [seed] * 32, 'blocks 0+32 after the delete read %s'
          % checker.summarize_seeds(got))
    verify(w.c, ADAPTER, 64, 1024, jp)
    # With a store on it, delete is refused; after the store goes, it works.
    w.c.call('bdev_lvol_create_lvstore', {'bdev_name': ADAPTER, 'lvs_name': 'lvs_d',
                                          'cluster_sz': CLUSTER, 'clear_method': 'none'})
    msg = expect_error(errno.EBUSY, 'delete with a store on the adapter', w.c.dnv_blk4k_delete,
                       ADAPTER)
    check('claimed' in msg, 'the refusal does not say why: %s' % msg)
    check(adapter_st(w.c)['state'] == 'online', 'the refused delete changed the adapter')
    w.c.call('bdev_lvol_delete_lvstore', {'lvs_name': 'lvs_d'})
    check(w.c.dnv_blk4k_delete(ADAPTER) is True, 'dnv_blk4k_delete after the store went failed')
    check(not claimed(w.c, BASE), 'the base is still claimed')
    log('delete_under_io: answered under IO, the load ended cleanly, the data intact')


# ---------------------------------------------------------------------------
# 7. base_removed
# ---------------------------------------------------------------------------

@S.case('base_removed')
def base_removed(ctx):
    """bdev_aio_delete of the base under a store, an lvol and a load: the adapter, the store and
    the lvol go, the base's delete completes, nothing is left registered."""
    w = World(ctx)
    w.base(blocks=64 * MiB // BBS + TAIL)
    w.adapter()
    w.c.call('bdev_lvol_create_lvstore', {'bdev_name': ADAPTER, 'lvs_name': 'lvs_r',
                                          'cluster_sz': CLUSTER, 'clear_method': 'none'})
    lv = w.c.call('bdev_lvol_create', {'lvs_name': 'lvs_r', 'lvol_name': 'lv', 'size_in_mib': 16,
                                       'thin_provision': False, 'clear_method': 'none'})
    ld = Load(w.c, 'rl', lv, 0, 2048, journal(ctx, 'rload'), qd=16, write_pct=70,
              io_blocks=8).start()
    wait_until(lambda: ld.ios() > 200, 30, 0.1, 'the load to get going')
    t0 = time.monotonic()
    slow = ctx.proc('mod').client(timeout=120)
    check(slow.call('bdev_aio_delete', {'name': BASE}) is True, 'bdev_aio_delete did not answer true')
    log('bdev_aio_delete of the base answered after %.3f s', time.monotonic() - t0)
    stats = ld.stop()
    log('the load after the removal: %r', stats)
    check(not stats.get('stuck'), 'the load\'s IO did not end: %r' % stats)
    left = bdev_names(w.c) & {BASE, ADAPTER, lv}
    check(not left, 'still registered after the base went: %s' % sorted(left))
    check(adapter_names(w.c) == [], 'dnv_blk4k_get still lists %s' % adapter_names(w.c))
    check(w.c.call('bdev_lvol_get_lvstores') == [], 'a store is left: %r'
          % w.c.call('bdev_lvol_get_lvstores'))
    log('base_removed: the adapter went with its base, and the store and lvol above it')


# ---------------------------------------------------------------------------
# 8. refusals
# ---------------------------------------------------------------------------

@S.case('refusals')
def refusals(ctx):
    """The create refusals that can be made on real bdevs (a missing base, a 4096-byte base, a base
    claimed by another adapter, a name taken, a base of 7 blocks), delete and get of an unknown
    name; nothing left claimed."""
    w = World(ctx)
    w.base(blocks=64 * FACTOR)
    expect_error(errno.ENODEV, 'a missing base', w.c.dnv_blk4k_create, 'a1', 'nosuch')
    path4k = w.image('b4k', 1 * MiB)
    w.c.call('bdev_aio_create', {'name': 'b4k', 'filename': path4k, 'block_size': BS})
    msg = expect_error(errno.EINVAL, 'a base of 4096-byte blocks', w.c.dnv_blk4k_create, 'a1',
                       'b4k')
    check('512-byte' in msg, 'the refusal does not name the block size: %s' % msg)
    check(not claimed(w.c, 'b4k'), 'the refused 4096-byte base stays claimed')
    w.base('b7', blocks=7)
    msg = expect_error(errno.EINVAL, 'a base of 7 blocks', w.c.dnv_blk4k_create, 'a1', 'b7')
    check('less than one block' in msg, 'the refusal does not say why: %s' % msg)
    check(not claimed(w.c, 'b7'), 'the refused small base stays claimed')
    w.adapter()
    expect_error(errno.EPERM, 'a base claimed by another adapter', w.c.dnv_blk4k_create, 'a1', BASE)
    expect_error(errno.EEXIST, 'the name of a bdev', w.c.dnv_blk4k_create, 'b4k', 'b7')
    expect_error(errno.EEXIST, 'the name of the adapter', w.c.dnv_blk4k_create, ADAPTER, 'b7')
    msg = expect_error(errno.EINVAL, 'an adapter as the base', w.c.dnv_blk4k_create, 'a1', ADAPTER)
    check('4096-byte' in msg, 'the refusal does not name the block size: %s' % msg)
    expect_error(errno.ENODEV, 'delete of an unknown name', w.c.dnv_blk4k_delete, 'nosuch')
    expect_error(errno.ENODEV, 'get of an unknown name', w.c.dnv_blk4k_get, 'nosuch')
    check(adapter_names(w.c) == [ADAPTER], 'adapters after the refusals: %s' % adapter_names(w.c))
    check(not claimed(w.c, ADAPTER) and not claimed(w.c, 'b7') and not claimed(w.c, 'b4k'),
          'a refused create left a claim')
    check(w.c.dnv_blk4k_delete(ADAPTER) is True, 'dnv_blk4k_delete failed')
    check(not claimed(w.c, BASE), 'the base is still claimed')
    log('refusals: every refusal with its code, nothing left claimed')


# ---------------------------------------------------------------------------
# 9. lab_dn_role
# ---------------------------------------------------------------------------

# A lab DN's disk under the option blk4k: a 4 GiB image of 512-byte blocks (the lab's own size)
LAB_DISK = {'kind': 'aio-file', 'size_gib': 4, 'block_size': BBS, 'blk4k': True}


def _lab():
    """The stage's lab (dnv/lab/dnvlab), imported by the one case that needs it."""
    lab = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..', 'lab')
    if lab not in sys.path:
        sys.path.insert(0, lab)
    import dnvlab  # noqa: F401  (puts the harness and python/ on sys.path, as they are)
    from dnvlab import flows, inspect, names, world
    return flows, inspect, names, world


def lab_layout(world):
    """The lab's lane table (world.LAYOUT: cn_a, cn_b, dn1 to dn3, the host process, with their
    cores, hugepages and ports) as a machine layout (World(ctx, layout=...)) whose DNs' disks
    are LAB_DISK."""
    procs = {}
    for n, s in world.LAYOUT.items():
        if n == world.DN4:
            continue
        p = {'role': s.role, 'cores': s.cores, 'mem_mb': s.mem_mb}
        if s.port:
            p['port'] = s.port
        if s.role == 'dn':
            p['disk'] = dict(LAB_DISK)
        procs[n] = p
    return {'layout': 1, 'name': 'blk4k-lab', 'numbers': 'discard', 'processes': procs}


def store_calls(records, base, adapter):
    """([problem], loads) of a DN agent's dnv_tgt calls in order (its log's "tgt rpc" records):
    every store load or format (bdev_lvol_load_lvstore, bdev_lvol_create_lvstore) on the adapter,
    after a dnv_blk4k_create of it since the disk's last bdev_aio_create (a new process); loads:
    the loads that succeeded."""
    out, loads, made = [], 0, False
    for r in records:
        m, prm, ok = r.get('method'), r.get('params') or {}, not r.get('error')
        if m == 'bdev_aio_create' and prm.get('name') == base and ok:
            made = False
        elif m == 'dnv_blk4k_create' and prm.get('name') == adapter and ok:
            if prm.get('base') != base:
                out.append('dnv_blk4k_create %s over %s, not over the disk %s'
                           % (adapter, prm.get('base'), base))
            made = True
        elif m in ('bdev_lvol_load_lvstore', 'bdev_lvol_create_lvstore'):
            if prm.get('bdev_name') != adapter:
                out.append('%s on %s, not on the adapter %s' % (m, prm.get('bdev_name'), adapter))
            elif not made:
                out.append('%s on %s before the adapter was made in that process' % (m, adapter))
            if m == 'bdev_lvol_load_lvstore' and ok:
                loads += 1
    return out, loads


@S.case('lab_dn_role')
def lab_dn_role(ctx):
    """The lab's DN role end to end with dnv_blk4k under each DN's store: flows.dn_role (the
    refusal probe, the pool, the DN restarts with a dirty load, depose and resume, the sweep, the
    end) in a lab World whose DNs' disks are images of 512-byte blocks under the disk option
    blk4k; then, on every DN, the store on the adapter over the 512-byte disk (the record, the
    store, the adapter's status and bdev, the disk), every load and format of a store through
    the adapter, made before it in each process (the DN agent's log), and a dirty load (the
    blobstore's recovery) on the DN that was started again."""
    flows, inspect, names, world = _lab()
    with world.World(ctx, layout=lab_layout(world)) as w:
        out = flows.dn_role(w)
        log('lab_dn_role: dn_role: %s', sorted(out))
        restarted = []
        for n in w.dn_names():
            d = w.record.dn(n)
            check(d.disk.blk4k is True and d.disk.block_size == BBS and d.disk.kind == 'aio-file',
                  '%s: the record\'s disk %s is not an image of 512-byte blocks under blk4k'
                  % (n, d.disk))
            base = names.disk_bdev(w.c, d.id)
            ad = names.disk_adapter(w.c, d.id)
            own = names.dn_store(w.c, d.id)
            cl = w.client(n)
            try:
                st = cl.get_lvstore(own)
                check(st is not None and st.get('base_bdev') == ad
                      and st.get('block_size') == BS,
                      '%s: store %s is %s, want it on the adapter %s with %d-byte blocks'
                      % (n, own, st, ad, BS))
                a = cl.get_bdev(ad)
                ds = ((a or {}).get('driver_specific') or {}).get('dnv_blk4k') or {}
                check(a is not None and a.get('block_size') == BS and ds.get('base') == base
                      and ds.get('base_block_size') == BBS and ds.get('factor') == FACTOR,
                      '%s: the adapter %s is %s, want %d-byte blocks over %s of %d'
                      % (n, ad, a, BS, base, BBS))
                b = cl.get_bdev(base)
                check(b is not None and b.get('block_size') == BBS
                      and ((b.get('driver_specific') or {}).get('aio') or {}).get('filename')
                      == w.image_path(n),
                      '%s: the disk %s is %s, want an AIO bdev of %d-byte blocks on %s'
                      % (n, base, b, BBS, w.image_path(n)))
                check(int(a['num_blocks']) == int(b['num_blocks']) // FACTOR,
                      '%s: the adapter has %s blocks over the disk\'s %s'
                      % (n, a['num_blocks'], b['num_blocks']))
                status = cl.get_blk4k(ad)
                check(status is not None and status.get('state') == 'online'
                      and status.get('base') == base and not status.get('base_removed')
                      and status.get('errors') == 0,
                      '%s: dnv_blk4k_get %s: %s' % (n, ad, status))
            finally:
                cl.close()
            probs, loads = store_calls(flows.agent_rpcs(w, n, 0), base, ad)
            check(not probs, '%s: %s' % (n, '; '.join(probs)))
            if loads >= 2:
                restarted.append(n)
            log('lab_dn_role: %s: store %s on %s (%d blocks of %d over %s of %d), %d load(s) '
                'through it', n, own, ad, int(a['num_blocks']), BS, base, BBS, loads)
        check(restarted, 'no DN loaded its store twice through its adapter (dn_role restarts '
              'the pool\'s last DN with its local store and with it lost)')
        for n in restarted:
            rec = w.proc(n).grep_log(inspect.RECOVERY_TEXT, whole=True)
            check(rec, '%s: no "%s" in its log: no dirty load through the adapter'
                  % (n, inspect.RECOVERY_TEXT))
            log('lab_dn_role: %s started again: %d dirty load(s) through its adapter', n,
                len(rec))
    log('lab_dn_role: the DN role held with dnv_blk4k under every store')


# ---------------------------------------------------------------------------
# 10. kit_stale_store
# ---------------------------------------------------------------------------

# What unclean_load.py --nvme-blk4k leaves on its drive (perf/unclean_load.py: NVME_BLK4K, LVS):
# its adapter over the namespace, a split at the adapter's block 0, its store on the split
UC_ADAPTER = 'ucnvme4k'
UC_STORE = 'lvsu'
UC_SPLIT_MIB = 512


def _kit():
    """The stage's performance kit (dnv/perf/dnvperf), imported by the one case that needs it."""
    perf = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..', 'perf')
    if perf not in sys.path:
        sys.path.insert(0, perf)
    from dnvperf.stacks import common as kit
    return kit


@S.case('kit_stale_store')
def kit_stale_store(ctx):
    """The kit's clear of a store an earlier run left on a DN's drive (perf/dnvperf/stacks/
    common.py clear_store_on: the stock and dnv stacks run it on each drive once the DNs run and
    before their first converge), against SPDK, an image of 512-byte blocks in the drive
    namespace's place, in a lab World whose dn1 has the disk option blk4k: unclean_load.py
    --nvme-blk4k's leftover made on dn1's disk (its adapter, a split at the adapter's block 0,
    the store with written lvols on it), dn1 killed with it dirty and started again; the disk
    made as the DN makes it, then the clear: the adapter made over it, the store loaded through
    it (the blobstore's recovery), deleted by its uuid; the disk and the adapter left, the
    adapter unclaimed. The DN's converge then finds both present, loads nothing and formats its
    own store on the adapter, every row ok; a second clear finds that store and leaves it; a
    base of 4096-byte blocks under the option is left alone (nothing made, nothing loaded, its
    store still there). The DN's machine runs its Go agent, which makes nothing before its
    first SyncupDn; the test's own calls go through the World's test client."""
    flows, inspect, names, world = _lab()
    from dnvlab import goagents
    kit = _kit()
    n = 'dn1'
    with world.World(ctx, layout=lab_layout(world)) as w:
        d = w.record.dn(n)
        base = names.disk_bdev(w.c, d.id)
        ad = names.disk_adapter(w.c, d.id)
        own = names.dn_store(w.c, d.id)
        path = d.disk.path or w.image_path(n)
        fallocate = True if d.disk.fallocate is None else bool(d.disk.fallocate)
        w.start(n)
        cl = w.client(n)
        try:
            cl.bdev_aio_create(base, path, block_size=BBS, fallocate=fallocate)
            cl.dnv_blk4k_create(UC_ADAPTER, base)
            cl.call('bdev_split_create', {'base_bdev': UC_ADAPTER, 'split_count': 1,
                                          'split_size_mb': UC_SPLIT_MIB})
            uuid = cl.bdev_lvol_create_lvstore(UC_ADAPTER + 'p0', UC_STORE, cluster_sz=CLUSTER,
                                               clear_method='none')
            lvols = [cl.bdev_lvol_create('lv%d' % i, 16, lvs_name=UC_STORE, thin_provision=True)
                     for i in range(2)]
            seed = SEEDS.one()
            for lv in lvols:
                io_ok(cl, lv, 'write', 0, 8, seed)
            # never unloaded, the store's super block says "not clean" (spdk_bs_init writes it
            # so): the kill leaves it as unclean_load.py's crash does
        finally:
            cl.close()
        log('kit_stale_store: %s left on %s: store %s (%s) on %sp0, lvols %s', n, base,
            UC_STORE, uuid, UC_ADAPTER, lvols)
        flows.restart_dn(w, n)
        amark = w.agent_mark(n)
        cl = w.client(n)
        try:
            cl.bdev_aio_create(base, path, block_size=BBS, fallocate=fallocate)
            info = kit.clear_store_on(cl, base, True, ad, own, kind='aio-file')
            log('kit_stale_store: the clear: %s', info)
            check(info == {'on': ad, 'block_size': BBS, 'skipped': None, 'found': UC_STORE,
                           'uuid': uuid, 'deleted': True, 'load': None},
                  'the clear of %s: %s; want %s (%s) found through %s and deleted'
                  % (base, info, UC_STORE, uuid, ad))
            check(cl.bdev_lvol_get_lvstores() == [], 'a store is left after the delete: %s'
                  % cl.bdev_lvol_get_lvstores())
            left = set(lvols) & bdev_names(cl)
            check(not left, 'lvols left after the store\'s delete: %s' % sorted(left))
            check(bdev_info(cl, ad) is not None and not claimed(cl, ad) and claimed(cl, base),
                  'after the clear: the adapter %s is %s, the disk %s is %s; want the adapter '
                  'there and unclaimed over the claimed disk'
                  % (ad, bdev_info(cl, ad), base, bdev_info(cl, base)))
            check(adapter_st(cl, ad)['base'] == base, 'the adapter is over %s'
                  % adapter_st(cl, ad)['base'])
        finally:
            cl.close()
        rec = w.proc(n).grep_log(inspect.RECOVERY_TEXT)
        check(rec, '%s: no "%s" in the log of its second run: the clear\'s load did not recover '
              'the dirty store' % (n, inspect.RECOVERY_TEXT))
        # the DN agent's first converge pass (its first SyncupDn, as the stacks' pool makes
        # it), then until it settles: it adopts the disk and the adapter the clear left (no
        # bdev_aio_create, no dnv_blk4k_create of its own) and formats its store on the adapter
        # (the clear's load was the test's, not in the agent's log)
        rows = flows.converge_dn(w, n)
        calls = flows.agent_rpcs(w, n, amark)
        made = [(x.get('method'), (x.get('params') or {}).get('name')
                 or (x.get('params') or {}).get('bdev_name')) for x in calls
                if x.get('method') in ('bdev_aio_create', 'dnv_blk4k_create',
                                       'bdev_lvol_create_lvstore') and not x.get('error')]
        log('kit_stale_store: the DN agent\'s first converge: %s', made)
        check(rows.all_ok(), '%s: the DN\'s converge after the clear: %s' % (n, rows.problems()))
        check(made == [('bdev_lvol_create_lvstore', ad)],
              'the DN agent\'s first converge made %s; want only its store on the adapter %s (the '
              'disk and the adapter the clear left found)' % (made, ad))
        rows = goagents.sync_dn(w, n)
        check(rows.all_ok(), '%s: the DN\'s converge, settled: %s' % (n, rows.problems()))
        loads = [x for x in flows.agent_rpcs(w, n, amark)
                 if x.get('method') == 'bdev_lvol_load_lvstore' and not x.get('error')]
        check(not loads, '%s: the agent loaded a store since the restart: %s (want none: the '
              'clear deleted the leftover)' % (n, loads))
        cl = w.client(n)
        try:
            st = cl.get_lvstore(own)
            check(st is not None and st.get('base_bdev') == ad and st.get('block_size') == BS,
                  'the DN\'s store %s is %s, want it on %s with %d-byte blocks' % (own, st, ad, BS))
            again = kit.clear_store_on(cl, base, True, ad, own, kind='aio-file')
            check(again['found'] == own and not again['deleted'] and again['load'] is None,
                  'a second clear: %s; want the DN\'s own store found and left' % again)
            check(cl.get_lvstore(own) is not None, 'the DN\'s store is gone after a second clear')
            # a base of 4096-byte blocks under the option: nothing made, loaded or deleted
            p4k = os.path.join(ctx.tdir, 'stale4k.img')
            with open(p4k, 'wb') as f:
                f.truncate(64 * MiB)
            cl.bdev_aio_create('stale4k', p4k, block_size=BS)
            cl.bdev_lvol_create_lvstore('stale4k', 'lvs4k', cluster_sz=CLUSTER,
                                        clear_method='none')
            m4 = w.mark(n)
            skip = kit.clear_store_on(cl, 'stale4k', True, 'stale4k_da', own, kind='aio-file')
            log('kit_stale_store: a base of 4096-byte blocks: %s', skip)
            check(skip['skipped'] and kit.DISK_ASK_4096 in skip['skipped']
                  and not skip['deleted'] and skip['found'] is None,
                  'the clear over a base of 4096-byte blocks: %s' % skip)
            writes = [r['method'] for r in w.writes_since(n, m4, actor=None)]
            check(writes == [], 'the skipped clear sent %s' % writes)
            check(bdev_info(cl, 'stale4k_da') is None, 'an adapter was made over the 4096 base')
            check(cl.get_lvstore('lvs4k') is not None, 'the store on the 4096 base is gone')
            cl.bdev_lvol_delete_lvstore(lvs_name='lvs4k')
            cl.call('bdev_aio_delete', {'name': 'stale4k'})
        finally:
            cl.close()
    log('kit_stale_store: the kit\'s clear deleted the leftover through the adapter, and the '
        'DN formatted over it')


if __name__ == '__main__':
    sys.exit(S.main())
