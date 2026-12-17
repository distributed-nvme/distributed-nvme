# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows_m6's pure parts: each case's World (dn4 for the 3-leg cases,
none for the forced starts), the allow() of a dead DN's fence rows, the region of P-40's held
cluster in an answer and before it, the controls' order, the repair's RPC order, the
AllocWriter's budgets, the cases' timing constants and the bounds that follow the pool's lease
and leg deadline. No socket, no SPDK."""

import os
import sys
import types
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import flows_m6, names  # noqa: E402
from dnvlab import rpc as lrpc  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

MiB = sz.MiB


class Topology(unittest.TestCase):
    def test_worlds(self):
        self.assertEqual(set(flows_m6.M6_WORLD), set(flows_m6.M6_FLOWS))
        for n in flows_m6.M6_FLOWS:
            want = n not in ('md_forced_start', 'data_forced_start')
            self.assertEqual(flows_m6.M6_WORLD[n], {'dn4': want}, n)
        self.assertEqual(len(flows_m6.M6_FLOWS), 9)

    def test_sizes(self):
        # max_data_groups 31 gives a 32 MiB metadata mirror (4 regions) at metadata ratio 100,
        # which the leg-operation cases' pool keeps; the lab's default ratio would make it one
        # region of 8 MiB
        self.assertEqual(flows_m6.M6_RATIO, 100)
        s = sz.SliceSizes(256 * MiB, flows_m6.MAX_DG, flows_m6.M6_RATIO)
        self.assertEqual((s.md_size, s.md_regions, s.data_regions), (32 * MiB, 4, 32))
        self.assertEqual((s.md_len, s.md_side_mib, s.data_side_mib), (8188, 33, 257))
        dflt = sz.SliceSizes(256 * MiB, flows_m6.MAX_DG)
        self.assertEqual((dflt.md_size, dflt.md_regions), (8 * MiB, 1))
        # the hole layout fits the volumes in the data mirror
        used = flows_m6.V1_MIB + flows_m6.V3_MIB + flows_m6.V4_MIB + flows_m6.VK_MIB
        self.assertLess(used, 256)
        self.assertLess(flows_m6.AW_MAX_REPLACE * MiB, flows_m6.V4_MIB * MiB)

    def test_alloc_budgets(self):
        # every case's AllocWriter quotas fit its budget
        f, m = flows_m6.AW_FAULT, flows_m6.AW_FILL
        uses = {'md_leg_fail_readd': 3 * f, 'data_leg_fail_readd': 2 * f, 'leg_deadline': 2 * f,
                'md_leg_replace': m, 'leg_repair': m, 'md_forced_start': f,
                'data_forced_start': f}
        for case, n in uses.items():
            self.assertLessEqual(n, flows_m6.AW_MAX, case)
        # data_leg_replace: c*, its whole budget and v3's two rewrites end before region 15
        cpr = sz.REGION_SIZE // sz.CLUSTER_SIZE
        self.assertLess(8 * cpr + 1 + flows_m6.AW_MAX_REPLACE + 2, 15 * cpr)

    def test_timers(self):
        old = types.SimpleNamespace(lease_ms=10000, deadline_ms=3000)   # the mirror's fallback
        new = types.SimpleNamespace(lease_ms=4000, deadline_ms=2000)
        # P-40's held write: below the pool's leg deadline (2.5 s at 3 s, 1.5 s at 2 s), and
        # still pending at the case's check 0.5 s after it was sent
        self.assertEqual(flows_m6.p40_hold_us(old), 2500000)
        self.assertEqual(flows_m6.p40_hold_us(new), 1500000)
        for p in (old, new):
            self.assertLess(flows_m6.p40_hold_us(p), p.deadline_ms * 1000)
            self.assertGreater(flows_m6.p40_hold_us(p), 500000)
        self.assertLess(flows_m6.CUT_S, 2.0)                     # P-15: 1 s, not 2 s
        self.assertLess(flows_m6.CUT_S * 1000, new.deadline_ms)  # (c): below the deadline
        self.assertGreater(flows_m6.LISTENER_GONE_S, 30.0 + 1.0)  # past ctrlr_loss_timeout
        self.assertLess(flows_m6.DN_BACK_S, 30.0)
        # the forced starts' (b): the watch's bound, at both sets of timers
        self.assertEqual(flows_m6.lease_loss_bound_s(old), 10.0 + 3.0 + 3.0 + 30.0)
        self.assertEqual(flows_m6.lease_loss_bound_s(new), 4.0 + 2.0 + 3.0 + 30.0)


class Helpers(unittest.TestCase):
    def test_fence_errors(self):
        allow = flows_m6.fence_errors('dn 0000000000000003')
        self.assertTrue(allow({'object': 'leg 000000000000000c fence', 'status': 'error',
                               'text': 'dn 0000000000000003: unreachable'}))
        self.assertFalse(allow({'object': 'leg 000000000000000c fence', 'status': 'error',
                                'text': 'dn 0000000000000001: refused'}))
        self.assertFalse(allow({'object': 'mirror', 'status': 'error',
                                'text': 'dn 0000000000000003'}))

    def test_c_star_region(self):
        class C:
            class p:
                region_size = sz.REGION_SIZE
        ans = {'ranges': [[0, 97]], 'member_offset': 32 * MiB, 'member_size': 256 * MiB,
               'region_set': [0, 1, 2, 3, 4, 5, 6, 7, 8]}
        # store cluster 96 = data cluster 64 = d0's region 8
        self.assertTrue(flows_m6.c_star_region_in(C, 96, ans))
        self.assertFalse(flows_m6.c_star_region_in(C, 96, dict(ans, region_set=[0])))
        self.assertFalse(flows_m6.c_star_region_in(C, 96, {}))

    def test_region_held(self):
        # d0 from store cluster 32 (32 MiB), 256 MiB; data regions 0-7 and 16-19 used
        ranges = [[0, 32], [32, 64], [160, 32]]
        args = (32 * MiB, 256 * MiB, sz.CLUSTER_SIZE, sz.REGION_SIZE)
        self.assertEqual(flows_m6.region_held(ranges, args[0], args[1], 96, *args[2:]),
                         (8, False))                # the hole's first cluster
        self.assertEqual(flows_m6.region_held(ranges, args[0], args[1], 40, *args[2:]),
                         (1, True))
        self.assertEqual(flows_m6.region_held(ranges + [[100, 1]], args[0], args[1], 96,
                                              *args[2:]), (8, True))
        self.assertEqual(flows_m6.region_held(ranges, args[0], args[1], 3, *args[2:]),
                         (None, False))             # a metadata cluster

    def test_answered_regions(self):
        # every answer of a watch: the regions each held (each was copied or compared on every
        # leg that filled); one answer: its regions
        self.assertEqual(flows_m6.answered_regions({'answered': [0, 1, 8]}), {0, 1, 8})
        self.assertEqual(flows_m6.answered_regions({'answered': [0, 1, 2, 8],
                                                    'answer_sets': [[0, 1, 8], [0, 1, 2, 8]]}),
                         {0, 1, 8})
        self.assertEqual(flows_m6.answered_regions({'answered': None}), set())

    def test_pick_controls(self):
        used = set(range(8)) | {16, 17, 18, 19}
        # the highest free regions first: the lowest free is where the next allocation goes
        self.assertEqual(flows_m6.pick_controls(32, [], used, 2), [31, 30])
        self.assertEqual(flows_m6.pick_controls(32, [31], used, 2, prefer=(15, 20)), [15, 20])
        self.assertEqual(flows_m6.pick_controls(32, [30], used | {15}, 2, prefer=(15, 20)),
                         [20, 31])
        self.assertEqual(flows_m6.pick_controls(4, [0, 1], {2, 3}, 2), [])

    def test_repair_order(self):
        def rec(seq, method, error=None, actor=lrpc.AGENT, **params):
            return {'seq': seq, 'method': method, 'actor': actor, 'error': error,
                    'params': dict(name='m', **params)}
        recs = [rec(1, 'dnv_mirror_remove_leg', leg='UC'),                # C's stale slot
                rec(2, 'dnv_mirror_add_leg', bdev='bC', wipe=True),
                rec(3, 'dnv_mirror_remove_leg', leg='uB1', error={'code': -16}),
                rec(4, 'dnv_mirror_remove_leg', leg='UB1'),
                rec(5, 'dnv_mirror_add_leg', bdev='bC', actor=lrpc.TEST),
                rec(6, 'dnv_mirror_remove_leg', leg='bB1')]
        recs[-1]['params']['name'] = 'other'            # another mirror
        self.assertEqual(flows_m6.repair_order(recs, 'm', 'bC', ('ub1', None, 'bB1')),
                         ([2], [4]))
        self.assertEqual(flows_m6.repair_order(recs, 'm', 'bC', ('nobody',)), ([2], []))

    def test_dn_label(self):
        class R:
            @staticmethod
            def dn(name):
                class D:
                    id = 3
                return D

        class C:
            r = R
        self.assertEqual(flows_m6.dn_hex(C, 'dn3'), 'dn %s' % names.hex16(3))


if __name__ == '__main__':
    unittest.main()
