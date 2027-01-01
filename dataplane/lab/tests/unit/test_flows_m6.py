# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows_m6's pure parts: each case's World (dn4 for the 3-leg cases,
none for the forced starts), the allow() of a dead DN's legs' rows, the region of data_leg_replace (a)'s held
cluster in an answer (by the answer's time) and before it, a refused start's missing legs, the
controls' order, the repair's RPC order, the forced start's answers, the starts of
leg_repair_restart's takeover, the AllocWriter's budgets, the cases' timing constants and the
bounds that follow the pool's lease and leg deadline. No socket, no SPDK."""

import json
import os
import sys
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import flows_m6  # noqa: E402
from dnvlab import rpc as lrpc  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

MiB = sz.MiB


class Topology(unittest.TestCase):
    def test_worlds(self):
        self.assertEqual(set(flows_m6.M6_WORLD), set(flows_m6.M6_FLOWS))
        for n in flows_m6.M6_FLOWS:
            want = n not in ('md_forced_start', 'data_forced_start')
            self.assertEqual(flows_m6.M6_WORLD[n], {'dn4': want}, n)
        self.assertEqual(len(flows_m6.M6_FLOWS), 10)
        i = flows_m6.M6_FLOWS.index('leg_repair')
        self.assertEqual(flows_m6.M6_FLOWS[i + 1], 'leg_repair_restart')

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
                'md_leg_replace': m, 'leg_repair': m, 'leg_repair_restart': m,
                'md_forced_start': f,
                'data_forced_start': f}
        for case, n in uses.items():
            self.assertLessEqual(n, flows_m6.AW_MAX, case)
        # data_leg_replace: c*, its whole budget and v3's two rewrites end before region 15
        cpr = sz.REGION_SIZE // sz.CLUSTER_SIZE
        self.assertLess(8 * cpr + 1 + flows_m6.AW_MAX_REPLACE + 2, 15 * cpr)

    def test_timers(self):
        old = types.SimpleNamespace(lease_ms=10000, deadline_ms=3000)   # the mirror's fallback
        new = types.SimpleNamespace(lease_ms=4000, deadline_ms=2000)
        # data_leg_replace (a)'s held write: below the pool's leg deadline (2.5 s at 3 s, 1.5 s at 2 s), and
        # still pending at the case's check 0.5 s after it was sent
        self.assertEqual(flows_m6.p40_hold_us(old), 2500000)
        self.assertEqual(flows_m6.p40_hold_us(new), 1500000)
        for p in (old, new):
            self.assertLess(flows_m6.p40_hold_us(p), p.deadline_ms * 1000)
            self.assertGreater(flows_m6.p40_hold_us(p), 500000)
        self.assertLess(flows_m6.CUT_S, 2.0)                     # the short cut: 1 s, not 2 s
        self.assertLess(flows_m6.CUT_S * 1000, new.deadline_ms)  # (c): below the deadline
        self.assertGreater(flows_m6.LISTENER_GONE_S, 30.0 + 1.0)  # past ctrlr_loss_timeout
        self.assertLess(flows_m6.DN_BACK_S, 30.0)
        # the forced starts' (b): the watch's bound, at both sets of timers
        self.assertEqual(flows_m6.lease_loss_bound_s(old), 10.0 + 3.0 + 3.0 + 30.0)
        self.assertEqual(flows_m6.lease_loss_bound_s(new), 4.0 + 2.0 + 3.0 + 30.0)


class Helpers(unittest.TestCase):
    def test_fence_errors(self):
        """The rows of the legs on a DN that is down (their ids), error or pending; no other
        leg's, no other field's, no ok row."""
        allow = flows_m6.fence_errors(frozenset([0xc, 0xd]), frozenset([0x10]))
        leg = {'object': 'dnv-x-c9', 'field': 'leg_id_to_leg', 'status': 'error', 'text': 'x'}
        self.assertTrue(allow(dict(leg, ids=(0xc,))))
        self.assertTrue(allow(dict(leg, ids=(0x10,), status='pending')))
        self.assertFalse(allow(dict(leg, ids=(0xe,))))
        self.assertFalse(allow(dict(leg, ids=(0xc,), status='ok')))
        self.assertFalse(allow(dict(leg, ids=(0xc,), field='grp_id_to_mirror')))
        self.assertFalse(allow(dict(leg, ids=())))

    def test_c_star_region(self):
        """The CN agent answers from F3 read at the answer: an answer from the time F3 listed
        c* on (with regions) holds its region; one before it, or none, does not."""
        ans = {'token': 7, 'regions': 9, 'region_count': 32, 'how': 'used', 'mono': 105.0}
        self.assertTrue(flows_m6.c_star_region_in(None, 96, ans, 104.5))
        self.assertTrue(flows_m6.c_star_region_in(None, 96, ans, 105.0))
        self.assertFalse(flows_m6.c_star_region_in(None, 96, ans, 105.5))
        self.assertFalse(flows_m6.c_star_region_in(None, 96, dict(ans, regions=0), 104.0))
        self.assertFalse(flows_m6.c_star_region_in(None, 96, {}, 104.0))

    def test_parse_missing_and_same_hex(self):
        u1, u2 = '0123abcd-0000-1111-2222-333344445555', 'FFFFFFFF-0000-1111-2222-333344445555'
        msg = 'dnv_mirror_start: healthy legs missing: %s, %s (code -11)' % (u1, u2)
        self.assertEqual(flows_m6.parse_missing(msg), [u1, u2.lower()])
        self.assertEqual(flows_m6.parse_missing('refused (code -5)'), [])
        self.assertTrue(flows_m6.same_hex(u2.lower(), u2.replace('-', '')))
        self.assertFalse(flows_m6.same_hex(u1, None))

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

    def test_rpc_answers_order(self):
        """rpc_answers numbers a call by its place in the agent's whole log since the mark, so
        seqs of two methods compare as the order of the calls (one remove, then one add, each
        the first of its method; then an add that comes before a remove)."""
        def tgt(method, **params):
            return {'msg': 'tgt rpc', 'method': method, 'params': dict(name='m', **params),
                    'duration_ms': 1, 'time': '2026-12-19T10:00:00.000Z'}
        log = [tgt('dnv_mirror_set_mode', mode='x'),
               tgt('dnv_mirror_remove_leg', leg='UB1'),
               {'msg': 'cn timeline', 'event': 'leg_add'},
               tgt('dnv_mirror_add_leg', bdev='bC'),
               tgt('bdev_nvme_detach_controller', ctrlr='c'),
               tgt('dnv_mirror_add_leg', bdev='bD'),
               tgt('dnv_mirror_remove_leg', leg='UC')]
        w = types.SimpleNamespace(agent_records=lambda node, since: [dict(x) for x in log])
        rms = flows_m6.rpc_answers(w, 'cn_a', 0, 'dnv_mirror_remove_leg')
        ads = flows_m6.rpc_answers(w, 'cn_a', 0, 'dnv_mirror_add_leg')
        self.assertEqual([x['seq'] for x in rms], [1, 5])
        self.assertEqual([x['seq'] for x in ads], [2, 4])
        self.assertEqual({x['actor'] for x in rms + ads}, {lrpc.AGENT})
        # leg_repair's check: the dead leg removed before the new one added
        self.assertLess(rms[0]['seq'], ads[0]['seq'])
        # _forced_b's "add, then remove" check through repair_order: C added before B1 removed
        adds, removes = flows_m6.repair_order(ads + rms, 'm', 'bD', ('uc',))
        self.assertEqual((adds, removes), ([4], [5]))
        self.assertLess(max(adds), min(removes))
        adds, removes = flows_m6.repair_order(ads + rms, 'm', 'bC', ('ub1',))
        self.assertFalse(max(adds) < min(removes))      # B1 went before C came: refused

    def test_forced_start_answers(self):
        """The forced start's answer of the forced-start case's part (b): the calls with force
        true, the confirmation's dry run left out, params logged as an object or as JSON
        text; a dry run alone is no forced start."""
        def rec(method='dnv_mirror_start', error=None, text=False, **params):
            prm = dict(name='m', legs=['bA'], term=3, **params)
            x = {'method': method, 'actor': lrpc.AGENT,
                 'params': json.dumps(prm) if text else prm}
            if error:
                x['error'] = {'message': 'dnv_mirror_start: %s' % error, 'code': -5}
            return x
        dry = rec(force=True, dry_run=True)
        refused = rec(force=True, error='start refused')
        started = rec(force=True, text=True)
        recs = [rec(), dry, refused, rec('dnv_mirror_add_leg', force=True), started]
        self.assertEqual(flows_m6.forced_start_answers(recs), [refused, started])
        self.assertEqual(flows_m6.forced_start_answers([rec(), dry]), [])
        self.assertEqual(flows_m6.forced_start_answers(
            [rec(force=True, dry_run=True, text=True)]), [])

    def test_restart_starts(self):
        """leg_repair_restart's reading of the takeover's starts: the calls of one mirror at
        one term, dry runs left out; one refused as removed naming the old leg, the last given
        two legs and answered."""
        def rec(legs, error=None, name='m', term=7, **kw):
            x = {'method': 'dnv_mirror_start', 'actor': lrpc.AGENT,
                 'params': dict(name=name, legs=list(legs), term=term, **kw)}
            if error:
                x['error'] = {'message': 'dnv_mirror_start: nothing written: %s (code %d)'
                              % error, 'code': error[1]}
            return x
        unread = ('start refused: leg unreadable (read error, no valid superblock, or newer '
                  'major version): leg bY', -5)
        removed = ('start refused: leg was removed from the array: leg bX', -2)
        recs = [rec(['bA', 'bB', 'bX', 'bY'], name='m', term=6),            # another term
                rec(['bA', 'bB', 'bX', 'bY'], unread),
                rec(['bA', 'bB', 'bX'], removed),
                rec(['bA', 'bB', 'bX'], removed, name='n'),                 # another mirror
                rec(['bA', 'bB'], dry_run=True),                            # a dry run
                rec(['bA', 'bB'])]
        got = flows_m6.term_starts(recs, 'm', 7)
        self.assertEqual(got, [(['bA', 'bB', 'bX', 'bY'], -5, unread[0]),
                               (['bA', 'bB', 'bX'], -2, removed[0]), (['bA', 'bB'], 0, '')])
        self.assertEqual(flows_m6.restart_start_problems(got, 'bX'), [])
        # no refusal naming the old leg as removed
        self.assertEqual(len(flows_m6.restart_start_problems(got, 'bZ')), 1)
        self.assertEqual(len(flows_m6.restart_start_problems(
            [x for x in got if x[1] != -2], 'bX')), 1)
        # an ENOENT that names another leg, or another verdict naming the old leg
        self.assertEqual(len(flows_m6.restart_start_problems(
            [(['bA', 'bX'], -2, 'start refused: leg was removed from the array: leg bA'),
             (['bX'], -5, 'start refused: leg unreadable (...): leg bX'), (['bA', 'bB'], 0, '')],
            'bX')), 1)
        # the last start refused, or given the old leg, or given three legs
        self.assertEqual(len(flows_m6.restart_start_problems(got[:2], 'bX')), 1)
        self.assertEqual(len(flows_m6.restart_start_problems(
            got[:2] + [(['bA', 'bX'], 0, '')], 'bX')), 1)
        self.assertEqual(len(flows_m6.restart_start_problems(
            got[:2] + [(['bA', 'bB', 'bC'], 0, '')], 'bX')), 1)
        self.assertEqual(len(flows_m6.restart_start_problems([], 'bX')), 2)

    def test_dn_label(self):
        """dn_hex: the ids of the case's pool's legs on the DN (flows.legs_on)."""
        class C:
            w, p = object(), object()
        legs = [mock.Mock(id=0xc), mock.Mock(id=0xd)]
        with mock.patch.object(flows_m6.flows, 'legs_on', return_value=legs) as lo:
            self.assertEqual(flows_m6.dn_hex(C, 'dn3'), frozenset([0xc, 0xd]))
        lo.assert_called_once_with(C.w, C.p, 'dn3')


if __name__ == '__main__':
    unittest.main()
