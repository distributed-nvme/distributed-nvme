# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The campaign's scenarios, its suite's cases and the recorded cases of scripts/vm-run.sh
agree; every scenario is a function of the World. The pure parts of its oracle: the crash states
read after a load (is_snapshot, whole or absent, inside a merge), the successful writes, the kill
inside an RPC timed from its request (InFlightKill, over a pretend node)."""

import importlib.util
import inspect
import os
import re
import sys
import tempfile
import threading
import time
import types
import unittest
from unittest import mock

LAB = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
ROOT = os.path.join(LAB, '..')
sys.path.insert(0, LAB)

from dnvlab import campaign, names, rpc  # noqa: E402
import common  # noqa: E402
import dnv_rpc  # noqa: E402

V, O, S1, S2 = 0x15, 0x9, 0x21, 0x22


def lv(kind, td, snapshot=False, clones=(), base=None):
    return {'kind': kind, 'td': names.hex16(td), 'snapshot': snapshot, 'clone': base is not None,
            'clones': list(clones), 'base_snapshot': base, 'num_allocated_clusters': 0,
            'esnap_clone': False}


def tree(*entries):
    return {('%s-%s' % (e['kind'], e['td'])): e for e in entries}


class Agreement(unittest.TestCase):

    def test_scenarios_cases_and_vm_run(self):
        spec = importlib.util.spec_from_file_location(
            'run_campaign', os.path.join(LAB, 'campaign', 'run_campaign.py'))
        rc = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(rc)
        self.assertEqual(rc.S.name, 'campaign')
        self.assertEqual([n for n, _ in rc.S.cases], list(campaign.SCENARIOS))
        self.assertEqual(len(campaign.SCENARIOS), 13)           # campaign's docstring lists 13
        for n in campaign.SCENARIOS:
            fn = getattr(campaign, n)
            self.assertEqual(list(inspect.signature(fn).parameters), ['w'], n)
        with open(os.path.join(ROOT, 'scripts', 'vm-run.sh')) as f:
            text = f.read()
        m = re.search(r'^\s*\[campaign\]="([^"]*)"', text, re.M)
        self.assertIsNotNone(m, 'no LANE_CASES[campaign] list in scripts/vm-run.sh')
        self.assertEqual(m.group(1).split(), list(campaign.SCENARIOS))


class CrashStates(unittest.TestCase):
    """The checks of scenarios 4 and 5 (snapshot_kill, merge_kill), over trees as
    snapshots.snapshot_tree reads them."""

    def test_is_snapshot(self):
        cb, c3 = names.snapshot_lvol(V), names.volume_lvol(O)
        good = tree(lv('cb', V, True, [c3]), lv('c3', O, base=cb))
        self.assertEqual(campaign.is_snapshot_problems(good), ([], {}))
        bad = tree(lv('cb', V, False, [c3]), lv('c3', O, base=cb))
        probs, _ = campaign.is_snapshot_problems(bad)
        self.assertIn('reads is_snapshot false', probs[0])
        lone = tree(lv('cb', V, False), lv('c3', O))
        self.assertEqual(campaign.is_snapshot_problems(lone), ([], {cb: False}))
        other_base = tree(lv('cb', V, True, [c3]), lv('c3', O, base='cb-0000000000000077'))
        self.assertIn('whose base is', campaign.is_snapshot_problems(other_base)[0][0])

    def held(self, t):
        return {'trees': {'lvs': t}}

    def test_whole_or_absent(self):
        o, v = types.SimpleNamespace(id=O), types.SimpleNamespace(id=V)
        cb, c3 = names.snapshot_lvol(V), names.volume_lvol(O)
        res = campaign._whole_or_absent(None, self.held(tree(lv('c3', O))), o, v, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'absent')
        res = campaign._whole_or_absent(None, self.held(tree(lv('cb', V, True, [c3]),
                                                             lv('c3', O, base=cb))), o, v, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'whole')
        for t in (tree(lv('cb', V, False), lv('c3', O)),              # made, never the base
                  tree(lv('c3', O, base=cb))):                         # gone, still the base
            with self.assertRaises(common.TestFail):
                campaign._whole_or_absent(None, self.held(t), o, v, 'x')
        with self.assertRaises(common.TestFail):
            campaign._whole_or_absent(None, {}, o, v, 'x')            # no load seen

    def test_inside_merge(self):
        s1, s2 = types.SimpleNamespace(id=S1), types.SimpleNamespace(id=S2)
        cb1, cb2 = names.snapshot_lvol(S1), names.snapshot_lvol(S2)
        res = campaign._inside_merge(self.held(tree(lv('cb', S2, True, ['c3-x']))), s1, s2, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'merged')
        res = campaign._inside_merge(self.held(tree(lv('cb', S1, True, [cb2]),
                                                    lv('cb', S2, True, ['c3-x'], base=cb1))),
                                     s1, s2, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'not merged')
        res = campaign._inside_merge(self.held(tree(lv('cb', S1, False),
                                                    lv('cb', S2, True, ['c3-x']))), s1, s2, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'cb-s1 left without its clone')
        self.assertEqual(res['stores']['lvs']['no_clone_is_snapshot'], {cb1: False})
        with self.assertRaises(common.TestFail):     # gone, yet named as the base
            campaign._inside_merge(self.held(tree(lv('cb', S2, True, ['c3-x'], base=cb1))),
                                   s1, s2, 'x')


class Writes(unittest.TestCase):

    def test_ok_writes(self):
        self.assertEqual(campaign.ok_writes({'writes': 10, 'write_failures': 3}), 7)
        self.assertEqual(campaign.ok_writes(None), 0)

    def test_kill_after(self):
        for what, (lo, hi) in campaign.KILL_AFTER.items():
            for _ in range(20):
                x = campaign.kill_after(what)
                self.assertTrue(lo * campaign.DELAY_US / 1e6 - 1e-3 <= x
                                <= hi * campaign.DELAY_US / 1e6 + 1e-3, (what, x))
                y = campaign.kill_after(what, unit_s=0.01)
                self.assertTrue(lo * 0.01 - 1e-4 <= y <= hi * 0.01 + 1e-4, (what, y))
        w = types.SimpleNamespace(args=types.SimpleNamespace(kill_after=0.95))
        self.assertEqual(campaign.kill_after('merge', w=w), 0.95)
        w.args.kill_after = None
        self.assertLess(campaign.kill_after('merge', w=w), 1.01)


class InFlight(unittest.TestCase):
    """InFlightKill over a pretend node: the kill is made after_s after the request of the call
    match() accepts; landed() wants no answer before it."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.log = rpc.RpcLog(os.path.join(self.tmp.name, 'rpc-cn_a.jsonl'), 'cn_a')
        self.w = types.SimpleNamespace(rpc_log=lambda name: self.log)
        self.c = rpc.RecordingClient('/nonexistent/x.sock', 'cn_a', self.log)
        self.killed = threading.Event()

    def tearDown(self):
        self.log.close()
        self.tmp.cleanup()

    def fake_kill(self, w, name, kind='kill'):
        self.killed.set()
        return time.monotonic()

    def call(self, params, answer_after_kill):
        def send(cl, method, prm=None):
            if answer_after_kill:
                self.assertTrue(self.killed.wait(5.0))
                raise ConnectionResetError('the process died')
            return True
        with mock.patch.object(dnv_rpc.Client, 'call', autospec=True, side_effect=send):
            try:
                self.c.call('bdev_lvol_delete', params)
            except ConnectionResetError:
                pass

    def test_kill_inside(self):
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_delete', 0.05,
                                      match=lambda p: p.get('name', '').endswith('cb-1'))
            self.call({'name': 'lvs/c3-1'}, False)          # not the one: no kill
            self.assertIsNone(k.rec)
            t = threading.Thread(target=self.call, args=({'name': 'lvs/cb-1'}, True))
            t.start()
            k.wait('x')
            t.join(5.0)
        out = k.landed('x')
        self.assertEqual(out['params'], {'name': 'lvs/cb-1'})
        self.assertIn('the process died', out['error'])
        self.assertEqual(self.log.send_hooks, [])

    def test_answer_before_the_kill_fails(self):
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_delete', 0.05)
            self.call({'name': 'lvs/cb-1'}, False)
            k.wait('x')
        with self.assertRaises(common.TestFail):
            k.landed('x')

    def test_never_sent(self):
        k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_snapshot', 0.05)
        with self.assertRaises(common.TestFail):
            k.wait('x', timeout=0.2)


if __name__ == '__main__':
    unittest.main()
