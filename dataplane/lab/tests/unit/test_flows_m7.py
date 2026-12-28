# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of flows_m7's pure helpers: the barrier's journal cut, replayed (a seed after the cut
is "unexpected", an "I" without "W" at the cut either value), the holds of a take, the image
checks against the reference, and its Barrier over the agent's timeline records (LogWorld, a
stand-in World of the agents' logs and hold folders). No socket, no SPDK."""

import inspect
import os
import sys
import tempfile
import time
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import loads, names  # noqa: E402
from dnvlab import flows_m7 as f7  # noqa: E402


class LogWorld:
    """A stand-in World of the agents' logs and hold folders: agent_mark (a record count),
    agent_records, hold, unhold, reached, wait_reached, kill_agent, cn_names, save_flow,
    on_close; add() appends a record, reach() the agent's mark of a held event."""

    def __init__(self, cns=('cn_a', 'cn_b')):
        self.logs = {n: [] for n in cns}
        self.holds = set()
        self.marks = {}
        self.saved = {}
        self.closers = []
        self.killed = []

    def cn_names(self):
        return list(self.logs)

    def add(self, name, **rec):
        self.logs[name].append(rec)

    def agent_mark(self, name):
        return len(self.logs.get(name, ()))

    def agent_records(self, name, since=0):
        return [dict(x) for x in self.logs.get(name, [])[since or 0:]]

    def hold(self, name, event):
        self.holds.add((name, event))
        self.marks[(name, event)] = []

    def unhold(self, name, event):
        had = (name, event) in self.holds
        self.holds.discard((name, event))
        return had

    def reach(self, name, event, sp):
        if (name, event) in self.holds:
            self.marks.setdefault((name, event), []).append(sp)

    def reached(self, name, event):
        return sorted(self.marks.get((name, event), []))

    def wait_reached(self, name, event, sp=None, timeout=120.0, poll=0.01):
        deadline = time.monotonic() + min(timeout, 5.0)
        while time.monotonic() < deadline:
            got = self.reached(name, event)
            if got and (sp is None or sp in got):
                return 0.0
            time.sleep(poll)
        raise f7.TestFail('%s did not reach %s' % (name, event))

    def kill_agent(self, name):
        self.killed.append(name)

    def save_flow(self, **kv):
        self.saved.update(kv)

    def on_close(self, fn, desc=None):
        self.closers.append(fn)


class FlowHelpers(unittest.TestCase):
    """flows_m7's helpers: the barrier's journal cut and its replay, the holds of a take, the
    agents' timeline records read back (LogWorld)."""

    def test_cut_journal_replay(self):
        """A seed issued after the cut is "unexpected"; an "I" without its "W" at the cut
        accepts either value; an acknowledged write must be held; the cut line is ignored."""
        lines = ['A 0 16\n', 'I 0 1 1001\n', 'W 0 1 1001\n', 'I 1 1 1002\n', 'W 1 1 1002\n',
                 'I 2 1 1003\n', 'W 2 1 1003\n']
        with tempfile.TemporaryDirectory() as d:
            src = os.path.join(d, 'j')
            with open(src, 'w') as f:
                f.write(''.join(lines))
            size = len(''.join(lines[:4])) + 3                  # into "W 1 1 1002"
            dst = f7.cut_journal(src, size, os.path.join(d, 'cut'))
            self.assertEqual(f7.journal_size(dst), size)
            with open(dst, 'rb') as f:
                rp = loads.Replay(0, 16).feed(f.read())
        self.assertTrue(rp.partial_tail)
        self.assertEqual(rp.bad_lines, 0)
        rules = rp.rules(True)

        def kind(lba, s):
            return loads.KIND_NAMES[loads.classify(s, rp.blk(lba), rules)[0]]
        self.assertEqual(kind(0, 1001), 'ok')
        self.assertEqual(kind(0, 0), 'lost')                    # acknowledged before the cut
        self.assertEqual(kind(1, 1002), 'ok')                   # in flight across the barrier
        self.assertEqual(kind(1, 0), 'ok')
        self.assertEqual(kind(2, 1003), 'unexpected')           # issued after the cut
        self.assertEqual(kind(2, 0), 'ok')
        self.assertEqual(f7.journal_size('/nonexistent/journal'), 0)

    def test_kill_at_cuts_after_the_kill(self):
        """kill_at reads the journal once the process is gone: a write that reached the origin
        while the kill was under way (the gate active again at the clone and made events) is in
        the cut, so the next primary's take holding it is not "unexpected"."""
        with tempfile.TemporaryDirectory() as d:
            j = os.path.join(d, 'o.journal')
            with open(j, 'w') as f:
                f.write('I 0 1 1001\nW 0 1 1001\n')

            def kill(w, name):
                with open(j, 'a') as f:
                    f.write('I 8 1 1002\nW 8 1 1002\n')
                return 12.5
            held = {}
            stop = f7.kill_at(None, 'cn_a', held, {'o': j})
            with mock.patch.object(f7.faults, 'kill', side_effect=kill) as k:
                stop({'event': f7.EV['clone'], 'slice_idx': 0})
                self.assertEqual(k.call_count, 1)
            self.assertEqual(held['cut'], {'o': f7.journal_size(j)})
            self.assertEqual((held['fault'], held['event']['slice_idx']), (12.5, 0))

    def test_held_take(self):
        """held_take: the agent held at the event, the stop made once it is reached, the hold
        let go; the take's call that the stop cut ends it (Stopped); a take that ends without
        the stop fails the case."""
        w = LogWorld()
        stopped = []

        def take():
            w.add('cn_a', msg=f7.TIMELINE, event=f7.EV['made'], td_id='x', sp_id='0001')
            w.reach('cn_a', f7.EV['made'], 1)
            deadline = time.monotonic() + 5.0
            while not stopped and time.monotonic() < deadline:
                time.sleep(0.01)
            raise f7.goagents.AgentCallError('a:1', '/ControllerNodeAgent/SyncupCn',
                                             'UNAVAILABLE', 'gone')

        def stop(e):
            self.assertIn(('cn_a', f7.EV['made']), w.holds)
            stopped.append(e)
        with self.assertRaises(f7.Stopped):
            f7.held_take(w, 'cn_a', f7.EV['made'], take, stop, 'K', sp=1)
        self.assertEqual(stopped[0]['td_id'], 'x')
        self.assertNotIn(('cn_a', f7.EV['made']), w.holds)

        def plain():
            w.reach('cn_a', f7.EV['made'], 1)
            return 'done'
        with self.assertRaises(f7.TestFail):
            f7.held_take(w, 'cn_a', f7.EV['made'], plain, lambda e: None, 'K', sp=1)

    def test_the_barrier_reads_the_journals_at_the_hold(self):
        """Barrier: the journal's size before the take (t1) and while the agent is held at
        snapshot_suspended (t2): a line appended once the hold is let go is after t2; the
        event's record gives the gates; close() leaves no hold."""
        w = LogWorld()
        with tempfile.TemporaryDirectory() as d:
            j = os.path.join(d, 'load.journal')
            with open(j, 'w') as fh:
                fh.write('I 0 1 1001\nW 0 1 1001\n')
            bar = f7.Barrier(w, 'cn_a', {'o': j})
            self.assertIn(('cn_a', f7.EV['suspended']), w.holds)
            w.add('cn_a', msg=f7.TIMELINE, event=f7.EV['suspended'], td_id='x', gates=['g'])
            w.reach('cn_a', f7.EV['suspended'], 1)
            deadline = time.monotonic() + 5.0
            while ('cn_a', f7.EV['suspended']) in w.holds and time.monotonic() < deadline:
                time.sleep(0.01)
            with open(j, 'a') as fh:
                fh.write('I 8 1 1002\n')
            bar.close()
            self.assertEqual((bar.t1['o'], bar.t2['o']), (22, 22))
            self.assertEqual(f7.journal_size(j), 33)
        self.assertEqual(bar.event['gates'], ['g'])
        bar.check_gates(['g'], 'x')
        self.assertNotIn(('cn_a', f7.EV['suspended']), w.holds)

    def test_in_order(self):
        ms = ['suspend', 'get', 'snapshot', 'get', 'resume', 'get', 'clone']
        self.assertEqual(f7.in_order(ms, 'suspend', 'snapshot', 'get', 'resume', 'clone'), [])
        self.assertTrue(f7.in_order(['suspend', 'resume', 'snapshot'], 'suspend', 'snapshot',
                                    'resume'))
        self.assertTrue(f7.in_order(ms, 'suspend', 'snapshot', 'get', 'clone', 'resume'))

    def test_image_problems_against_the_reference(self):
        """The quiescent compare judges each read against the origin as read right before the
        take. After the take the three lvols read through one hidden snapshot, so they agree
        with each other even when the take lost a block: only the reference shows it."""
        ref = {'runs': [(0, 11), (1, 12), (2, -1)], 'raw': {2: b'g', 3: b'w'}}
        same = {'runs': list(ref['runs']), 'raw': dict(ref['raw'])}
        self.assertEqual(f7.image_problems(ref, {'a': same, 'b': same}, 'o'), [])
        lost = {'runs': [(0, 11), (1, 0), (2, -1)], 'raw': dict(ref['raw'])}
        probs = f7.image_problems(ref, {'c3-o': lost, 'c3-v': lost, 'cb-v': lost}, 'o')
        self.assertEqual(len(probs), 3)
        self.assertIn('c3-o: 1 blocks decode differently from o (first at 1: (1, 0), want '
                      '(1, 12))', probs)
        raw = {'runs': list(ref['runs']), 'raw': {2: b'h', 3: b'w'}}
        self.assertEqual(f7.image_problems(ref, {'x': raw}, 'o'),
                         ['x: the raw bytes of 1 blocks differ from o (first at 2)'])
        short = {'runs': ref['runs'][:2], 'raw': dict(ref['raw'])}
        self.assertEqual(len(f7.image_problems(ref, {'x': short}, 'o')), 1)

    def quiescent(self, after_runs, after_raw=None, own_after=None):
        """flows_m7._quiescent_take against pretend reads: the origin c3-o read before the
        take, then c3-o, c3-v and cb-v read after it as after_runs (and after_raw) say."""
        blk = f7.BLOCK
        o = types.SimpleNamespace(id=2, name='v1', size=4 * blk)
        v = types.SimpleNamespace(id=9, name='s2')
        lo, lv, lh = names.volume_lvol(2), names.volume_lvol(9), names.snapshot_lvol(9)
        ref_runs = [(0, 11), (1, 12), (2, 13), (3, -1)]
        state = {'taken': False}
        listing = iter([{'free_clusters': 10, 'used_md_pages': 5},
                        {'free_clusters': 10, 'used_md_pages': 7}])

        def read_blocks(cl, b, off, n):
            return list(after_runs if state['taken'] else ref_runs)

        def read_raw(cl, b, lba, k):
            if state['taken'] and after_raw is not None:
                return after_raw * k
            return b'r' * (k * blk)

        def take(w, p, origin, name):
            state['taken'] = True
            return v

        def tree(w, p):
            if not state['taken']:
                return {lo: {'num_allocated_clusters': 3}}
            own = own_after or {lo: 0, lv: 0, lh: 3}
            return {k: {'num_allocated_clusters': n} for k, n in own.items()}

        def alias(w, p, x, slc=0):
            return ('lvs/' + names.volume_lvol(x.id), 'lvs/' + names.snapshot_lvol(x.id))
        f4 = types.SimpleNamespace(ranges=[[0, 4]], allocated_clusters=4)
        pool = types.SimpleNamespace(slices=[types.SimpleNamespace(id=1)])     # one slice
        pt = [mock.patch.object(f7.flows, 'clients', return_value=lambda name: None),
              mock.patch.object(f7.flows, 'prim_name', return_value='cn_a'),
              mock.patch.object(f7.flows, 'close_bdev'),
              mock.patch.object(f7.flows, 'volume_bdev', side_effect=lambda w, p, x: alias(
                  w, p, x)[0]),
              mock.patch.object(f7, 'aliases', side_effect=alias),
              mock.patch.object(f7, 'slice_aliases', side_effect=lambda w, p, x: [alias(w, p,
                                                                                         x)]),
              mock.patch.object(f7.checker, 'read_blocks', side_effect=read_blocks),
              mock.patch.object(f7.sbdecode, 'read_raw', side_effect=read_raw),
              mock.patch.object(f7.bitmap, 'allocated_clusters', return_value=f4),
              mock.patch.object(f7, 'trees', side_effect=lambda w, p: [tree(w, p)]),
              mock.patch.object(f7, 'store_listing',
                                side_effect=lambda w, p, slc=0: next(listing)),
              mock.patch.object(f7, 'create_snapshot', side_effect=take)]
        for x in pt:
            x.start()
        try:
            return f7._quiescent_take(None, pool, o, 's2')
        finally:
            for x in pt:
                x.stop()

    def test_a_quiescent_take_against_the_origin_read_before_it(self):
        """After the take the origin, the snapshot volume and the hidden snapshot all read through
        the hidden snapshot, so a take that lost a block reads the same on all three; the
        compare against the origin as read right before the take sees it (a compare of the
        three with each other passes it)."""
        v, res = self.quiescent([(0, 11), (1, 12), (2, 13), (3, -1)])
        self.assertEqual((v.name, res['md_pages'], res['garbage_blocks'], res['raw_blocks']),
                         ('s2', 2, 1, 4))
        with self.assertRaises(f7.TestFail) as e:
            self.quiescent([(0, 11), (1, 0), (2, 13), (3, -1)])
        self.assertIn('decode differently', str(e.exception))
        with self.assertRaises(f7.TestFail) as e:
            self.quiescent([(0, 11), (1, 12), (2, 13), (3, -1)], after_raw=b'x' * f7.BLOCK)
        self.assertIn('raw bytes', str(e.exception))
        with self.assertRaises(f7.TestFail) as e:
            self.quiescent([(0, 11), (1, 12), (2, 13), (3, -1)],
                           own_after={names.volume_lvol(2): 0, names.volume_lvol(9): 0,
                                      names.snapshot_lvol(9): 2})
        self.assertIn('num_allocated_clusters', str(e.exception))

    def test_take_move_problems(self):
        """A quiescent take: the origin's clusters move to the hidden snapshot, both clones hold
        none, F4 of both the origin's before (it counts the ancestors' clusters)."""
        f4 = [[0, 96]]
        before = {'own': 61, 'f4': f4}
        good = {'own': {'c3-o': 0, 'c3-v': 0, 'cb-v': 61}, 'f4': {'c3-o': f4, 'c3-v': f4}}
        self.assertEqual(f7.take_move_problems(before, good, 'c3-o', 'c3-v', 'cb-v'), [])
        dropped = {'own': {'c3-o': 0, 'c3-v': 0, 'cb-v': 60},
                   'f4': {'c3-o': [[0, 95]], 'c3-v': [[0, 95]]}}
        probs = f7.take_move_problems(before, dropped, 'c3-o', 'c3-v', 'cb-v')
        self.assertEqual(len(probs), 3)
        self.assertIn('num_allocated_clusters', probs[0])

    def test_pause_problem(self):
        self.assertIsNone(f7.pause_problem({'max_pause_ms': 162.0}, 10000, 'x'))
        self.assertIn('x: the load paused 14032.2 ms, the bound is 10000 ms',
                      f7.pause_problem({'max_pause_ms': 14032.2}, 10000, 'x'))
        # the longest time without a successful IO when the load reports it
        self.assertIsNotNone(f7.pause_problem({'max_pause_ms': 10.0, 'max_ok_pause_ms': 31000.0},
                                              30000, 'x'))
        self.assertIsNotNone(f7.pause_problem({}, 10000, 'x'))      # nothing measured
        with self.assertRaises(f7.TestFail):
            f7.check_pause({'max_pause_ms': 10000.0}, 10000, 'x')

    def test_the_takeovers_pause_guard(self):
        """A kill step's load is judged by the failover cases' takeover pause guard (T_io plus the
        case's own time from the kill to the takeover), as the takeover case's parts are."""
        t = {'lease_ms': 10000, 'deadline_ms': 5000, 'hold_ms': 10000, 'age_cap_ms': 30000,
             'lease_margin_s': 2.0, 'io_timeout_ms': 30000}
        tc = types.SimpleNamespace(c=types.SimpleNamespace(t=t))
        to = {'own_s': 0.25}
        to = f7.Result(to)
        g = f7._takeover_pause(tc, {'load': {'max_pause_ms': 14032.2,
                                             'max_ok_pause_ms': 14032.2}}, to, 'K1')
        self.assertEqual(g, 30.25)
        with self.assertRaises(f7.TestFail):
            f7._takeover_pause(tc, {'load': {'max_pause_ms': 30300.0}}, to, 'K1')

    def test_a_takeovers_take_has_no_barrier(self):
        w = LogWorld()
        tc = types.SimpleNamespace(w=w)
        to = f7.Result(new='cn_b', marks={'cn_b': 0})
        v = types.SimpleNamespace(id=1, name='k1')
        td = names.hex16(1)
        w.add('cn_b', msg=f7.TIMELINE, event=f7.EV['made'], td_id=td, gates=None)
        self.assertEqual(f7._take_without_barrier(tc, to, v, 'K1')['event'], f7.EV['made'])
        w.add('cn_b', msg=f7.TIMELINE, event=f7.EV['made'], td_id=td, gates=['g'])
        with self.assertRaises(f7.TestFail):
            f7._take_without_barrier(tc, to, v, 'K1')
        to['marks'] = {'cn_b': w.agent_mark('cn_b')}
        with self.assertRaises(f7.TestFail):
            f7._take_without_barrier(tc, to, v, 'K1')

    def test_the_barriers_gates(self):
        """Barrier.check_gates: the agent emits snapshot_suspended for a take with no gate too,
        whose t2 is no cut at a barrier."""
        w = LogWorld()
        bar = f7.Barrier(w, 'cn_a', {})
        bar.close()
        with self.assertRaises(f7.TestFail):
            bar.check_gates(['g'], 'x')                              # no event
        bar.t2 = {}
        bar.event = {'event': f7.EV['suspended'], 'gates': None}
        with self.assertRaises(f7.TestFail):
            bar.check_gates(['g'], 'x')
        bar.event = {'event': f7.EV['suspended'], 'gates': ['g']}
        bar.check_gates(['g'], 'x')

    def test_the_events_are_kept(self):
        """The agents' snapshot events (their logs' timeline records) go to flow.json
        (snapshot_events), each once, an agent's start again included (its log goes on)."""
        w = LogWorld()
        w.add('cn_a', msg=f7.TIMELINE, event='snapshot_suspended', td_id='x')
        w.add('cn_a', msg=f7.TIMELINE, event='store_loaded')
        w.add('cn_a', msg='tgt rpc', method='bdev_lvol_snapshot')
        ev = f7.Events(w)
        self.assertEqual(len(w.closers), 1)
        ev.keep()
        self.assertEqual(w.saved['snapshot_events'], {'cn_a': [], 'cn_b': []})
        w.add('cn_a', msg=f7.TIMELINE, event='snapshot_taken', td_id='x')
        ev.keep()
        w.add('cn_a', msg=f7.TIMELINE, event='snapshot_made', td_id='x')
        w.add('cn_b', msg=f7.TIMELINE, event='snapshot_gc')
        self.assertEqual(w.closers[0](), [])
        self.assertEqual([e['event'] for e in w.saved['snapshot_events']['cn_a']],
                         ['snapshot_taken', 'snapshot_made'])
        self.assertEqual([e['event'] for e in w.saved['snapshot_events']['cn_b']],
                         ['snapshot_gc'])
        ev.keep()
        self.assertEqual(len(w.saved['snapshot_events']['cn_a']), 2)

    def test_the_discard_hits_the_origins_own_copy(self):
        """snapshot_diverge's discard (_discard_frees_nothing, decision row 25, item (14)) targets a
        cluster the origin holds a copy of and is judged by its own num_allocated_clusters and
        free_clusters; F4, which counts the hidden snapshot's clusters, is recorded only."""
        own = {'n': 52}
        free = {'n': 88}
        hits = []
        lo = names.volume_lvol(7)
        f4 = types.SimpleNamespace(ranges=[[0, 64]], allocated_clusters=64)

        class Io:
            def __init__(self, exp, sh=None, journal=None):
                pass

            def discard(self, lba, num):
                hits.append((lba, num))
                return {'ok': True}
        o = types.SimpleNamespace(id=7, name='v1')
        pt = [mock.patch.object(f7.flows, 'clients', return_value=lambda name: None),
              mock.patch.object(f7.flows, 'prim_name', return_value='cn_a'),
              mock.patch.object(f7, 'slice_aliases', return_value=[('lvs/' + lo, 'lvs/cb')]),
              mock.patch.object(f7, 'own_clusters', side_effect=lambda w, p, lvols: {
                  k: own['n'] for k in lvols}),
              mock.patch.object(f7.bitmap, 'allocated_clusters', return_value=f4),
              mock.patch.object(f7, 'free_clusters', side_effect=lambda w, p: [free['n']]),
              mock.patch.object(f7.flows, 'HostIo', Io)]
        for x in pt:
            x.start()
        try:
            res = f7._discard_frees_nothing(None, None, o, None, 'j', None, 50)
            self.assertEqual(hits, [(50 * f7.CLUSTER_BLOCKS, f7.CLUSTER_BLOCKS)])
            self.assertEqual((res['cluster'], res['own_clusters']), (50, 52))

            def release(self, lba, num):
                own['n'] -= 1               # the origin's copy released, F4 the same
                free['n'] += 1
                return {'ok': True}
            with mock.patch.object(Io, 'discard', release):
                with self.assertRaises(f7.TestFail):
                    f7._discard_frees_nothing(None, None, o, None, 'j', None, 50)
        finally:
            for x in pt:
                x.stop()

    def test_take_events(self):
        w = LogWorld()
        for ev, td in (('snapshot_made', 'x'), ('term', 'x'), ('snapshot_torn', 'y'),
                       ('snapshot_torn', 'x')):
            w.add('cn_a', msg=f7.TIMELINE, event=ev, td_id=td)
        w.add('cn_a', msg='tgt rpc', method='bdev_lvol_delete', params={'name': 's/c3-x'})
        w.add('cn_a', msg='tgt rpc', method='bdev_lvol_delete', params={'name': 's/cb-x'},
              error='busy')
        self.assertEqual([e['event'] for e in f7.take_events(w, 'cn_a', 'x')],
                         ['snapshot_made', 'snapshot_torn'])
        self.assertEqual([e['event'] for e in f7.take_events(w, 'cn_a', 'x', 1)],
                         ['snapshot_torn'])
        self.assertEqual(f7.torn_count(w, 'cn_a', 'x'), 1)
        self.assertEqual(f7.lvol_deletes(w, 'cn_a'), ['c3-x'])

    def test_take_steps(self):
        """_take_rpcs: the take's calls of this gate and snapshot volume and its check, in the
        log's order; a call that failed, another gate's, another volume's are not."""
        w = LogWorld()
        td = names.hex16(7)
        hv = names.snapshot_lvol(7)
        for x in ({'msg': 'tgt rpc', 'method': 'dnv_gate_suspend', 'params': {'name': 'g'}},
                  {'msg': 'tgt rpc', 'method': 'dnv_gate_suspend', 'params': {'name': 'h'}},
                  {'msg': 'tgt rpc', 'method': 'bdev_lvol_snapshot',
                   'params': {'lvol_name': 's/c3-o', 'snapshot_name': hv}},
                  {'msg': f7.TIMELINE, 'event': f7.EV['checked'], 'td_id': td},
                  {'msg': 'tgt rpc', 'method': 'dnv_gate_resume', 'params': {'name': 'g'},
                   'error': 'x'},
                  {'msg': 'tgt rpc', 'method': 'dnv_gate_resume', 'params': {'name': 'g'}},
                  {'msg': 'tgt rpc', 'method': 'bdev_lvol_clone',
                   'params': {'snapshot_name': 's/' + hv, 'clone_name': 'c3-v'}}):
            w.add('cn_a', **x)
        calls = f7._take_rpcs(w, 'cn_a', 0, 'g', td)
        self.assertEqual(calls, ['suspend', 'snapshot', 'checked', 'resume', 'clone'])
        self.assertEqual(f7.in_order(calls, 'suspend', 'snapshot', 'checked', 'resume',
                                     'clone'), [])

    def test_tune_holds_to_the_agents_bounds(self):
        w = types.SimpleNamespace(args=types.SimpleNamespace(snapshot_deadline_ms=10000,
                                                             snapshot_retry_s=30.0))
        f7.tune(w)
        w.args.snapshot_deadline_ms = 5000
        with self.assertRaises(f7.TestFail):
            f7.tune(w)

    def test_case_lists(self):
        self.assertEqual(f7.M7_FLOWS, ('snapshot', 'snapshot_diverge', 'snapshot_torn',
                                       'snapshot_delete_order'))
        for n in f7.M7_FLOWS:
            self.assertTrue(callable(getattr(f7, n)), n)

    def test_every_case_serves_a_volume(self):
        """Every snapshot case sets its pool up with a volume served to both hosts: its failovers
        run failover.promotion_checks, which time the lease wait by the listener going
        optimized, and a pool with no namespace has none (a handover there fails with "never
        went optimized; no RPC set a listener of the pool optimized")."""
        sig = inspect.signature(f7.f5.setup)

        class Stop(Exception):
            pass

        for n in f7.M7_FLOWS:
            seen = []

            def setup(*a, **kw):
                b = sig.bind(*a, **kw)
                b.apply_defaults()
                seen.append(b.arguments['export'])
                raise Stop()
            with mock.patch.object(f7.f5, 'setup', setup):
                with self.assertRaises(Stop):
                    getattr(f7, n)(mock.Mock())
            self.assertEqual(seen, [True], n)


if __name__ == '__main__':
    unittest.main()
