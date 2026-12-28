# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.oracle's pure parts: the cluster classes of the raw compare (used
clusters through the concat layout at cluster grain, known regions, the metadata mirror all
must-equal), the judgement of synthetic leg digests, the first differing byte, the control
regions, the superblock checks (sbdecode.encode), the quiet test and the fill checks. No socket,
no SPDK."""

import os
import sys
import unittest
import uuid as uuidlib

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import bitmap, loads, model, oracle  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import sbdecode  # noqa: E402  (mirror/test/harness, via dnvlab)

MiB = sz.MiB
RS = sz.REGION_SIZE


class Classes(unittest.TestCase):
    def test_member_clusters(self):
        # store clusters 0-31 metadata (32 MiB), d0 from 32: concat cluster 32 is d0's cluster 0
        rs = [[0, 32], [32, 64], [128, 32]]
        self.assertEqual(oracle.member_clusters(rs, 32 * MiB, 256 * MiB),
                         set(range(0, 64)) | set(range(96, 128)))
        self.assertEqual(oracle.member_clusters(rs, 0, 32 * MiB), set(range(32)))
        self.assertEqual(oracle.member_clusters([[300, 10]], 32 * MiB, 256 * MiB),
                         set(range(268, 278)) & set(range(256)))
        with self.assertRaises(ValueError):
            oracle.member_clusters(rs, MiB // 2, 256 * MiB)

    def test_twin_of_member_regions(self):
        rs = [[0, 32], [40, 3], [100, 1], [287, 1]]
        cl = oracle.member_clusters(rs, 32 * MiB, 256 * MiB)
        regs = bitmap.member_regions(rs, 32 * MiB, 256 * MiB, sz.CLUSTER_SIZE, RS)
        self.assertEqual({k // 8 for k in cl}, regs)

    def test_classify(self):
        self.assertEqual(oracle.classify(model.META, 4), [oracle.MUST] * 4)
        cls = oracle.classify(model.DATA, 32, used={0, 9}, known_regions={3})
        self.assertEqual([k for k, c in enumerate(cls) if c == oracle.MUST],
                         [0, 9] + list(range(24, 32)))

    def test_judge(self):
        classes = [oracle.MUST, oracle.MAY, oracle.MAY, oracle.MUST]
        d = {'a': ['x', 'y', 'p', 'z'], 'b': ['x', 'y', 'q', 'z'], 'c': ['x', 'y', 'q', 'w']}
        mism, may, by_leg = oracle.judge(d, classes)
        self.assertEqual(mism, [(3, {'a': 'z', 'b': 'z', 'c': 'w'})])
        self.assertEqual((may, by_leg), (1, {'a': 1, 'b': 0, 'c': 0}))
        self.assertEqual(oracle.judge({'a': ['x'], 'b': ['x']}, [oracle.MUST]), ([], 0,
                                                                                 {'a': 0,
                                                                                  'b': 0}))

    def test_first_diff(self):
        self.assertEqual(oracle.first_diff({'a': b'abcd', 'b': b'abXd'}), (2, {'a': 99, 'b': 88}))
        self.assertIsNone(oracle.first_diff({'a': b'ab', 'b': b'ab'}))

    def test_controls(self):
        self.assertEqual(oracle.control_problems(5, 7, [7] * 16, {'o': [0] * 16}), [])
        self.assertEqual(len(oracle.control_problems(5, 7, [7] * 15 + [0], {'o': [0] * 16})), 1)
        self.assertEqual(len(oracle.control_problems(5, 7, [7] * 16, {'o': [7] * 16})), 1)
        self.assertEqual(len(oracle.control_problems(5, 7, [], {})), 1)

    def test_interior_hole(self):
        self.assertTrue(oracle.interior_hole([0, 1, 2, 4], 32))
        self.assertFalse(oracle.interior_hole([0, 1, 2, 3], 32))
        self.assertFalse(oracle.interior_hole(list(range(32)), 32))
        self.assertFalse(oracle.interior_hole([], 32))


def sb(array, leg, term, gen, members):
    s = sbdecode.Superblock()
    s.major = 1
    s.array_uuid, s.leg_uuid, s.instance = array, leg, str(uuidlib.UUID(int=9))
    s.term, s.generation = term, gen
    s.block_size, s.region_blocks, s.data_offset_blocks, s.data_blocks = 4096, 2048, 256, 65536
    s.members = list(members) + [(sbdecode.NULL_UUID, sbdecode.EMPTY)] * (4 - len(members))
    return s


def pick_of(*sbs):
    buf = bytearray(8192)
    for s in sbs:
        slot = s.generation % 2
        buf[slot * 4096:(slot + 1) * 4096] = sbdecode.encode(s)
    return sbdecode.pick(bytes(buf))


class Superblocks(unittest.TestCase):
    def setUp(self):
        self.arr = str(uuidlib.UUID(int=1))
        self.u = [str(uuidlib.UUID(int=10 + i)) for i in range(4)]
        H, O = sbdecode.HEALTHY, sbdecode.OUT
        self.mem = [(self.u[0], H), (self.u[1], H), (self.u[2], O)]
        self.st = {'uuid': self.arr, 'term': 3, 'durable_generation': 8}

    def test_clean(self):
        picks = {'a': pick_of(sb(self.arr, self.u[0], 3, 8, self.mem)),
                 'b': pick_of(sb(self.arr, self.u[1], 3, 8, self.mem),
                              sb(self.arr, self.u[1], 3, 7, self.mem))}
        self.assertEqual(oracle.superblock_problems(picks, self.st, {'a': self.u[0],
                                                                     'b': self.u[1]}), [])

    def test_problems(self):
        other = str(uuidlib.UUID(int=2))
        picks = {'a': pick_of(sb(other, self.u[0], 3, 8, self.mem)),
                 'b': pick_of(sb(self.arr, self.u[1], 3, 6, self.mem)),
                 'c': sbdecode.pick(bytes(8192))}
        probs = oracle.superblock_problems(picks, self.st, {'a': self.u[0], 'b': self.u[1],
                                                            'c': self.u[2]})
        self.assertTrue(any('array' in x for x in probs))
        self.assertTrue(any('key (3, 6)' in x for x in probs))
        self.assertTrue(any('no superblock' in x for x in probs))
        self.assertTrue(any('healthy slots' in x for x in probs))

    def test_removed_leg(self):
        R = sbdecode.REMOVED
        good = {'a': pick_of(sb(self.arr, self.u[0], 3, 8, self.mem))}
        own_removed = pick_of(sb(self.arr, self.u[3], 3, 8, self.mem[:2] + [(self.u[3], R)]))
        older = pick_of(sb(self.arr, self.u[3], 3, 5, self.mem))
        newer_member = pick_of(sb(self.arr, self.u[3], 3, 8, self.mem[:2] +
                                  [(self.u[3], sbdecode.HEALTHY)]))
        u = {'a': self.u[0]}
        mem = [(self.u[0], sbdecode.HEALTHY)]
        st = self.st
        good = {'a': pick_of(sb(self.arr, self.u[0], 3, 8, mem))}
        self.assertEqual(oracle.superblock_problems(good, st, u, {'x': own_removed}), [])
        self.assertEqual(oracle.superblock_problems(good, st, u, {'x': older}), [])
        self.assertEqual(len(oracle.superblock_problems(good, st, u, {'x': newer_member})), 1)


class Stray(unittest.TestCase):
    """SPDK v26.09's corrupt_data on a write: the corrupted copy lands at the side's byte 0
    (slot A), the write's own blocks keep their old bytes (scrub (b), (c))."""

    def setUp(self):
        self.arr = str(uuidlib.UUID(int=1))
        self.u = str(uuidlib.UUID(int=10))
        self.mem = [(self.u, sbdecode.HEALTHY)]
        self.block = loads.pattern_block(9, 3000001682)
        self.copy = oracle.corrupted_copy(self.block, 100, 255)

    def raw(self, a, b):
        return bytes(a) + bytes(b)

    def test_corrupted_copy(self):
        self.assertEqual(self.copy[100], self.block[100] ^ 255)
        self.assertEqual(self.copy[:100] + self.copy[101:], self.block[:100] + self.block[101:])

    def test_stray_over_slot_a(self):
        b1 = sbdecode.encode(sb(self.arr, self.u, 1, 1, self.mem))
        self.assertEqual(oracle.stray_problems(self.raw(self.copy, b1), (1, 1), self.copy), [])
        self.assertEqual(oracle.stray_problems(self.raw(self.copy, b1), (1, 1)), [])
        # no stray: slot A still the older superblock
        a0 = sbdecode.encode(sb(self.arr, self.u, 1, 0, self.mem))
        probs = oracle.stray_problems(self.raw(a0, b1), (1, 1), self.copy)
        self.assertEqual(len(probs), 2, probs)
        self.assertIn('still holds a valid superblock (1, 0)', probs[0])
        # the stray took the newest superblock (an even generation lives in slot A)
        probs = oracle.stray_problems(self.raw(self.copy, b1), (1, 2), self.copy)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('newest valid superblock is (1, 1)', probs[0])
        # both slots gone
        probs = oracle.stray_problems(self.raw(self.copy, self.copy), (1, 1))
        self.assertTrue(any('no valid superblock' in x for x in probs), probs)


class Quiet(unittest.TestCase):
    def test_quiet_problems(self):
        a = {'m': {'legs': [{'state': 'healthy'}], 'counters': {'writes': 5}}}
        self.assertEqual(oracle.quiet_problems(a, a), [])
        b = {'m': {'legs': [{'state': 'filling'}], 'resync': {'active': True},
                   'counters': {'writes': 6}}}
        self.assertEqual(len(oracle.quiet_problems(a, b)), 3)


class Fills(unittest.TestCase):
    def rec(self, ranges):
        return {'ranges': ranges, 'member_offset': 32 * MiB, 'member_size': 256 * MiB}

    def copy(self, ranges=None):
        # used clusters: d0 regions 0-7 and 16-19 (store clusters from 32)
        ranges = ranges or [[0, 32], [32, 64], [160, 32]]
        ans = sorted(bitmap.member_regions(ranges, 32 * MiB, 256 * MiB, MiB, RS))
        return {'mode': 'copy', 'answered': ans, 'record': self.rec(ranges), 'copied': len(ans),
                'f3_before': ans, 'f3_after': ans + [8],
                'bytes_new': len(ans) * RS + 40 * MiB, 'bytes_surv_lo': 39 * MiB,
                'bytes_surv_hi': 41 * MiB}

    def test_copy(self):
        fr = self.copy()
        self.assertEqual(fr['answered'], list(range(8)) + [16, 17, 18, 19])
        self.assertEqual(oracle.fill_problems(fr, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(fr, copied=13), model.DATA, 32,
                                                  bytes_check=False)), 1)
        self.assertEqual(oracle.fill_problems(dict(fr, copied=13), model.DATA, 32, exact=False,
                                              bytes_check=False), [])
        # bytes off by a region
        self.assertEqual(len(oracle.fill_problems(dict(fr, bytes_new=fr['bytes_new'] + RS),
                                                  model.DATA, 32)), 1)
        # an answer that is not the map of the responder's own read of F3
        self.assertTrue(oracle.fill_problems(dict(fr, answered=fr['answered'][:-1], copied=11),
                                             model.DATA, 32, bytes_check=False))
        # no interior hole: a set-up problem
        full = [[0, 32], [32, 96]]
        a2 = sorted(bitmap.member_regions(full, 32 * MiB, 256 * MiB, MiB, RS))
        probs = oracle.fill_problems({'mode': 'copy', 'answered': a2, 'record': self.rec(full),
                                      'copied': len(a2)}, model.DATA, 32, bytes_check=False)
        self.assertTrue(any(x.startswith('set-up') for x in probs))

    def test_bytes_from_the_fill_start(self):
        # the window starts at the agent's RPC (bracketed), not at the watch's start: a window
        # from the watch's start passes a copy such as leg_repair's (12 regions; the new leg
        # 45.8 MiB above the survivor's writes after the first poll that saw the fill, 128.7 MiB
        # before it) even with 16 regions of extra bytes on the new leg
        fr = dict(self.copy(), copied=12, bytes_surv_lo=int(80.5 * MiB),
                  bytes_surv_hi=int(81.9 * MiB), bytes_new=12 * RS + 81 * MiB)
        self.assertEqual(oracle.fill_problems(fr, model.DATA, 32), [])
        for extra in (16 * RS, 4 * MiB, -4 * MiB):
            self.assertEqual(len(oracle.fill_problems(
                dict(fr, bytes_new=fr['bytes_new'] + extra), model.DATA, 32)), 1, extra)
        self.assertEqual(oracle.bytes_window(10, 20, slack=2), (8, 22))
        # no bracket of the fill's start: the bytes cannot be checked, which an exact fill
        # names
        probs = oracle.fill_problems(dict(fr, bytes_surv_lo=None), model.DATA, 32)
        self.assertEqual(len(probs), 1)
        self.assertIn('no bytes', probs[0])
        self.assertEqual(oracle.fill_problems(dict(fr, bytes_surv_lo=None), model.DATA, 32,
                                              bytes_check=False), [])

    def test_answer_against_the_labs_own_f3(self):
        # an answer is checked against F3 as the lab read it, not only against the
        # responder's record of its own read
        fr = self.copy()
        # every region answered without a read of F3 (the record has no ranges): the regions
        # F3 never mapped are named
        every = dict(fr, answered=list(range(32)), record={'ranges': None}, copied=32,
                     bytes_new=32 * RS + 40 * MiB)
        probs = oracle.fill_problems(every, model.DATA, 32)
        self.assertTrue(any('does not map after the fill' in x for x in probs), probs)
        # a record consistent with itself, but missing a region F3 held before the request
        short = [[0, 32], [32, 56], [160, 32]]
        a2 = sorted(bitmap.member_regions(short, 32 * MiB, 256 * MiB, MiB, RS))
        miss = dict(fr, answered=a2, record=self.rec(short), copied=len(a2),
                    bytes_new=len(a2) * RS + 40 * MiB)
        probs = oracle.fill_problems(miss, model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('lacks regions [7]', probs[0])
        # not read: not judged
        self.assertEqual(oracle.fill_problems(dict(miss, f3_before=None), model.DATA, 32), [])

    def test_the_agents_answer(self):
        """The CN agent's responder logs how many regions an answer marks, not the set: the set
        is F3 when the lab's reads before and after the fill agree (it must hold as many as the
        agent counted); otherwise the count alone, bounded by the two reads, gives the copy's
        count and the interior hole."""
        fr = self.copy()
        n = len(fr['answered'])
        agent = dict(fr, record={'token': 5, 'regions': n}, answer_count=n,
                     f3_after=fr['answered'])
        self.assertEqual(oracle.fill_problems(agent, model.DATA, 32), [])
        probs = oracle.fill_problems(dict(agent, answer_count=n + 1), model.DATA, 32)
        self.assertEqual(probs, ['copy: the agent answered %d regions, the answer\'s set holds '
                                 '%d' % (n + 1, n)])
        # F3 moved during the fill: the count alone, between the two reads
        moved = dict(agent, answered=None, f3_after=fr['answered'] + [8, 9])
        self.assertEqual(oracle.fill_problems(moved, model.DATA, 32), [])
        self.assertEqual(oracle.fill_problems(dict(moved, answer_count=n + 2, copied=n + 2,
                                                   bytes_new=(n + 2) * RS + 40 * MiB),
                                              model.DATA, 32), [])
        probs = oracle.fill_problems(dict(moved, answer_count=n - 1, copied=n - 1,
                                          bytes_new=(n - 1) * RS + 40 * MiB), model.DATA, 32)
        self.assertEqual(probs, ['copy: the agent answered %d regions, fewer than the %d F3 '
                                 'mapped before the request' % (n - 1, n)])
        probs = oracle.fill_problems(dict(moved, answer_count=n + 3, copied=n + 3,
                                          bytes_new=(n + 3) * RS + 40 * MiB), model.DATA, 32)
        self.assertEqual(probs, ['copy: the agent answered %d regions, more than the %d F3 maps '
                                 'after the fill' % (n + 3, n + 2)])
        # the copy's count is the answer's
        probs = oracle.fill_problems(dict(moved, copied=n + 1), model.DATA, 32,
                                     bytes_check=False)
        self.assertEqual(probs, ['copy fill of 1 leg(s): %d regions copied, the answer marks %d'
                                 % (n + 1, n)])
        # no interior hole between the reads: a set-up problem
        whole = dict(moved, f3_before=list(range(12)), f3_after=list(range(12)), answer_count=12,
                     copied=12)
        probs = oracle.fill_problems(whole, model.DATA, 32, bytes_check=False)
        self.assertTrue(any(x.startswith('set-up') for x in probs), probs)
        # a metadata copy answers every region
        meta = {'mode': 'copy', 'answered': None, 'answer_count': 4, 'copied': 4}
        self.assertEqual(oracle.fill_problems(meta, model.META, 4, bytes_check=False), [])
        self.assertEqual(len(oracle.fill_problems(dict(meta, answer_count=3), model.META, 4,
                                                  bytes_check=False)), 2)
        # no answer at all
        self.assertEqual(oracle.fill_problems({'mode': 'copy', 'copied': 4}, model.DATA, 32,
                                              bytes_check=False),
                         ['copy fill: no answer of the data bitmap was recorded'])

    def test_interior_hole_between(self):
        f = oracle.interior_hole_between
        self.assertTrue(f([0, 4], [0, 4, 9], 3, 32))
        self.assertFalse(f([0, 1, 2], [0, 1, 2], 3, 32))
        self.assertFalse(f([0, 4], [0, 1, 2, 3, 4], 5, 32))   # F3 after fills the hole
        self.assertFalse(f([0, 4], [0, 4], 32, 32))           # every region
        self.assertFalse(f(None, [0, 4], 2, 32))
        self.assertFalse(f([], [0, 4], 2, 32))

    def test_answers_count(self):
        self.assertEqual(oracle.answers_count([4], 2), {8})
        self.assertEqual(oracle.answers_count([3, 4], 2), {7})
        self.assertEqual(oracle.answers_count([3, 4], 3), {10, 11})
        self.assertEqual(oracle.answers_count([3, 4, 5], 2), set())
        self.assertEqual(oracle.answers_count([], 2), set())

    def test_metadata_copy(self):
        fr = {'mode': 'copy', 'answered': [0, 1, 2, 3], 'record': {'ranges': None}, 'copied': 4}
        self.assertEqual(oracle.fill_problems(fr, model.META, 4, bytes_check=False), [])
        self.assertEqual(len(oracle.fill_problems(dict(fr, answered=[0, 1]), model.META, 4,
                                                  bytes_check=False)), 2)

    def test_compare(self):
        ranges = [[0, 32], [32, 16], [96, 8]]
        ans = [0, 1, 8]
        fr = {'mode': 'compare', 'answered': ans, 'record': self.rec(ranges), 'compared': 3,
              'f3_before': ans, 'f3_after': ans,
              'bytes_new': MiB, 'bytes_surv_lo': MiB, 'bytes_surv_hi': MiB}
        self.assertEqual(oracle.fill_problems(fr, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(fr, bytes_new=4 * RS), model.DATA, 32)),
                         1)
        # a data compare must skip too (an interior hole), as a copy must
        full = [[0, 32], [32, 72]]
        a2 = sorted(bitmap.member_regions(full, 32 * MiB, 256 * MiB, MiB, RS))
        probs = oracle.fill_problems(dict(fr, answered=a2, record=self.rec(full),
                                          compared=len(a2), f3_before=a2, f3_after=a2),
                                     model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertTrue(probs[0].startswith('set-up'))
        # two legs compared together: each fill counts its regions, no bytes check
        two = dict(fr, compared=6, legs=2, bytes_new=10 * RS)
        self.assertEqual(oracle.fill_problems(two, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(two, compared=3), model.DATA, 32)), 1)
        # two legs, two answers (F3 changed between them): each fill compared its own
        sizes = dict(two, answered=[0, 1, 2, 8], answer_sizes=[3, 4], compared=7,
                     record=self.rec([[0, 32], [32, 24], [96, 8]]),
                     f3_after=[0, 1, 2, 8])
        self.assertEqual(oracle.fill_problems(sizes, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(sizes, compared=8), model.DATA, 32)), 1)
        # one answer for both: each leg compares its regions
        self.assertEqual(oracle.fill_problems(dict(two, answer_sizes=[3]), model.DATA, 32), [])

    def test_catchup(self):
        cu = {'mode': 'catchup', 'copied': 8, 'missed_before': 8, 'missed_pre': 8, 'total0': 8,
              'bytes_new': 8 * RS + MiB, 'bytes_surv_lo': MiB, 'bytes_surv_hi': MiB}
        self.assertEqual(oracle.fill_problems(cu, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(cu, copied=7, total0=7,
                                                       bytes_new=7 * RS + MiB),
                                                  model.DATA, 32)), 2)
        self.assertEqual(oracle.fill_problems(dict(cu, missed_before='unknown'), model.DATA, 32),
                         [])
        self.assertTrue(oracle.fill_problems({'mode': None}, model.DATA, 32))
        # a catch-up that copies more than it missed, every region at worst, fails (a bound by
        # the whole mirror alone would pass it)
        every = dict(cu, copied=32, total0=32, bytes_new=32 * RS + MiB)
        probs = oracle.fill_problems(every, model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('it missed 8 right before its re-add', probs[0])
        # one region a write touched between the reading and the re-add: allowed
        self.assertEqual(oracle.fill_problems(dict(cu, copied=9, total0=9,
                                                   bytes_new=9 * RS + MiB), model.DATA, 32), [])
        # the counter against the fill's own total
        self.assertEqual(len(oracle.fill_problems(dict(cu, total0=9), model.DATA, 32)), 1)
        # no reading right before the re-add: named for an exact fill, not for another
        self.assertEqual(len(oracle.fill_problems(dict(cu, missed_pre=None), model.DATA, 32)), 1)
        self.assertEqual(oracle.fill_problems(dict(every, missed_pre=None), model.DATA, 32,
                                              exact=False, bytes_check=False), [])

    def restarted(self, **kw):
        """leg_deadline (e) with its fill started twice: the first re-add's fill fails at its first
        write (it copies nothing), the third leg step after it re-adds the leg, whose catch-up
        copies its 12 regions; dn3's listener dropped before."""
        starts = [{'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': 12, 'copied': 0,
                   'compared': 0, 'equalized': 0},
                  {'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': 12, 'copied': 12,
                   'compared': 0, 'equalized': 0}]
        fr = {'mode': 'catchup', 'copied': 12, 'missed_before': 12, 'missed_pre': 12,
              'total0': 12, 'bytes_new': 12 * RS + 400 * MiB, 'bytes_surv_lo': 399 * MiB,
              'bytes_surv_hi': 401 * MiB, 'restarts': 1, 'starts': starts,
              'last': {'copied': 12, 'compared': 0, 'equalized': 0},
              'restart_fault': {'event': 'fault', 'kind': 'drop', 'node': 'dn3', 'mono': 1.0}}
        fr.update(kw)
        return fr

    def test_restarted(self):
        cu = self.restarted()
        self.assertEqual(oracle.fill_problems(cu, model.DATA, 32), [])
        # the window from the first start held the survivor's writes while the leg was out
        probs = oracle.fill_problems(dict(cu, bytes_surv_lo=773 * MiB, bytes_surv_hi=776 * MiB),
                                     model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('catch-up: new leg bytes', probs[0])
        # no counters before the last start: named
        probs = oracle.fill_problems(dict(cu, last={'copied': None, 'compared': None}),
                                     model.DATA, 32)
        self.assertTrue(any('no counters' in x for x in probs), probs)
        # the last start off by more than one region: the missed bound, the total, the bytes
        probs = oracle.fill_problems(dict(cu, copied=14, last=dict(cu['last'], copied=14)),
                                     model.DATA, 32)
        self.assertEqual(len(probs), 3, probs)
        # what the leg missed when watched is checked against the watch's count
        st = [dict(cu['starts'][0], missed_pre=11), dict(cu['starts'][1], missed_pre=11,
                                                         copied=11)]
        probs = oracle.fill_problems(dict(cu, copied=11, missed_before=12, starts=st,
                                          last=dict(cu['last'], copied=11), missed_pre=11,
                                          total0=11, bytes_new=11 * RS + 400 * MiB),
                                     model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('it missed 12 when watched', probs[0])

    def test_restart_states_and_fault(self):
        cu = self.restarted()
        # a later start that found the slot anything its RPC does not expect: named
        for state in ('filling', 'healthy', 'unread', 'removed', 'empty'):
            st = [cu['starts'][0], dict(cu['starts'][1], state_pre=state)]
            probs = oracle.fill_problems(dict(cu, starts=st), model.DATA, 32)
            self.assertEqual(len(probs), 1, (state, probs))
            self.assertIn('want out or None', probs[0])
        st = [cu['starts'][0], dict(cu['starts'][1], state_pre=None)]
        self.assertEqual(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32), [])
        # an add right after the agent's own remove may find the slot removed or empty
        for event in ('leg_add', 'lineage_wiped'):
            for state in ('removed', 'empty', None, 'out'):
                st = [cu['starts'][0], dict(cu['starts'][1], event=event, state_pre=state)]
                self.assertEqual(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32), [],
                                 (event, state))
        st = [cu['starts'][0], dict(cu['starts'][1], event='leg_replace', state_pre='removed')]
        self.assertEqual(len(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32)), 1)
        # the starts recorded must match the count
        self.assertEqual(len(oracle.fill_problems(dict(cu, starts=cu['starts'][:1]),
                                                  model.DATA, 32)), 1)
        # no fault the worker made on the new leg's DN before the last start: named for a fill
        # no fault was declared to hit, not for another
        probs = oracle.fill_problems(dict(cu, restart_fault=None), model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('no fault the worker made', probs[0])
        self.assertEqual(oracle.fill_problems(dict(cu, restart_fault=None), model.DATA, 32,
                                              exact=False), [])
        # nor is a later start's slot excused by exact=False
        st = [cu['starts'][0], dict(cu['starts'][1], state_pre='healthy')]
        self.assertEqual(len(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32,
                                                  exact=False)), 1)

    def test_earlier_starts(self):
        cu = self.restarted()
        # the first start copied 3 regions of its 12 before it failed: allowed; the fill's
        # checks take the last start's 12, what the leg missed when watched the watch's 15
        st = [dict(cu['starts'][0], copied=3), cu['starts'][1]]
        self.assertEqual(oracle.fill_problems(dict(cu, copied=15, starts=st), model.DATA, 32),
                         [])
        self.assertEqual(oracle.fill_problems(dict(cu, copied=15, starts=st, missed_before=15),
                                              model.DATA, 32), [])
        # an earlier start that copied more than it missed, the whole mirror at worst
        for c in (14, 32):
            st = [dict(cu['starts'][0], copied=c), cu['starts'][1]]
            probs = oracle.fill_problems(dict(cu, copied=c + 12, starts=st), model.DATA, 32)
            self.assertTrue(any('fill start 1 of 2 (it failed) copied %d' % c in x
                                for x in probs), (c, probs))
        st = [dict(cu['starts'][0], copied=13), cu['starts'][1]]   # one region more: allowed
        self.assertEqual(oracle.fill_problems(dict(cu, copied=25, starts=st), model.DATA, 32),
                         [])
        # an earlier start with no counters around it: named
        st = [dict(cu['starts'][0], copied=None), cu['starts'][1]]
        probs = oracle.fill_problems(dict(cu, starts=st), model.DATA, 32)
        self.assertTrue(any('no counters read around it' in x for x in probs), probs)
        # not judged for a fill a fault was declared to hit
        st = [dict(cu['starts'][0], copied=14), cu['starts'][1]]
        self.assertEqual(oracle.fill_problems(dict(cu, copied=26, starts=st), model.DATA, 32,
                                              exact=False, bytes_check=False), [])
        # the passes' bound is the watch's, as for a fill started once: a first start that
        # copied 21 (less than its 32 missed) and a full second one fail only that bound
        st = [dict(cu['starts'][0], copied=21, missed_pre=32),
              dict(cu['starts'][1], copied=32, missed_pre=32)]
        probs = oracle.fill_problems(dict(cu, copied=53, starts=st, missed_pre=32, total0=32,
                                          last=dict(cu['last'], copied=32),
                                          bytes_new=32 * RS + 400 * MiB), model.DATA, 32)
        self.assertEqual(probs, ['catch-up copied 53 regions of 32'])
        # three starts: the middle one judged by its own missed count
        st = [cu['starts'][0], dict(cu['starts'][0], missed_pre=4, copied=6), cu['starts'][1]]
        probs = oracle.fill_problems(dict(cu, restarts=2, copied=18, starts=st), model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('fill start 2 of 3 (it failed) copied 6', probs[0])

    def test_restarted_copy_and_compare(self):
        # a copy started again (a replace or an add after the agent's remove: no slot before
        # it): its count is the last start's, against the last answer; an earlier start copied
        # at most the largest answer
        fr = self.copy()
        n = len(fr['answered'])
        starts = [{'event': 'leg_replace', 'state_pre': None, 'missed_pre': None, 'copied': 3,
                   'compared': 0, 'equalized': 0},
                  {'event': 'leg_add', 'state_pre': None, 'missed_pre': None, 'copied': n,
                   'compared': 0, 'equalized': 0}]
        rc = dict(fr, copied=n + 3, restarts=1, starts=starts, answer_sizes=[n, n],
                  last={'copied': n, 'compared': 0, 'equalized': 0},
                  restart_fault={'event': 'fault', 'kind': 'kill', 'node': 'dn4', 'mono': 1.0})
        self.assertEqual(oracle.fill_problems(rc, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(rc, last=dict(rc['last'], copied=n + 1)),
                                                  model.DATA, 32)), 2)  # the count, the bytes
        st = [dict(starts[0], copied=n + 1), starts[1]]
        self.assertEqual(len(oracle.fill_problems(dict(rc, starts=st, copied=2 * n + 1),
                                                  model.DATA, 32)), 1)
        # a compare re-add started again: its count is the last start's compared
        ranges = [[0, 32], [32, 16], [96, 8]]
        cmp_ = {'mode': 'compare', 'answered': [0, 1, 8], 'record': self.rec(ranges),
                'compared': 5, 'f3_before': [0, 1, 8], 'f3_after': [0, 1, 8], 'bytes_new': MiB,
                'bytes_surv_lo': MiB, 'bytes_surv_hi': MiB, 'restarts': 1, 'answer_sizes': [3, 3],
                'starts': [{'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': None,
                            'copied': 0, 'compared': 2, 'equalized': 0},
                           {'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': None,
                            'copied': 0, 'compared': 3, 'equalized': 0}],
                'last': {'copied': 0, 'compared': 3, 'equalized': 0},
                'restart_fault': {'event': 'restart', 'node': 'dn2', 'mono': 1.0}}
        self.assertEqual(oracle.fill_problems(cmp_, model.DATA, 32), [])
        self.assertEqual(len(oracle.fill_problems(dict(cmp_, last=dict(cmp_['last'], compared=5)),
                                                  model.DATA, 32)), 1)
        st = [dict(cmp_['starts'][0], compared=4), cmp_['starts'][1]]
        self.assertEqual(len(oracle.fill_problems(dict(cmp_, starts=st), model.DATA, 32)), 1)

    def test_restart_rules_pinned(self):
        cu = self.restarted()
        # a replace started again finds no slot (legs.plan replaces only then)
        st = [dict(cu['starts'][0], event='leg_replace', state_pre=None),
              dict(cu['starts'][1], event='leg_replace', state_pre=None)]
        self.assertEqual(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32), [])
        # a reading that failed is refused before every kind of later start
        for event in oracle.RESTART_STATES:
            st = [cu['starts'][0], dict(cu['starts'][1], event=event, state_pre='unread')]
            probs = oracle.fill_problems(dict(cu, starts=st), model.DATA, 32)
            self.assertEqual(len(probs), 1, (event, probs))
            self.assertIn('found the slot unread', probs[0])
        # the first start's own slot is not judged (it is the watch's start)
        for state in ('filling', 'unread', 'healthy'):
            st = [dict(cu['starts'][0], state_pre=state), cu['starts'][1]]
            self.assertEqual(oracle.fill_problems(dict(cu, starts=st), model.DATA, 32), [],
                             state)
        # no counters before the last start: named with exact and without
        for exact in (True, False):
            probs = oracle.fill_problems(dict(cu, last=None), model.DATA, 32, exact=exact,
                                         bytes_check=False)
            self.assertTrue(any('no counters read right before its last start' in x
                                for x in probs), (exact, probs))
        # an earlier start compares at most the largest answer, whatever it missed
        st = [dict(cu['starts'][0], compared=1), cu['starts'][1]]
        probs = oracle.fill_problems(dict(cu, starts=st), model.DATA, 32)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('copied 0 and compared 1 regions, at most 13 and 0', probs[0])
        # ... and copies at most what it missed or the largest answer, the larger of the two
        fr = self.copy()
        n = len(fr['answered'])
        starts = [{'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': 2, 'copied': n,
                   'compared': 0, 'equalized': 0},
                  {'event': 'leg_add', 'state_pre': 'removed', 'missed_pre': None,
                   'copied': n, 'compared': 0, 'equalized': 0}]
        rc = dict(fr, copied=2 * n, restarts=1, starts=starts, answer_sizes=[n, n],
                  last={'copied': n, 'compared': 0, 'equalized': 0},
                  restart_fault={'event': 'restart', 'node': 'dn4', 'mono': 1.0})
        self.assertEqual(oracle.fill_problems(rc, model.DATA, 32), [])

    def test_restart_of_two_legs(self):
        # a fill of two legs keeps the watch's counts: done() reads no restart for it, and the
        # oracle judges none (even a malformed one)
        cu = self.restarted()
        st = [cu['starts'][0], dict(cu['starts'][1], state_pre='filling')]
        two = dict(cu, legs=2, copied=24, missed_before=12, missed_pre=None, total0=None,
                   starts=st, restart_fault=None)
        self.assertEqual(oracle.fill_problems(two, model.DATA, 32), [])

if __name__ == '__main__':
    unittest.main()
