# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The campaign's scenarios, its suite's cases and the recorded cases of scripts/vm-run.sh
agree; every scenario is a function of the World. The pure parts of its oracle: the crash states
read after a load (is_snapshot, whole or absent, inside a merge), the successful writes; the kill
inside an RPC timed from its request (InFlightKill: at a hold of the CN agent's test hooks, or
when a deleted lvol's bdev leaves the listing) and the agent's log followed as it grows
(AgentTail, ArmAt), over a pretend World and agent log."""

import importlib.util
import inspect
import os
import re
import socket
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

import json  # noqa: E402

from dnvlab import campaign, names, world  # noqa: E402
import common  # noqa: E402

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
        to = types.SimpleNamespace(new='cn_b', term=2)

        def case():
            return types.SimpleNamespace(out={})
        c = case()
        res = campaign._whole_or_absent(c, to, self.held(tree(lv('c3', O))), o, v, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'absent')
        self.assertEqual(c.out['takeover'], {'new': 'cn_b', 'term': 2})
        res = campaign._whole_or_absent(case(), to, self.held(tree(lv('cb', V, True, [c3]),
                                                                   lv('c3', O, base=cb))),
                                        o, v, 'x')
        self.assertEqual(res['stores']['lvs']['state'], 'whole')
        for t in (tree(lv('cb', V, False), lv('c3', O)),              # made, never the base
                  tree(lv('c3', O, base=cb))):                         # gone, still the base
            with self.assertRaises(common.TestFail):
                campaign._whole_or_absent(case(), to, self.held(t), o, v, 'x')
        with self.assertRaises(common.TestFail):
            campaign._whole_or_absent(case(), to, {}, o, v, 'x')      # no load seen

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


class PretendWorld:
    """What the campaign's kill and log tools read of a World: one CN agent's log file (records
    appended as an agent writes them), its hold folder (hold, unhold, a reach the test makes)
    and the CN's bdev listing (get_bdev through a client)."""

    def __init__(self, d):
        self.path = os.path.join(d, 'agent-cn_a.log')
        with open(self.path, 'w') as f:
            f.write('==== agent-cn_a start #1\n')
        self.holds = set()
        self.reached_ev = threading.Event()
        self.bdevs = {'lvs/c3-0000000000000001'}
        self.signals = []           # (SIGSTOP or SIGCONT, node, the holds then)
        self.closers = []

    def agent_log_path(self, node):
        return self.path

    def agent_mark(self, node):
        return os.path.getsize(self.path)

    def agent_records(self, node, since=0):
        with open(self.path, 'rb') as f:
            f.seek(since)
            return world.log_records(f.read().decode())

    def write(self, **rec):
        with open(self.path, 'a') as f:
            f.write(json.dumps(dict({'time': '2026-12-19T19:00:00.5Z', 'level': 'INFO'},
                                    **rec)) + '\n')

    def hold(self, node, event):
        self.holds.add(event)

    def unhold(self, node, event):
        self.holds.discard(event)

    def wait_reached(self, node, event, sp=None, timeout=120.0, poll=0.01):
        if not self.reached_ev.wait(timeout):
            raise common.TestFail('%s: the agent did not reach %s' % (node, event))
        return 0.0

    def pause(self, node):
        self.signals.append(('SIGSTOP', node, sorted(self.holds)))

    def resume(self, node):
        self.signals.append(('SIGCONT', node, sorted(self.holds)))

    def on_close(self, fn, desc=None):
        self.closers.append(fn)

    def sock(self, node):
        """A pretend dnv_tgt RPC socket: bdev_get_bdevs {name} answered from self.bdevs (-19
        once gone, self.error when set), the requests read and answered in rounds."""
        if getattr(self, '_sock', None) is None:
            self._sock = os.path.join(os.path.dirname(self.path), 'rpc.sock')
            self.most_in_a_round = 0
            self.error = None
            srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            srv.bind(self._sock)
            srv.listen(4)
            threading.Thread(target=self._serve, args=(srv,), daemon=True).start()
        return self._sock

    def _serve(self, srv):
        dec = json.JSONDecoder()
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                return
            conn.settimeout(0.005)
            buf = ''
            while True:
                time.sleep(0.004)          # one round
                try:
                    data = conn.recv(65536)
                except socket.timeout:
                    continue
                except OSError:
                    break
                if not data:
                    break
                buf += data.decode()
                n = 0
                while buf.strip():
                    obj, end = dec.raw_decode(buf.lstrip())
                    buf = buf.lstrip()[end:]
                    n += 1
                    name = obj['params']['name']
                    if self.error is not None:
                        out = {'id': obj['id'], 'error': self.error}
                    elif name in self.bdevs:
                        out = {'id': obj['id'], 'result': [{'name': name}]}
                    else:
                        out = {'id': obj['id'], 'error': {'code': -19,
                                                          'message': 'No such device'}}
                    try:
                        conn.sendall(json.dumps(out).encode())
                    except OSError:
                        break
                self.most_in_a_round = max(self.most_in_a_round, n)
            conn.close()

    def client(self, node, **kw):
        w = self

        class C:
            def get_bdev(self, name):
                return {'name': name} if name in w.bdevs else None

            def close(self):
                pass
        return C()


class InFlight(unittest.TestCase):
    """InFlightKill over a pretend World: the kill is made after_s after the request shows (the
    hold reached and let go; the bdev gone); landed() wants no answered record of the call in
    the agent's log."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.w = PretendWorld(self.tmp.name)
        self.kills = []

    def tearDown(self):
        self.tmp.cleanup()

    def fake_kill(self, w, name, kind='kill', tgt_first=False):
        self.kills.append((name, kind, time.monotonic()))
        self.tgt_first = tgt_first
        return time.monotonic()

    def test_kill_at_a_hold(self):
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_snapshot', 0.05,
                                      kind='snapshot_kill', hold='snapshot_suspended', sp=1)
            self.assertEqual(self.w.holds, {'snapshot_suspended'})
            t0 = time.monotonic()
            self.w.reached_ev.set()
            k.wait('x')
        self.assertEqual([x[:2] for x in self.kills], [('cn_a', 'snapshot_kill')])
        self.assertGreaterEqual(self.kills[0][2] - t0, 0.05)
        self.assertTrue(self.tgt_first)             # dnv_tgt first: the RPC is cut at once
        self.assertEqual(self.w.holds, set())               # let go once reached
        # the call's record never written (the agent died inside it): landed
        self.w.write(msg='tgt rpc', method='bdev_lvol_delete', params={'name': 'x'})
        out = k.landed('x')
        self.assertEqual((out['method'], out['records'], out['by']),
                         ('bdev_lvol_snapshot', 0, 'hold snapshot_suspended'))

    def test_an_answer_before_the_kill_fails(self):
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_snapshot', 0.0,
                                      hold='snapshot_suspended')
            self.w.reached_ev.set()
            k.wait('x')
        self.w.write(msg='tgt rpc', method='bdev_lvol_snapshot', params={}, duration_ms=3)
        with self.assertRaises(common.TestFail):
            k.landed('x')

    def test_a_failed_call_landed(self):
        """A record of the call with an error (it did not answer: the process died) is no
        answer; match() picks the call."""
        alias = 'lvs/c3-0000000000000001'
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_delete', 0.0, gone=alias,
                                      match=lambda p: p.get('name', '').endswith('c3-1'))
            self.w.bdevs.discard(alias)
            k.wait('x')
        self.w.write(msg='tgt rpc', method='bdev_lvol_delete', params={'name': 'lvs/c3-1'},
                     error='bdev_lvol_delete: did not answer (it may have applied): EOF')
        self.w.write(msg='tgt rpc', method='bdev_lvol_delete', params={'name': 'lvs/c3-2'})
        out = k.landed('x')
        self.assertEqual(out['records'], 1)
        self.assertIn('did not answer', out['error'])

    def test_never_reached(self):
        with mock.patch.object(self.w, 'wait_reached',
                               side_effect=common.TestFail('not reached')), \
                mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_snapshot', 0.05,
                                      hold='snapshot_suspended')
            with self.assertRaises(common.TestFail):
                k.wait('x', timeout=0.2)
        self.assertEqual(self.kills, [])
        self.assertEqual(self.w.holds, set())

    def test_wait_gone(self):
        """The bdev watch's reads are pipelined (several sent before an answer: the server
        here answers in rounds, as dnv_tgt's does); it answers the time of the first -ENODEV,
        or None once halted; any other error fails."""
        alias = 'lvs/c3-0000000000000001'
        halt = threading.Event()
        halt.set()
        self.assertIsNone(campaign.wait_gone(self.w, 'cn_a', alias, halt))
        threading.Timer(0.05, lambda: self.w.bdevs.discard(alias)).start()
        t0 = time.monotonic()
        t = campaign.wait_gone(self.w, 'cn_a', alias)
        self.assertGreaterEqual(t - t0, 0.04)
        self.assertGreater(self.w.most_in_a_round, 1)
        self.w.bdevs.add(alias)
        self.w.error = {'code': -5, 'message': 'Input/output error'}
        with self.assertRaises(common.TestFail):
            campaign.wait_gone(self.w, 'cn_a', alias)

    def test_a_stall_around_the_kill(self):
        """A stall stops its nodes at the hold of its event, before the hold is let go (the call
        not sent yet), and lets them go right after the kill; landed() names them; the close's
        SIGCONT then finds none stopped."""
        alias = 'lvs/c3-0000000000000001'
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_delete', 0.0, gone=alias,
                                      kind='delete_kill', sp=1,
                                      stall=('gates_attached', ['dn1', 'dn2']))
            self.assertEqual(self.w.holds, {'gates_attached'})
            self.assertEqual(self.w.signals, [])
            self.w.reached_ev.set()
            self.w.bdevs.discard(alias)
            k.wait('x')
        self.assertEqual([x[:2] for x in self.kills], [('cn_a', 'delete_kill')])
        self.assertEqual(self.w.signals, [('SIGSTOP', 'dn1', ['gates_attached']),
                                          ('SIGSTOP', 'dn2', ['gates_attached']),
                                          ('SIGCONT', 'dn1', []), ('SIGCONT', 'dn2', [])])
        self.assertEqual(self.w.holds, set())
        self.assertEqual([e['event'] for e in self.w.worker_timeline], ['stall', 'stall_end'])
        out = k.landed('x')
        self.assertEqual((out['stall']['at'], out['stall']['nodes']),
                         ('gates_attached', ['dn1', 'dn2']))
        self.assertGreaterEqual(out['stall']['seconds'], 0.0)
        self.assertEqual([fn() for fn in self.w.closers], [[]])
        self.assertEqual(len(self.w.signals), 4)

    def test_a_stall_closed_before_its_hold(self):
        """close() before the hold is reached: the hold let go, no node stopped, then or
        later."""
        alias = 'lvs/c3-0000000000000001'
        with mock.patch.object(campaign.faults, 'kill', side_effect=self.fake_kill):
            k = campaign.InFlightKill(self.w, 'cn_a', 'bdev_lvol_delete', 0.0, gone=alias,
                                      stall=('gates_attached', ['dn1']))
            k.close()
            self.assertEqual(self.w.holds, set())
            self.w.reached_ev.set()
            k._t.join(5.0)
        self.assertFalse(k._t.is_alive())
        self.assertEqual((self.kills, self.w.signals), ([], []))

    def test_one_trigger(self):
        with self.assertRaises(ValueError):
            campaign.InFlightKill(self.w, 'cn_a', 'm', 0.1)
        with self.assertRaises(ValueError):
            campaign.InFlightKill(self.w, 'cn_a', 'm', 0.1, hold='e', gone='b')
        with self.assertRaises(ValueError):
            campaign.InFlightKill(self.w, 'cn_a', 'm', 0.1, hold='e', stall=('e', ['dn1']))


class Tail(unittest.TestCase):
    """AgentTail follows the log as it grows; ArmAt arms once at the record it follows."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.w = PretendWorld(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_the_tail_finds_a_later_record(self):
        self.w.write(msg='tgt rpc', method='dnv_concat_append', params={})    # before the mark
        t = campaign.AgentTail(self.w, 'cn_a', campaign.tgt_call('dnv_concat_append'))
        t.start()
        time.sleep(0.05)
        self.assertIsNone(t.hit)
        self.w.write(msg='tgt rpc', method='dnv_concat_append', params={}, error='x (code -5)')
        self.w.write(msg='tgt rpc', method='dnv_concat_append', params={'name': 'c'})
        t.join(5.0)
        self.assertEqual(t.hit[0]['params'], {'name': 'c'})     # the answered one
        self.assertIsNone(t.error)

    def test_the_tail_stops(self):
        t = campaign.AgentTail(self.w, 'cn_a', lambda rec: False)
        t.start()
        t.stop()
        t.join(5.0)
        self.assertFalse(t.is_alive())
        self.assertIsNone(t.hit)

    def test_arm_after_a_record(self):
        armed = []
        with mock.patch.object(campaign, '_fail_md_write',
                               side_effect=lambda w, p: armed.append(time.monotonic())):
            a = campaign.ArmAt(self.w, types.SimpleNamespace(id=1), 'cn_a', 'bdev_lvol_delete',
                               after=campaign.tgt_call(
                                   'bdev_lvol_delete',
                                   match=lambda p: p.get('name', '').endswith('c3-9')))
            self.w.write(msg='tgt rpc', method='bdev_lvol_delete', params={'name': 'l/c3-8'})
            self.w.write(msg='tgt rpc', method='bdev_lvol_delete', params={'name': 'l/c3-9'})
            common.wait_until(lambda: a.fired, 5.0, 0.01, 'armed')
            a.close()
        self.assertEqual(len(armed), 1)
        self.assertEqual(a.fired['method'], 'bdev_lvol_delete')

    def test_arm_at_a_hold(self):
        armed = []
        with mock.patch.object(campaign, '_fail_md_write',
                               side_effect=lambda w, p: armed.append(1)):
            a = campaign.ArmAt(self.w, types.SimpleNamespace(id=1), 'cn_a', 'bdev_lvol_clone',
                               hold='snapshot_resumed')
            self.assertEqual(self.w.holds, {'snapshot_resumed'})
            self.w.reached_ev.set()
            common.wait_until(lambda: a.fired, 5.0, 0.01, 'armed')
            a.close()
        self.assertEqual(armed, [1])
        self.assertEqual(self.w.holds, set())


if __name__ == '__main__':
    unittest.main()
