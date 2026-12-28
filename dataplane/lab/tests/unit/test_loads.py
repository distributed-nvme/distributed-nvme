# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.loads: dnvtest's block pattern and checking rules in Python, the journal
replay and verify over an in-memory disk, the pause meter, and the kernel load's workers and
verifier on a regular file in a temporary folder (no O_DIRECT, no device, no SPDK)."""

import base64
import os
import struct
import sys
import tempfile
import time
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import loads as L  # noqa: E402
import checker  # noqa: E402  (mirror/test/harness, put on sys.path by dnvlab)
import common  # noqa: E402

B = L.BLOCK


def crc32c_ref(data):
    c = 0xFFFFFFFF
    for b in data:
        c ^= b
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
    return c ^ 0xFFFFFFFF


class Pattern(unittest.TestCase):
    def test_crc32c(self):
        self.assertEqual(L.crc32c(b'123456789'), 0xE3069283)
        self.assertEqual(L.crc32c(b''), 0)
        data = bytes(range(256)) * 17 + b'abc'
        self.assertEqual(L.crc32c(data), crc32c_ref(data))
        self.assertEqual(L.crc32c(data[100:], L.crc32c(data[:100])), L.crc32c(data))
        self.assertEqual(L.crc32c(bytearray(data)), L.crc32c(memoryview(data)))

    def test_splitmix64(self):
        # splitmix64 from state 0 (the reference implementation's first outputs)
        out = L._stream(0, 0)
        self.assertEqual(out[0], 0xE220A8397B1DCDAF)
        self.assertEqual(out[1], 0x6E789E6AA1B965F4)
        self.assertEqual(out[2], 0x06C45D188009454F)
        self.assertLess(out[508], 1 << 32)

    def test_block_layout(self):
        b = L.pattern_block(77, 12345)
        self.assertEqual(len(b), B)
        self.assertEqual(b[:8], b'DNVTSTBK')
        self.assertEqual(struct.unpack_from('<QQ', b, 8), (77, 12345))
        crc = struct.unpack_from('<I', b, 24)[0]
        self.assertEqual(crc, crc32c_ref(b[:24] + b'\0\0\0\0' + b[28:]))
        state = (12345 * 0x9E3779B97F4A7C15 + 77 * 0xC2B2AE3D27D4EB4F) & ((1 << 64) - 1)
        state = (state + 0x9E3779B97F4A7C15) & ((1 << 64) - 1)
        z = ((state ^ (state >> 30)) * 0xBF58476D1CE4E5B9) & ((1 << 64) - 1)
        z = ((z ^ (z >> 27)) * 0x94D049BB133111EB) & ((1 << 64) - 1)
        self.assertEqual(struct.unpack_from('<Q', b, 28)[0], z ^ (z >> 31))
        with self.assertRaises(ValueError):
            L.pattern_block(1, 0)
        with self.assertRaises(ValueError):
            L.pattern_block(1, 1 << 63)

    def test_decode(self):
        b = L.pattern_block(5, 99)
        self.assertEqual(L.pattern_decode(b, 5), 99)
        self.assertEqual(L.pattern_decode(b, 6), -1)          # names another LBA
        self.assertEqual(L.pattern_decode(L.ZERO_BLOCK, 5), 0)
        self.assertEqual(L.pattern_decode(b'\x01' + bytes(B - 1), 5), -1)
        for pos in (0, 9, 20, 25, 100, B - 1):
            bad = bytearray(b)
            bad[pos] ^= 0x40
            self.assertEqual(L.pattern_decode(bytes(bad), 5), -1, pos)
        self.assertEqual(L.pattern_decode(b[:100], 5), -1)
        data = L.pattern_blocks(10, 3, 7) + L.ZERO_BLOCK
        self.assertEqual(L.decode_blocks(data, 10), [7, 7, 7, 0])

    def test_selfcheck(self):
        def client_with(block):
            c = mock.Mock()

            def call(method, params=None):
                if method == 'dnvtest_io':
                    return {'status': 'success', 'nvme_sct': 0, 'nvme_sc': 0}
                return {'status': 'success', 'data': base64.b64encode(block).decode()}
            c.call.side_effect = call
            return c
        good = client_with(L.pattern_block(42, 4242))
        self.assertEqual(L.pattern_selfcheck(good, 'h1n1', 42, seed=4242), 4242)
        self.assertEqual(good.call.call_args_list[1].args,
                         ('dnvtest_read_raw', {'bdev': 'h1n1', 'offset_blocks': 42,
                                               'num_blocks': 1}))
        bad = bytearray(L.pattern_block(42, 4242))
        bad[3000] ^= 1
        with self.assertRaises(common.TestFail):
            L.pattern_selfcheck(client_with(bytes(bad)), 'h1n1', 42, seed=4242)
        with tempfile.TemporaryDirectory() as d:
            j = os.path.join(d, 'j')
            L.pattern_selfcheck(good, 'h1n1', 42, journal=j, seed=4242)
            with open(j) as f:
                self.assertEqual(f.read(), 'I 42 1 4242\nW 42 1 4242\n')


def verify_rules():
    return L.Rules(0, 99, set(), True)


class Classify(unittest.TestCase):
    def live(self):
        return L.live_rules(1000)

    def test_unknown_block(self):
        r = L.Rules(0, 999, set(), False)
        blk = L.Blk()
        self.assertEqual(L.classify(0, blk, r)[0], L.OK)
        self.assertEqual(L.classify(500, blk, r)[0], L.OK)         # from before the journal
        self.assertEqual(L.classify(-1, blk, r)[0], L.GARBAGE)
        self.assertEqual(L.classify(5000, blk, r)[0], L.UNEXPECTED)

    def test_acked_write(self):
        r = self.live()
        blk = L.Blk()
        blk.ack(1010)
        self.assertEqual(L.classify(1010, blk, r), (L.OK, 1010))
        self.assertEqual(L.classify(0, blk, r)[0], L.LOST)
        self.assertEqual(L.classify(1005, blk, r)[0], L.LOST)
        self.assertEqual(L.classify(-1, blk, r)[0], L.GARBAGE)
        self.assertEqual(L.classify(1020, blk, r)[0], L.UNEXPECTED)

    def test_assume_zero(self):
        blk = L.Blk()
        blk.assume_zero()
        r = self.live()
        self.assertEqual(L.classify(0, blk, r)[0], L.OK)
        self.assertEqual(L.classify(500, blk, r)[0], L.UNEXPECTED)  # older content is not allowed
        self.assertEqual(L.classify(-1, blk, r)[0], L.GARBAGE)

    def test_floor_and_back_in_time(self):
        r = L.Rules(0, 0, set(), False)
        blk = L.Blk()
        blk.ack(10)
        blk.issue(12)                     # pending, or cut by a crash: may be seen
        kind, floor = L.classify(12, blk, r)
        self.assertEqual((kind, floor), (L.OK, 12))
        blk.note_read(12, floor)
        self.assertEqual(L.classify(10, blk, r)[0], L.BACK_IN_TIME)
        self.assertEqual(L.classify(0, blk, r)[0], L.BACK_IN_TIME)

    def test_failed_seed_is_no_floor(self):
        blk = L.Blk()
        blk.ack(10)
        blk.issue(12)
        r = L.Rules(0, 0, {12}, False)    # "R" line rules: a read of a failed seed is no floor
        kind, floor = L.classify(12, blk, r)
        self.assertEqual((kind, floor), (L.OK, 0))
        blk.note_read(12, floor)
        self.assertEqual(L.classify(10, blk, r)[0], L.OK)
        v = L.Rules(0, 0, {12}, True)     # a verify's own read is a floor even of a failed seed
        blk2 = L.Blk()
        blk2.ack(10)
        blk2.issue(12)
        kind, floor = L.classify(12, blk2, v)
        blk2.note_read(12, floor)
        self.assertEqual(L.classify(10, blk2, v)[0], L.BACK_IN_TIME)

    def test_live_failed_after_ack(self):
        r = self.live()                   # failed=None: every seed issued after the ack failed
        blk = L.Blk()
        blk.ack(1010)
        blk.issue(1012)
        kind, floor = L.classify(1012, blk, r)
        self.assertEqual((kind, floor), (L.OK, 0))          # a failed seed's read is no floor
        blk.note_read(1012, floor)
        self.assertEqual(L.classify(1010, blk, r)[0], L.OK)

    def test_unmap_and_zero(self):
        r = verify_rules()
        blk = L.Blk()
        blk.ack(150)
        blk.ack(160, L.WK_UNMAP)
        for s in (0, -1, 150, 120):
            self.assertEqual(L.classify(s, blk, r)[0], L.OK, s)
        self.assertEqual(L.classify(170, blk, r)[0], L.UNEXPECTED)
        z = L.Blk()
        z.ack(150)
        z.ack(160, L.WK_ZERO)
        self.assertEqual(L.classify(0, z, r), (L.OK, 160))
        self.assertEqual(L.classify(150, z, r)[0], L.LOST)
        p = L.Blk()                       # a Write Zeroes issued, not acknowledged
        p.ack(150)
        p.issue(160, L.WK_ZERO)
        self.assertEqual(L.classify(0, p, r), (L.OK, 160))
        self.assertEqual(L.classify(150, p, r), (L.OK, 150))


class Disk:
    """An in-memory disk of 4096-byte blocks (zeros unless written)."""

    def __init__(self, num):
        self.num = num
        self.blocks = {}
        self.fail = set()

    def write(self, lba, seed, count=1):
        for i in range(count):
            self.blocks[lba + i] = L.pattern_block(lba + i, seed)

    def zero(self, lba, count=1):
        for i in range(count):
            self.blocks.pop(lba + i, None)

    def read(self, lba, n):
        if any(lba + i in self.fail for i in range(n)):
            raise OSError(5, 'injected')
        return b''.join(self.blocks.get(lba + i, L.ZERO_BLOCK) for i in range(n))


class Replay(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.j = os.path.join(self.tmp.name, 'j.journal')

    def tearDown(self):
        self.tmp.cleanup()

    def put(self, text):
        with open(self.j, 'w') as f:
            f.write(text)

    def verify(self, disk, offset=0, num=None, record=False, chunk=4):
        return L.verify_journal_file(self.j, offset, disk.num if num is None else num, disk.read,
                                     record=record, chunk=chunk)

    def test_clean(self):
        d = Disk(16)
        d.write(2, 1001, 2)
        d.write(8, 1003)
        self.put('A 0 16\nI 2 2 1001\nW 2 2 1001\nI 8 1 1002\nF 8 1 1002\nI 8 1 1003\n'
                 'W 8 1 1003\nR 2 1001\nR 3 1001\nR 4 0\n')
        res = self.verify(d)
        self.assertEqual((res['checked'], res['ok'], res['journal_lines'], res['failed_seeds']),
                         (16, 16, 10, 1))
        checker.assert_verify_clean(res)

    def test_lost_and_garbage_and_unexpected(self):
        d = Disk(8)
        d.write(1, 1001)                  # acked 1002 over it: lost
        d.blocks[3] = b'\x07' * B         # garbage
        d.write(5, 1500)                  # never issued, newer than the journal: unexpected
        self.put('I 1 1 1001\nW 1 1 1001\nI 1 1 1002\nW 1 1 1002\n')
        res = self.verify(d)
        self.assertEqual((res['lost'], res['garbage'], res['unexpected']), (1, 1, 1))
        self.assertEqual(res['samples'][0]['kind'], 'lost')
        with self.assertRaises(common.TestFail):
            checker.assert_verify_clean(res)

    def test_older_content_before_the_journal(self):
        d = Disk(4)
        d.write(0, 500)                   # an earlier load's seed (below the journal's): ok
        d.write(1, 1001)
        self.put('I 1 1 1001\nW 1 1 1001\n')
        res = self.verify(d)
        self.assertEqual(res['ok'], 4)

    def test_r_line_violation_is_found(self):
        d = Disk(4)
        d.write(1, 1001)
        self.put('I 1 1 1001\nW 1 1 1001\nR 1 0\nR 1 1001\n')
        res = self.verify(d)
        self.assertEqual(res['journal_violations'], 1)
        self.assertEqual(res['journal_violation_samples'][0]['line'], 3)
        self.assertEqual(res['lost'], 0)

    def test_record_then_back_in_time(self):
        d = Disk(4)
        d.write(1, 1002)                  # the pending write 1002 reached the disk
        self.put('I 1 1 1001\nW 1 1 1001\nI 1 1 1002\n')
        res = self.verify(d, record=True)
        self.assertEqual((res['ok'], res['recorded']), (4, 4))
        with open(self.j) as f:
            self.assertIn('V 1 1002\n', f.read())
        d.write(1, 1001)                  # later the block reads the older write again
        res = self.verify(d)
        self.assertEqual(res['back_in_time'], 1)

    def test_partial_and_torn_and_bad_lines(self):
        d = Disk(4)
        d.write(1, 1001)
        self.put('I 1 1 1001\nW 1 1 1001\nW 1 1 1002 junk\nX 1\n\nR 1 1001 2!\nW 1 1 100')
        res = self.verify(d, record=True)
        self.assertTrue(res['journal_partial_tail'])
        self.assertEqual((res['journal_bad_lines'], res['journal_torn_lines']), (3, 1))
        self.assertEqual(res['lost'], 0)
        with open(self.j) as f:
            text = f.read()
        self.assertIn('W 1 1 100!\nV 0 0\n', text)    # the cut line is closed before V lines
        res = self.verify(d)
        self.assertFalse(res['journal_partial_tail'])
        self.assertEqual(res['journal_torn_lines'], 2)

    def test_parse_edges(self):
        rp = L.Replay(0, 8)
        for good in ('I 1 1 5 z', 'I 1 1 6 u', 'W1 1 7', 'R 1 -1', 'A 0 8', 'U 2 1 9'):
            self.assertTrue(rp.line(good), good)
        for bad in ('I 1 1 5 zz', 'W 1 0 5', 'W 1 1 0', 'W 1 1 %d' % (1 << 63), 'R 1 -2',
                    'W 1 1 +5', 'A 1', 'W 18446744073709551615 2 5', 'Q', ''):
            self.assertFalse(rp.line(bad), bad)
        self.assertEqual(rp.seed_min, 5)

    def test_read_failure_and_range(self):
        d = Disk(16)
        d.fail.add(9)
        self.put('W 20 1 1001\n')         # outside the range: ignored
        res = self.verify(d, offset=4, num=8)
        self.assertEqual((res['checked'], res['read_failures'], res['unreadable']), (4, 1, 4))
        with self.assertRaises(common.TestFail):
            checker.assert_verify_clean(res)


class Meter(unittest.TestCase):
    def test_pause(self):
        m = L.PauseMeter(0.0)
        for t, n in ((0.1, 5), (0.2, 9), (0.3, 9), (0.4, 9), (1.4, 9), (1.5, 20), (1.6, 25)):
            m.feed(t, n)
        longest, start = m.result()
        self.assertAlmostEqual(longest, 1.3)
        self.assertAlmostEqual(start, 0.2)
        self.assertAlmostEqual(m.result(5.0)[0], 3.4)            # the open gap counts at the end
        self.assertEqual(m.as_dict()['max_pause_ms'], 1300.0)

    def test_failure_times(self):
        m = L.PauseMeter(0.0)
        for t, f in ((0.1, 0), (0.2, 0), (0.3, 4), (0.4, 9), (0.5, 9), (0.6, 9)):
            m.feed_failures(t, f)
        d = m.as_dict()
        self.assertEqual((d['first_failure_mono'], d['last_failure_mono'],
                          d['sampled_failures']), (0.3, 0.4, 9))
        self.assertIsNone(L.PauseMeter(0.0).as_dict()['first_failure_mono'])


class SpdkLoadPause(unittest.TestCase):
    """The SPDK load's two pauses from its status samples: dnvtest's ios counts failed IOs too,
    so a host failing IO (its ANA transition timeout) shows no pause in max_pause_ms; the pause
    over successful IOs (max_ok_pause_ms) goes on until an IO succeeds again."""

    def test_failures_are_no_progress(self):
        statuses = [{'ios': 100, 'write_failures': 0, 'read_failures': 0},   # t 1
                    {'ios': 100, 'write_failures': 0, 'read_failures': 0},   # 2: paused
                    {'ios': 400, 'write_failures': 200, 'read_failures': 100},   # 3: failing
                    {'ios': 900, 'write_failures': 600, 'read_failures': 200},   # 4
                    {'ios': 950, 'write_failures': 600, 'read_failures': 200},   # 5: back
                    {'ios': 990, 'write_failures': 600, 'read_failures': 200}]   # 6
        ld = L.SpdkLoad(None, 'x', 'b', 0, 8, os.devnull, interval=0.0)
        clock = iter(float(t) for t in range(1, 100))

        class Status:
            def call(self, method, params):
                if not statuses:
                    ld._stop_sampling.set()
                    raise OSError('done')
                return statuses.pop(0)
        ld.status_client = Status()
        with mock.patch.object(L.time, 'monotonic', lambda: next(clock)):
            ld.meter = L.PauseMeter(0.0, 0)
            ld.ok_meter = L.PauseMeter(0.0, 0)
            ld._sample()
            st = ld.pause_stats()
        self.assertEqual(st['max_pause_ms'], 2000.0)        # 1 -> 3: failures count as ios
        self.assertEqual(st['max_ok_pause_ms'], 4000.0)     # 1 -> 5: the first success after
        self.assertEqual(st['max_ok_pause_from_mono'], 1.0)
        self.assertEqual((st['first_failure_mono'], st['last_failure_mono']), (3.0, 4.0))


class KernelLoadOnAFile(unittest.TestCase):
    """The kernel load's workers, journal and verifier on a regular file (direct=False)."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dev = os.path.join(self.tmp.name, 'disk.img')
        with open(self.dev, 'wb') as f:
            f.truncate(4 * 1024 * 1024)
        self.journal = os.path.join(self.tmp.name, 'k.journal')

    def tearDown(self):
        self.tmp.cleanup()

    def run_load(self, **kw):
        ld = L.KernelLoad(self.dev, 64, 512, self.journal, threads=3, io_blocks=4, direct=False,
                          **kw)
        ld.start()
        deadline = time.monotonic() + 5.0
        while ld.ios() < 60 and time.monotonic() < deadline:
            time.sleep(0.02)
        st = ld.stop()
        return ld, st

    def test_load_and_verify(self):
        ld, st = self.run_load(assume_zero=True)
        self.assertGreaterEqual(st['ios'], 60)
        self.assertGreater(st['writes'], 0)
        self.assertGreater(st['reads'], 0)
        self.assertFalse(st['stuck'])
        self.assertEqual(st['last_seed'], ld.seed_base + st['writes'])
        ld.assert_clean()
        self.assertEqual(ld.stripes(), [(64, 170), (234, 170), (404, 172)])
        res = ld.verify(record=True)
        self.assertEqual(res['checked'], 512)
        self.assertEqual(res['journal_violations'], 0)
        # an acknowledged write lost: the last block written now holds zeros
        last = None
        with open(self.journal) as f:
            for line in f:
                if line.startswith('W '):
                    last = int(line.split()[1])
        with open(self.dev, 'r+b') as f:
            f.seek(last * B)
            f.write(L.ZERO_BLOCK)
        res = ld.verify(check_clean=False)
        self.assertGreaterEqual(res['lost'] + res['back_in_time'], 1)
        self.assertIn(last, [s['lba'] for s in res['samples']])

    def test_journaled_write_and_discard_lines(self):
        ld, _st = self.run_load(write_pct=100)
        r = ld.write(100, 2)
        self.assertTrue(r['ok'])
        with open(self.journal) as f:
            tail = f.read().splitlines()[-2:]
        self.assertEqual(tail, ['I 100 2 %d' % r['seed'], 'W 100 2 %d' % r['seed']])
        self.assertTrue(r['seed'] > ld.seed_base + ld.stats['writes'])
        res = ld.verify()
        self.assertEqual(res['ok'], 512)

    def test_options_checked(self):
        with self.assertRaises(common.TestFail):
            L.KernelLoad(self.dev, 0, 8, self.journal, write_pct=50, wz_pct=40, unmap_pct=20)
        with self.assertRaises(common.TestFail):
            L.KernelLoad(self.dev, 0, 2, self.journal, threads=4)


if __name__ == '__main__':
    unittest.main()
