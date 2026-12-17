# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.failover's pure parts: the timer rule, the budgets per fault, the
takeover timings, the lease-wait and attach-after-fence checks of a promotion, the RPC sequence
matcher and the teardown patterns, the held fence (P-63), the options. No socket, no SPDK."""

import argparse
import ast
import inspect
import os
import sys
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import cn, dn, failover as fo, model, names, world  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)


def T(**kw):
    # the lab's defaults (test_the_defaults_hold ties them to model, world and cn)
    d = dict(lease_ms=4000, deadline_ms=2000, hold_ms=10000, margin_s=3.0,
             suspends_ms=(5000, 20000, 10000, 8000), io_timeout_ms=30000)
    d.update(kw)
    return fo.timers_of(d['lease_ms'], d['deadline_ms'], d['hold_ms'], d['margin_s'],
                        d['suspends_ms'], d['io_timeout_ms'])


class Timers(unittest.TestCase):
    def test_the_defaults_hold(self):
        t = T()
        self.assertEqual(fo.timer_problems(t), [])
        self.assertEqual(fo.at_target_problems(t), [])
        # the lab's own constants and options give the same
        t2 = fo.timers_of(world.DEFAULTS['lease_ms'], world.DEFAULTS['deadline_ms'],
                          world.DEFAULTS['hold_ms'], cn.LEASE_MARGIN_S,
                          (cn.RELEASE_DEADLINE_MS, cn.RESTACK_DEADLINE_MS)
                          + fo.WORKER_SUSPEND_MS)
        self.assertEqual(fo.timer_problems(t2), [])
        self.assertEqual(t2['io_timeout_ms'], fo.IO_TIMEOUT_MS)
        self.assertEqual(t2, t)

    def test_the_defaults_are_f9(self):
        # decision row 140: lease 4 s, leg deadline 2 s, margin 3 s; the gate's hold 10 s; the
        # World's options and a new pool's record follow the constants
        self.assertEqual((model.LEASE_MS, model.DEADLINE_MS, model.HOLD_MS), (4000, 2000, 10000))
        self.assertEqual(cn.LEASE_MARGIN_S, 3.0)
        self.assertEqual((world.DEFAULTS['lease_ms'], world.DEFAULTS['deadline_ms'],
                          world.DEFAULTS['hold_ms']),
                         (model.LEASE_MS, model.DEADLINE_MS, model.HOLD_MS))
        a = world.options()
        self.assertEqual((a.lease_ms, a.deadline_ms), (4000, 2000))

    def test_each_rule(self):
        def probs(**kw):
            return fo.timer_problems(T(**kw))
        self.assertTrue(probs(deadline_ms=10000)[0].startswith('leg deadline'))
        self.assertTrue(any('gate hold' in p for p in probs(hold_ms=19001)))
        self.assertEqual(probs(hold_ms=19000, lease_ms=10000, io_timeout_ms=30000), [])
        self.assertTrue(any('suspend deadline of 20001' in p
                            for p in probs(suspends_ms=(20001,))))
        # L + H is 14 s at the lease of 4 s
        self.assertTrue(any('lease + hold' in p for p in probs(io_timeout_ms=14000)))
        self.assertFalse(any('lease + hold' in p for p in probs(io_timeout_ms=14001)))
        self.assertTrue(any('age cap' in p for p in probs(io_timeout_ms=20000)))
        self.assertTrue(any('below 0.5 s' in p for p in probs(margin_s=0.2)))
        # the margin: at least the leg deadline (at a lease of 10 s a margin of 2 s, as 1 s
        # would also miss the lease poll + 0.5 s of decision row 140, 1.125 s)
        self.assertEqual(probs(margin_s=1.0), ['lease margin 1.0 s below the leg deadline '
                                               '2000 ms'])
        self.assertEqual(probs(lease_ms=10000, deadline_ms=3000, margin_s=2.0),
                         ['lease margin 2.0 s below the leg deadline 3000 ms'])

    def test_f9_values_hold(self):
        # decision row 140: lease 4 s, leg deadline 2 s, margin 3 s; T's gate hold, suspends
        # and host timeout of 30 s
        t = T(lease_ms=4000, deadline_ms=2000, margin_s=3.0)
        self.assertEqual(fo.timer_problems(t), [])
        self.assertEqual(fo.at_target_problems(t), [])
        # the mirror module's fallback lease and deadline (10 s, 3 s) with a margin of 3 s
        # pass both checks of decision row 140 too
        self.assertEqual(fo.timer_problems(T(lease_ms=10000, deadline_ms=3000, margin_s=3.0)),
                         [])
        # and a pool's lease of 15 s with the same deadline and margin (the hazard case's
        # unclean takeover: 15 + 10 s below 30 s; 2.1 s below 10.3125 s; 3 s at least 1.4375 s)
        self.assertEqual(fo.timer_problems(T(lease_ms=15000, deadline_ms=2000, margin_s=3.0)),
                         [])

    def test_f10_the_deadline_below_11_16_of_the_lease(self):
        # a hung probe of an idle leg ends by L/4 + L/16 + D + 0.1 s: inside the lease
        def probs(**kw):
            return fo.timer_problems(T(**kw))
        want = ('leg deadline 3000 ms + 100 ms is not below 11/16 of the lease 4000 ms '
                '(2750 ms)')
        # a deadline of 3000 with a lease of 4000: D < L holds, D + 0.1 s < 11 L / 16 does not
        self.assertEqual(probs(lease_ms=4000, deadline_ms=3000), [want])
        # the edge at 4000: 2649 + 100 < 2750, 2650 + 100 is not
        self.assertEqual(probs(lease_ms=4000, deadline_ms=2649), [])
        self.assertEqual(probs(lease_ms=4000, deadline_ms=2650),
                         ['leg deadline 2650 ms + 100 ms is not below 11/16 of the lease 4000 ms '
                          '(2750 ms)'])
        # at 10000: up to 6774 ms (a margin that covers the deadline)
        self.assertEqual(probs(lease_ms=10000, deadline_ms=6774, margin_s=7.0), [])
        self.assertEqual(probs(lease_ms=10000, deadline_ms=6775, margin_s=7.0),
                         ['leg deadline 6775 ms + 100 ms is not below 11/16 of the lease '
                          '10000 ms (6875 ms)'])
        # a share that is not a whole ms is written as it is
        self.assertIn('(10312.5 ms)', probs(lease_ms=15000, deadline_ms=10300,
                                            margin_s=11.0)[0])

    def test_f10_the_margin_covers_a_lease_poll(self):
        def probs(**kw):
            return fo.timer_problems(T(**kw))
        want = 'lease margin 0.5 s below a lease poll 0.625 s + 0.5 s'
        # a margin of 0.5 with a lease of 10000 is refused (with the deadline of T, also by
        # M >= D)
        self.assertIn(want, probs(lease_ms=10000, margin_s=0.5))
        # alone: a deadline the margin covers
        self.assertEqual(probs(lease_ms=10000, deadline_ms=400, margin_s=0.5), [want])
        # the edge at 10000: 1.125 s
        self.assertEqual(probs(lease_ms=10000, deadline_ms=1000, margin_s=1.125), [])
        self.assertEqual(probs(lease_ms=10000, deadline_ms=1000, margin_s=1.12),
                         ['lease margin 1.12 s below a lease poll 0.625 s + 0.5 s'])
        # at 4000: 0.75 s
        self.assertEqual(probs(lease_ms=4000, deadline_ms=600, margin_s=0.75), [])
        self.assertEqual(probs(lease_ms=4000, deadline_ms=600, margin_s=0.74),
                         ['lease margin 0.74 s below a lease poll 0.25 s + 0.5 s'])

    def test_f10_constants_are_the_mirrors(self):
        # the rule's 0.1 s and L/16 are the mirror module's deadline and lease pollers
        mod = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                           'mirror', 'module')
        src = ''
        for n in sorted(os.listdir(mod)):
            if n.endswith(('.c', '.h')):
                with open(os.path.join(mod, n)) as f:
                    src += f.read()
        self.assertRegex(src, r'#define DNV_DEADLINE_POLL_US\s+%d\b'
                         % (fo.DEADLINE_POLL_MS * 1000))
        self.assertIn('lease_ms / %du' % fo.LEASE_POLLS, src)

    def test_budgets(self):
        t = T()
        b = fo.budget('handover', t)
        self.assertEqual((b['at_target_s'], b['guard_s']), (2.0, 30.0))
        # a handover opens without the lease wait (its starts clean): the bring-up alone
        self.assertAlmostEqual(b['pause_s'], fo.BRING_UP_S)
        self.assertAlmostEqual(fo.budget('takeover', t)['pause_s'], 4 + 3 + fo.BRING_UP_S)
        self.assertEqual(fo.budget('takeover', t)['at_target_s'], 0.0)
        # fenced while serving: min(H, L + L/16, C): the lease's 4.25 s at 4 s; the hold's
        # below it; at a lease of 10 s the hold's 10 s, or the lease's 10.625 s at a hold of 19 s
        self.assertEqual(fo.budget('deposed_fenced', t)['at_target_s'], 4.25)
        self.assertEqual(fo.budget('deposed_fenced', T(hold_ms=3000))['at_target_s'], 3.0)
        self.assertEqual(fo.budget('deposed_fenced', T(lease_ms=10000))['at_target_s'], 10.0)
        self.assertEqual(fo.budget('deposed_fenced', T(lease_ms=10000, hold_ms=19000))
                         ['at_target_s'], 10.625)
        self.assertIsNone(fo.budget('deposed_fenced', t)['guard_s'])
        # hung: the stop, then as fenced, capped at C (20 s)
        self.assertEqual(fo.budget('hung', t, stop_s=15)['at_target_s'], 19.25)
        self.assertEqual(fo.budget('hung', t, stop_s=16)['at_target_s'], 20.0)
        self.assertEqual(fo.budget('park', t, park_s=35)['pause_s'], 35)
        self.assertEqual(fo.budget('read_only', t)['guard_s'], fo.PAUSE_GUARD_S)
        with self.assertRaises(ValueError):
            fo.budget('meteor', t)
        for k in fo.FAULT_KINDS:
            self.assertLess(fo.budget(k, t)['at_target_s'] * 1000, t['io_timeout_ms'], k)
        # a host whose IO timeout is shorter than the fenced bound (the lease's 4.25 s at a
        # lease of 4 s; the hold's 10 s at 10 s): the fenced budget is past it
        self.assertTrue(fo.at_target_problems(T(io_timeout_ms=4000)))
        self.assertEqual(fo.at_target_problems(T(io_timeout_ms=4300)), [])
        self.assertTrue(fo.at_target_problems(T(lease_ms=10000, io_timeout_ms=9000)))


def ev(name, mono, **kw):
    d = {'event': name, 'mono': mono}
    d.update(kw)
    return d


class Timings(unittest.TestCase):
    EVENTS = [ev('fault', 100.0), ev('promote', 101.0), ev('term', 101.1, term=2),
              ev('fence_confirmed', 101.5, last=101.4, all=True), ev('legs_attached', 101.6),
              ev('mirrors_started', 101.8), ev('store_loaded', 102.3), ev('gates_attached', 102.5),
              ev('lease_waited', 114.4), ev('ana_optimized', 114.5)]

    def test_timing(self):
        tm = fo.timing(self.EVENTS, 100.0)
        self.assertEqual(tm['steps']['fault'], 0.0)
        self.assertEqual(tm['steps']['store_loaded'], 2.3)
        self.assertEqual(tm['total_s'], 14.5)
        self.assertEqual(fo.timing(self.EVENTS, 100.0, exclude_s=1.5)['total_s'], 13.0)
        self.assertIsNone(fo.timing(self.EVENTS[:4], 100.0)['total_s'])
        # events before t0 are left out; the first occurrence counts
        tm = fo.timing([ev('x', 99.0), ev('x', 100.5), ev('x', 101.0)], 100.0)
        self.assertEqual(tm['steps'], {'x': 0.5})

    def test_merge(self):
        a = [ev('b', 2.0)]
        b = [ev('a', 1.0), ev('c', 3.0)]
        self.assertEqual([e['event'] for e in fo.merge_timelines(a, b)], ['a', 'b', 'c'])

    def test_lease_wait(self):
        self.assertEqual(fo.lease_wait_problems(self.EVENTS, 2, 10000, 3.0), [])
        early = [e if e['event'] != 'ana_optimized' else ev('ana_optimized', 112.0)
                 for e in self.EVENTS]
        p = fo.lease_wait_problems(early, 2, 10000, 3.0)
        self.assertEqual(len(p), 1)
        self.assertIn('want at least 13.000 s', p[0])
        self.assertEqual(fo.lease_wait_problems(self.EVENTS[:5], 2, 10000, 3.0),
                         ['term 2: never went optimized'])
        # a pass that did not confirm every leg does not count
        partial = [e if e['event'] != 'fence_confirmed' else dict(e, all=False)
                   for e in self.EVENTS]
        self.assertIn('without a complete fence pass', fo.lease_wait_problems(partial, 2, 10000,
                                                                              3.0)[0])
        # the last complete pass before the optimized state is the one that counts
        two = self.EVENTS[:4] + [ev('fence_confirmed', 110.0, last=109.0, all=True)] \
            + self.EVENTS[4:]
        self.assertEqual(len(fo.lease_wait_problems(two, 2, 10000, 3.0)), 1)

    def test_lease_wait_m6_rule(self):
        """The rule with a DN down: a pass that confirmed the legs given to a start serves, a DN
        down or not; the wait still counts from that pass's last confirmation."""
        partial = [e if e['event'] != 'fence_confirmed' else dict(e, all=False)
                   for e in self.EVENTS]
        self.assertEqual(fo.lease_wait_problems(partial, 2, 10000, 3.0, complete=False), [])
        early = [e if e['event'] != 'ana_optimized' else ev('ana_optimized', 112.0)
                 for e in partial]
        p = fo.lease_wait_problems(early, 2, 10000, 3.0, complete=False)
        self.assertEqual(len(p), 1)
        self.assertIn('want at least 13.000 s', p[0])
        # the last pass of any kind before the optimized state counts
        two = partial[:4] + [ev('fence_confirmed', 110.0, last=109.0, all=False)] + partial[4:]
        self.assertEqual(len(fo.lease_wait_problems(two, 2, 10000, 3.0, complete=False)), 1)
        none = [e for e in partial if e['event'] != 'fence_confirmed']
        self.assertEqual(fo.lease_wait_problems(none, 2, 10000, 3.0, complete=False),
                         ['term 2: optimized without a fence pass'])

    def test_lease_wait_per_pool(self):
        """Two pools promoted in one converge: their events interleave, and each pool's check
        reads its own (filtered by sp); unfiltered, p3's early open would hide behind p1's."""
        p1 = [dict(e, sp='01') for e in self.EVENTS]
        p3 = [ev('term', 101.2, term=2, sp='03'),
              ev('fence_confirmed', 104.0, last=103.9, all=True, sp='03'),
              ev('ana_optimized', 115.0, sp='03')]       # 11.1 s after its confirmation
        both = p1 + p3
        self.assertEqual(fo.lease_wait_problems(both, 2, 10000, 3.0, sp='01'), [])
        p = fo.lease_wait_problems(both, 2, 10000, 3.0, sp='03')
        self.assertEqual(len(p), 1)
        self.assertIn('want at least 13.000 s', p[0])

    def test_lease_wait_from_the_dns(self):
        """The lease wait judged from the DNs' own confirmations and the RPC that set the
        listener optimized, not from the agent's own timeline."""
        confirms = {'4421': 100.3, '4422': 101.6, '4423': 103.1}
        self.assertEqual(fo.lease_wait_dn_problems(confirms, 116.2, 2, 10000, 3.0), [])
        # a wait counted from the first confirmation (an agent that took the wrong one)
        p = fo.lease_wait_dn_problems(confirms, 113.4, 2, 10000, 3.0)
        self.assertEqual(len(p), 1)
        self.assertIn('port 4423', p[0])
        self.assertIn('no RPC',
                      fo.lease_wait_dn_problems(confirms, None, 2, 10000, 3.0)[0])
        self.assertIn('no DN recorded', fo.lease_wait_dn_problems({}, 120.0, 2, 10000, 3.0)[0])
        recs = [{'method': 'nvmf_subsystem_listener_set_ana_state', 'mono': 110.0,
                 'params': {'nqn': 'nqn:p3', 'ana_state': 'optimized'}},
                {'method': 'nvmf_subsystem_listener_set_ana_state', 'mono': 111.0,
                 'params': {'nqn': 'nqn:p1', 'ana_state': 'inaccessible'}},
                {'method': 'nvmf_subsystem_listener_set_ana_state', 'mono': 112.0,
                 'params': {'nqn': 'nqn:p1', 'ana_state': 'optimized'},
                 'error': {'code': -32602}},
                {'method': 'nvmf_subsystem_listener_set_ana_state', 'mono': 116.2,
                 'params': {'nqn': 'nqn:p1', 'ana_state': 'optimized'}}]
        self.assertEqual(fo.first_optimized(recs, ['nqn:p1']), 116.2)
        self.assertEqual(fo.first_optimized(recs, ['nqn:p3']), 110.0)
        self.assertIsNone(fo.first_optimized(recs, ['nqn:p2']))

    def test_pool_attaches(self):
        recs = [{'method': 'bdev_nvme_attach_controller', 'mono': 1.0, 'params': {'name': 'a1'}},
                {'method': 'bdev_nvme_attach_controller', 'mono': 2.0, 'params': {'name': 'b1'}},
                {'method': 'dnv_mirror_start', 'mono': 3.0, 'params': {'name': 'a1'}}]
        self.assertEqual([x['mono'] for x in fo.pool_attaches(recs, ['a1', 'a2'])], [1.0])

    def test_pause_guard(self):
        t = T()
        self.assertEqual(fo.pause_guard_s(t, 'handover'), 30.0)
        self.assertEqual(fo.pause_guard_s(t, 'takeover', own_s=15.0), 45.0)
        # a kind the case shapes (no guard in the budget) is guarded as a takeover
        self.assertEqual(fo.pause_guard_s(t, 'deposed_fenced', own_s=16.5), 46.5)
        self.assertEqual(fo.pause_guard_s(t, 'level', own_s=10.0), 40.0)
        ok = {'spdk': {'max_pause_ms': 11015.0, 'max_ok_pause_ms': 13700.0},
              'kernel': {'max_io_ms': 13624.4}}
        self.assertEqual(fo.pause_problems(ok, 30.0, 'handover (a)'), [])
        # the SPDK host failing IO from ANATT on: its failures end max_pause_ms, not the guard
        long_ = {'spdk': {'max_pause_ms': 11015.0, 'max_ok_pause_ms': 100100.0},
                 'kernel': {'max_io_ms': 100500.0}}
        p = fo.pause_problems(long_, 30.0, 'handover (a)')
        self.assertEqual(len(p), 2)
        self.assertIn('kernel host IO took 100500 ms', p[0])
        self.assertIn('no IO successfully for 100100 ms', p[1])
        # no kernel host; an old result without max_ok_pause_ms reads max_pause_ms
        self.assertEqual(len(fo.pause_problems({'spdk': {'max_pause_ms': 31000.0}}, 30.0, 'x')),
                         1)
        self.assertEqual(fo.pause_problems({}, 30.0, 'x'), [])

    def test_attach_after_confirm(self):
        recs = [{'method': 'bdev_nvme_attach_controller', 'mono': 10.0,
                 'params': {'name': 'c1', 'trsvcid': '4421'}},
                {'method': 'dnv_mirror_start', 'mono': 9.0, 'params': {}},
                {'method': 'bdev_nvme_attach_controller', 'mono': 10.2,
                 'params': {'name': 'c2', 'trsvcid': '4422'}}]
        self.assertEqual(fo.attach_problems(recs, {'4421': 9.9, '4422': 10.1}), [])
        p = fo.attach_problems(recs, {'4421': 10.5})
        self.assertEqual(len(p), 2)
        self.assertIn('before its DN', p[0])
        self.assertIn('confirmed nothing', p[1])


def mirrors(*states):
    """{name: status} of the pool's mirrors as dnv_mirror_get answers them: each state
    'clean', 'unclean', 'created', 'forced', 'missing', 'frozen' or 'old' (another term)."""
    out = {}
    for i, x in enumerate(states):
        st = {'name': 'm%d' % i, 'state': 'running', 'term': 2, 'clean_start': x == 'clean'}
        if x == 'forced':
            st['forced'] = True
        if x == 'frozen':
            st.update(state='frozen', clean_start=True)
        if x == 'old':
            st.update(term=1, clean_start=True)
        out['m%d' % i] = None if x == 'missing' else st
    return out


class LeaseSkipped(unittest.TestCase):
    """The checks of a promotion whose wait may be skipped on evidence (decision row 139; cn.py
    step 13): which rule holds is read from the new primary's mirrors, every one running under
    the term with a clean start after a complete fence pass; then lease_skipped, no
    lease_waited, and the listener optimized no earlier than the last fence confirmation;
    otherwise the lease wait, and a lease_skipped is a problem that names the mirrors."""
    SKIP = [ev('fault', 100.0), ev('promote', 101.0), ev('term', 101.1, term=2),
            ev('fence_confirmed', 101.5, last=101.4, all=True), ev('legs_attached', 101.6),
            ev('mirrors_started', 101.8), ev('store_loaded', 102.0),
            ev('gates_attached', 102.1), ev('lease_skipped', 102.15, term=2, mirrors=2),
            ev('ana_optimized', 102.2)]
    CONFIRMS = {'4421': 101.3, '4422': 101.4}

    def probs(self, events, ms, optimized=102.2, confirms=None, **kw):
        return fo.lease_problems(events, ms, 2, 10000, 3.0,
                                 self.CONFIRMS if confirms is None else confirms, optimized,
                                 **kw)

    def test_the_evidence(self):
        self.assertEqual(fo.skip_expected(self.SKIP, mirrors('clean', 'clean'), 2), (True, []))
        for x in ('unclean', 'created', 'forced', 'missing', 'frozen', 'old'):
            ok, why = fo.skip_expected(self.SKIP, mirrors('clean', x), 2)
            self.assertFalse(ok, x)
            self.assertEqual(len(why), 1, (x, why))
            self.assertIn('mirror m1', why[0])
        self.assertIn('a forced start', fo.skip_expected(self.SKIP, mirrors('forced'), 2)[1][0])
        self.assertEqual(fo.skip_expected(self.SKIP, {}, 2), (False, ['no mirror']))
        # a pass that did not confirm every leg: no evidence, whatever the mirrors say
        partial = [dict(e, all=False) if e['event'] == 'fence_confirmed' else e
                   for e in self.SKIP]
        self.assertEqual(fo.skip_expected(partial, mirrors('clean', 'clean'), 2),
                         (False, ['the fence pass of the lease step did not confirm every leg']))
        # a complete pass only after the listener went optimized does not count
        late = [e for e in self.SKIP if e['event'] != 'fence_confirmed'] + [
            ev('fence_confirmed', 103.0, last=102.9, all=True)]
        self.assertEqual(fo.skip_expected(late, mirrors('clean', 'clean'), 2),
                         (False, ['no fence pass before the lease step']))

    def test_a_correct_skip_passes(self):
        ms = mirrors('clean', 'clean')
        self.assertEqual(self.probs(self.SKIP, ms), [])
        self.assertEqual(self.probs(self.SKIP, ms, expect='skip'), [])
        # a promotion the caller expected to wait (a takeover) that started clean
        p = self.probs(self.SKIP, ms, expect='wait')
        self.assertEqual(len(p), 1)
        self.assertIn('should wait one lease', p[0])
        # per pool: another pool's events do not count
        other = [dict(e, sp='03') for e in self.SKIP]
        mine = [dict(e, sp='01') for e in self.SKIP]
        self.assertEqual(self.probs(other + mine, ms, sp='01'), [])

    def test_a_skip_with_an_unclean_mirror_fails(self):
        for x in ('unclean', 'created', 'forced', 'missing'):
            p = self.probs(self.SKIP, mirrors('clean', x))
            skipped = [t for t in p if 'the lease wait was skipped' in t]
            self.assertEqual(len(skipped), 1, (x, p))
            self.assertIn('mirror m1', skipped[0])
            # and the wait itself: 13 s from the last confirmation, by the timeline and the DNs
            self.assertTrue(any('want at least 13.000 s' in t for t in p), p)
            self.assertTrue(any('DNs\' last confirmation' in t for t in p), p)
        p = self.probs(self.SKIP, mirrors('clean', 'unclean'), expect='skip')
        self.assertIn('should skip the lease wait, but mirror m1', p[0])

    def test_a_wait_shorter_than_lease_and_margin_fails(self):
        ms = mirrors('unclean', 'clean')
        waited = Timings.EVENTS
        self.assertEqual(self.probs(waited, ms, optimized=114.5,
                                    confirms={'4421': 101.4}), [])
        self.assertEqual(self.probs(waited, ms, optimized=114.5, confirms={'4421': 101.4},
                                    expect='wait'), [])
        early = [e if e['event'] != 'ana_optimized' else ev('ana_optimized', 112.0)
                 for e in waited]
        p = self.probs(early, ms, optimized=112.0, confirms={'4421': 101.4})
        self.assertEqual(len(p), 2, p)
        self.assertIn('want at least 13.000 s', p[0])
        self.assertIn('one lease and the margin', p[1])
        # a takeover the caller expected to skip
        p = self.probs(waited, ms, optimized=114.5, confirms={'4421': 101.4}, expect='skip')
        self.assertEqual(len(p), 1)
        self.assertIn('should skip the lease wait, but mirror m0', p[0])

    def test_clean_mirrors_but_the_agent_waited(self):
        """Every mirror clean after a complete pass: a wait is a problem, even a long one."""
        p = self.probs(Timings.EVENTS, mirrors('clean', 'clean'), optimized=114.5)
        self.assertEqual(len(p), 2, p)
        self.assertIn('no lease_skipped', p[0])
        self.assertIn('waited one lease', p[1])

    def test_a_skip_still_comes_after_the_fence(self):
        ms = mirrors('clean', 'clean')
        early = [dict(e, last=102.3) if e['event'] == 'fence_confirmed' else e
                 for e in self.SKIP]
        p = self.probs(early, ms)
        self.assertEqual(len(p), 1, p)
        self.assertIn('optimized 0.100 s before the last fence confirmation', p[0])
        p = self.probs(self.SKIP, ms, confirms={'4421': 101.3, '4423': 102.5})
        self.assertEqual(len(p), 1, p)
        self.assertIn("0.300 s before the DNs' last confirmation (port 4423)", p[0])
        self.assertIn('no RPC', self.probs(self.SKIP, ms, optimized=None)[0])
        self.assertIn('no DN recorded', self.probs(self.SKIP, ms, confirms={})[0])
        self.assertEqual(self.probs(self.SKIP[:-1], ms), ['term 2: never went optimized'])

    def test_no_complete_pass_keeps_the_wait(self):
        """Clean mirrors, but a leg not fenced in the pass: the wait holds (the rule with a DN
        down judges the timeline with complete False), and a skip is a problem."""
        partial = [dict(e, all=False) if e['event'] == 'fence_confirmed' else e
                   for e in self.SKIP]
        p = self.probs(partial, mirrors('clean', 'clean'), complete=False)
        self.assertTrue(any('want at least 13.000 s' in t for t in p), p)
        self.assertTrue(any('the lease wait was skipped, but the fence pass of the lease step '
                            'did not confirm every leg' in t for t in p), p)

    # pass 1 confirmed every leg with a slice not up (step 13 decides nothing), pass 2 left a
    # leg unfenced (its DN down) with every slice up: step 13 is decided in pass 2
    TWO_PASSES = [ev('fault', 100.0), ev('promote', 101.0), ev('term', 101.1, term=2),
                  ev('fence_confirmed', 101.5, last=101.4, all=True, legs=4),
                  ev('legs_attached', 101.6), ev('mirrors_started', 101.8),
                  ev('fence_confirmed', 103.5, last=103.4, all=False, legs=2),
                  ev('store_loaded', 104.0), ev('gates_attached', 104.1)]
    TWO_CONFIRMS = {'4421': 103.3, '4422': 103.4}
    LACKING = 'the fence pass of the lease step did not confirm every leg'

    def test_the_decision_pass(self):
        """decision_pass: step 13's event (lease_skipped or lease_waited, else the first
        ana_optimized) and the last fence_confirmed before it, not a later pass's."""
        skipped = self.TWO_PASSES + [ev('lease_skipped', 104.15), ev('ana_optimized', 104.2)]
        i, fence = fo.decision_pass(skipped)
        self.assertEqual((skipped[i]['event'], fence['mono']), ('lease_skipped', 103.5))
        # without a lease event, the first ana_optimized
        i, fence = fo.decision_pass(self.TWO_PASSES + [ev('ana_optimized', 104.2)])
        self.assertEqual((i, fence['mono']), (len(self.TWO_PASSES), 103.5))
        # a pass after the decision (the term served, the listener optimized a pass later)
        later = self.TWO_PASSES + [ev('lease_waited', 116.45),
                                   ev('fence_confirmed', 117.0, last=116.9, all=True),
                                   ev('ana_optimized', 117.1)]
        self.assertEqual(fo.decision_pass(later)[1]['mono'], 103.5)
        self.assertEqual(fo.decision_pass([]), (0, None))
        self.assertEqual(fo.decision_pass(self.TWO_PASSES[:3])[1], None)

    def test_a_skip_is_judged_by_its_own_pass(self):
        """The agent decides step 13 per pass (cn.py: a skip needs the pass it is in to have
        confirmed every leg): an earlier complete pass of the term is no evidence for a skip
        decided in a pass that left a leg unfenced."""
        ms = mirrors('clean', 'clean')
        skipped = self.TWO_PASSES + [ev('lease_skipped', 104.15, term=2, mirrors=2),
                                     ev('ana_optimized', 104.2)]
        self.assertEqual(fo.skip_expected(skipped, ms, 2), (False, [self.LACKING]))
        p = self.probs(skipped, ms, optimized=104.2, confirms=self.TWO_CONFIRMS)
        self.assertIn('term 2: the lease wait was skipped, but %s' % self.LACKING, p)
        # and the wait it skipped: 13 s from the confirmations, by the timeline and the DNs
        self.assertTrue(any('want at least 13.000 s' in t for t in p), p)
        self.assertTrue(any('DNs\' last confirmation' in t for t in p), p)
        p = self.probs(skipped, ms, optimized=104.2, confirms=self.TWO_CONFIRMS,
                       expect='skip')
        self.assertEqual(p[0], 'term 2: the promotion should skip the lease wait, but %s'
                         % self.LACKING)
        p = self.probs(skipped, ms, optimized=104.2, confirms=self.TWO_CONFIRMS,
                       complete=False)
        self.assertIn('term 2: the lease wait was skipped, but %s' % self.LACKING, p)
        # lease_skip_problems alone (a caller that expects the skip) names the pass too
        self.assertEqual(fo.lease_skip_problems(skipped, 2), ['term 2: %s' % self.LACKING])

    def test_a_wait_is_judged_by_its_own_pass(self):
        """The same two passes, and the agent waited (the pass of its decision left a leg
        unfenced): right, and no problem, although an earlier pass of the term confirmed every
        leg."""
        ms = mirrors('clean', 'clean')
        waited = self.TWO_PASSES + [ev('lease_waited', 116.45, term=2, legs=2, unfenced=[3, 4]),
                                    ev('ana_optimized', 116.5)]
        self.assertEqual(fo.skip_expected(waited, ms, 2), (False, [self.LACKING]))
        for kw in ({}, {'expect': 'wait'}, {'complete': False}):
            self.assertEqual(self.probs(waited, ms, optimized=116.5, confirms=self.TWO_CONFIRMS,
                                        **kw), [], kw)
        # the converse: pass 1 left a leg unfenced, pass 2 confirmed every leg and skipped
        swapped = [dict(e, all=not e['all']) if e['event'] == 'fence_confirmed' else e
                   for e in self.TWO_PASSES] + [ev('lease_skipped', 104.15, term=2, mirrors=2),
                                                ev('ana_optimized', 104.2)]
        self.assertEqual(fo.skip_expected(swapped, ms, 2), (True, []))
        self.assertEqual(self.probs(swapped, ms, optimized=104.2, confirms=self.TWO_CONFIRMS,
                                    expect='skip'), [])

    def test_promotion_checks_read_the_new_primarys_mirrors(self):
        """promotion_checks passes the new primary's mirrors (mirror_statuses), the pool's
        lease, the agent's margin, the DNs' confirmations, the first optimized RPC and expect
        to lease_problems, and fails on what it reports; the wait's seconds end at
        lease_skipped."""
        tl = [dict(e, sp=names.hex16(1)) for e in self.SKIP]
        agent = types.SimpleNamespace(timeline=tl, lease_margin_s=3.0)
        pool = types.SimpleNamespace(id=1, name='p1', lease_ms=10000, slices=[1],
                                     subsystems=[types.SimpleNamespace(nqn='nqn:p1')])
        r = types.SimpleNamespace(cluster=0x1234, pool=lambda p: pool,
                                  cn=lambda n: types.SimpleNamespace(id=2),
                                  legs=lambda p: [])
        recs = [{'method': 'nvmf_subsystem_listener_set_ana_state', 'mono': 102.2,
                 'params': {'nqn': 'nqn:p1', 'ana_state': 'optimized'}}]
        log_ = types.SimpleNamespace(since=lambda mark, actor: recs)
        w = types.SimpleNamespace(record=r, rpc_log=lambda n: log_)
        seen = {}

        def statuses(w_, p, name):
            seen['cn'] = name
            return seen['mirrors']
        with mock.patch.object(fo.cn, 'agent', lambda w_, n: agent), \
                mock.patch.object(fo, 'confirms_by_port', lambda w_, p: dict(self.CONFIRMS)), \
                mock.patch.object(fo, 'mirror_statuses', statuses):
            seen['mirrors'] = mirrors('clean', 'clean')
            self.assertEqual(fo.promotion_checks(w, 'p1', 'cn_b', 0, 0, 2, expect='skip'),
                             0.05)
            self.assertEqual(seen['cn'], 'cn_b')
            seen['mirrors'] = mirrors('clean', 'unclean')
            with self.assertRaises(common.TestFail) as cm:
                fo.promotion_checks(w, 'p1', 'cn_b', 0, 0, 2)
            self.assertIn('the lease wait was skipped, but mirror m1', str(cm.exception))
            seen['mirrors'] = mirrors('clean', 'clean')
            with self.assertRaises(common.TestFail) as cm:
                fo.promotion_checks(w, 'p1', 'cn_b', 0, 0, 2, expect='wait')
            self.assertIn('should wait one lease', str(cm.exception))


class Expectations(unittest.TestCase):
    """Every promotion the lab's flows check states which rule it must take (the lane flows are
    not run on the build host: this reads their source): a planned handover the skip, every
    takeover, deposed or forced promotion the wait (the old primary never stopped its mirrors
    in order)."""

    def calls(self):
        here = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', 'dnvlab')
        out = []
        for name in sorted(os.listdir(here)):
            if not name.endswith('.py'):
                continue
            with open(os.path.join(here, name)) as f:
                tree = ast.parse(f.read())
            for fn in ast.walk(tree):
                if not isinstance(fn, ast.FunctionDef):
                    continue
                for n in ast.walk(fn):
                    if isinstance(n, ast.Call) and getattr(n.func, 'attr', getattr(
                            n.func, 'id', None)) in ('promotion_checks', 'takeover'):
                        kw = {k.arg: k.value for k in n.keywords}
                        out.append((name, fn.name, getattr(n.func, 'attr', getattr(
                            n.func, 'id', None)), kw.get('expect')))
        return out

    def test_every_promotion_states_its_rule(self):
        checks = [(m, f, ast.unparse(e) if e is not None else None)
                  for m, f, what, e in self.calls() if what == 'promotion_checks']
        self.assertIn(('failover.py', 'handover', "'skip'"), checks)
        self.assertIn(('failover.py', 'takeover', 'expect'), checks)
        others = [x for x in checks if x[0] != 'failover.py']
        self.assertEqual(len(others), 9, others)
        self.assertEqual({x[2] for x in others}, {"'wait'"}, others)
        # takeover() waits unless told otherwise; only the hazard case tells it, and only its
        # part 3 (the old primary's mirrors stopped in order by the worker before the
        # promotion: clean starts) to skip
        self.assertEqual(inspect.signature(fo.takeover).parameters['expect'].default, 'wait')
        self.assertEqual([(m, f, ast.unparse(e)) for m, f, what, e in self.calls()
                          if what == 'takeover' and e is not None],
                         [('hazard.py', '_event', "'skip' if part == '3' else 'wait'")])


class Sequences(unittest.TestCase):
    RELEASE = ['nvmf_subsystem_listener_set_ana_state', 'dnv_gate_set_mode', 'dnv_gate_suspend',
               'bdev_lvol_unload_lvstore', 'dnv_concat_delete', 'dnv_mirror_stop',
               'dnv_mirror_stop'] + ['bdev_nvme_detach_controller'] * 6

    def test_release(self):
        pat = fo.teardown_pattern(True)
        self.assertEqual(fo.match_sequence(self.RELEASE, pat), [])
        self.assertTrue(fo.match_sequence(self.RELEASE[:-1], pat))
        self.assertTrue(fo.match_sequence(self.RELEASE + ['dnv_mirror_stop'], pat))
        swapped = list(self.RELEASE)
        swapped[3], swapped[4] = swapped[4], swapped[3]
        self.assertTrue(fo.match_sequence(swapped, pat))

    def test_the_fixed_release_of_a_suspended_gate(self):
        steps = [('dnv_gate_set_mode', 1, 1), ('dnv_gate_resume', 1, 1),
                 ('dnv_gate_suspend', 1, 1)]
        pat = fo.teardown_pattern(True, gate_steps=steps)
        have = self.RELEASE[:2] + ['dnv_gate_resume'] + self.RELEASE[2:]
        self.assertEqual(fo.match_sequence(have, pat), [])
        self.assertTrue(fo.match_sequence(self.RELEASE, pat))      # no resume: no match

    def test_deposed(self):
        have = ['dnv_mirror_freeze', 'nvmf_subsystem_listener_set_ana_state', 'dnv_gate_suspend',
                'bdev_lvol_unload_lvstore', 'dnv_concat_delete', 'dnv_mirror_delete',
                'dnv_mirror_delete', 'bdev_nvme_detach_controller']
        pat = fo.teardown_pattern(False, set_mode=(0, 1), detach_lo=0)
        self.assertEqual(fo.match_sequence(have, pat), [])
        # a mirror stop is not a deposed teardown
        bad = have[:5] + ['dnv_mirror_stop', 'dnv_mirror_delete'] + have[7:]
        self.assertTrue(fo.match_sequence(bad, pat))
        self.assertTrue(fo.match_sequence(have[1:], pat))        # no freeze

    def test_unload_retries(self):
        """An unload answered -EBUSY or -ENOMEM is sent again (cn._unload): the pattern takes
        up to cn.UNLOAD_TRIES calls per store, not one more."""
        rel = self.RELEASE
        i = rel.index('bdev_lvol_unload_lvstore')
        pat = fo.teardown_pattern(True)
        self.assertEqual(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore'] * 3
                                           + rel[i + 1:], pat), [])
        self.assertEqual(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore']
                                           * cn.UNLOAD_TRIES + rel[i + 1:], pat), [])
        self.assertTrue(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore']
                                          * (cn.UNLOAD_TRIES + 1) + rel[i + 1:], pat))


class HeldFence(unittest.TestCase):
    def test_held(self):
        c, sp, ct = 0x1234, 0x10, 0x11
        host = names.cntlr_host_nqn(c, sp, ct)
        calls = []

        def fence(dn_node, leg, term, new_host, old_host=None):
            calls.append(dn_node)
            return 1.0
        f = fo.held_fence(fence, [3])
        self.assertIs(f.inner, fence)
        self.assertEqual(f(names.hex16(1), 7, 4, host, None), 1.0)
        with self.assertRaises(dn.FenceError) as cm:
            f(names.hex16(3), 8, 4, host, None)
        self.assertEqual((cm.exception.reason, cm.exception.sp, cm.exception.term),
                         ('held', sp, 4))
        self.assertEqual(calls, [names.hex16(1)])


class GatesReleased(unittest.TestCase):
    """The fence watch's until() for a deposed CN's gates: every gate of the pool's namespaces
    on that CN no_base (a gate still suspended, until its release's deadline, or missing, is not
    released)."""

    def test_gates_released(self):
        r = types.SimpleNamespace(cluster=0x1234,
                                  pool=lambda name: types.SimpleNamespace(id=1),
                                  cn=lambda name: types.SimpleNamespace(id=2),
                                  namespaces=lambda p: [(None, types.SimpleNamespace(id=20)),
                                                        (None, types.SimpleNamespace(id=21))])
        w = types.SimpleNamespace(record=r)
        g20, g21 = names.ns_gate(0x1234, 2, 1, 20), names.ns_gate(0x1234, 2, 1, 21)
        states = {}
        with mock.patch.object(fo.flows, 'clients', lambda w_: lambda name: name), \
                mock.patch.object(fo.lstatus, 'gates', lambda cl: dict(states)):
            fn = fo.gates_released(w, 'cn_a', 'p1')
            states.update({g20: {'state': 'no_base'}, g21: {'state': 'suspended'}})
            self.assertFalse(fn())
            states[g21] = {'state': 'no_base'}
            self.assertTrue(fn())
            del states[g20]
            self.assertFalse(fn())


class Options(unittest.TestCase):
    class W:
        def __init__(self, **kw):
            self.args = argparse.Namespace(**dict(world.DEFAULTS, **kw))

    def test_add_args(self):
        ap = argparse.ArgumentParser()
        world.add_args(ap)
        fo.add_args(ap)
        a = ap.parse_args(['--parts', 'a,c', '--cn-dup-host', 'allow'])
        self.assertEqual((a.parts, a.cn_dup_host, a.hold_fence_s), ('a,c', 'allow', 15.0))

    def test_parts_and_policy(self):
        self.assertEqual(fo.parts(self.W(), 'abc'), ['a', 'b', 'c'])
        self.assertEqual(fo.parts(self.W(parts='c,a'), 'abc'), ['a', 'c'])
        with self.assertRaises(common.TestFail):
            fo.parts(self.W(parts='z'), 'abc')
        self.assertEqual(fo.cn_policy(self.W()), 'restrict')
        self.assertEqual(fo.cn_policy(self.W(cn_dup_host='allow')), 'allow')
        # --cn-dup-host wins over cn_restrict (the failover cases' start and the perf kit set
        # the latter)
        self.assertEqual(fo.cn_policy(self.W(cn_dup_host='allow', cn_restrict=True)), 'allow')
        self.assertEqual(fo.cn_policy(self.W(cn_dup_host='restrict', cn_restrict=False)),
                         'restrict')
        self.assertEqual(fo.cn_policy(self.W(cn_restrict=False)), 'allow')
        self.assertEqual(fo.opt(self.W(), 'park_s', 35.0), 35.0)

    def test_cn_restrict_in_every_case(self):
        """restrict_per_listener is the CNs' setting in every case (the cases of flows.py too);
        --cn-dup-host allow starts them with SPDK's default, an evidence run."""
        ap = argparse.ArgumentParser()
        world.add_args(ap)
        fo.add_args(ap)
        self.assertTrue(world.cn_restrict(world.options()))
        self.assertTrue(world.cn_restrict(world.options(ap.parse_args([]))))
        self.assertTrue(world.cn_restrict(world.options(ap.parse_args(['--cn-dup-host',
                                                                       'restrict']))))
        self.assertFalse(world.cn_restrict(world.options(ap.parse_args(['--cn-dup-host',
                                                                        'allow']))))
        with self.assertRaises(SystemExit):
            ap.parse_args(['--cn-restrict'])


if __name__ == '__main__':
    unittest.main()
