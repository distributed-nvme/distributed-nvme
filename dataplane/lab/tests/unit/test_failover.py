# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.failover: the timer rule, the budgets per fault, the agents' log records
(times, timeline events, calls, the DNs' confirmations), the takeover timings, the lease-wait and
attach-after-fence checks of a promotion (from the agents' logs), the typed reads (gates with no
base, the legs back), the RPC sequence matcher and the teardown patterns, the order of a planned
handover (HOLD, then FLIP) and of a takeover over stand-ins of the agents' calls, the held fence, the options. No socket, no SPDK."""

import argparse
import ast
import contextlib
import inspect
import os
import sys
import time
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import failover as fo, goagents, model, names, pbconv, world  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)

S = pbconv.schema()


def T(**kw):
    # the lab's defaults (test_the_defaults_hold ties them to model, world and cn)
    d = dict(lease_ms=4000, deadline_ms=2000, hold_ms=10000, margin_s=3.0,
             suspends_ms=(5000, 20000, 20000, 10000, 8000), io_timeout_ms=30000)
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
                          world.DEFAULTS['hold_ms'], fo.LEASE_MARGIN_S,
                          (fo.RELEASE_DEADLINE_MS, fo.HOLD_DEADLINE_MS, fo.RESTACK_DEADLINE_MS)
                          + fo.WORKER_SUSPEND_MS)
        self.assertEqual(fo.timer_problems(t2), [])
        self.assertEqual(t2['io_timeout_ms'], fo.IO_TIMEOUT_MS)
        self.assertEqual(t2, t)

    def test_the_defaults_are_f9(self):
        # decision row 140: lease 4 s, leg deadline 2 s, margin 3 s; the gate's hold 10 s; the
        # World's options and a new pool's record follow the constants
        self.assertEqual((model.LEASE_MS, model.DEADLINE_MS, model.HOLD_MS), (4000, 2000, 10000))
        # the margin is the one the scripted worker sends (BdevConf.lease_conf.margin_ms)
        self.assertEqual(fo.LEASE_MARGIN_S, 3.0)
        self.assertEqual(pbconv.Relay().margin_ms, 3000)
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

    def test_constants_are_the_agents(self):
        """The release deadlines, the store's unload tries and the margin are the Go CN agent's
        and the schema's (agent/cnagent, common; a check of the repository's sources, skipped
        where they are not)."""
        root = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..', '..')
        gates = os.path.join(root, 'agent', 'cnagent', 'gates.go')
        if not os.path.isfile(gates):
            self.skipTest('no Go sources beside the lab')
        src = ''
        for sub in (('agent', 'cnagent'), ('common',)):
            d = os.path.join(root, *sub)
            for n in sorted(os.listdir(d)):
                if n.endswith('.go') and not n.endswith('_test.go'):
                    with open(os.path.join(d, n)) as f:
                        src += f.read()
        self.assertRegex(src, r'releaseDeadlineMs\s*=\s*%d\b' % fo.RELEASE_DEADLINE_MS)
        self.assertRegex(src, r'storeUnloadTries\s*=\s*%d\b' % fo.UNLOAD_TRIES)
        self.assertRegex(src, r'MaxGateSuspendMs\s*=\s*%d\b' % fo.HOLD_DEADLINE_MS)
        self.assertRegex(src, r'DefaultMarginMs\s*=\s*%d\b' % pbconv.MARGIN_MS)
        # the planned handover's bounds (decision row 153): the term-served wait, the product's wait for
        # the release the lab logs a longer release against, and a takeover's demotion hold
        self.assertRegex(src, r'FenceRoundIntervals\s*=\s*%d\b' % fo.FENCE_ROUND_INTERVALS)
        self.assertRegex(src, r'DefaultHealthCheckInterval\s*=\s*%d\b' % fo.CNTLR_INTERVAL_S)
        self.assertRegex(src, r'DemotionHoldTimeout\s*=\s*%d\b' % int(fo.DEMOTION_HOLD_S))
        self.assertRegex(src, r'HandoverReleaseTimeout\s*=\s*%d\b' % int(fo.HANDOVER_RELEASE_S))
        # the wait for the release ends before the old primary's gates give up the HOLD
        self.assertLess(fo.HANDOVER_RELEASE_S * 1000, fo.HOLD_DEADLINE_MS)
        self.assertGreaterEqual(fo.HANDOVER_RELEASE_S, fo.DEMOTION_HOLD_S)

    def test_budgets(self):
        t = T()
        b = fo.budget('handover', t)
        # the HOLD queues a host command at the old primary until the FLIP, at most the gate's
        # longest suspend (20 s, below the host's 30 s)
        self.assertEqual((b['at_target_s'], b['guard_s']), (20.0, 30.0))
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
        self.assertTrue(any(x.startswith('deposed_fenced')
                            for x in fo.at_target_problems(T(io_timeout_ms=4000))))
        # (the handover's HOLD, 20 s, is past it too)
        self.assertEqual(fo.at_target_problems(T(io_timeout_ms=4300)),
                         ['handover: 20.0 s at a target, the host times out at 4300 ms'])
        self.assertEqual(fo.at_target_problems(T(io_timeout_ms=20001)), [])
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
    """The checks of a promotion whose wait may be skipped on evidence (decision row 139; the
    CN agent's step 13): which rule holds is read from the new primary's mirrors, every one
    running under the term with a clean start after a complete fence pass; then lease_skipped,
    no lease_waited, and the listener optimized no earlier than the last fence confirmation;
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
        """The agent decides step 13 per pass (a skip needs the pass it is in to have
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

    def test_promotion_checks_read_the_agents_logs(self):
        """promotion_checks reads the new primary's timeline and calls from its agent's log
        (from the marks given), the DNs' confirmations from theirs, the new primary's mirrors
        (mirror_statuses), the pool's lease and the margin the worker sends, passes them with
        expect to lease_problems, and fails on what it reports; the wait's seconds end at
        lease_skipped."""
        r = record()
        p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
        r.promote(p, 'cn_b')                    # term 2
        sp = names.hex16(p.id)
        nqn = r.add_subsystem(p).nqn
        agent = [log_rec(e['mono'], 'cn timeline', event=e['event'], sp_id=sp, cntlr_id=3,
                         term=2) for e in self.SKIP if e['event'] not in
                 ('fault', 'promote', 'fence_confirmed')]
        agent.append(log_rec(102.25, 'tgt rpc', method='nvmf_subsystem_listener_set_ana_state',
                             params={'nqn': nqn, 'ana_state': 'optimized'}, duration_ms=50))
        # another pool's events in the same log do not count
        agent.append(log_rec(101.0, 'cn timeline', event='ana_optimized',
                             sp_id=names.hex16(99), term=2))
        dns = {d.name: [log_rec(101.3 + 0.1 * i, 'dn fence confirmed', sp_id=p.id, term=2),
                        log_rec(90.0, 'dn fence confirmed', sp_id=p.id, term=1)]
               for i, d in enumerate(r.dns_of(p))}
        logs = dict(dns, cn_b=agent)
        w = types.SimpleNamespace(record=r, agent_records=lambda n, since=0: logs.get(n, []))
        seen = {}

        def statuses(w_, p_, name):
            seen['cn'] = name
            return seen['mirrors']
        with mock.patch.object(fo, 'mono_offset', lambda: OFFSET), \
                mock.patch.object(fo, 'mirror_statuses', statuses):
            seen['mirrors'] = mirrors('clean', 'clean')
            self.assertEqual(fo.promotion_checks(w, p, 'cn_b', 0, 0, 2, expect='skip'), 0.05)
            self.assertEqual(seen['cn'], 'cn_b')
            seen['mirrors'] = mirrors('clean', 'unclean')
            with self.assertRaises(common.TestFail) as cm:
                fo.promotion_checks(w, p, 'cn_b', 0, 0, 2)
            self.assertIn('the lease wait was skipped, but mirror m1', str(cm.exception))
            seen['mirrors'] = mirrors('clean', 'clean')
            with self.assertRaises(common.TestFail) as cm:
                fo.promotion_checks(w, p, 'cn_b', 0, 0, 2, expect='wait')
            self.assertIn('should wait one lease', str(cm.exception))
            # an attach before its DN's confirmation
            agent.append(log_rec(101.35, 'tgt rpc', method='bdev_nvme_attach_controller',
                                 params={'name': names.leg_ctrlr(r.cluster, r.cn('cn_b').id,
                                                                 p.id, r.legs(p)[0][2].id),
                                         'trsvcid': str(r.dns_of(p)[1].port)},
                                 duration_ms=10))
            with self.assertRaises(common.TestFail) as cm:
                fo.promotion_checks(w, p, 'cn_b', 0, 0, 2, expect='skip')
            self.assertIn('before its DN (port %d)' % r.dns_of(p)[1].port, str(cm.exception))


def record(dns=4, cns=2):
    r = model.Record(None, creation_epoch=1765000000)
    for i in range(dns):
        r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.%d' % (i + 2), '/img/dn%d' % i, 4 * sz.GiB)
    for i in range(cns):
        r.add_cn('cn_%s' % 'abcd'[i], 4430 + i, '127.0.1.%d' % (i + 1))
    return r


OFFSET = 1765000000.0       # the wall clock minus the monotonic clock of the records below


def iso(mono, offset=OFFSET, tz='Z'):
    """A Go slog time (RFC 3339, nanoseconds) of a lab monotonic time."""
    t = mono + offset
    whole = int(t)
    return time.strftime('%Y-%m-%dT%H:%M:%S', time.gmtime(whole)) + \
        '.%09d%s' % (int(round((t - whole) * 1e9)), tz)


def log_rec(mono, msg, **kw):
    d = {'time': iso(mono), 'level': 'INFO', 'msg': msg}
    d.update(kw)
    return d


class LogRecords(unittest.TestCase):
    """The agents' log records as the checks read them: Go's slog times, the CN agent's timeline
    events, the calls to dnv_tgt (their start), the DNs' confirmations of a pool's term, and the
    fence events made of them."""

    def test_times(self):
        self.assertEqual(fo.log_epoch('1970-01-01T00:00:01Z'), 1.0)
        self.assertAlmostEqual(fo.log_epoch('1970-01-01T00:00:01.5Z'), 1.5)
        self.assertAlmostEqual(fo.log_epoch('1970-01-01T00:00:01.123456789Z'), 1.123456789)
        # an offset: 01:00:00+01:00 is midnight UTC
        self.assertEqual(fo.log_epoch('1970-01-01T01:00:00+01:00'), 0.0)
        self.assertEqual(fo.log_epoch('1969-12-31T16:00:00-08:00'), 0.0)
        for bad in (None, '', 'yesterday', '1970-01-01'):
            self.assertIsNone(fo.log_epoch(bad))
        self.assertAlmostEqual(fo.log_mono({'time': iso(12.25)}, OFFSET), 12.25, places=5)
        self.assertIsNone(fo.log_mono({}, OFFSET))
        # the wall clock and the monotonic clock of this process
        now = fo.log_mono({'time': iso(time.monotonic(), fo.mono_offset())})
        self.assertLess(abs(now - time.monotonic()), 0.5)

    def test_timeline_and_calls(self):
        recs = [log_rec(10.0, 'cn timeline', event='term', sp_id='0000000000000001',
                        cntlr_id=3, term=2, trace_id='x'),
                log_rec(9.0, 'cn timeline', event='stripe_created', sp_id='0000000000000001',
                        stripe='s1', term=2),
                log_rec(11.0, 'tgt rpc', method='dnv_mirror_start', params={'name': 'm'},
                        duration_ms=250),
                log_rec(11.5, 'tgt rpc', method='bdev_get_bdevs', duration_ms=1,
                        error='boom'),
                {'msg': 'cn timeline', 'event': 'no time'},
                log_rec(12.0, 'cn data bitmap', mirror='m', token=4)]
        tl = fo.timeline_events(recs, OFFSET)
        self.assertEqual([e['event'] for e in tl], ['stripe_created', 'term'])
        self.assertEqual((tl[1]['sp'], tl[1]['term'], tl[1]['cntlr']),
                         ('0000000000000001', 2, 3))
        self.assertEqual(tl[0]['stripe'], 's1')
        self.assertNotIn('trace_id', tl[1])
        self.assertAlmostEqual(tl[1]['mono'], 10.0, places=5)
        calls = fo.rpc_records(recs, OFFSET)
        self.assertEqual([c['method'] for c in calls], ['dnv_mirror_start', 'bdev_get_bdevs'])
        # a call's mono is its start: the record is written when it ends
        self.assertAlmostEqual(calls[0]['mono'], 10.75, places=5)
        self.assertAlmostEqual(calls[0]['end'], 11.0, places=5)
        self.assertEqual((calls[0]['params'], calls[1]['error']), ({'name': 'm'}, 'boom'))

    def test_dn_confirmations(self):
        recs = [log_rec(20.0, 'dn fence begun', sp_id=1, term=3),
                log_rec(21.0, 'dn fence confirmed', sp_id=1, term=3),
                log_rec(25.0, 'dn fence confirmed', sp_id=1, term=3),
                log_rec(19.0, 'dn fence confirmed', sp_id=1, term=2),
                log_rec(22.0, 'dn fence taken as confirmed', sp_id=2, term=3)]
        self.assertAlmostEqual(fo.dn_confirm_time(recs, 1, 3, OFFSET), 21.0, places=5)
        self.assertAlmostEqual(fo.dn_confirm_time(recs, 1, 2, OFFSET), 19.0, places=5)
        self.assertAlmostEqual(fo.dn_confirm_time(recs, names.hex16(2), 3, OFFSET), 22.0,
                               places=5)
        self.assertIsNone(fo.dn_confirm_time(recs, 1, 4, OFFSET))
        evs = fo.fence_events({'dn2': 21.5, 'dn1': 21.0}, 3, 3, 'aa')
        self.assertEqual([(e['dn'], e['last'], e['all'], e['term'], e['sp']) for e in evs],
                         [('dn1', 21.0, False, 3, 'aa'), ('dn2', 21.5, False, 3, 'aa')])
        evs = fo.fence_events({'dn2': 21.5, 'dn1': 21.0, 'dn3': 22.0}, 3, 3)
        self.assertEqual([e['all'] for e in evs], [False, False, True])
        self.assertNotIn('sp', evs[0])


class FenceBeforeTerm(unittest.TestCase):
    """The protocol's order: the worker's fence round confirms the new term on the DNs before
    the new primary takes it (its term event); a fence event of the term counts before the term
    event, an older term's does not."""
    EVENTS = [ev('fence_confirmed', 100.4, last=100.4, all=False, term=2),
              ev('fence_confirmed', 100.5, last=100.5, all=True, term=2),
              ev('term', 101.0, term=2), ev('legs_attached', 101.6),
              ev('mirrors_started', 101.8), ev('store_loaded', 102.3),
              ev('gates_attached', 102.5), ev('lease_waited', 107.6),
              ev('ana_optimized', 107.7)]

    def test_the_wait_counts_from_the_fence_round(self):
        self.assertEqual(fo.lease_wait_problems(self.EVENTS, 2, 4000, 3.0), [])
        early = [e if e['event'] != 'ana_optimized' else ev('ana_optimized', 107.2)
                 for e in self.EVENTS]
        p = fo.lease_wait_problems(early, 2, 4000, 3.0)
        self.assertEqual(len(p), 1)
        self.assertIn('want at least 7.000 s', p[0])
        # an older term's confirmations are no fence pass of this term
        old = [dict(e, term=1) if e['event'] == 'fence_confirmed' else e for e in self.EVENTS]
        self.assertEqual(fo.lease_wait_problems(old, 2, 4000, 3.0),
                         ['term 2: optimized without a complete fence pass'])
        # the skip's evidence: every DN confirmed before the decision
        skip = [e for e in self.EVENTS if e['event'] not in ('lease_waited', 'ana_optimized')]
        skip += [ev('lease_skipped', 102.6), ev('ana_optimized', 102.7)]
        self.assertEqual(fo.skip_expected(skip, mirrors('clean', 'clean'), 2), (True, []))
        self.assertEqual(fo.lease_skip_problems(skip, 2), [])


class Expectations(unittest.TestCase):
    """Every promotion the lab's flows check states which rule it must take (the lane flows are
    not run on the build host: this reads their source): a planned handover the skip (but over
    a mirror that carries no_orderly, the wait), every takeover, deposed or forced promotion the
    wait (the old primary never stopped its mirrors in order)."""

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
                            n.func, 'id', None)) in ('promotion_checks', 'takeover',
                                                     'handover'):
                        kw = {k.arg: k.value for k in n.keywords}
                        out.append((name, fn.name, getattr(n.func, 'attr', getattr(
                            n.func, 'id', None)), kw.get('expect')))
        return out

    def test_every_promotion_states_its_rule(self):
        checks = [(m, f, ast.unparse(e) if e is not None else None)
                  for m, f, what, e in self.calls() if what == 'promotion_checks']
        self.assertIn(('failover.py', 'handover', 'expect'), checks)
        self.assertIn(('failover.py', 'takeover', 'expect'), checks)
        # handover() skips unless told otherwise; only gate_hold_resumed tells it to wait, since
        # its data mirror's writes failed on its one leg (no_orderly: no orderly-stop flag)
        self.assertEqual(inspect.signature(fo.handover).parameters['expect'].default, 'skip')
        handed = {(m, f, ast.unparse(e)) for m, f, what, e in self.calls()
                  if what == 'handover' and e is not None}
        self.assertEqual(handed, {('flows_go.py', 'gate_hold_resumed', "'wait'")})
        self.assertIn(('legflows.py', 'takeover_same', "'wait'"), checks)
        others = [x for x in checks if x[0] != 'failover.py']
        self.assertEqual({x[2] for x in others}, {"'wait'"}, others)
        # takeover() waits unless told otherwise; only the hazard case may tell it, and the
        # handover's fallback for an unserved primary (decision row 151), which judges by the mirrors
        # (the old primary may or may not have started them under its unserved term)
        self.assertEqual(inspect.signature(fo.takeover).parameters['expect'].default, 'wait')
        told = {(m, f, ast.unparse(e)) for m, f, what, e in self.calls()
                if what == 'takeover' and e is not None}
        self.assertLessEqual({m for m, f, _e in told if f != 'handover_unserved'},
                             {'hazard.py'})
        self.assertLessEqual({(m, e) for m, f, e in told if f == 'handover_unserved'},
                             {('failover.py', 'None')})


class Sequences(unittest.TestCase):
    """The CN agent's teardowns as call sequences: a planned handover's HOLD (no listener call,
    each gate suspended with its queue, clean unloads, mirror stops) and the deposed teardown
    (freeze, the listener inaccessible, each gate in fail_all and suspended, abandoned unloads,
    mirror deletes)."""
    HOLD = ['dnv_gate_suspend', 'bdev_lvol_unload_lvstore', 'dnv_concat_delete',
            'dnv_mirror_stop', 'dnv_mirror_stop'] + ['bdev_nvme_detach_controller'] * 6

    def test_hold(self):
        pat = fo.teardown_pattern(True)
        self.assertEqual(fo.match_sequence(self.HOLD, pat), [])
        self.assertTrue(fo.match_sequence(self.HOLD[:-1], pat))
        self.assertTrue(fo.match_sequence(self.HOLD + ['dnv_mirror_stop'], pat))
        swapped = list(self.HOLD)
        swapped[1], swapped[2] = swapped[2], swapped[1]
        self.assertTrue(fo.match_sequence(swapped, pat))
        # a snapshot barrier's suspend resumed first
        self.assertEqual(fo.match_sequence(['dnv_gate_resume'] + self.HOLD, pat), [])
        # the HOLD keeps the listener: an ANA call is no HOLD
        self.assertTrue(fo.match_sequence(['nvmf_subsystem_listener_set_ana_state'] + self.HOLD,
                                          pat))
        # stripes go after the gates and before the stores
        pat2 = fo.teardown_pattern(True, stripes=1)
        self.assertEqual(fo.match_sequence(self.HOLD[:1] + ['dnv_stripe_delete'] + self.HOLD[1:],
                                           pat2), [])

    def test_deposed(self):
        have = ['dnv_mirror_freeze', 'nvmf_subsystem_listener_set_ana_state', 'dnv_gate_suspend',
                'bdev_lvol_unload_lvstore', 'dnv_concat_delete', 'dnv_mirror_delete',
                'dnv_mirror_delete', 'bdev_nvme_detach_controller']
        pat = fo.teardown_pattern(False, set_mode=(0, 1), detach_lo=0)
        self.assertEqual(fo.match_sequence(have, pat), [])
        full = have[:2] + ['dnv_gate_set_mode'] + have[2:]
        self.assertEqual(fo.match_sequence(full, fo.teardown_pattern(False, detach_lo=0)), [])
        # a mirror stop is not a deposed teardown
        bad = have[:5] + ['dnv_mirror_stop', 'dnv_mirror_delete'] + have[7:]
        self.assertTrue(fo.match_sequence(bad, pat))
        self.assertTrue(fo.match_sequence(have[1:], pat))        # no freeze

    def test_deposed_gate_watch(self):
        """A fenced primary's gate watch resumes each held gate once before the freeze, while
        its lease still reads held: deposed_split takes those resumes, each answered one
        matched by its event before the frozen event, each failed one by the watch's record of
        a failed resume, and leaves the teardown that the pattern matches; the pattern alone
        takes no call before the freeze."""
        tear = ['dnv_mirror_freeze', 'nvmf_subsystem_listener_set_ana_state',
                'dnv_gate_suspend', 'bdev_lvol_unload_lvstore', 'dnv_concat_delete',
                'dnv_mirror_delete', 'dnv_mirror_delete', 'bdev_nvme_detach_controller']
        pat = fo.teardown_pattern(False, set_mode=(0, 1), detach_lo=0)
        gates = {'g1', 'g2'}

        def calls(pre, after=()):
            return list(pre) + [(m, None, True) for m in tear] + list(after)

        def ev(gate, why='error'):
            return (fo.GATE_WATCH_EVENT, gate, why)

        def rec(gate, start, why='error', early=True):
            return (gate, why, start + ' dnv_gate_get: no answer', early)
        frozen = ('frozen', None, None)
        res = ('dnv_gate_resume', 'g1', True)
        self.assertTrue(fo.match_sequence(['dnv_gate_resume'] + tear, pat))
        # nothing before the freeze
        self.assertEqual(fo.deposed_split(calls([]), [frozen], [], gates), ([], tear))
        # one resume of each gate, each with its event before the frozen event
        two = [res, ('dnv_gate_resume', 'g2', True)]
        probs, rest = fo.deposed_split(calls(two), [ev('g2'), ev('g1'), frozen], [], gates)
        self.assertEqual((probs, rest), ([], tear))
        self.assertEqual(fo.match_sequence(rest, pat), [])
        # a failed resume (no event, no memo) with the watch's record of a failed resume
        bad = ('dnv_gate_resume', 'g1', False)
        failed = rec('g1', fo.WATCH_RESUME_FAILED)
        self.assertEqual(fo.deposed_split(calls([bad]), [frozen], [failed], gates)[0], [])
        self.assertTrue(fo.deposed_split(calls([bad]), [frozen], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([bad]), [ev('g1'), frozen], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([]), [frozen], [failed], gates)[0])
        self.assertTrue(fo.deposed_split(calls([bad]), [frozen], [failed[:3] + (False,)],
                                         gates)[0])
        # ... sent again by the next round, which it answers
        self.assertEqual(fo.deposed_split(calls([bad, res]), [ev('g1'), frozen], [failed],
                                          gates)[0], [])
        # an answered resume whose listing after it failed: its record, its event
        unl = rec('g1', fo.WATCH_NOT_LISTED)
        self.assertEqual(fo.deposed_split(calls([res]), [ev('g1'), frozen], [unl], gates)[0],
                         [])
        self.assertTrue(fo.deposed_split(calls([]), [frozen], [unl], gates)[0])
        self.assertTrue(fo.deposed_split(calls([bad]), [frozen], [failed, unl], gates)[0])
        self.assertTrue(fo.deposed_split(calls([res]), [ev('g1'), frozen], [unl, unl],
                                         gates)[0])
        self.assertTrue(fo.deposed_split(calls([res]), [ev('g1'), frozen],
                                         [rec('g2', fo.WATCH_NOT_LISTED)], gates)[0])
        # any other record of the watch: another call failed, another reason, after the freeze
        for other in (rec('g1', 'mode pass:'), rec('g1', 'hold on no space:', 'no_space_stuck'),
                      rec('g1', fo.WATCH_NOT_LISTED, 'hold_deadline'),
                      rec('g1', fo.WATCH_NOT_LISTED, early=False)):
            self.assertTrue(fo.deposed_split(calls([res]), [ev('g1'), frozen], [other],
                                             gates)[0], other)
        # not matched: a resume without its event, an event without its resume
        self.assertTrue(fo.deposed_split(calls([res]), [frozen], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([]), [ev('g1'), frozen], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([res]), [ev('g2'), frozen], [], gates)[0])
        # the event after the frozen event, or another event after it
        self.assertTrue(fo.deposed_split(calls([res]), [frozen, ev('g1')], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([res]), [ev('g1'), frozen, ev('g2')], [],
                                         gates)[0])
        # a second resume of one gate after its answered one, a gate not of the pool, another
        # reason, another call
        self.assertTrue(fo.deposed_split(calls([res, res]), [ev('g1'), ev('g1'), frozen], [],
                                         gates)[0])
        self.assertTrue(fo.deposed_split(calls([res, bad]), [ev('g1'), frozen], [failed],
                                         gates)[0])
        self.assertTrue(fo.deposed_split(calls([('dnv_gate_resume', 'gx', True)]),
                                         [ev('gx'), frozen], [], gates)[0])
        self.assertTrue(fo.deposed_split(calls([res]), [ev('g1', 'hold_deadline'), frozen], [],
                                         gates)[0])
        mode = ('dnv_gate_set_mode', 'g1', True)
        self.assertTrue(fo.deposed_split(calls([mode]), [frozen], [], gates)[0])
        # a resume after the freeze is no teardown
        probs, rest = fo.deposed_split(calls([], [res]), [frozen], [], gates)
        self.assertEqual(probs, [])
        self.assertTrue(fo.match_sequence(rest, pat))
        # no freeze: every call is left to the pattern, which wants the freeze first
        probs, rest = fo.deposed_split([res], [ev('g1')], [], gates)
        self.assertTrue(probs)
        self.assertEqual(rest, ['dnv_gate_resume'])
        self.assertTrue(fo.match_sequence(rest, pat))

    def test_deposed_no_watch(self):
        """A primary deposed while every leg still admits it holds nothing in its gates:
        without watch, deposed_split takes no call before the freeze, and no event or failure
        record of the gate watch at all, even one that would match a resume."""
        tear = ['dnv_mirror_freeze', 'dnv_gate_suspend', 'dnv_mirror_delete']
        gates = {'g1'}
        frozen = ('frozen', None, None)
        res = ('dnv_gate_resume', 'g1', True)
        ok = [(m, None, True) for m in tear]
        ev = (fo.GATE_WATCH_EVENT, 'g1', 'error')
        self.assertEqual(fo.deposed_split(ok, [frozen], [], gates, watch=False), ([], tear))
        self.assertEqual(fo.deposed_split([res] + ok, [ev, frozen], [], gates)[0], [])
        self.assertTrue(fo.deposed_split([res] + ok, [ev, frozen], [], gates, watch=False)[0])
        self.assertTrue(fo.deposed_split(ok, [ev, frozen], [], gates, watch=False)[0])
        self.assertTrue(fo.deposed_split(ok, [frozen, ev], [], gates, watch=False)[0])
        self.assertTrue(fo.deposed_split(
            ok, [frozen], [('g1', 'error', fo.WATCH_RESUME_FAILED + ' x', True)], gates,
            watch=False)[0])

    def test_watch_failures(self):
        """The gate watch's failure records of one pool, in order, each marked before or after
        the pool's first frozen event; another pool's records and events left out."""
        sp, other = names.hex16(0x11), names.hex16(0x22)
        c, cn = names.hex16(1), names.hex16(2)

        def failed(spid, gate, err='resume the hold: x'):
            return {'msg': fo.MSG_GATE_WATCH_FAILED, 'cntlr': '%s-%s-%s-%s'
                    % (c, cn, spid, names.hex16(5)), 'gate': gate, 'why': 'error',
                    'error': err}

        def frozen(spid):
            return {'msg': fo.MSG_TIMELINE, 'event': 'frozen', 'sp_id': spid}
        recs = [failed(sp, 'g1'), failed(other, 'h1'), frozen(other), failed(sp, 'g2'),
                {'msg': 'tgt rpc', 'method': 'dnv_gate_resume'}, frozen(sp),
                failed(sp, 'g1', 'not listed: y'), frozen(sp)]
        self.assertEqual(fo.watch_failures(recs, sp), [
            ('g1', 'error', 'resume the hold: x', True),
            ('g2', 'error', 'resume the hold: x', True),
            ('g1', 'error', 'not listed: y', False)])
        self.assertEqual(fo.watch_failures(recs, other),
                         [('h1', 'error', 'resume the hold: x', True)])
        # the pool's id elsewhere in the key names another pool's cntlr
        self.assertEqual(fo.watch_failures([dict(failed(other, 'h2'), cntlr='%s-%s-%s-%s' % (
            sp, cn, other, sp))], sp), [])

    def test_unload_retries(self):
        """An unload answered -EBUSY or -ENOMEM is sent again: the pattern takes up to
        UNLOAD_TRIES calls per store, not one more."""
        rel = self.HOLD
        i = rel.index('bdev_lvol_unload_lvstore')
        pat = fo.teardown_pattern(True)
        self.assertEqual(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore'] * 3
                                           + rel[i + 1:], pat), [])
        self.assertEqual(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore']
                                           * fo.UNLOAD_TRIES + rel[i + 1:], pat), [])
        self.assertTrue(fo.match_sequence(rel[:i] + ['bdev_lvol_unload_lvstore']
                                          * (fo.UNLOAD_TRIES + 1) + rel[i + 1:], pat))


def ev_value(enum, name):
    return pbconv.enum_value(enum, name)


class TypedReads(unittest.TestCase):
    """The worker's decisions from the agents' typed reports: the old primary's gates with no
    base (the FLIP's end), the primary's slots (the legs back), and the check round."""

    def test_gates_no_base(self):
        info = S.CntlrInfo()
        info.ns_id_to_gate_info[20].state = ev_value('GateState', 'GATE_STATE_NO_BASE')
        info.ns_id_to_gate_info[21].state = ev_value('GateState', 'GATE_STATE_SUSPENDED')
        info.xfer_id_to_gate_info[30].state = ev_value('GateState', 'GATE_STATE_NO_BASE')
        self.assertFalse(fo.gates_no_base(info, [20, 21], [30]))
        self.assertTrue(fo.gates_no_base(info, [20, 22], [30]))     # no gate: no base
        info.ns_id_to_gate_info[21].state = ev_value('GateState', 'GATE_STATE_NO_BASE')
        self.assertTrue(fo.gates_no_base(info, [20, 21], [30]))
        info.xfer_id_to_gate_info[30].state = ev_value('GateState', 'GATE_STATE_ACTIVE')
        self.assertFalse(fo.gates_no_base(info, [20, 21], [30]))
        # the HOLD's suspend (base closed, mode pass) is not the FLIP; suspended in fail_all is
        # (the FLIP failed the queue; the HOLD's deadline alone ends the state)
        info.xfer_id_to_gate_info[30].state = ev_value('GateState', 'GATE_STATE_NO_BASE')
        info.ns_id_to_gate_info[21].state = ev_value('GateState', 'GATE_STATE_SUSPENDED')
        info.ns_id_to_gate_info[21].mode = ev_value('GateMode', 'GATE_MODE_PASS')
        self.assertFalse(fo.gates_no_base(info, [20, 21], [30]))
        info.ns_id_to_gate_info[21].mode = ev_value('GateMode', 'GATE_MODE_FAIL_ALL')
        self.assertTrue(fo.gates_no_base(info, [20, 21], [30]))
        info.ns_id_to_gate_info[21].state = ev_value('GateState', 'GATE_STATE_HELD')
        self.assertFalse(fo.gates_no_base(info, [20, 21], [30]))

    def info(self, slots, resync=False, grp=5):
        info = S.CntlrInfo()
        mi = info.grp_id_to_mirror_info[grp]
        mi.state = ev_value('MirrorState', 'MIRROR_STATE_RUNNING')
        mi.resync.active = resync
        for i, (leg, state, fill) in enumerate(slots):
            s = mi.slot_list.add(slot=i, leg_id=leg,
                                 state=ev_value('MirrorSlotState', 'MIRROR_SLOT_STATE_' + state))
            if fill:
                s.fill.total = 4
        return info

    def test_slots(self):
        info = self.info([(7, 'HEALTHY', False), (8, 'OUT', False), (9, 'FILLING', True),
                          (0, 'OUT', False)])
        c = fo.slot_counts(info, [5, 6])
        self.assertEqual((c['out'], c['filling'], c['other'], c['missing'], c['resync']),
                         ({5: [8]}, {5: [9]}, {}, [6], []))
        self.assertFalse(fo.legs_settled(info, [5]))
        self.assertTrue(fo.legs_settled(self.info([(7, 'HEALTHY', False),
                                                   (8, 'HEALTHY', False)]), [5]))
        # a fill, a resync, a failing slot, a group with no mirror: not settled
        self.assertFalse(fo.legs_settled(self.info([(7, 'HEALTHY', True)]), [5]))
        self.assertFalse(fo.legs_settled(self.info([(7, 'HEALTHY', False)], resync=True), [5]))
        self.assertFalse(fo.legs_settled(self.info([(7, 'FAILING', False)]), [5]))
        self.assertFalse(fo.legs_settled(self.info([(7, 'HEALTHY', False)]), [5, 6]))

    def test_check_round(self):
        r = record()
        p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
        q = r.create_pool('p2', ['cn_b'], legs=1, data_size=128 * sz.MiB)
        w = types.SimpleNamespace(record=r)
        asked = []

        class Client:
            def check(self, method, req):
                asked.append((method, req.cntlr_pointer.sp_id, req.revision))
                rep = S.CheckCntlrReply(revision=req.revision)
                rep.cntlr_info.term_served = 1
                return rep
        with mock.patch.object(goagents, 'client_of', lambda w_, n: Client()):
            rows = fo.check_round(w, 'cn_b')
        self.assertEqual(asked, [('CheckCntlr', p.id, p.revision),
                                 ('CheckCntlr', q.id, q.revision)])
        self.assertEqual(len(rows.replies), 2)
        # each reply kept as the cntlr's last typed info
        self.assertEqual(goagents.cntlr_info(w, q, r.primary(q)).term_served, 1)

    def test_cntlr_until(self):
        """A wait sends the cntlr its request again each round (an agent that waits answers
        PENDING and finishes on a later pass) and reads check rounds between; TimeoutError after
        the bound."""
        r = record()
        p = r.create_pool('p1', ['cn_a'], legs=1, data_size=128 * sz.MiB)
        w = types.SimpleNamespace(record=r)
        pushed, waits = [], []
        done = S.CntlrInfo(term_served=1)

        def wait(w_, p_, ct, pred, timeout, what=''):
            waits.append(timeout)
            if len(waits) < 3:
                raise TimeoutError('pending')
            self.assertTrue(pred(done))
            return done
        with mock.patch.object(goagents, 'push_cntlr',
                               lambda w_, p_, ct: pushed.append(ct.id) or (None, 0)), \
                mock.patch.object(goagents, 'wait_cntlr', wait):
            got = fo.cntlr_until(w, p, r.primary(p), lambda i: i.term_served == 1, 60.0, 'x',
                                 every=0.5)
            self.assertIs(got, done)
            self.assertEqual((len(pushed), waits), (3, [0.5, 0.5, 0.5]))
            # a bound passed: TimeoutError naming the wait; the last round is cut to what is left
            del waits[:]
            with self.assertRaises(TimeoutError) as cm:
                fo.cntlr_until(w, p, r.primary(p), lambda i: False, 0.0, 'term 1 served')
            self.assertIn('term 1 served: not done within 0 s', str(cm.exception))
            self.assertEqual(waits, [0.0])
            with self.assertRaises(common.TestFail):
                fo._served(w, p, r.primary(p), 1, 0.0, 'the primary serves term 1')

    def test_legs_back(self):
        r = record()
        p = r.create_pool('p1', ['cn_a'], legs=2, data_size=128 * sz.MiB)
        w = types.SimpleNamespace(record=r)
        gid = r.groups(p)[0][1].id
        out = self.info([(7, 'HEALTHY', False), (8, 'OUT', False)], grp=gid)
        back = self.info([(7, 'HEALTHY', False), (8, 'HEALTHY', False)], grp=gid)
        for _s, g in r.groups(p)[1:]:
            back.grp_id_to_mirror_info[g.id].state = ev_value('MirrorState',
                                                              'MIRROR_STATE_RUNNING')
        rounds = []

        def wait(w_, p_, ct, pred, timeout, what=''):
            rounds.append(timeout)
            if len(rounds) < 3:
                self.assertFalse(pred(out))
                raise TimeoutError('not yet')
            self.assertTrue(pred(back))
            return back
        pushed = []
        with mock.patch.object(goagents, 'get_cntlr_info',
                               lambda w_, p_, ct: S.GetCntlrInfoReply(cntlr_info=out)), \
                mock.patch.object(goagents, 'push_cntlr',
                                  lambda w_, p_, ct: pushed.append(ct.id) or (None, 0)), \
                mock.patch.object(goagents, 'wait_cntlr', wait):
            res = fo.legs_back(w, p)
        self.assertEqual((res['out_legs'], res['filling']), (1, 0))
        self.assertEqual(list(res['legs'].values()), [[names.hex16(8)]])
        # a SyncupCntlr each round (the agent re-adds in its leg step), then its check rounds
        self.assertEqual(len(pushed), 3)
        self.assertEqual(rounds, [fo.ROUND_S] * 3)
        with mock.patch.object(goagents, 'get_cntlr_info',
                               lambda w_, p_, ct: S.GetCntlrInfoReply(cntlr_info=out)), \
                mock.patch.object(goagents, 'push_cntlr', lambda w_, p_, ct: (None, 0)), \
                mock.patch.object(goagents, 'wait_cntlr',
                                  mock.Mock(side_effect=TimeoutError('never'))):
            with self.assertRaises(common.TestFail):
                fo.legs_back(w, p, timeout=0.0)


class Steps(unittest.TestCase):
    """The order of the worker's failover steps, over stand-ins of the agents' calls: a planned
    handover holds, then flips (the term served first; the HOLD at the new term, the demotion hold for
    released, the fence round, the new primary served, the FLIP until the old gates have no
    base); a takeover fences every side first and waits for the new primary's term served."""

    def world(self):
        r = record()
        p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
        r.add_namespace(p, r.add_subsystem(p), r.add_volume(p, 'v1', 64 * sz.MiB))
        w = types.SimpleNamespace(record=r, c=r.cluster, cut_cns=set(),
                                  alive=lambda n: True, agent_alive=lambda n: True,
                                  cn_names=lambda: ['cn_a', 'cn_b'],
                                  dn_names=lambda: ['dn1', 'dn2', 'dn3', 'dn4'])
        return w, p

    def stand_ins(self, w, p, released=True, served=True, flip_writes=None):
        r = w.record
        relay = goagents.relay_of(w)
        calls = []
        self.bounds = {}

        def release_of(ct):
            return relay.release.get((p.id, ct.id))

        def until(w_, p_, ct, pred, timeout, what, every=1.0):
            name = r.cn(ct.cn).name
            info = S.CntlrInfo()
            if 'serves term' in what:
                self.bounds.setdefault('served', []).append(timeout)
                if not served and p.term == 1:
                    calls.append(('not served', name, p.term))
                    raise TimeoutError('%s: not done within %.0f s' % (what, timeout))
                info.term_served = p.term
                self.assertTrue(pred(info))
                calls.append(('served', name, p.term))
            elif 'release of' in what:
                self.bounds['released'] = timeout
                calls.append(('released', name, p.term))
                if not released:
                    raise TimeoutError('%s: not done within %.0f s' % (what, timeout))
                info.released = p.term
                self.assertTrue(pred(info))
            else:
                self.bounds['flip'] = timeout
                calls.append(('flip', name, release_of(ct)))
                for _ss, ns in r.namespaces(p):
                    info.ns_id_to_gate_info[ns.id].state = ev_value('GateState',
                                                                    'GATE_STATE_ACTIVE')
                self.assertFalse(pred(info))
                for _ss, ns in r.namespaces(p):
                    info.ns_id_to_gate_info[ns.id].state = ev_value('GateState',
                                                                    'GATE_STATE_NO_BASE')
                self.assertTrue(pred(info))
            return info

        def sync_cntlr(w_, p_, ct):
            calls.append(('sync_cntlr', r.cn(ct.cn).name, release_of(ct), p.term))
            return goagents.Rows()

        def fence(w_, p_, dns=None):
            calls.append(('fence', p.term, pbconv.primary_host_nqn(r, p)))
            return goagents.FenceRound(p.term, 'h', [1], [], {}, 0.1, goagents.Rows())

        def sync_cns(w_, names_, what='', allow=None):
            ct = r.cntlr(p, names_[0])
            calls.append(('sync_cns', tuple(names_), release_of(ct)))
            return {n: goagents.Rows() for n in names_}

        def checks(w_, p_, new, n_tl, mark, term, complete=True, expect=None):
            calls.append(('checks', new, term, expect))
            return 0.0
        patches = [
            mock.patch.object(fo, 'cntlr_until', until),
            mock.patch.object(goagents, 'sync_cntlr', sync_cntlr),
            mock.patch.object(goagents, 'fence_round', fence),
            mock.patch.object(goagents, 'sync_cn',
                              lambda w_, n: calls.append(('sync_cn', n)) or goagents.Rows()),
            mock.patch.object(goagents, 'sync_dns',
                              lambda w_: calls.append(('sync_dns_once',)) or {}),
            mock.patch.object(fo.flows, 'sync_cns', sync_cns),
            mock.patch.object(fo.flows, 'sync_dns',
                              lambda w_, *a, **k: calls.append(('sync_dns',)) or {}),
            mock.patch.object(fo.flows, 'marks', lambda w_, n=None: {'cn_a': 0, 'cn_b': 0}),
            mock.patch.object(fo.flows, 'rpc_sequences', lambda w_, m: {}),
            mock.patch.object(fo, 'promotion_checks', checks),
            mock.patch.object(fo, 'pool_timeline', lambda w_, n, since, pool: []),
            mock.patch.object(fo.faults, 'kill',
                              lambda w_, n: calls.append(('kill', n)) or 1.0),
            mock.patch.object(fo, 'flip_records', lambda w_, n, mark, pool: (
                good_flip(fo.flip_gates(w_, pool, n)) if flip_writes is None
                else flip_writes)),
        ]
        return calls, patches

    def run_with(self, patches, fn):
        with contextlib.ExitStack() as st:
            for x in patches:
                st.enter_context(x)
            return fn()

    def test_handover_holds_then_flips(self):
        w, p = self.world()
        calls, patches = self.stand_ins(w, p)
        seen = []
        res = self.run_with(patches, lambda: fo.handover(
            w, p, after_release=lambda: seen.append(len(calls)) or 'checked'))
        self.assertEqual(calls, [
            ('served', 'cn_a', 1),                      # row 151: the old primary serves its term
            ('sync_cntlr', 'cn_a', 'hold', 2),          # HOLD at the new term
            ('released', 'cn_a', 2),                    # the demotion hold
            ('fence', 2, pbconv.cntlr_host_nqn(w.record.cluster, p.id,
                                               w.record.cntlr(p, 'cn_b').id, 2)),
            ('sync_cn', 'cn_b'), ('served', 'cn_b', 2), ('sync_cns', ('cn_b',), None),
            ('flip', 'cn_a', 'flip'),                   # FLIP until the old gates have no base
            ('sync_cns', ('cn_a',), None), ('sync_dns',),
            ('checks', 'cn_b', 2, 'skip')])
        self.assertEqual(seen, [3])                     # after_release right after released
        self.assertEqual((res.term, res.old, res.new, res.after_release),
                         (2, 'cn_a', 'cn_b', 'checked'))
        self.assertEqual(w.record.cn(w.record.primary(p).cn).name, 'cn_b')
        self.assertEqual(goagents.relay_of(w).release, {})
        self.assertEqual([e['event'] for e in w.worker_timeline],
                         ['fault', 'promote', 'released', 'fence_begin', 'fence_confirmed',
                          'flipped'])

    def test_handover_bounds(self):
        """The term served within FenceRoundIntervals x cntlr_interval (10 s), released within the
        release deadline + 2 s, the FLIP within what is left of the HOLD's 20 s deadline."""
        w, p = self.world()
        _calls, patches = self.stand_ins(w, p)
        res = self.run_with(patches, lambda: fo.handover(w, p))
        self.assertEqual(self.bounds['served'][0], 10)
        self.assertEqual(fo.HANDOVER_SERVED_S, 10)
        self.assertEqual(fo.RELEASED_S, 7.0)
        self.assertLessEqual(self.bounds['released'], 7.0)
        self.assertGreater(self.bounds['flip'], 0)
        self.assertLessEqual(self.bounds['flip'], fo.HOLD_DEADLINE_MS / 1000.0)
        self.assertEqual((res.flip_s <= 20.0, res.unserved), (True, False))

    def test_a_flip_without_its_writes_fails(self):
        """The old gates with no base prove nothing of the FLIP (the HOLD's deadline fails them
        too): no fail_all of the gate after the release fails the handover."""
        w, p = self.world()
        calls, patches = self.stand_ins(w, p, flip_writes=[])
        with self.assertRaises(common.TestFail) as cm:
            self.run_with(patches, lambda: fo.handover(w, p))
        self.assertIn('no dnv_gate_set_mode fail_all', str(cm.exception))
        self.assertEqual(calls[-1], ('sync_dns',))

    def test_unserved_primary(self):
        """Decision row 151: a primary that does not serve its term within the bound is not handed
        over: the case fails, or (unserved 'takeover') the pool is taken over without HOLD or
        FLIP and the old primary gets its standby syncup."""
        w, p = self.world()
        calls, patches = self.stand_ins(w, p, served=False)
        with self.assertRaises(common.TestFail) as cm:
            self.run_with(patches, lambda: fo.handover(w, p))
        self.assertIn('taken over instead', str(cm.exception))
        self.assertEqual(calls, [('not served', 'cn_a', 1)])
        self.assertEqual(p.term, 1)
        w, p = self.world()
        calls, patches = self.stand_ins(w, p, served=False)
        res = self.run_with(patches, lambda: fo.handover(w, p, unserved='takeover'))
        self.assertEqual(calls, [
            ('not served', 'cn_a', 1),
            ('fence', 2, pbconv.cntlr_host_nqn(w.record.cluster, p.id,
                                               w.record.cntlr(p, 'cn_b').id, 2)),
            ('sync_cn', 'cn_b'), ('served', 'cn_b', 2), ('sync_cns', ('cn_b',), None),
            ('sync_dns',), ('checks', 'cn_b', 2, None), ('sync_cns', ('cn_a',), None)])
        self.assertNotIn('hold', [c[2] for c in calls if c[0] == 'sync_cntlr'])
        self.assertEqual((res.unserved, res.term, res.old, res.new), (True, 2, 'cn_a', 'cn_b'))
        self.assertEqual([e['kind'] for e in w.worker_timeline if e['event'] == 'fault'],
                         ['handover_unserved'])

    def test_a_release_that_does_not_end_still_promotes(self):
        w, p = self.world()
        calls, patches = self.stand_ins(w, p, released=False)
        with self.assertRaises(common.TestFail) as cm:
            self.run_with(patches, lambda: fo.handover(w, p))
        self.assertIn('the release of cn_a did not end', str(cm.exception))
        # the worker went on: the new primary fenced, built and served, the old one flipped
        self.assertIn(('served', 'cn_b', 2), calls)
        self.assertIn(('flip', 'cn_a', 'flip'), calls)
        self.assertEqual(calls[-1], ('sync_dns',))
        # a release that the HOLD's own call took past the bound fails as well
        w, p = self.world()
        calls, patches = self.stand_ins(w, p)
        with mock.patch.object(fo, 'RELEASED_S', -1.0):
            with self.assertRaises(common.TestFail) as cm:
                self.run_with(patches, lambda: fo.handover(w, p))
        self.assertIn('past -1 s (B.4', str(cm.exception))
        self.assertEqual(self.bounds['released'], 0.0)

    def test_takeover_fences_first(self):
        w, p = self.world()
        calls, patches = self.stand_ins(w, p)
        got = []
        res = self.run_with(patches, lambda: fo.takeover(w, p, after_fence=got.append))
        self.assertEqual(calls, [
            ('kill', 'cn_a'),
            ('fence', 2, pbconv.cntlr_host_nqn(w.record.cluster, p.id,
                                               w.record.cntlr(p, 'cn_b').id, 2)),
            ('sync_cn', 'cn_b'), ('served', 'cn_b', 2), ('sync_cns', ('cn_b',), None),
            ('sync_dns',), ('checks', 'cn_b', 2, 'wait')])
        self.assertEqual(len(got), 1)
        self.assertEqual((res.term, res.fence['fenced']), (2, [names.hex16(1)]))
        # without the fence round first: the CN, the DNs (each SyncupSide with the new fence),
        # the CN again
        w, p = self.world()
        calls, patches = self.stand_ins(w, p)
        self.run_with(patches, lambda: fo.takeover(w, p, kill=False, fence_first=False,
                                                   checks=False))
        self.assertEqual(calls[:4], [('sync_cn', 'cn_b'), ('sync_dns_once',),
                                     ('sync_cn', 'cn_b'), ('served', 'cn_b', 2)])
        self.assertNotIn('fence', [c[0] for c in calls])


def good_flip(gates):
    """The FLIP's writes for gates ({gate: (nqn, ANA group)}): each group inaccessible, then
    each gate's queue failed with the path status."""
    out = [{'method': 'nvmf_subsystem_listener_set_ana_state',
            'params': {'nqn': nqn, 'anagrpid': idx, 'ana_state': 'inaccessible'}, 't': 1.0}
           for _g, (nqn, idx) in sorted(gates.items())]
    out += [{'method': 'dnv_gate_set_mode', 't': 1.5,
             'params': {'name': g, 'mode': 'fail_all', 'nvme_sct': 3, 'nvme_sc': 2}}
            for g in sorted(gates)]
    return out


class Flip(unittest.TestCase):
    def test_flip_problems(self):
        gates = {'g1': ('nqn1', 1), 'g2': ('nqn1', 2)}
        good = good_flip(gates)
        self.assertEqual(fo.flip_problems(good, gates, 10.0), [])
        # a gate the HOLD's deadline released: no fail_all of it
        probs = fo.flip_problems([x for x in good if x['params'].get('name') != 'g2'], gates,
                                 10.0)
        self.assertEqual(len(probs), 1)
        self.assertIn('gate g2: no dnv_gate_set_mode fail_all', probs[0])
        # the queue failed before the listener went inaccessible
        late_ana = good[2:3] + good[:2] + good[3:]
        self.assertIn('gate g1: its queue failed before its ANA group went inaccessible',
                      fo.flip_problems(late_ana, gates, 10.0))
        # no ANA move, a status other than the path's, an error, past the HOLD's deadline
        bad = [dict(x, params=dict(x['params'])) for x in good[2:]]
        bad[0]['params']['nvme_sc'] = 1
        bad[1]['error'] = {'message': 'EIO', 'code': -5}
        probs = fo.flip_problems(bad, gates, 1.0)
        self.assertEqual(len(probs), 6, probs)
        self.assertTrue(any('want the path status 3/2' in x for x in probs))
        self.assertTrue(any('fail_all failed: EIO' in x for x in probs))
        self.assertTrue(any('was not set inaccessible' in x for x in probs))
        self.assertTrue(any('past the HOLD\'s deadline' in x for x in probs))

    def test_flip_gates_and_records(self):
        r = record()
        p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
        ss = r.add_subsystem(p)
        v1 = r.add_volume(p, 'v1', 64 * sz.MiB)
        v2 = r.add_volume(p, 'v2', 64 * sz.MiB)
        n1 = r.add_namespace(p, ss, v1)
        r.add_namespace(p, ss, v2, parked=True)
        sp = names.hex16(p.id)
        recs = [log_rec(1.0, 'tgt rpc', method='dnv_gate_suspend', params={'name': 'x'}),
                log_rec(1.1, 'cn timeline', event='released', sp_id='0' * 16),
                log_rec(1.2, 'cn timeline', event='released', sp_id=sp),
                log_rec(1.3, 'tgt rpc', method='dnv_gate_set_mode',
                        params={'name': 'g', 'mode': 'fail_all'}, error='x: boom (code -5)')]
        w = types.SimpleNamespace(record=r, c=r.cluster,
                                  agent_records=lambda n, mark: list(recs))
        gates = fo.flip_gates(w, p, 'cn_a')
        self.assertEqual(gates, {names.ns_gate(r.cluster, r.cn('cn_a').id, p.id, n1.id):
                                 (ss.nqn, n1.idx)})
        got = fo.flip_records(w, 'cn_a', 0, p)
        self.assertEqual([x['method'] for x in got], ['dnv_gate_set_mode'])
        self.assertEqual(got[0]['error']['code'], -5)


class HoldFence(unittest.TestCase):
    def test_held(self):
        """A DN whose fence the test holds gets no call of the worker until released;
        a cut CN neither."""
        w = types.SimpleNamespace(alive=lambda n: True, agent_alive=lambda n: True,
                                  record=None)
        fo.hold_fence(w, ['dn3'])
        self.assertFalse(goagents.reachable(w, 'dn3'))
        self.assertTrue(goagents.reachable(w, 'dn1'))
        fo.release_fence(w, ['dn3'])
        self.assertTrue(goagents.reachable(w, 'dn3'))
        self.assertEqual([e['event'] for e in w.worker_timeline],
                         ['hold_fence', 'release_fence'])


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

    def test_start_world_refuses_allow(self):
        """The Go CN agent refuses a dnv_tgt without restrict_per_listener: a failover case
        with --cn-dup-host allow fails before anything starts."""
        with mock.patch.object(fo.flows, 'start_world') as sw:
            with self.assertRaises(common.TestFail) as cm:
                fo.start_world(self.W(cn_dup_host='allow'))
        sw.assert_not_called()
        self.assertIn('restrict_per_listener', str(cm.exception))


if __name__ == '__main__':
    unittest.main()
