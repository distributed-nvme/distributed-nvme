# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Journaled loads, their verifiers, journaled discards and the no-space detector.

Test tools, run only on the lane. The pure parts (dnvtest's block pattern, its checking rules,
the journal replay and the verify over a read function, the pause meter) run anywhere and are
tested in lab/tests/unit/test_loads.py.

Two loads, one journal format: dnvtest's (app/dnv_tgt/dnvtest.h, "Block pattern", "Journal",
"Checking"), so that either load's journal can be checked by dnvtest_verify in a dnv_tgt or by
this module's own verifier, and both find the same things: an acknowledged write lost, a read
that goes back in time (older than a write it was acknowledged after, or than an earlier
read), garbage, a seed never issued to the block.

SpdkLoad (the default oracle). checker.Load (dnvtest_load_start in a dnv_tgt) on the host
process's bdev "h{sp}{ss}n{nsid}" (host.SpdkHost): that process survives a kill of a CN or a DN,
so the load and its journal do (the host process itself is never a fault). A thread samples
dnvtest_load_status every 100 ms; the longest interval without progress is the host's pause.
After: checker.assert_load_clean (no write or read failure: a pause, not an error) and
dnvtest_verify of the journal on the same bdev (checker.verify_journal with record, so a later
verify catches a read that went back in time, e.g. after a resync). In-target loads are never
run on a gate: the target's claim of a namespace refuses another writer.

KernelLoad. Python threads with O_DIRECT on the kernel host's namespace head device (the
lane's kernel NVMe/TCP initiator with native multipath, host.KernelHost), each on its own
stripe of the range (so no block ever has two IOs in flight), writing dnvtest's block pattern
(stamped with the namespace LBA, the same LBA the host process's bdev and the CN's gate use)
and appending dnvtest's journal lines, one write(2) per event on an O_APPEND descriptor: "I"
before a write-class IO, "W" / "Z" / "U" after it succeeded, "F" after it failed, "R" for every
block a read returned. Each read is checked live by dnvtest's rules (violations counted as
dnvtest's load counts them); Write Zeroes and Unmaps go out as the BLKZEROOUT and BLKDISCARD
ioctls (wz_pct, unmap_pct). Afterwards verify() replays the journal and reads the range back
through the head (verify_device), or verify_spdk() hands the journal to dnvtest_verify on the
host process's bdev of the same namespace. The gate's lane cases have such a load
(gate/test/lane/hostload.py, gate/design/DESIGN.md section 13); this is the lab's own, after
that description.

journaled_write / journaled_discard: one write of the pattern, or a blkdiscard (-z), through
the kernel head with its "I" line before and its "W"/"Z"/"U"/"F" line after, so a later verify
knows what the range must hold (the Write Zeroes checks).

NoSpaceDetector: probe writes through either host into a new cluster; a full pool is
ENOSPC at the kernel host (NVMe Capacity Exceeded -> BLK_STS_NOSPC) and nvme_sct 0 / nvme_sc
0x81 at the host process (dnvtest_io); the kernel log since a mark must show no path error.

Seeds come from checker.SEEDS (one allocator per process: a later load's seeds are always
larger, so "older" is "smaller" across loads). A load's journal starts empty unless append.
"""

import base64
import collections
import errno as _errno
import os
import random
import re
import struct
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import host as lhost
from . import names
from . import rpc as lrpc
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
import dnv_rpc  # noqa: E402  (python/)
from common import TestFail, check, log  # noqa: E402

BLOCK = 4096
MiB = 1024 * 1024
MAGIC = b'DNVTSTBK'
SEED_MAX = (1 << 63) - 1            # INT64_MAX
UINT64_MAX = (1 << 64) - 1
ZERO_BLOCK = bytes(BLOCK)
MAX_SAMPLES = 100                   # DNVTEST_MAX_SAMPLES
LOG_VIOLATIONS = 10                 # DNVTEST_LOG_VIOLATIONS
VERIFY_CHUNK = 256                  # blocks per verify read (1 MiB), as dnvtest_verify
TORN_MARK = '!'                     # ends a cut journal line a recording verify closed

KERNEL_LOAD_MIB = 64                # a kernel load's range when none is given
SPDK_VERIFY_TIMEOUT = 700.0         # dnvtest_verify gives up after 600 s
STATUS_INTERVAL = 0.1               # SpdkLoad's dnvtest_load_status sampling

# -- the block pattern (dnvtest.h "Block pattern") ---------------------------------------------

_M64 = UINT64_MAX
_GOLDEN = 0x9E3779B97F4A7C15
_LBA_MUL = 0xC2B2AE3D27D4EB4F
_MIX1 = 0xBF58476D1CE4E5B9
_MIX2 = 0x94D049BB133111EB
_HEAD = struct.Struct('<8sQQI')     # magic, LBA, seed, CRC32C: 28 bytes
_BODY = struct.Struct('<508QI')     # 4068 stream bytes: 508 outputs and 4 bytes of the 509th


def _crc_tables():
    t0 = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        t0.append(c)
    tabs = [t0]
    for _ in range(7):
        prev = tabs[-1]
        tabs.append([(prev[i] >> 8) ^ t0[prev[i] & 0xFF] for i in range(256)])
    return tuple(tuple(t) for t in tabs)


_CRC = _crc_tables()
_QWORDS = {}


def crc32c(data, crc=0):
    """CRC32C (Castagnoli; crc32c(b'123456789') == 0xE3069283), slicing by 8. crc continues
    an earlier result."""
    t0, t1, t2, t3, t4, t5, t6, t7 = _CRC
    c = crc ^ 0xFFFFFFFF
    mv = memoryview(data).cast('B')
    q = len(mv) // 8
    if q:
        st = _QWORDS.get(q)
        if st is None:
            st = _QWORDS[q] = struct.Struct('<%dQ' % q)
        for w in st.unpack_from(mv):
            x = w ^ c
            c = (t7[x & 0xFF] ^ t6[(x >> 8) & 0xFF] ^ t5[(x >> 16) & 0xFF]
                 ^ t4[(x >> 24) & 0xFF] ^ t3[(x >> 32) & 0xFF] ^ t2[(x >> 40) & 0xFF]
                 ^ t1[(x >> 48) & 0xFF] ^ t0[x >> 56])
    for b in mv[q * 8:]:
        c = t0[(c ^ b) & 0xFF] ^ (c >> 8)
    return c ^ 0xFFFFFFFF


def _stream(lba, seed):
    """The 509 splitmix64 outputs of a block (the last cut to its 4 low bytes)."""
    s = (seed * _GOLDEN + lba * _LBA_MUL) & _M64
    out = [0] * 509
    for i in range(509):
        s = (s + _GOLDEN) & _M64
        z = ((s ^ (s >> 30)) * _MIX1) & _M64
        z = ((z ^ (z >> 27)) * _MIX2) & _M64
        out[i] = z ^ (z >> 31)
    out[508] &= 0xFFFFFFFF
    return out


def pattern_block(lba, seed):
    """The 4096 bytes dnvtest writes at lba with seed (dnvtest_pattern_fill)."""
    if not 1 <= seed <= SEED_MAX:
        raise ValueError('seed %r out of 1..INT64_MAX' % (seed,))
    lba &= _M64
    body = _BODY.pack(*_stream(lba, seed))
    head = _HEAD.pack(MAGIC, lba, seed, 0)
    crc = crc32c(body, crc32c(head))
    return _HEAD.pack(MAGIC, lba, seed, crc) + body


def pattern_blocks(lba, count, seed):
    """count blocks of seed from lba, as one bytes object."""
    return b''.join(pattern_block(lba + i, seed) for i in range(count))


def pattern_decode(block, lba):
    """dnvtest_pattern_decode: the seed (>= 1) of a block read at lba, 0 for an all-zero block,
    -1 for anything else (garbage)."""
    b = block if isinstance(block, bytes) else bytes(block)
    if len(b) != BLOCK:
        return -1
    if b[:8] != MAGIC:
        return 0 if b == ZERO_BLOCK else -1
    _magic, blba, seed, _crc = _HEAD.unpack_from(b, 0)
    if blba != (lba & _M64) or seed == 0 or seed > SEED_MAX:
        return -1
    return seed if pattern_block(lba, seed) == b else -1


def decode_blocks(data, lba):
    """The decoded value of every block of data, the first read at lba."""
    return [pattern_decode(data[i * BLOCK:(i + 1) * BLOCK], lba + i)
            for i in range(len(data) // BLOCK)]


def pattern_selfcheck(client, bdev, lba, journal=None, seed=None):
    """On the lane: dnvtest writes one block at lba of bdev (a dnv_tgt's, e.g. the host
    process's namespace bdev) and reads it back raw; it must equal pattern_block(lba, seed)
    byte for byte, so the kernel load's blocks and dnvtest's are the same. The write is
    journaled into journal (a path) if given; otherwise lba must lie outside every load's
    range (an unjournaled seed reads as "unexpected"). The seed."""
    seed = seed or checker.SEEDS.one()
    j = Journal(journal, append=True) if journal else None
    try:
        if j is not None:
            j.write(io_line('I', lba, 1, seed))
        res = checker.io(client, bdev, 'write', lba, 1, seed)
        if j is not None:
            j.write(io_line('W' if checker.status_ok(res) else 'F', lba, 1, seed))
    finally:
        if j is not None:
            j.close()
    check(checker.status_ok(res), 'selfcheck write at %d of %s failed: %s'
          % (lba, bdev, checker.describe_io(res)))
    raw = client.call('dnvtest_read_raw', {'bdev': bdev, 'offset_blocks': int(lba),
                                           'num_blocks': 1})
    check(raw.get('status') == 'success', 'dnvtest_read_raw at %d of %s: %r' % (lba, bdev, raw))
    data = base64.b64decode(raw['data'])
    want = pattern_block(lba, seed)
    if data != want:
        first = next(i for i in range(min(len(data), BLOCK)) if data[i] != want[i])
        raise TestFail('the Python block pattern differs from dnvtest\'s at byte %d of lba %d '
                       'seed %d (dnvtest %r, Python %r)' % (first, lba, seed,
                                                            data[first:first + 8],
                                                            want[first:first + 8]))
    check(pattern_decode(data, lba) == seed, 'pattern_decode of dnvtest\'s block failed')
    log('block pattern: Python equals dnvtest (lba %d of %s, seed %d)', lba, bdev, seed)
    return seed


# -- checking (dnvtest.h "Checking"; dnvtest_classify) -----------------------------------------

OK, GARBAGE, BACK_IN_TIME, LOST, UNEXPECTED = range(5)
KIND_NAMES = ('ok', 'garbage', 'back_in_time', 'lost', 'unexpected')

WK_WRITE, WK_ZERO, WK_UNMAP = range(3)
_WK_OF_TAG = {'W': WK_WRITE, 'Z': WK_ZERO, 'U': WK_UNMAP}
_ACK_TAG = {WK_WRITE: 'W', WK_ZERO: 'Z', WK_UNMAP: 'U'}

F_INFLIGHT = 0x1
F_KNOWN = 0x2
F_ACKED_ZERO = 0x4
F_ACKED_UNMAP = 0x8


class Blk:
    """What a load (live) or a replay knows of one block (struct dnvtest_blk). Versions are
    seeds; 0 is the content from before any journaled IO."""

    __slots__ = ('acked', 'issued_max', 'zero_max', 'unmap_max', 'floor', 'last_read', 'flags')

    def __init__(self):
        self.acked = 0
        self.issued_max = 0
        self.zero_max = 0
        self.unmap_max = 0
        self.floor = 0
        self.last_read = 0
        self.flags = 0

    def issue(self, seed, wk=WK_WRITE):
        """A write-class IO with seed was issued to the block."""
        self.issued_max = max(self.issued_max, seed)
        if wk == WK_ZERO:
            self.zero_max = max(self.zero_max, seed)
        elif wk == WK_UNMAP:
            self.unmap_max = max(self.unmap_max, seed)

    def ack(self, seed, wk=WK_WRITE):
        """A write-class IO with seed was acknowledged on the block."""
        self.issue(seed, wk)
        self.acked = seed
        self.flags &= ~(F_ACKED_ZERO | F_ACKED_UNMAP)
        self.flags |= F_KNOWN
        if wk == WK_ZERO:
            self.flags |= F_ACKED_ZERO
        elif wk == WK_UNMAP:
            self.flags |= F_ACKED_UNMAP

    def assume_zero(self):
        """Zeroed outside the journal ("A"): zeros, version 0; nothing journaled before counts."""
        inflight = self.flags & F_INFLIGHT
        self.__init__()
        self.flags = inflight | F_KNOWN | F_ACKED_ZERO

    def note_read(self, s, floor):
        self.last_read = s
        self.floor = floor

    def __repr__(self):
        return ('Blk(acked=%d issued_max=%d zero_max=%d unmap_max=%d floor=%d last_read=%d '
                'flags=%#x)' % (self.acked, self.issued_max, self.zero_max, self.unmap_max,
                                self.floor, self.last_read, self.flags))


Rules = collections.namedtuple('Rules', 'min_seed init_max failed all_fixed')
Rules.__doc__ = """How reads are judged (struct dnvtest_rules): writer seeds are > min_seed; a seed
<= init_max may be content from before the journal; failed: the set of failed seeds (None: every
seed issued after the ack failed, the live load's case); all_fixed: every read is a floor."""


def live_rules(seed_base):
    """A live load's rules: its seeds are > seed_base, older content has smaller seeds, and it
    never reads a block with IO in flight."""
    return Rules(seed_base, seed_base, None, False)


def _seed_fixed(r, seed):
    return r.all_fixed or (r.failed is not None and seed not in r.failed)


def classify(s, blk, r):
    """dnvtest_classify: the kind (OK...) of read value s (a seed, 0 zeros, -1 garbage) of blk
    under rules r, and the block's floor after the read (unchanged unless OK)."""
    floor = blk.floor
    guarantee = None
    any_ = False
    admissible = False
    u = s if s > 0 else 0
    expl = []
    if blk.flags & F_KNOWN:
        if blk.flags & F_ACKED_UNMAP:
            if s <= 0 or u < blk.acked:
                expl.append((blk.acked, False))
        elif blk.flags & F_ACKED_ZERO:
            if s == 0:
                expl.append((blk.acked, True))
        elif s > 0 and u == blk.acked:
            expl.append((blk.acked, True))
    elif s == 0:
        expl.append((0, True))
    elif s > 0 and u <= r.init_max:
        expl.append((u, True))
    if s > 0 and blk.acked < u <= blk.issued_max and u > r.min_seed:
        expl.append((u, _seed_fixed(r, u)))
    if s == 0 and blk.zero_max > blk.acked:
        expl.append((blk.zero_max, _seed_fixed(r, blk.zero_max)))
    if blk.unmap_max > blk.acked and (s <= 0 or u < blk.unmap_max):
        expl.append((blk.unmap_max, False))
    for version, fixed in expl:
        any_ = True
        if version < floor:
            continue
        admissible = True
        g = version if fixed else floor
        guarantee = g if guarantee is None else min(guarantee, g)
    if admissible:
        return OK, max(floor, guarantee)
    if any_:
        return BACK_IN_TIME, floor
    if s < 0:
        return GARBAGE, floor
    if u < floor:
        return BACK_IN_TIME, floor
    if (blk.flags & F_KNOWN) and u < blk.acked:
        return LOST, floor
    return UNEXPECTED, floor


def sample(lba, kind, s, blk, line=0):
    """A violation sample as dnvtest reports one."""
    d = {'lba': lba, 'kind': KIND_NAMES[kind], 'seed': s, 'acked': blk.acked,
         'last_read': blk.last_read, 'floor': blk.floor}
    if line:
        d['line'] = line
    return d


# -- the journal (dnvtest.h "Journal") ---------------------------------------------------------

def io_line(tag, lba, count, seed, wk=WK_WRITE):
    """An "I", "W", "Z", "U" or "F" line; an "I" line of a Write Zeroes or Unmap carries " z" or
    " u"."""
    suffix = ''
    if tag == 'I' and wk == WK_ZERO:
        suffix = ' z'
    elif tag == 'I' and wk == WK_UNMAP:
        suffix = ' u'
    return '%s %d %d %d%s\n' % (tag, lba, count, seed, suffix)


def read_lines(tag, lba, values):
    """"R" (a load's read) or "V" (a recording verify's) lines, one per block."""
    return ''.join('%s %d %d\n' % (tag, lba + i, v) for i, v in enumerate(values))


class Journal:
    """An append-only journal file: one write(2) per event on an O_APPEND descriptor, so a kill
    can cut only the last line short. errors counts the writes that failed."""

    def __init__(self, path, append=False, create=True):
        flags = os.O_WRONLY | os.O_APPEND | getattr(os, 'O_CLOEXEC', 0)
        if create:
            flags |= os.O_CREAT
        if not append:
            flags |= os.O_TRUNC
        self.path = path
        self.fd = os.open(path, flags, 0o644)
        self.errors = 0
        self.writes = 0

    def write(self, text):
        """Append text in one write(2); False (and errors + 1) if it did not all go."""
        data = text.encode('ascii')
        try:
            ok = os.write(self.fd, data) == len(data)
        except OSError:
            ok = False
        if ok:
            self.writes += 1
        else:
            self.errors += 1
        return ok

    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None


_DIGITS = re.compile(r'^[0-9]+$')
_SDIGITS = re.compile(r'^-?[0-9]+$')


def _u64(tok):
    if not _DIGITS.match(tok):
        raise ValueError(tok)
    v = int(tok)
    if v > UINT64_MAX:
        raise ValueError(tok)
    return v


def _i64(tok):
    if not _SDIGITS.match(tok):
        raise ValueError(tok)
    v = int(tok)
    if not -(1 << 63) <= v <= SEED_MAX:
        raise ValueError(tok)
    return v


class Replay:
    """dnvtest_verify's replay of a journal over blocks [offset, offset + num): the state of
    every block the journal touched, the failed seeds, the smallest seed, and the "R" lines
    that were violations where they stand (a violation the load's live checker saw is found
    even if the load's process died)."""

    def __init__(self, offset, num):
        self.offset = int(offset)
        self.num = int(num)
        self.blks = {}
        self.failed = set()
        self.seed_min = 0
        self.lines = 0
        self.bad_lines = 0
        self.torn_lines = 0
        self.partial_tail = False
        self.violations = 0
        self.violation_samples = []

    def in_range(self, lba):
        return self.offset <= lba < self.offset + self.num

    def blk(self, lba):
        """The block's state (created if new)."""
        b = self.blks.get(lba)
        if b is None:
            b = self.blks[lba] = Blk()
        return b

    def rules(self, all_fixed):
        """A verify's rules: content from before the journal has seeds below the journal's;
        all_fixed for its own reads and "V" lines, not for "R" lines."""
        init_max = self.seed_min - 1 if self.seed_min else UINT64_MAX
        return Rules(0, init_max, self.failed, all_fixed)

    def feed(self, data):
        """Replay a journal's bytes (the whole file): complete lines only; a line cut short at the
        end is ignored (partial_tail), a line closed with "!" is skipped (torn_lines)."""
        if isinstance(data, str):
            data = data.encode('ascii', 'replace')
        parts = data.split(b'\n')
        tail = parts.pop()
        for raw in parts:
            if raw.endswith(TORN_MARK.encode()):
                self.torn_lines += 1
                continue
            self.line(raw.decode('ascii', 'replace'))
        if tail:
            self.partial_tail = True
        return self

    def line(self, text):
        """One complete line (without its newline); False if it is bad (ignored)."""
        self.lines += 1
        try:
            self._line(text.rstrip('\r'))
            return True
        except (ValueError, KeyError):
            self.bad_lines += 1
            return False

    def _clip(self, lba, count):
        return max(lba, self.offset), min(lba + count, self.offset + self.num)

    def _line(self, text):
        if not text:
            raise ValueError('empty line')
        tag, toks = text[0], text[1:].split()
        if tag in ('I', 'W', 'Z', 'U', 'F'):
            wk = WK_WRITE
            if tag == 'I' and len(toks) == 4:
                wk = {'z': WK_ZERO, 'u': WK_UNMAP}[toks[3]]
            elif len(toks) != 3:
                raise ValueError(text)
            lba, count, seed = _u64(toks[0]), _u64(toks[1]), _u64(toks[2])
            if count == 0 or count > UINT64_MAX - lba or seed == 0 or seed > SEED_MAX:
                raise ValueError(text)
            if not self.seed_min or seed < self.seed_min:
                self.seed_min = seed
            if tag == 'F':
                self.failed.add(seed)   # the blocks keep what "I" recorded: indeterminate
                return
            lo, hi = self._clip(lba, count)
            for b in range(lo, hi):
                if tag == 'I':
                    self.blk(b).issue(seed, wk)
                else:
                    self.blk(b).ack(seed, _WK_OF_TAG[tag])
        elif tag == 'A':
            if len(toks) != 2:
                raise ValueError(text)
            lba, count = _u64(toks[0]), _u64(toks[1])
            if count == 0 or count > UINT64_MAX - lba:
                raise ValueError(text)
            lo, hi = self._clip(lba, count)
            for b in range(lo, hi):
                self.blk(b).assume_zero()
        elif tag in ('R', 'V'):
            if len(toks) != 2:
                raise ValueError(text)
            lba, s = _u64(toks[0]), _i64(toks[1])
            if s < -1:
                raise ValueError(text)
            self._read(tag, lba, s)
        else:
            raise ValueError(text)

    def _read(self, tag, lba, s):
        if not self.in_range(lba):
            return
        blk = self.blk(lba)
        kind, floor = classify(s, blk, self.rules(tag == 'V'))
        if kind != OK and tag == 'R':
            self.violations += 1
            if self.violations <= LOG_VIOLATIONS:
                log('journal line %d: %s at lba %d: read %d, acked %d, last read %d, floor %d',
                    self.lines, KIND_NAMES[kind], lba, s, blk.acked, blk.last_read, blk.floor)
            if len(self.violation_samples) < MAX_SAMPLES:
                self.violation_samples.append(sample(lba, kind, s, blk, self.lines))
        blk.note_read(s, floor)


def replay_file(path, offset, num):
    """The Replay of the journal at path over [offset, offset + num)."""
    with open(path, 'rb') as f:
        return Replay(offset, num).feed(f.read())


_UNKNOWN = Blk()        # a block the journal never touched (classify does not change it)


def verify_reads(rp, read_fn, record=None, chunk=VERIFY_CHUNK):
    """dnvtest_verify's read phase: read every block of rp's range once with read_fn(lba, n)
    (bytes; OSError on a failure: the chunk is unreadable, the verify goes on) and check it
    against the replayed journal (every read is a floor). record: a Journal to append one "V"
    line per block read to (one write per chunk). The result has dnvtest_verify's keys, so
    checker.assert_verify_clean() takes it."""
    rules = rp.rules(True)
    kinds = [0] * len(KIND_NAMES)
    checked = read_failures = unreadable = recorded = journal_errors = 0
    samples = []
    pos = 0
    while pos < rp.num:
        n = min(chunk, rp.num - pos)
        lba0 = rp.offset + pos
        try:
            data = read_fn(lba0, n)
            if len(data) != n * BLOCK:
                raise OSError(_errno.EIO, 'short read: %d of %d bytes' % (len(data), n * BLOCK))
        except OSError as e:
            read_failures += 1
            unreadable += n
            if read_failures <= LOG_VIOLATIONS:
                log('verify: read of %d blocks at %d failed: %s', n, lba0, e)
            pos += n
            continue
        vals = []
        for i in range(n):
            lba = lba0 + i
            s = pattern_decode(data[i * BLOCK:(i + 1) * BLOCK], lba)
            blk = rp.blks.get(lba, _UNKNOWN)
            kind, floor = classify(s, blk, rules)
            kinds[kind] += 1
            checked += 1
            if kind != OK and len(samples) < MAX_SAMPLES:
                samples.append(sample(lba, kind, s, blk))
            if blk is not _UNKNOWN:
                blk.note_read(s, floor)
            vals.append(s)
        if record is not None:
            if record.write(read_lines('V', lba0, vals)):
                recorded += n
            else:
                journal_errors += n
        pos += n
    return {'status': 'success', 'checked': checked, 'ok': kinds[OK], 'lost': kinds[LOST],
            'back_in_time': kinds[BACK_IN_TIME], 'garbage': kinds[GARBAGE],
            'unexpected': kinds[UNEXPECTED], 'read_failures': read_failures,
            'unreadable': unreadable, 'journal_lines': rp.lines,
            'journal_bad_lines': rp.bad_lines, 'journal_partial_tail': rp.partial_tail,
            'journal_torn_lines': rp.torn_lines, 'failed_seeds': len(rp.failed),
            'journal_violations': rp.violations,
            'journal_violation_samples': list(rp.violation_samples), 'recorded': recorded,
            'journal_errors': journal_errors, 'samples': samples, 'verifier': 'python'}


def verify_journal_file(path, offset, num, read_fn, record=False, chunk=VERIFY_CHUNK):
    """Replay the journal at path, then verify_reads(); record: append "V" lines to the journal
    (closing a cut last line with "!" first, as dnvtest_verify does)."""
    rp = replay_file(path, offset, num)
    j = None
    torn_errors = 0
    if record:
        j = Journal(path, append=True, create=False)
        if rp.partial_tail and not j.write(TORN_MARK + '\n'):
            torn_errors = 1
    try:
        res = verify_reads(rp, read_fn, j, chunk)
    finally:
        if j is not None:
            j.close()
    res['journal_errors'] += torn_errors
    return res


def log_verify(res, what, t0=None):
    log('verify (%s) %s: checked %s ok %s lost %s back_in_time %s garbage %s unexpected %s '
        'read_failures %s journal_violations %s%s%s', res.get('verifier', 'dnvtest'), what,
        res.get('checked'), res.get('ok'), res.get('lost'), res.get('back_in_time'),
        res.get('garbage'), res.get('unexpected'), res.get('read_failures'),
        res.get('journal_violations'),
        (' recorded %s' % res.get('recorded')) if res.get('recorded') else '',
        (' in %.1f s' % (time.monotonic() - t0)) if t0 is not None else '')


def verify_device(dev, offset, num, journal, record=False, direct=True, chunk=VERIFY_CHUNK):
    """Verify a journal against a block device (the kernel head) read with O_DIRECT."""
    t0 = time.monotonic()
    fd = lhost.open_dev(dev, write=False, direct=direct)
    buf = lhost.AlignedBuffer(chunk * BLOCK)
    try:
        res = verify_journal_file(journal, offset, num,
                                  lambda lba, n: lhost.pread_exact(fd, buf, lba * BLOCK, n * BLOCK),
                                  record, chunk)
    finally:
        os.close(fd)
        buf.close()
    log_verify(res, '%s of %s [%d, %d)' % (journal, dev, offset, offset + num), t0)
    return res


def verify_spdk(client, bdev, offset, num, journal, record=False):
    """dnvtest_verify of a journal on a bdev of a dnv_tgt (the host process's namespace bdev,
    or the primary's gate). client: one with a long timeout (SPDK_VERIFY_TIMEOUT)."""
    return checker.verify_journal(client, bdev, offset, num, journal, record)


def assert_verify_clean(res, allow_garbage=False):
    checker.assert_verify_clean(res, allow_garbage)


# -- the host's pause --------------------------------------------------------------------------

class PauseMeter:
    """The longest time a load made no progress, from (time, IO count) observations (a sampled
    count, or every completion). The gap that is still open counts at the end."""

    def __init__(self, t0, count=0):
        self.t0 = t0
        self.count = count
        self.since = t0             # time of the last progress (or the start)
        self.last = t0
        self.longest = 0.0
        self.longest_from = t0
        self.samples = 0
        self.failures = 0           # failed IOs seen so far (feed_failures)
        self.first_failure = None   # the time of the first sample that showed a failure
        self.last_failure = None    # the time of the last sample whose failure count rose

    def feed_failures(self, t, failures):
        """A sampled count of failed IOs: when they first showed and when they last rose."""
        if failures > self.failures:
            if self.first_failure is None:
                self.first_failure = t
            self.last_failure = t
            self.failures = failures

    def feed(self, t, count):
        self.samples += 1
        self.last = max(self.last, t)
        if count != self.count:
            gap = t - self.since
            if gap > self.longest:
                self.longest, self.longest_from = gap, self.since
            self.count = count
            self.since = t

    def result(self, t=None):
        """(longest pause in s, its start time), with the open gap up to t (default: the last
        observation)."""
        t = self.last if t is None else t
        gap = t - self.since
        if gap > self.longest:
            return gap, self.since
        return self.longest, self.longest_from

    def as_dict(self, t=None):
        longest, start = self.result(t)
        return {'max_pause_ms': round(longest * 1000.0, 1),
                'max_pause_from_mono': round(start, 6) if start is not None else None,
                'progress_samples': self.samples, 'sampled_failures': self.failures,
                'first_failure_mono': (round(self.first_failure, 6)
                                       if self.first_failure is not None else None),
                'last_failure_mono': (round(self.last_failure, 6)
                                      if self.last_failure is not None else None)}


def wait_progress(load, ios=1, timeout=30.0):
    """Wait until load (SpdkLoad or KernelLoad) completed ios more IOs; its count then."""
    start = load.ios()
    return common.wait_until(lambda: load.ios() >= start + ios and load.ios(), timeout, 0.1,
                             'load %s to complete %d more IOs' % (load.name, ios))


# -- the load in the host process --------------------------------------------------------------

class SpdkLoad(checker.Load):
    """checker.Load (dnvtest_load_start) on a bdev of the host process, with a thread that
    samples dnvtest_load_status every interval for the host's pause: max_pause_ms, the longest
    time without a completion (dnvtest's ios counts failed IOs too), and max_ok_pause_ms, the
    longest without a successful one (ios less write_failures and read_failures: a host that
    fails IO, as at its ANA transition timeout, is not making progress).

    ld = SpdkLoad.for_world(w, sp, ss, nsid, assume_zero=True)   (a fresh volume reads zeros)
    ld.start(); <fault and recovery>; ld.stop(); ld.assert_clean(); ld.verify()
    """

    def __init__(self, client, name, bdev, offset, num, journal, status_client=None,
                 verify_client=None, interval=STATUS_INTERVAL, qd=16, write_pct=70, io_blocks=8,
                 **kw):
        checker.Load.__init__(self, client, name, bdev, offset, num, journal, qd=qd,
                              write_pct=write_pct, io_blocks=io_blocks, **kw)
        self.status_client = status_client
        self.verify_client = verify_client
        self.interval = interval
        self.meter = None
        self.ok_meter = None
        self.status_errors = 0
        self.last_status = None
        self._ios = 0
        self._stop_sampling = threading.Event()
        self._thread = None

    @classmethod
    def for_world(cls, w, sp, ss, nsid, name='load', offset=0, num=None, journal=None,
                  register=True, **kw):
        """A load on the host process's bdev h{sp}{ss}n{nsid} of pool sp (host.SpdkHost
        attached it), journal <case>/<name>.journal; num: the bdev's blocks from offset by
        default. register: stop it at w.close()."""
        bdev = names.spdk_host_bdev(sp, ss, nsid)
        c = w.client(lhost.HOST_PROCESS, actor=lrpc.TEST)
        if num is None:
            b = c.get_bdev(bdev)
            check(b is not None, 'no bdev %s on the host process' % bdev)
            num = int(b['num_blocks']) - int(offset)
        ld = cls(c, name, bdev, offset, num, journal or os.path.join(w.dir, '%s.journal' % name),
                 status_client=dnv_rpc.Client(w.sock(lhost.HOST_PROCESS), 10.0),
                 verify_client=w.client(lhost.HOST_PROCESS, actor=lrpc.TEST,
                                        timeout=SPDK_VERIFY_TIMEOUT), **kw)
        if register:
            w.on_close(ld.cleanup, 'load %s: stop' % name)
        return ld

    def start(self):
        checker.Load.start(self)
        self.meter = PauseMeter(time.monotonic())
        self.ok_meter = PauseMeter(self.meter.t0)
        self._ios = 0
        if self.status_client is not None:
            self._stop_sampling.clear()
            self._thread = threading.Thread(target=self._sample, name='status-%s' % self.name,
                                            daemon=True)
            self._thread.start()
        return self

    def _sample(self):
        while not self._stop_sampling.wait(self.interval):
            try:
                st = self.status_client.call('dnvtest_load_status', {'name': self.name})
            except Exception:  # noqa: BLE001 - counted; the host process outlives the faults
                self.status_errors += 1
                continue
            self.last_status = st
            self._ios = int(st.get('ios', 0))
            t = time.monotonic()
            failures = int(st.get('write_failures', 0) or 0) + int(st.get('read_failures', 0) or 0)
            self.meter.feed(t, self._ios)
            self.meter.feed_failures(t, failures)
            self.ok_meter.feed(t, self._ios - failures)

    def _stop_sampler(self):
        self._stop_sampling.set()
        if self._thread is not None:
            self._thread.join(5.0)
            self._thread = None
        if self.status_client is not None:
            try:
                self.status_client.close()      # the next call (a restart) reconnects
            except Exception:  # noqa: BLE001
                pass

    def ios(self):
        """IOs completed (from the sampler; a status call without it)."""
        if self._thread is not None:
            return self._ios
        return checker.Load.ios(self)

    def pause_stats(self):
        now = time.monotonic()
        out = self.meter.as_dict(now) if self.meter else {}
        if self.ok_meter is not None:
            longest, start = self.ok_meter.result(now)
            out['max_ok_pause_ms'] = round(longest * 1000.0, 1)
            out['max_ok_pause_from_mono'] = round(start, 6) if start is not None else None
        out['status_errors'] = self.status_errors
        return out

    def stop(self, timeout_ms=30000):
        if not self.running:
            return self.stats
        self._stop_sampler()
        stats = checker.Load.stop(self, timeout_ms)
        if stats is not None:
            stats.update(self.pause_stats())
            log('load %s: longest pause %.0f ms', self.name, stats.get('max_pause_ms') or 0)
        return stats

    def cleanup(self):
        """Stop the load if it runs (World.close; errors logged, not raised)."""
        try:
            if self.running:
                self.stop(10000)
        except Exception as e:  # noqa: BLE001
            log('load %s: stop at close: %s', self.name, lrpc.err_text(e))
        finally:
            self._stop_sampler()

    def assert_clean(self, allow_write_failures=False, allow_read_failures=False):
        checker.assert_load_clean(self.stats, allow_write_failures, allow_read_failures)

    def verify(self, record=True, client=None, check_clean=True):
        """dnvtest_verify of the journal on the load's bdev (record: "V" lines, so a later verify
        catches a read that goes back in time)."""
        check(not self.running, 'load %s still runs: stop it before the verify' % self.name)
        res = verify_spdk(client or self.verify_client or self.client, self.bdev, self.offset,
                          self.num, self.journal, record)
        if check_clean:
            checker.assert_verify_clean(res)
        return res


# -- the load through the kernel host ----------------------------------------------------------

_REOPEN_ERRNOS = (_errno.ENODEV, _errno.ENXIO, _errno.EBADF)


def _errname(e):
    n = getattr(e, 'errno', None)
    return _errno.errorcode.get(n, str(n)) if n is not None else type(e).__name__


class KernelLoad:
    """A journaled load through a block device (the kernel host's namespace head) with
    O_DIRECT: `threads` workers, each on its own stripe of [offset, offset + num) blocks, one
    IO at a time of io_blocks blocks; write_pct percent write-class (wz_pct Write Zeroes and
    unmap_pct Unmaps out of it, by ioctl), the rest reads checked live. Seeds: seed_base + n
    for the n-th write-class IO (checker.SEEDS by default).

    ld = KernelLoad.for_world(w, kh, nqn, nsid)
    ld.start(); <fault>; ld.stop(); ld.assert_clean(); ld.verify()
    """

    def __init__(self, dev, offset, num, journal, name='kload', threads=4, write_pct=70,
                 io_blocks=8, wz_pct=0, unmap_pct=0, assume_zero=False, append=False,
                 seed_base=None, direct=True, backoff_s=0.01, reopen_s=1.0):
        check(0 <= write_pct <= 100, 'write_pct %r' % write_pct)
        check(wz_pct >= 0 and unmap_pct >= 0 and wz_pct + unmap_pct <= write_pct,
              'wz_pct + unmap_pct must stay within write_pct')
        check(1 <= io_blocks <= 1024, 'io_blocks %r' % io_blocks)
        check(threads >= 1 and num >= threads, 'need at least one block per thread')
        self.dev = dev
        self.offset = int(offset)
        self.num = int(num)
        self.journal = journal
        self.name = name
        self.threads = int(threads)
        self.write_pct = int(write_pct)
        self.io_blocks = int(io_blocks)
        self.wz_pct = int(wz_pct)
        self.unmap_pct = int(unmap_pct)
        self.assume_zero = bool(assume_zero)
        self.append = bool(append)
        self.seed_base = seed_base
        self.direct = bool(direct)
        self.backoff_s = backoff_s
        self.reopen_s = reopen_s
        self.running = False
        self.started = False
        self.stats = None
        self.rules = None
        self.meter = None
        self._j = None
        self._lock = threading.Lock()
        self._stop = threading.Event()
        self._workers = []
        self._c = collections.Counter()
        self._errnos = collections.Counter()
        self._samples = []
        self._max_ms = collections.Counter()
        self._writes_issued = 0
        self._inflight = 0
        self._t0 = None
        self._t1 = None

    @classmethod
    def for_world(cls, w, kh, nqn, nsid, name='kload', offset=0, num=None, register=True, **kw):
        """A load on the kernel host's head of namespace nsid of nqn (host.KernelHost), journal
        <case>/<name>.journal; num: KERNEL_LOAD_MIB from offset by default (at most the
        device). register: stop it at w.close()."""
        h = kh.wait_head(nqn, nsid)
        blocks = h['size_bytes'] // BLOCK
        if num is None:
            num = min(blocks - int(offset), KERNEL_LOAD_MIB * MiB // BLOCK)
        ld = cls(h['dev'], offset, num, os.path.join(w.dir, '%s.journal' % name), name=name, **kw)
        if register:
            w.on_close(ld.cleanup, 'kernel load %s: stop' % name)
        return ld

    def stripes(self):
        """[(first block, blocks)] per worker."""
        per = self.num // self.threads
        out = []
        for k in range(self.threads):
            n = per + (self.num - per * self.threads if k == self.threads - 1 else 0)
            out.append((self.offset + k * per, n))
        return out

    def _check_device(self):
        fd = lhost.open_dev(self.dev, write=False, direct=self.direct)
        try:
            bs = lhost.dev_block_size(fd)
            size = lhost.dev_size(fd)
        finally:
            os.close(fd)
        check(bs == BLOCK, '%s has %d-byte logical blocks; the load needs %d'
              % (self.dev, bs, BLOCK))
        check((self.offset + self.num) * BLOCK <= size,
              '%s holds %d blocks; the load needs [%d, %d)' % (self.dev, size // BLOCK, self.offset,
                                                              self.offset + self.num))

    def start(self):
        check(not self.started, 'kernel load %s was started already (make a new one, with '
              'append, to go on)' % self.name)
        self._check_device()
        if self.seed_base is None:
            self.seed_base = checker.SEEDS.load_base()
        self.rules = live_rules(self.seed_base)
        if not self.append:
            try:
                os.remove(self.journal)
            except FileNotFoundError:
                pass
        self._j = Journal(self.journal, append=self.append)
        if self.assume_zero:
            self._j.write('A %d %d\n' % (self.offset, self.num))
        self._t0 = time.monotonic()
        self.meter = PauseMeter(self._t0)
        self._stop.clear()
        self.started = self.running = True
        for k, (lo, n) in enumerate(self.stripes()):
            blks = [Blk() for _ in range(n)]
            if self.assume_zero:
                for b in blks:
                    b.assume_zero()
            t = threading.Thread(target=self._worker, args=(k, lo, n, blks),
                                 name='%s-%d' % (self.name, k), daemon=True)
            self._workers.append(t)
        for t in self._workers:
            t.start()
        log('kernel load %s: start on %s blocks [%d, %d), %d threads, write %d%% wz %d%% '
            'unmap %d%%, io %d blocks, seeds from %d%s, journal %s', self.name, self.dev,
            self.offset, self.offset + self.num, self.threads, self.write_pct, self.wz_pct,
            self.unmap_pct, self.io_blocks, self.seed_base + 1,
            ', range assumed zero' if self.assume_zero else '', self.journal)
        return self

    # -- the workers --------------------------------------------------------------------------

    def _next_seed(self):
        with self._lock:
            self._writes_issued += 1
            return self.seed_base + self._writes_issued

    def _pick(self, rng):
        if self.write_pct == 0:
            return 'read'
        p = rng.randrange(100)
        if p < self.wz_pct:
            return 'zero'
        if p < self.wz_pct + self.unmap_pct:
            return 'unmap'
        if p < self.write_pct:
            return 'write'
        return 'read'

    def _worker(self, k, lo, length, blks):
        rng = random.Random((self.seed_base * 0x9E3779B97F4A7C15 + k + 1) & _M64)
        n = min(self.io_blocks, length)
        buf = lhost.AlignedBuffer(n * BLOCK)
        fd = None
        try:
            while not self._stop.is_set():
                if fd is None:
                    try:
                        fd = lhost.open_dev(self.dev, write=self.write_pct > 0, direct=self.direct)
                    except OSError as e:
                        self._failed_open(e)
                        self._stop.wait(self.reopen_s)
                        continue
                op = self._pick(rng)
                start = rng.randrange(length - n + 1)
                if op == 'read':
                    err = self._read(fd, buf, blks, start, lo + start, n)
                else:
                    err = self._write(fd, buf, blks, start, lo + start, n, op)
                if err is not None:
                    if getattr(err, 'errno', None) in _REOPEN_ERRNOS:
                        os.close(fd)            # the device went: open it again
                        fd = None
                    self._stop.wait(self.backoff_s)
        except Exception as e:  # noqa: BLE001 - a bug in the load must not pass for a pause
            with self._lock:
                self._c['worker_errors'] += 1
            log('kernel load %s: worker %d died: %s: %s', self.name, k, type(e).__name__, e)
        finally:
            if fd is not None:
                os.close(fd)
            buf.close()

    def _failed_open(self, e):
        with self._lock:
            self._c['submit_failures'] += 1
            self._errnos[_errname(e)] += 1
            first = self._c['submit_failures'] == 1
        if first:
            log('kernel load %s: cannot open %s: %s; trying again every %.1f s', self.name,
                self.dev, e, self.reopen_s)

    def _begin(self):
        with self._lock:
            self._inflight += 1

    def _done(self, op, ok, t0, t1, err=None):
        with self._lock:
            self._inflight -= 1
            if op == 'read':
                self._c['reads'] += 1
                if not ok:
                    self._c['read_failures'] += 1
            else:
                self._c['writes'] += 1
                if op == 'zero':
                    self._c['write_zeroes'] += 1
                elif op == 'unmap':
                    self._c['unmaps'] += 1
                if not ok:
                    self._c['write_failures'] += 1
            if not ok:
                self._errnos[_errname(err) if err is not None else 'short'] += 1
                if getattr(err, 'errno', None) == _errno.ENOSPC:
                    self._c['nospc_failures'] += 1
            ms = (t1 - t0) * 1000.0
            if ms > self._max_ms[op]:
                self._max_ms[op] = ms
            self.meter.feed(t1, self._c['reads'] + self._c['writes'])

    def _write(self, fd, buf, blks, start, lba, n, op):
        wk = {'write': WK_WRITE, 'zero': WK_ZERO, 'unmap': WK_UNMAP}[op]
        seed = self._next_seed()
        for i in range(n):
            blks[start + i].issue(seed, wk)
        if op == 'write':
            for i in range(n):
                buf.put(i * BLOCK, pattern_block(lba + i, seed))
        self._j.write(io_line('I', lba, n, seed, wk))          # before the IO can reach the device
        err = None
        self._begin()
        t0 = time.monotonic()
        try:
            if op == 'write':
                done = buf.pwrite(fd, n * BLOCK, lba * BLOCK)
                ok = done == n * BLOCK
            else:
                lhost.ioctl_range(fd, lhost.BLKZEROOUT if op == 'zero' else lhost.BLKDISCARD,
                                  lba * BLOCK, n * BLOCK)
                ok = True
        except OSError as e:
            ok, err = False, e
        t1 = time.monotonic()
        if ok:
            for i in range(n):
                blks[start + i].ack(seed, wk)
            self._j.write(io_line(_ACK_TAG[wk], lba, n, seed))
        else:
            # indeterminate until the next ack (DESIGN_ISSUES 8): issued_max keeps it allowed
            self._j.write(io_line('F', lba, n, seed))
        self._done(op, ok, t0, t1, err)
        return None if ok else (err or OSError(_errno.EIO, 'short write'))

    def _read(self, fd, buf, blks, start, lba, n):
        err = None
        self._begin()
        t0 = time.monotonic()
        try:
            ok = buf.pread(fd, n * BLOCK, lba * BLOCK) == n * BLOCK
        except OSError as e:
            ok, err = False, e
        t1 = time.monotonic()
        if ok:
            data = buf.get(n * BLOCK)
            vals = []
            for i in range(n):
                blk = blks[start + i]
                s = pattern_decode(data[i * BLOCK:(i + 1) * BLOCK], lba + i)
                kind, floor = classify(s, blk, self.rules)
                if kind != OK:
                    self._violation(lba + i, kind, s, blk)
                blk.note_read(s, floor)
                vals.append(s)
            self._j.write(read_lines('R', lba, vals))
        self._done('read', ok, t0, t1, err)
        return None if ok else (err or OSError(_errno.EIO, 'short read'))

    def _violation(self, lba, kind, s, blk):
        with self._lock:
            self._c['violations'] += 1
            nv = self._c['violations']
            if len(self._samples) < MAX_SAMPLES:
                self._samples.append(sample(lba, kind, s, blk))
        if nv <= LOG_VIOLATIONS:
            log('kernel load %s: %s at lba %d: read %d, acked %d, last read %d, floor %d',
                self.name, KIND_NAMES[kind], lba, s, blk.acked, blk.last_read, blk.floor)

    # -- control ------------------------------------------------------------------------------

    def status(self):
        """dnvtest_load_status's counters, and the kernel load's own (nospc_failures, errnos,
        longest IO per kind, the longest time without a completion)."""
        now = time.monotonic()
        with self._lock:
            c = self._c
            st = {'name': self.name, 'dev': self.dev, 'journal': self.journal,
                  'state': 'running' if self.running else 'stopped',
                  'ios': c['reads'] + c['writes'], 'writes': c['writes'],
                  'write_zeroes': c['write_zeroes'], 'unmaps': c['unmaps'], 'reads': c['reads'],
                  'write_failures': c['write_failures'], 'read_failures': c['read_failures'],
                  'submit_failures': c['submit_failures'], 'nospc_failures': c['nospc_failures'],
                  'worker_errors': c['worker_errors'], 'errnos': dict(self._errnos),
                  'inflight': self._inflight,
                  'last_seed': (self.seed_base or 0) + self._writes_issued,
                  'violations': c['violations'], 'violation_samples': list(self._samples),
                  'journal_errors': self._j.errors if self._j else 0,
                  'max_write_ms': round(self._max_ms['write'], 1),
                  'max_read_ms': round(self._max_ms['read'], 1),
                  'max_zero_ms': round(self._max_ms['zero'], 1),
                  'max_unmap_ms': round(self._max_ms['unmap'], 1),
                  'threads': self.threads, 'offset': self.offset, 'num': self.num,
                  'seed_base': self.seed_base}
            if self.meter is not None:
                st.update(self.meter.as_dict(self._t1 if self._t1 is not None else now))
            if self._t0 is not None:
                st['seconds'] = round((self._t1 if self._t1 is not None else now) - self._t0, 3)
        return st

    def ios(self):
        with self._lock:
            return self._c['reads'] + self._c['writes']

    def stop(self, timeout=30.0):
        """Stop the workers (each ends its IO); the counters, with "stuck" if an IO did not end
        within timeout (its thread lives on; the journal stays open for its last line)."""
        if not self.running:
            return self.stats
        self._stop.set()
        deadline = time.monotonic() + timeout
        for t in self._workers:
            t.join(max(0.0, deadline - time.monotonic()))
        stuck = [t.name for t in self._workers if t.is_alive()]
        self.running = False
        self._t1 = time.monotonic()
        st = self.status()
        st['stuck'] = bool(stuck)
        if stuck:
            st['state'] = 'stopping'
            st['stuck_threads'] = stuck
        else:
            self._j.close()
        self.stats = st
        log('kernel load %s stopped: ios %d writes %d reads %d write_failures %d read_failures %d '
            'violations %d errnos %s longest pause %.0f ms%s', self.name, st['ios'], st['writes'],
            st['reads'], st['write_failures'], st['read_failures'], st['violations'], st['errnos'],
            st.get('max_pause_ms') or 0, '; STUCK: %s' % stuck if stuck else '')
        return st

    def cleanup(self):
        """Stop the load if it runs (World.close; errors logged, not raised)."""
        try:
            if self.running:
                self.stop(10.0)
        except Exception as e:  # noqa: BLE001
            log('kernel load %s: stop at close: %s', self.name, e)

    def assert_clean(self, allow_write_failures=False, allow_read_failures=False):
        st = self.stats if self.stats is not None else self.status()
        checker.assert_load_clean(st, allow_write_failures, allow_read_failures)
        check(not st.get('worker_errors'), 'kernel load %s: %s workers died'
              % (self.name, st['worker_errors']))

    def failures_except(self, *errnos):
        """Failed IOs whose errno is not one of errnos (ENOSPC for a full pool, say)."""
        skip = {_errno.errorcode.get(e, str(e)) for e in errnos}
        st = self.stats if self.stats is not None else self.status()
        return sum(n for name, n in st['errnos'].items() if name not in skip)

    def verify(self, record=False, check_clean=True, chunk=VERIFY_CHUNK):
        """Replay the journal and read the range back through the device (Python)."""
        check(not self.running, 'kernel load %s still runs: stop it before the verify' % self.name)
        res = verify_device(self.dev, self.offset, self.num, self.journal, record, self.direct,
                            chunk)
        if check_clean:
            checker.assert_verify_clean(res)
        return res

    def verify_spdk(self, client, bdev, record=False, check_clean=True):
        """dnvtest_verify of this journal on a dnv_tgt's bdev of the same namespace (the host
        process's h{sp}{ss}n{nsid}; same LBAs)."""
        check(not self.running, 'kernel load %s still runs: stop it before the verify' % self.name)
        res = verify_spdk(client, bdev, self.offset, self.num, self.journal, record)
        if check_clean:
            checker.assert_verify_clean(res)
        return res

    def write(self, lba, count, seed=None):
        """A journaled write of the pattern into the load's journal (while it is stopped)."""
        check(not self.running, 'kernel load %s runs' % self.name)
        return journaled_write(self.dev, lba, count, self.journal, seed, self.direct)

    def discard(self, lba, count, zeroout=False, tool=True):
        """A journaled discard (zeroout: Write Zeroes) into the load's journal (while it is
        stopped)."""
        check(not self.running, 'kernel load %s runs' % self.name)
        check(self.offset <= lba and lba + count <= self.offset + self.num,
              'discard [%d, %d) outside the load [%d, %d)' % (lba, lba + count, self.offset,
                                                              self.offset + self.num))
        return journaled_discard(self.dev, lba, count, self.journal, zeroout, tool=tool)


# -- journaled single operations ---------------------------------------------------------------

def journaled_write(dev, lba, count, journal=None, seed=None, direct=True, fd=None):
    """Write count blocks of the pattern (one seed) at lba of dev with O_DIRECT, journaled into
    journal (a path; "I" before, "W" or "F" after) if given; through fd if given (an open
    descriptor of dev, kept open). host.write_probe's result, with seed, lba and count."""
    seed = seed or checker.SEEDS.one()
    data = pattern_blocks(lba, count, seed)
    j = Journal(journal, append=True) if journal else None
    try:
        if j is not None:
            j.write(io_line('I', lba, count, seed))
        res = lhost.write_probe(dev, lba * BLOCK, data, direct=direct, fd=fd)
        if j is not None:
            j.write(io_line('W' if res['ok'] else 'F', lba, count, seed))
            res['journal_errors'] = j.errors
    finally:
        if j is not None:
            j.close()
    res.update(seed=seed, lba=lba, count=count)
    return res


def journaled_discard(dev, lba, count, journal=None, zeroout=False, seed=None, tool=True,
                      log_file=None):
    """blkdiscard (-z with zeroout) of count blocks at lba, journaled ("I ... u|z" before, "U",
    "Z" or "F" after) if journal is given: after "Z" the blocks must read zeros, after "U"
    anything but a newer seed. host.discard's result, with seed."""
    seed = seed or checker.SEEDS.one()
    wk = WK_ZERO if zeroout else WK_UNMAP
    j = Journal(journal, append=True) if journal else None
    try:
        if j is not None:
            j.write(io_line('I', lba, count, seed, wk))
        res = lhost.discard(dev, lba * BLOCK, count * BLOCK, zeroout=zeroout, tool=tool,
                            log_file=log_file)
        if j is not None:
            j.write(io_line(_ACK_TAG[wk] if res['ok'] else 'F', lba, count, seed))
            res['journal_errors'] = j.errors
    finally:
        if j is not None:
            j.close()
    res.update(seed=seed, lba=lba, count=count)
    return res


# -- no space ----------------------------------------------------------------------------------

class NoSpaceDetector:
    """What a host sees of a full pool that cannot grow (the gates' hold on no-space off): a
    write into a new cluster fails at once with ENOSPC at the kernel host (Capacity Exceeded
    becomes BLK_STS_NOSPC) and with nvme_sct 0 / nvme_sc 0x81 at the host process; nothing
    queues; the kernel log shows no path error.

    d = NoSpaceDetector(kernel_host=kh, spdk_host=sh, journal=<a journal path or None>)
    d.mark()                                  kernel log mark before the step
    d.kernel_write(dev, lba); d.spdk_write(bdev, lba)
    d.assert_no_space()                       a probe met no space; no path or I/O error line
    """

    def __init__(self, kernel_host=None, spdk_host=None, journal=None):
        self.kh = kernel_host
        self.sh = spdk_host
        self.journal = journal
        self.kmark = None
        self.probes = []

    def mark(self, text='no space'):
        if self.kh is not None:
            self.kmark = self.kh.klog.mark(text)
        return self.kmark

    def kernel_write(self, dev, lba, count=1, direct=True):
        """A journaled pattern write through the kernel head; ok, errno, no_space, ms."""
        res = journaled_write(dev, lba, count, self.journal, direct=direct)
        res['host'] = 'kernel'
        self.probes.append(res)
        log('no-space probe (kernel) %s lba %d +%d: %s (%.0f ms)', dev, lba, count,
            'ok' if res['ok'] else res['error'], res['ms'])
        return res

    def spdk_write(self, bdev, lba, count=1, seed=None):
        """A dnvtest_io write through the host process; ok, nvme_sct, nvme_sc, no_space."""
        check(self.sh is not None, 'no SPDK host given')
        seed = seed or checker.SEEDS.one()
        t0 = time.monotonic()
        res = self.sh.write(bdev, lba, count, seed)
        res.update(host='spdk', bdev=bdev, lba=lba, count=count, seed=seed,
                   ok=res.get('status') == 'success',
                   ms=round((time.monotonic() - t0) * 1000.0, 3))
        self.probes.append(res)
        log('no-space probe (spdk) %s lba %d +%d: %s', bdev, lba, count, checker.describe_io(res))
        return res

    def kernel_log(self):
        if self.kh is None:
            return lhost.kernel_findings([])
        return self.kh.klog.findings(self.kmark)

    def report(self):
        f = self.kernel_log()
        return {'probes': list(self.probes),
                'no_space': [p for p in self.probes if p.get('no_space')],
                'other_failures': [p for p in self.probes
                                   if not p.get('ok') and not p.get('no_space')],
                'kernel_no_space': f[lhost.KLOG_NO_SPACE], 'kernel_errors': lhost.kernel_errors(f),
                'kernel': f}

    def assert_no_space(self, kernel_line=False, wait_s=5.0):
        """A probe met no space, no probe failed otherwise, and the kernel log since the mark
        has no path, I/O or other error line (kernel_line: it must also show the no-space
        line, within wait_s). The report."""
        r = self.report()
        check(r['no_space'], 'no probe met a full pool: %r' % [
            {k: p.get(k) for k in ('host', 'lba', 'ok', 'error', 'nvme_sct', 'nvme_sc')}
            for p in self.probes])
        check(not r['other_failures'], 'probes failed otherwise than with no space: %r' % [
            {k: p.get(k) for k in ('host', 'lba', 'error', 'errno', 'nvme_sct', 'nvme_sc')}
            for p in r['other_failures']])
        if kernel_line and self.kh is not None:
            deadline = time.monotonic() + wait_s
            while not r['kernel_no_space'] and time.monotonic() < deadline:
                time.sleep(0.2)
                r = self.report()
            check(r['kernel_no_space'], 'the kernel log shows no Capacity Exceeded / no-space line')
        check(not r['kernel_errors'], 'the kernel log shows path or I/O errors: %s'
              % ' | '.join(r['kernel_errors'][:8]))
        return r

    def assert_writes_ok(self, since=0):
        """Every probe from index since succeeded (after a growth, say)."""
        bad = [p for p in self.probes[since:] if not p.get('ok')]
        if bad:
            raise TestFail('probes failed: %r' % [
                {k: p.get(k) for k in ('host', 'lba', 'error', 'nvme_sct', 'nvme_sc')}
                for p in bad])
