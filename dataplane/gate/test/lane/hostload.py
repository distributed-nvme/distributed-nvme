#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A journaled load from the lane's kernel NVMe host (gate/design/DESIGN.md section 13).

The gate's host cases run IO through the Linux NVMe/TCP host, the way a dnv host would, and must
show that a suspend, a swap, a hold on error or a controller reset loses and reorders nothing. This
module writes and reads the namespace's block device with O_DIRECT and keeps the same records as
dnvtest's own load inside dnv_tgt (app/dnv_tgt/dnvtest.h), so that dnvtest_verify can check the
journal afterwards through the gate in the target:

- Every block written carries dnvtest's block pattern: magic "DNVTSTBK", the LBA, the seed, a
  CRC32C and a splitmix64 stream (dnvtest.h, "Block pattern"; the same code as dnvtest.c's
  dnvtest_pattern_fill). A block reads back as its seed, as 0 when all zero, or as -1 (garbage).
- The journal has dnvtest's lines (dnvtest.h, "Journal"): "A <lba> <count>" once (the range held
  zeros when the load began), "I <lba> <count> <seed>" before a write is submitted, "W ..." after
  it succeeded, "F ..." after it failed, and "R <lba> <value>" for each block of a successful
  read. Lines are appended through one O_APPEND descriptor, each IO's lines in one write(2).
- Seeds are unique per write and grow over time (one counter for all workers, from seed_base + 1),
  so a newer write always carries a larger seed.
- Worker threads (default 4) each own a stripe of the range and run one IO at a time on it, so no
  two IOs are ever in flight on one block, and a worker reads a block only when its own write to
  it has ended. A read is checked at once against the worker's model: the block must hold the
  last acknowledged write (zeros before the first), or a write that failed since (its outcome is
  unknown); anything else is a violation (older content, garbage, a seed never written there).
- A write or read that fails (an errno from the host) is counted with its errno: the host cases
  expect none, since the host must see a pause, never an error.

After stop(), read_all() reads the whole range once more from the host and checks every block the
same way (and journals the reads), then the caller runs dnvtest_verify on the journal in the
target (checker.verify_journal), which applies dnvtest's rules, floors included.

The pattern costs about a millisecond of Python per block, so the load runs at a few hundred IOs
per second; the host cases need IO in flight at every moment, not speed. Workers can be pinned to
CPUs away from dnv_tgt's reactors (cpus=).

As a command, on a test VM only (it writes the device; the test-VM marker /etc/dnv-test-vm is
required), on a namespace whose range holds zeros:
    python3 -B hostload.py --dev /dev/nvme0n1 --num 4096 --journal /var/tmp/dnvtest/h.journal \
        --seconds 30
"""

import sys
sys.dont_write_bytecode = True

import argparse
import mmap
import os
import random
import stat
import struct
import threading
import time

BS = 4096
MAGIC = b'DNVTSTBK'
SEED_MAX = (1 << 63) - 1
ZERO_BLOCK = bytes(BS)
TEST_VM_MARKER = '/etc/dnv-test-vm'

_M64 = (1 << 64) - 1
_GOLDEN = 0x9E3779B97F4A7C15      # splitmix64's increment; the seed's factor in state0
_LBA_MUL = 0xC2B2AE3D27D4EB4F     # the LBA's factor in state0
_MIX1 = 0xBF58476D1CE4E5B9
_MIX2 = 0x94D049BB133111EB
_STREAM_WORDS = (BS - 28) // 8    # 508 whole outputs, then 4 bytes of the 509th
_PACK_STREAM = struct.Struct('<%dQ' % _STREAM_WORDS)
_PACK_HEAD = struct.Struct('<QQ')


# ---------------------------------------------------------------------------
# CRC32C (Castagnoli, reflected polynomial 0x82F63B78), slicing by 8
# ---------------------------------------------------------------------------

def _crc_tables():
    t0 = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        t0.append(c)
    tables = [t0]
    for _ in range(7):
        prev = tables[-1]
        tables.append([(prev[i] >> 8) ^ t0[prev[i] & 0xFF] for i in range(256)])
    return tables


_T = _crc_tables()
_ITER8 = struct.Struct('<II')


def crc32c(data):
    """Standard CRC32C of data (init and final xor 0xFFFFFFFF): crc32c(b'123456789') ==
    0xE3069283, as SPDK's spdk_crc32c_update(buf, len, ~0) ^ ~0."""
    t0, t1, t2, t3, t4, t5, t6, t7 = _T
    c = 0xFFFFFFFF
    n8 = len(data) & ~7
    for one, two in _ITER8.iter_unpack(memoryview(data)[:n8]):
        one ^= c
        c = (t7[one & 0xFF] ^ t6[(one >> 8) & 0xFF] ^ t5[(one >> 16) & 0xFF] ^ t4[one >> 24]
             ^ t3[two & 0xFF] ^ t2[(two >> 8) & 0xFF] ^ t1[(two >> 16) & 0xFF] ^ t0[two >> 24])
    for b in bytes(data[n8:]):
        c = t0[(c ^ b) & 0xFF] ^ (c >> 8)
    return c ^ 0xFFFFFFFF


# ---------------------------------------------------------------------------
# dnvtest's block pattern
# ---------------------------------------------------------------------------

def splitmix64(state, count):
    """(the next count outputs of splitmix64 from state, the new state)."""
    out = [0] * count
    m, g, a, b = _M64, _GOLDEN, _MIX1, _MIX2
    for i in range(count):
        state = (state + g) & m
        z = ((state ^ (state >> 30)) * a) & m
        z = ((z ^ (z >> 27)) * b) & m
        out[i] = z ^ (z >> 31)
    return out, state


def pattern(lba, seed):
    """The 4096 bytes dnvtest writes for (lba, seed) (dnvtest.c, dnvtest_pattern_fill)."""
    state = (seed * _GOLDEN + lba * _LBA_MUL) & _M64
    words, _ = splitmix64(state, _STREAM_WORDS + 1)
    stream = _PACK_STREAM.pack(*words[:_STREAM_WORDS]) + struct.pack('<I', words[-1] & 0xFFFFFFFF)
    head = MAGIC + _PACK_HEAD.pack(lba, seed)
    crc = crc32c(head + b'\0\0\0\0' + stream)
    return head + struct.pack('<I', crc) + stream


def decode(block, lba):
    """dnvtest_pattern_decode: the seed of a block read at lba, 0 for zeros, -1 for garbage."""
    block = bytes(block)
    if block[:8] != MAGIC:
        return 0 if block == ZERO_BLOCK else -1
    blba, seed = _PACK_HEAD.unpack_from(block, 8)
    if blba != lba or seed == 0 or seed > SEED_MAX:
        return -1
    return seed if pattern(lba, seed) == block else -1


# ---------------------------------------------------------------------------
# The load
# ---------------------------------------------------------------------------

_COUNTERS = ('ios', 'writes', 'reads', 'write_failures', 'read_failures', 'violations',
             'journal_errors', 'worker_errors', 'blocks_written', 'blocks_read')
MAX_SAMPLES = 20


class _Worker:
    """One thread on its own stripe [lba0, lba0 + nblk); one IO at a time."""

    def __init__(self, load, idx, lba0, nblk, rng_seed):
        self.load = load
        self.idx = idx
        self.lba0 = lba0
        self.nblk = nblk
        self.rng = random.Random(rng_seed)
        self.acked = [0] * nblk          # seed of the last acknowledged write (0: zeros)
        self.content = [None] * nblk     # its bytes (None: zeros)
        self.failed = [None] * nblk      # {seed: bytes} of writes that failed since the ack
        self.cnt = dict((k, 0) for k in _COUNTERS)
        self.busy_since = None           # monotonic start of the IO in progress
        self.busy_what = ''
        self.thread = None

    # -- the model -------------------------------------------------------

    def classify(self, j, block):
        """(value read, None) for a block this stripe's model explains, else (value, kind)."""
        a = self.acked[j]
        if block == (self.content[j] if a else ZERO_BLOCK):
            return a, None
        f = self.failed[j]
        if f:
            for s, b in f.items():
                if block == b:
                    return s, None
        v = decode(block, self.lba0 + j)
        if v < 0:
            return v, 'garbage'
        if v < a or (v == 0 and a > 0):
            return v, 'older'
        return v, 'unexpected'

    # -- the IO loop -------------------------------------------------------

    def run(self):
        ld = self.load
        if ld.cpus:
            try:
                os.sched_setaffinity(0, ld.cpus)
            except (OSError, AttributeError, ValueError):
                pass
        n = ld.io_blocks
        buf = mmap.mmap(-1, n * BS)      # page aligned, as O_DIRECT needs
        mv = memoryview(buf)
        fd = None
        try:
            fd = os.open(ld.dev, os.O_RDWR | getattr(os, 'O_DIRECT', 0))
            while not ld.stopping.is_set():
                start = self.rng.randrange(0, self.nblk - n + 1)
                if self.rng.randrange(100) < ld.write_pct:
                    self.write(fd, buf, mv, start, n)
                else:
                    self.read(fd, buf, mv, start, n)
        except Exception as e:  # noqa: BLE001 - reported in the stats
            ld.note_error('worker %d stopped: %r' % (self.idx, e))
            self.cnt['worker_errors'] += 1
        finally:
            mv.release()
            buf.close()
            if fd is not None:
                os.close(fd)

    def write(self, fd, buf, mv, start, n):
        ld = self.load
        lba = self.lba0 + start
        seed = ld.next_seed()
        blocks = [pattern(lba + i, seed) for i in range(n)]
        buf[:n * BS] = b''.join(blocks)
        ld.journal('I %d %d %d\n' % (lba, n, seed), self)
        self.busy_what = 'write %d+%d seed %d' % (lba, n, seed)
        self.busy_since = time.monotonic()
        err = None
        try:
            got = os.pwritev(fd, [mv[:n * BS]], lba * BS)
            if got != n * BS:
                err = 'short write: %d of %d bytes' % (got, n * BS)
        except OSError as e:
            err = 'errno %d (%s)' % (e.errno, os.strerror(e.errno))
        self.busy_since = None
        self.cnt['ios'] += 1
        self.cnt['writes'] += 1
        if err is None:
            ld.journal('W %d %d %d\n' % (lba, n, seed), self)
            self.cnt['blocks_written'] += n
            for i in range(n):
                j = start + i
                self.acked[j] = seed
                self.content[j] = blocks[i]
                self.failed[j] = None
            return
        ld.journal('F %d %d %d\n' % (lba, n, seed), self)
        self.cnt['write_failures'] += 1
        ld.note_error('write %d+%d seed %d: %s' % (lba, n, seed, err))
        for i in range(n):
            j = start + i
            if self.failed[j] is None:
                self.failed[j] = {}
            self.failed[j][seed] = blocks[i]

    def read(self, fd, buf, mv, start, n):
        ld = self.load
        lba = self.lba0 + start
        self.busy_what = 'read %d+%d' % (lba, n)
        self.busy_since = time.monotonic()
        err = None
        try:
            got = os.preadv(fd, [mv[:n * BS]], lba * BS)
            if got != n * BS:
                err = 'short read: %d of %d bytes' % (got, n * BS)
        except OSError as e:
            err = 'errno %d (%s)' % (e.errno, os.strerror(e.errno))
        self.busy_since = None
        self.cnt['ios'] += 1
        self.cnt['reads'] += 1
        if err is not None:
            self.cnt['read_failures'] += 1
            ld.note_error('read %d+%d: %s' % (lba, n, err))
            return
        self.cnt['blocks_read'] += n
        lines = []
        for i in range(n):
            v, kind = self.classify(start + i, buf[i * BS:(i + 1) * BS])
            lines.append('R %d %d\n' % (lba + i, v))
            if kind is not None:
                self.cnt['violations'] += 1
                ld.note_violation({'lba': lba + i, 'kind': kind, 'value': v,
                                   'acked': self.acked[start + i],
                                   'failed': sorted(self.failed[start + i] or ())})
        ld.journal(''.join(lines), self)


class HostLoad:
    """A journaled load on a block device, in worker threads of this process.

    dev: the namespace's block device; [offset, offset + num) the blocks used, which hold zeros
    when the load starts; journal: the file the "A", "I", "W", "F" and "R" lines go to (truncated
    at start); seed_base: seeds are seed_base + 1, + 2, ...; threads: workers (each its own
    stripe); io_blocks: blocks per IO; write_pct: share of writes; cpus: a set of CPUs for the
    workers (None: any); log: a printf-style function for progress lines.
    """

    def __init__(self, dev, offset, num, journal, seed_base, threads=4, io_blocks=2, write_pct=70,
                 cpus=None, rng_seed=1, log=None, name='hostload'):
        if threads < 1 or io_blocks < 1 or not 0 <= write_pct <= 100:
            raise ValueError('threads and io_blocks must be at least 1, write_pct 0 to 100')
        if num // threads < io_blocks:
            raise ValueError('%d blocks cannot give %d workers %d blocks each'
                             % (num, threads, io_blocks))
        if seed_base < 0 or seed_base >= SEED_MAX // 2:
            raise ValueError('seed_base %d out of range' % seed_base)
        self.name = name
        self.dev = dev
        self.offset = int(offset)
        self.num = int(num)
        self.journal_path = journal
        self.seed_base = int(seed_base)
        self.io_blocks = int(io_blocks)
        self.write_pct = int(write_pct)
        self.cpus = set(cpus) if cpus else None
        self.log = log or (lambda fmt, *a: sys.stderr.write((fmt % a if a else fmt) + '\n'))
        self.stopping = threading.Event()
        self._seed_lock = threading.Lock()
        self._next = self.seed_base
        self._note_lock = threading.Lock()
        self.errors = []
        self.violation_samples = []
        self.jfd = None
        self.t_start = None
        self.t_stop = None
        self.stats = None
        stripe = self.num // threads
        self.workers = []
        for k in range(threads):
            lba0 = self.offset + k * stripe
            nblk = stripe if k < threads - 1 else self.num - k * stripe
            self.workers.append(_Worker(self, k, lba0, nblk, rng_seed * 1000 + k))

    # -- shared by the workers ---------------------------------------------

    def next_seed(self):
        with self._seed_lock:
            self._next += 1
            if self._next > SEED_MAX:
                raise RuntimeError('seeds used up')
            return self._next

    def journal(self, text, worker=None):
        try:
            if self.jfd is None:
                raise OSError('the journal is closed')
            data = text.encode()
            if os.write(self.jfd, data) != len(data):
                raise OSError('short journal write')
        except OSError as e:
            if worker is not None:
                worker.cnt['journal_errors'] += 1
            self.note_error('journal write failed: %s' % e)

    def note_error(self, text):
        with self._note_lock:
            if len(self.errors) < MAX_SAMPLES:
                self.errors.append('%.3f %s' % (time.monotonic() - (self.t_start or 0), text))

    def note_violation(self, sample):
        with self._note_lock:
            if len(self.violation_samples) < MAX_SAMPLES:
                self.violation_samples.append(sample)

    # -- control -----------------------------------------------------------

    def start(self):
        st = os.stat(self.dev)
        if not stat.S_ISBLK(st.st_mode):
            raise ValueError('%s is not a block device' % self.dev)
        self.jfd = os.open(self.journal_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_APPEND,
                           0o644)
        self.journal('A %d %d\n' % (self.offset, self.num))
        self.t_start = time.monotonic()
        for w in self.workers:
            w.thread = threading.Thread(target=w.run, name='%s-%d' % (self.name, w.idx),
                                        daemon=True)
            w.thread.start()
        self.log('%s: %d workers on %s blocks [%d, %d), %d blocks per IO, %d%% writes, seeds from '
                 '%d, journal %s', self.name, len(self.workers), self.dev, self.offset,
                 self.offset + self.num, self.io_blocks, self.write_pct, self.seed_base + 1,
                 self.journal_path)
        return self

    def running(self):
        return any(w.thread is not None and w.thread.is_alive() for w in self.workers)

    def status(self):
        out = dict((k, sum(w.cnt[k] for w in self.workers)) for k in _COUNTERS)
        now = time.monotonic()
        busy = [(now - w.busy_since, w.idx, w.busy_what) for w in self.workers
                if w.busy_since is not None]
        out['oldest_io_s'] = round(max(busy)[0], 3) if busy else 0.0
        out['busy'] = ['worker %d: %s for %.1f s' % (i, what, age) for age, i, what in sorted(busy)]
        out['last_seed'] = self._next
        out['errors'] = list(self.errors)
        out['violation_samples'] = list(self.violation_samples)
        return out

    def ios(self):
        return sum(w.cnt['ios'] for w in self.workers)

    def request_stop(self):
        self.stopping.set()

    def stop(self, timeout=60.0):
        """Stop the workers after their current IO; returns the stats ("stuck" if a worker still
        waits for its IO after timeout seconds)."""
        if self.stats is not None:
            return self.stats
        self.stopping.set()
        deadline = time.monotonic() + timeout
        for w in self.workers:
            if w.thread is not None:
                w.thread.join(max(0.0, deadline - time.monotonic()))
        stats = self.status()
        stuck = [w.idx for w in self.workers if w.thread is not None and w.thread.is_alive()]
        if stuck:
            stats['stuck'] = True
            stats['stuck_workers'] = stuck
            self.log('%s: workers %s still wait for their IO after %.0f s: %s', self.name, stuck,
                     timeout, stats['busy'])
            return stats       # the journal stays open for them; nothing is final
        self.t_stop = time.monotonic()
        stats['seconds'] = round(self.t_stop - self.t_start, 1)
        self.stats = stats
        self.log('%s stopped: %s', self.name, describe(stats))
        return stats

    def read_all(self, chunk_blocks=64):
        """After stop(): read every block of the range once from the host, check it against the
        workers' models and journal the reads. Returns {checked, ok, violations, read_failures,
        samples, errors}."""
        if self.stats is None:
            raise RuntimeError('read_all() needs a stopped load')
        res = {'checked': 0, 'ok': 0, 'violations': 0, 'read_failures': 0, 'samples': [],
               'errors': []}
        buf = mmap.mmap(-1, chunk_blocks * BS)
        mv = memoryview(buf)
        fd = os.open(self.dev, os.O_RDONLY | getattr(os, 'O_DIRECT', 0))
        try:
            for w in self.workers:
                j = 0
                while j < w.nblk:
                    n = min(chunk_blocks, w.nblk - j)
                    lba = w.lba0 + j
                    try:
                        got = os.preadv(fd, [mv[:n * BS]], lba * BS)
                    except OSError as e:
                        got = -e.errno
                    if got != n * BS:
                        res['read_failures'] += 1
                        if len(res['errors']) < MAX_SAMPLES:
                            res['errors'].append('read %d+%d: %s' % (lba, n, got))
                        j += n
                        continue
                    lines = []
                    for i in range(n):
                        v, kind = w.classify(j + i, buf[i * BS:(i + 1) * BS])
                        lines.append('R %d %d\n' % (lba + i, v))
                        res['checked'] += 1
                        if kind is None:
                            res['ok'] += 1
                        else:
                            res['violations'] += 1
                            if len(res['samples']) < MAX_SAMPLES:
                                res['samples'].append({'lba': lba + i, 'kind': kind, 'value': v,
                                                       'acked': w.acked[j + i]})
                    self.journal(''.join(lines))
                    j += n
        finally:
            os.close(fd)
            mv.release()
            buf.close()
        self.log('%s: read back %d blocks from the host: %d as expected, %d violations, %d '
                 'failed reads', self.name, res['checked'], res['ok'], res['violations'],
                 res['read_failures'])
        return res

    def close(self):
        """Close the journal (only once no worker runs)."""
        if self.jfd is not None and not self.running():
            os.close(self.jfd)
            self.jfd = None


def describe(stats):
    keys = ('ios', 'writes', 'reads', 'write_failures', 'read_failures', 'violations',
            'journal_errors', 'worker_errors')
    text = ' '.join('%s %s' % (k, stats.get(k)) for k in keys)
    if stats.get('stuck'):
        text += ' STUCK %s' % stats.get('busy')
    if stats.get('errors'):
        text += '; errors: %s' % '; '.join(stats['errors'][:5])
    if stats.get('violation_samples'):
        text += '; violations: %r' % stats['violation_samples'][:5]
    return text


def problems(stats, min_ios=1):
    """What is wrong with a load's stats for a case whose host must see no error."""
    out = []
    if stats is None:
        return ['the load returned no stats']
    if stats.get('stuck'):
        out.append('IO still in flight at the stop: %s' % stats.get('busy'))
    if int(stats.get('ios', 0)) < min_ios:
        out.append('the load did %s IOs, fewer than %d' % (stats.get('ios'), min_ios))
    for k in ('write_failures', 'read_failures'):
        if int(stats.get(k, 0)):
            out.append('%s %s (the host saw errors: %s)' % (k, stats[k], stats.get('errors')[:5]))
    if int(stats.get('violations', 0)):
        out.append('%s reads the model cannot explain: %r' % (stats['violations'],
                                                               stats.get('violation_samples')[:5]))
    if int(stats.get('journal_errors', 0)):
        out.append('%s journal writes failed' % stats['journal_errors'])
    if int(stats.get('worker_errors', 0)):
        out.append('%s workers stopped on an exception: %s' % (stats['worker_errors'],
                                                              stats.get('errors')[:5]))
    return out


def read_problems(res):
    out = []
    if res['read_failures']:
        out.append('%d reads failed: %s' % (res['read_failures'], res['errors'][:5]))
    if res['violations']:
        out.append('%d blocks hold content the model cannot explain: %r'
                   % (res['violations'], res['samples'][:5]))
    if res['checked'] == 0:
        out.append('nothing was read')
    return out


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--dev', required=True, help='the namespace block device')
    ap.add_argument('--offset', type=int, default=0, help='first block (default 0)')
    ap.add_argument('--num', type=int, required=True, help='blocks used (they hold zeros)')
    ap.add_argument('--journal', required=True, help='the journal file (truncated)')
    ap.add_argument('--seconds', type=float, default=30.0)
    ap.add_argument('--threads', type=int, default=4)
    ap.add_argument('--io-blocks', type=int, default=2)
    ap.add_argument('--write-pct', type=int, default=70)
    ap.add_argument('--seed-base', type=int, default=1000)
    args = ap.parse_args(argv)
    if not os.path.exists(TEST_VM_MARKER):
        sys.stderr.write('refusing to write %s: %s is missing, so this is not a test VM\n'
                         % (args.dev, TEST_VM_MARKER))
        return 2
    ld = HostLoad(args.dev, args.offset, args.num, args.journal, args.seed_base,
                  threads=args.threads, io_blocks=args.io_blocks, write_pct=args.write_pct)
    ld.start()
    try:
        time.sleep(args.seconds)
    finally:
        stats = ld.stop()
    bad = problems(stats)
    if not stats.get('stuck'):
        bad += read_problems(ld.read_all())
        ld.close()
    print(describe(stats))
    for p in bad:
        print('PROBLEM: %s' % p)
    return 1 if bad else 0


if __name__ == '__main__':
    sys.exit(main())
