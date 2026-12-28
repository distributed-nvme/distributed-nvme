# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the leg operations' building blocks (dnvlab.legflows, dnvlab.faults_m6): fill
timeouts, slot lookups in both shapes (a node's listing, a typed report), the forced start's
refusals, the held legs, the gates' check, a fill's starts between two samples and its result,
the agent's answers and fill events from its log; the worker's steps over stand-ins of the
agents' calls (a converge round, the forced start's and the lineage's confirmations, a scrub
request, a new leg's side); the fault RPCs' parameters, the AllocWriter's budget (with a fake
host client). No socket, no SPDK."""

import os
import sys
import tempfile
import threading
import time
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import faults_m6, goagents, hostcheck, legflows, model, names, pbconv  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import checker  # noqa: E402  (mirror/test/harness, via dnvlab)
import common  # noqa: E402  (mirror/test/harness, via dnvlab)


def ev(enum, name):
    return pbconv.enum_value(enum, name)


class Pure(unittest.TestCase):
    def test_fill_timeout(self):
        self.assertEqual(legflows.fill_timeout(32), legflows.FILL_UNCAPPED_S)
        # 32 data regions at 8 MiB/s: one region a second
        self.assertEqual(legflows.fill_timeout(32, 8), 30.0 + 32.0)
        # 4 metadata regions at 4 MiB/s: two seconds each
        self.assertEqual(legflows.fill_timeout(4, 4), 30.0 + 8.0)

    def test_find_slot(self):
        st = {'legs': [{'slot': 0, 'bdev': 'a', 'uuid': 'U0', 'state': 'healthy'},
                       {'slot': 1, 'bdev': None, 'uuid': 'U1', 'state': 'out'},
                       {'slot': 2, 'bdev': None, 'uuid': None, 'state': 'empty'}]}
        self.assertEqual(legflows.find_slot(st, 'a')['slot'], 0)
        self.assertEqual(legflows.find_slot(st, 'b', 'u1')['slot'], 1)
        self.assertIsNone(legflows.find_slot(st, 'b'))
        self.assertIsNone(legflows.find_slot(None, 'a'))
        # a typed report's slots name their leg
        typed = {'legs': [{'slot': 0, 'leg_id': 7, 'uuid': 'U0', 'state': 'healthy'},
                          {'slot': 1, 'leg_id': 8, 'uuid': None, 'state': 'out'}]}
        self.assertEqual(legflows.find_slot(typed, 'a', None, 8)['slot'], 1)
        self.assertEqual(legflows.find_slot(typed, 'a', 'u0', 9)['slot'], 0)
        self.assertIsNone(legflows.find_slot(typed, 'a', None, 9))

    def test_mirror_dict(self):
        """A typed MirrorInfo read in dnv_mirror_get's shape, so that one predicate serves the
        worker's decisions (the report) and the checks (the node's listing)."""
        S = pbconv.schema()
        self.assertIsNone(legflows.mirror_dict(None))
        self.assertIsNone(legflows.mirror_dict(S.MirrorInfo()))      # MIRROR_STATE_NONE
        mi = S.MirrorInfo(state=ev('MirrorState', 'MIRROR_STATE_RUNNING'), term=3,
                          generation=9, clean_start=True)
        mi.resync.active = True
        mi.lease.held = True
        mi.scrub.mismatches = 1
        mi.scrub.mismatch_region_list.append(4)
        mi.scrub.done_epoch = 77
        s0 = mi.slot_list.add(slot=0, leg_id=7, uuid='U0',
                              state=ev('MirrorSlotState', 'MIRROR_SLOT_STATE_HEALTHY'))
        s1 = mi.slot_list.add(slot=1, leg_id=8, state=ev('MirrorSlotState',
                                                         'MIRROR_SLOT_STATE_FILLING'))
        s1.fill.mode = ev('FillMode', 'FILL_MODE_CATCHUP')
        s1.fill.total = 5
        s2 = mi.slot_list.add(slot=2, leg_id=9, missed_regions=3,
                              state=ev('MirrorSlotState', 'MIRROR_SLOT_STATE_OUT'))
        s2.failure.reason = ev('LegFailReason', 'LEG_FAIL_REASON_DEADLINE')
        d = legflows.mirror_dict(mi)
        self.assertEqual((d['state'], d['term'], d['clean_start'], d['forced'], d['resync'],
                          d['lease']['held']),
                         ('running', 3, True, False, {'active': True, 'done': 0, 'total': 0},
                          True))
        self.assertEqual(d['scrub'], {'active': False, 'done': 0, 'total': 0, 'mismatches': 1,
                                      'regions': [4], 'done_epoch': 77})
        self.assertEqual([(x['slot'], x['leg_id'], x['state']) for x in d['legs']],
                         [(0, 7, 'healthy'), (1, 8, 'filling'), (2, 9, 'out')])
        self.assertNotIn('fill', d['legs'][0])
        self.assertEqual(d['legs'][1]['fill'], {'mode': 'catchup', 'done': 0, 'total': 5})
        self.assertEqual((d['legs'][2]['failure']['reason'], d['legs'][2]['missed_regions']),
                         ('deadline', 3))
        self.assertEqual(d['legs'][0]['uuid'], 'U0')
        self.assertIsNone(d['legs'][1]['uuid'])
        self.assertIn('8 filling catchup 0/5', legflows.describe(d))
        self.assertEqual(legflows.describe(None), 'no mirror')

    def test_forced_start_refusals(self):
        """The guards of a person's forced start: no mirror of the group runs, no joining
        leg is given, and the primary's InspectGrp dry run (its refusal, and each refusal an
        override passes that was not named) loses no acknowledged write."""
        S = pbconv.schema()
        dry = S.ForcedStartDryRun()
        self.assertEqual(legflows.forced_start_refusals([], [], dry), [])
        self.assertEqual(legflows.forced_start_refusals([], [], None), [])
        p = legflows.forced_start_refusals(['cn_b', 'cn_a'], [0x10], None)
        self.assertEqual(p, ['its mirror runs on cn_a, cn_b: no forced start',
                             'leg 0000000000000010 is joining (never a member): not given to a '
                             'forced start'])
        older = ev('ForcedStartOverride', 'FORCED_START_OVERRIDE_OLDER_LEG')
        dry.refusal_list.add(override=older, text='leg A1 left out may hold writes',
                             overridden=False)
        p = legflows.forced_start_refusals([], [], dry)
        self.assertEqual(p, ['FORCED_START_OVERRIDE_OLDER_LEG: leg A1 left out may hold writes'])
        # passed by the override the request names
        dry.refusal_list[0].overridden = True
        self.assertEqual(legflows.forced_start_refusals([], [], dry), [])
        dry.refusal = 'a mirror of the group runs'
        self.assertEqual(legflows.forced_start_refusals([], [], dry),
                         ['the dry run refuses it: a mirror of the group runs'])

    def test_held_legs(self):
        S = pbconv.schema()
        info = S.CntlrInfo()
        info.held_leg_list.add(leg_id=7, grp_id=5, forced_term=3, forced_generation=11)
        info.held_leg_list.add(leg_id=8, grp_id=6, forced_term=3, forced_generation=12)
        self.assertEqual(legflows.held_legs(info, 5), [(7, 3, 11)])
        self.assertEqual(legflows.held_legs(info, 6, legs=[7]), [])
        self.assertEqual(legflows.held_legs(info, types.SimpleNamespace(id=6), [8]),
                         [(8, 3, 12)])

    def test_gate_problems(self):
        g0 = {'g': {'state': 'active', 'queued': 0, 'holds': 2}}
        self.assertEqual(legflows.gate_problems(g0, g0), [])
        g1 = {'g': {'state': 'held', 'queued': 3, 'holds': 3}}
        self.assertEqual(len(legflows.gate_problems(g0, g1)), 3)
        self.assertEqual(len(legflows.gate_problems(g0, g1, holds_may_rise=True)), 2)
        self.assertEqual(legflows.gate_problems(None, g0), [])


class _Client:
    def call(self, method, params):
        return {'status': 'success'}

    def close(self):
        pass


class _World:
    def __init__(self, d):
        self.dir = d
        self.closers = []

    def on_close(self, fn, what):
        self.closers.append(fn)

    def client(self, name, **kw):
        return _Client()

    def save_flow(self, **kv):
        self.flow = getattr(self, 'flow', {})
        self.flow.update(kv)


class _Exp:
    spdk_bdev = 'host0n1'
    blocks = 64 * 256


def _wait(fn, timeout=5.0):
    t = time.monotonic() + timeout
    while not fn():
        if time.monotonic() > t:
            raise AssertionError('not within %.0f s' % timeout)
        time.sleep(0.002)


class AllocWriterBudget(unittest.TestCase):
    """A resume writes at most its quota and pauses by itself; a resume past the case's budget
    is a set-up TestFail, never a second start of the thread (a RuntimeError)."""

    def test_quota_and_budget(self):
        with tempfile.TemporaryDirectory() as d:
            aw = legflows.AllocWriter(_World(d), _Exp, per_s=1000.0, max_clusters=5)
            try:
                aw.resume(3)
                _wait(lambda: aw.used() == 3)
                time.sleep(0.05)
                self.assertEqual(aw.used(), 3)              # paused by itself at its quota
                with self.assertRaises(legflows.TestFail):
                    aw.resume(3)                            # 2 left
                aw.resume()                                 # the rest of the budget
                _wait(lambda: aw.used() == 5)
                self.assertEqual(aw.left(), 0)
                self.assertTrue(aw.is_alive())              # spent, paused, not ended
                with self.assertRaises(legflows.TestFail) as cm:
                    aw.resume()
                self.assertIn('set-up', str(cm.exception))
                self.assertEqual(sorted(aw.written), [0, 1, 2, 3, 4])
                aw.other(63, 0, 7)
                self.assertEqual(aw.stats()['others'], [63])
            finally:
                aw.stop()
            self.assertFalse(aw.is_alive())
            with self.assertRaises(legflows.TestFail):
                aw.resume(1)                                # after its stop


class FaultParams(unittest.TestCase):
    def test_inject(self):
        p = faults_m6.inject_params('EE_x', 'write', 'corrupt_data', 1, corrupt_offset=100,
                                    corrupt_value=255)
        self.assertEqual(p, {'name': 'EE_x', 'io_type': 'write', 'error_type': 'corrupt_data',
                             'num': 1, 'corrupt_offset': 100, 'corrupt_value': 255})
        self.assertEqual(faults_m6.inject_params('EE_x', 'clear', 'failure', 0)['io_type'],
                         'clear')
        with self.assertRaises(ValueError):
            faults_m6.inject_params('EE_x', 'trim')
        with self.assertRaises(ValueError):
            faults_m6.inject_params('EE_x', 'write', 'bogus')

    def test_delay(self):
        ps = faults_m6.delay_updates('d', write_us=5000000)
        self.assertEqual([(x['latency_type'], x['latency_us']) for x in ps],
                         [('avg_write', 5000000), ('p99_write', 5000000), ('avg_read', 0),
                          ('p99_read', 0)])

    def test_rogue(self):
        self.assertEqual(faults_m6.rogue_params('dnv-x/d4-1-2'),
                         {'name': 'dnvlab-rogue', 'legs': ['dnv-x/d4-1-2'], 'term': 1000,
                          'lease_group': 'dnvlab-rogue', 'force': True})

    OLD = types.SimpleNamespace(lease_ms=10000, deadline_ms=3000)     # the mirror's fallback
    NEW = types.SimpleNamespace(lease_ms=4000, deadline_ms=2000)

    def test_bounds(self):
        # a stuck leg: the pool's deadline, the reset, the exclusion
        self.assertEqual(legflows.deadline_out_s(self.OLD), 3.0 + 1.5)
        self.assertEqual(legflows.deadline_out_s(self.NEW), 2.0 + 1.5)
        # an idle leg cut off: a quarter of the pool's lease, the probe's deadline, a margin
        self.assertEqual(legflows.idle_out_s(self.OLD), 2.5 + 3.0 + 3.0)
        self.assertEqual(legflows.idle_out_s(self.NEW), 1.0 + 2.0 + 3.0)
        # fail_leg's waits: those bounds plus 5 s
        self.assertEqual(legflows.out_bound_s(self.OLD, 'delay'), 3.0 + 1.5 + 5.0)
        self.assertEqual(legflows.out_bound_s(self.OLD, 'drop_dn'), 2.5 + 3.0 + 3.0 + 5.0)
        self.assertEqual(legflows.out_bound_s(self.NEW, 'delay'), 8.5)
        self.assertEqual(legflows.out_bound_s(self.NEW, 'drop_dn'), 11.0)
        # the others do not follow the timers
        for how, s in legflows.OUT_BOUND_S.items():
            self.assertEqual(legflows.out_bound_s(self.NEW, how), s, how)
        self.assertEqual(legflows.out_bound_s(self.NEW, 'meteor'), 30.0)
        self.assertEqual(sz.REGION_SIZE, 8 * sz.MiB)

    def test_fail_leg_waits_by_the_pools_timers(self):
        p = self.NEW
        lg = types.SimpleNamespace(id=16, side=types.SimpleNamespace(dn=3))
        r = types.SimpleNamespace(pool=lambda name: p, leg=lambda p_, x: lg,
                                  dn=lambda d: types.SimpleNamespace(name='dn3'))
        w = types.SimpleNamespace(record=r)
        bounds = []

        def wait_slot(w_, p_, lg_, states, bound, what, poll=None):
            self.assertIs(p_, p)
            bounds.append(bound)
            return {'state': 'out', 'failure': {'reason': 'deadline'}}
        with mock.patch.object(faults_m6, 'set_delay', lambda *a, **k: 1.0), \
                mock.patch.object(faults_m6, 'drop_dn', lambda *a, **k: 1.0), \
                mock.patch.object(legflows, 'wait_slot', wait_slot):
            legflows.fail_leg(w, 'p1', 'd02', 'delay', write_us=5000000)
            legflows.fail_leg(w, 'p1', 'd02', 'drop_dn')
            legflows.fail_leg(w, 'p1', 'd02', 'delay', bound=99.0)
        self.assertEqual(bounds, [8.5, 11.0, 99.0])


class LoadsAnatt(unittest.TestCase):
    """Loads.stop judges the SPDK host load's failed IOs, in a phase started as an outage, as
    the failover cases' host check does: the ANA transition timeout of bdev_nvme (a takeover by
    the same cntlr keeps the restarted primary's listener inaccessible for the lease wait, above
    the CNs' ANATT) is recorded, anything else fails; in any other phase every failed IO fails;
    the kernel load may fail nothing."""

    # as in md_leg_fail_readd (c): cn_a's path disconnected at the kill, back inaccessible a
    # second later, the first failure 10.3 s after that, optimized again
    SAMPLES = [(130.4, {'4420': 'current', '4430': 'inaccessible'}),
               (132.4, {'4420': 'disconnected', '4430': 'inaccessible'}),
               (133.4, {'4420': 'inaccessible', '4430': 'inaccessible'}),
               (146.6, {'4420': 'current', '4430': 'inaccessible'})]

    class _SLoad:
        name = 'v1p3'

        def __init__(self, stats):
            self.running = True
            self.stats = None
            self._st = stats
            # what the status sampler of a running SpdkLoad holds (wait_spdk_path_back)
            self.meter = types.SimpleNamespace(first_failure=stats.get('first_failure_mono'))
            self.last_status = {k: stats.get(k, 0) for k in ('write_failures', 'read_failures')}

        def stop(self):
            self.running = False
            self.stats = self._st
            return self._st

        def assert_clean(self):
            checker.assert_load_clean(self.stats)

    class _Sampler:
        def __init__(self, spdk):
            self.spdk = spdk
            self._running = True

        def running(self):
            return self._running

        def stop(self):
            self._running = False
            return {'spdk': hostcheck.path_changes(self.spdk), 'kernel': [], 'errors': 0}

    def stats(self, **kw):
        st = {'ios': 17903, 'writes': 12452, 'reads': 5451, 'write_failures': 1149,
              'read_failures': 499, 'submit_failures': 0, 'violations': 0, 'journal_errors': 0,
              'stuck': False, 'first_failure_mono': 143.8, 'last_failure_mono': 146.4,
              'sampled_failures': 1648}
        st.update(kw)
        return st

    def loads(self, d, stats, samples, codes, other=0, outage=True):
        ld = legflows.Loads(_World(d), _Exp)
        ld.outage = outage
        ld.sload = self._SLoad(stats)
        ld.sampler = self._Sampler(samples)
        ld.err0 = ({'asymmetric_access_inaccessible': 2}, 2)
        # the kill of cn_a aborts the 16 IOs in flight on its qpairs (ABORTED - SQ DELETION),
        # retried by bdev_nvme; the ANATT's failures complete ANA Inaccessible
        now = ({'asymmetric_access_inaccessible': 2 + codes, 'aborted_sq_deletion': 16 + other},
               2 + codes) if codes else None
        return ld, mock.patch.object(legflows.hck, 'nvme_errors', return_value=now)

    def test_anatt_recorded(self):
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(), self.SAMPLES, 1648)
            with p:
                out = ld.stop()
            self.assertEqual(out['anatt']['problems'], [])
            self.assertEqual(out['anatt']['failures'], 1648)
            self.assertEqual(out['anatt']['path_errors'], {'aborted_sq_deletion': 16})
            self.assertIn('loads_anatt_v1p3', ld.w.flow)
            self.assertIs(ld.judged, ld.sload)
            self.assertIsNone(ld.sampler)

    def test_other_failures_fail(self):
        with tempfile.TemporaryDirectory() as d:
            # failures while cn_a's path was disconnected (no ANATT for it)
            early = self.stats(first_failure_mono=132.9)
            ld, p = self.loads(d, early, self.SAMPLES, 1648)
            with p, self.assertRaises(common.TestFail):
                ld.stop()
            # a read violation is never the ANATT
            ld, p = self.loads(d, self.stats(violations=1), self.SAMPLES, 1648)
            with p, self.assertRaises(common.TestFail):
                ld.stop()
            # an error completion that is no path error
            ld, p = self.loads(d, self.stats(), self.SAMPLES, 1648)
            p = mock.patch.object(legflows.hck, 'nvme_errors', return_value=(
                {'asymmetric_access_inaccessible': 1650, 'internal_device_error': 1}, 1650))
            with p, self.assertRaises(common.TestFail):
                ld.stop()
            # the error completions could not be read: no evidence
            ld, p = self.loads(d, self.stats(), self.SAMPLES, 0)
            with p, self.assertRaises(common.TestFail):
                ld.stop()

    def test_waits_for_the_path_back(self):
        # IO completes again but the sampler has not read the paths since: the load runs on
        # until it has, and the rule then judges the failures
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(), self.SAMPLES[:3], 1648)
            back = self.SAMPLES[3]
            t = threading.Timer(0.3, lambda: ld.sampler.spdk.append(back))
            t.start()
            try:
                with p:
                    out = ld.stop()
            finally:
                t.cancel()
            self.assertEqual(out['anatt']['problems'], [])
            self.assertGreaterEqual(out['path_back_wait_s'], 0.25)
            self.assertFalse(ld.sload.running)

    def test_path_never_back(self):
        # the wait gives up and the rule still fails the phase
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(), self.SAMPLES[:3], 1648)
            with p, mock.patch.object(legflows.hck, 'PATH_BACK_WAIT_S', 0.3), \
                    self.assertRaises(common.TestFail) as cm:
                ld.stop()
            self.assertIn('no path came back', str(cm.exception))

    def test_only_in_an_outage(self):
        # the ANATT rule's scope: the same failures in a phase that is no outage
        # (a leg operation, a scrub, a DN cut) fail it, before any judgement is recorded
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(), self.SAMPLES, 1648, outage=False)
            with p, self.assertRaises(common.TestFail):
                ld.stop()
            self.assertNotIn('loads_anatt_v1p3', getattr(ld.w, 'flow', {}))

    def test_pause_guard(self):
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(max_ok_pause_ms=14800.0), self.SAMPLES, 1648)
            ld.pause_guard_s = 30.0
            with p:
                out = ld.stop()
            self.assertEqual(out['pause_guard_ms'], 30000.0)
            ld, p = self.loads(d, self.stats(max_ok_pause_ms=31000.0), self.SAMPLES, 1648)
            ld.pause_guard_s = 30.0
            with p, self.assertRaises(common.TestFail):
                ld.stop()

    def test_clean_load(self):
        with tempfile.TemporaryDirectory() as d:
            ld, p = self.loads(d, self.stats(write_failures=0, read_failures=0,
                                             first_failure_mono=None, last_failure_mono=None,
                                             sampled_failures=0), self.SAMPLES, 0)
            with p:
                out = ld.stop()
            self.assertNotIn('anatt', out)


class DropDn(unittest.TestCase):
    """faults_m6.drop_dn drops the DN's leg listener by its address and port
    (faults.listener_rules), not every packet of the port on the shared WSL2 stack."""

    def test_listener_rules(self):
        class Rec:
            def __init__(self):
                self.argv = []

            def __call__(self, argv, check_rc=True):
                self.argv.append(argv)
                return type('R', (), {'returncode': 0, 'stdout': ''})()
        rec = Rec()
        w = type('W', (), {})()
        w._m6_firewall = faults_m6.faults.Firewall(run=rec)
        w.worker_timeline = []
        w.listen = lambda name: ('127.0.0.1', 4422) if name == 'dn2' else None
        faults_m6.drop_dn(w, 'dn2')
        self.assertEqual(w._m6_firewall.rules, faults_m6.faults.listener_rules('127.0.0.1', 4422))
        self.assertNotIn('tcp dport 4422 drop', w._m6_firewall.rules)
        e = w.worker_timeline[-1]
        self.assertEqual((e['kind'], e['node'], e['addr'], e['port']),
                         ('drop', 'dn2', '127.0.0.1', 4422))


OFFSET = 1765000000.0       # the wall clock minus the monotonic clock of the records below


def iso(mono):
    t = mono + OFFSET
    whole = int(t)
    return time.strftime('%Y-%m-%dT%H:%M:%S', time.gmtime(whole)) + \
        '.%09dZ' % int(round((t - whole) * 1e9))


def log_rec(mono, msg, **kw):
    d = {'time': iso(mono), 'level': 'INFO', 'msg': msg}
    d.update(kw)
    return d


def sample(mono, slot, surv=None, counters=None, new=None, f3=None):
    return {'mono': mono, 'slots': {14: slot}, 'counters': counters or {}, 'surv': surv,
            'new': {14: new}, 'f3': f3}


def slot(state, missed=None, mode=None, total=None, done=0):
    d = {'state': state}
    if missed is not None:
        d['missed_regions'] = missed
    if mode is not None:
        d['fill'] = {'mode': mode, 'done': done, 'total': total}
    return d


class Brackets(unittest.TestCase):
    """FillWatch's samples (every 100 ms, its own thread): a fill's start between two samples
    (started), its bracket (the survivor's bytes, the slot and F3 of the sample before; the
    fill's total and mode of the one after), a later start's counters and new bytes; the result
    of done() measured from the last start, with each start's RPC from the agent's timeline and
    the answers from its log."""

    LEG = '000000000000000e'

    def watch(self):
        fw = legflows.FillWatch.__new__(legflows.FillWatch)
        leg = types.SimpleNamespace(id=14)
        fw.new, fw.hexes, fw.brackets = [leg], {self.LEG: leg}, {self.LEG: []}
        fw.states, fw.modes, fw.totals, fw.first_totals = {14: []}, [], {}, {}
        fw.passes, fw.samples, fw.t1, fw._prev = 0, 0, None, None
        fw._lock = threading.Lock()
        return fw

    def test_started(self):
        f = legflows.started
        self.assertTrue(f(slot('out', 8), slot('filling', 8, 'catchup', 8)))
        self.assertTrue(f(None, slot('filling', mode='copy', total=30)))
        self.assertTrue(f(slot('removed'), slot('filling', mode='copy', total=30)))
        # a fill that started and ended between two samples
        self.assertTrue(f(slot('out', 1), slot('healthy')))
        self.assertTrue(f(None, slot('healthy')))
        # the same fill going on; a new fill in the gap (its total changed, its progress back)
        self.assertFalse(f(slot('filling', mode='copy', total=30, done=3),
                           slot('filling', mode='copy', total=30, done=9)))
        self.assertTrue(f(slot('filling', mode='copy', total=30, done=3),
                          slot('filling', mode='copy', total=31, done=4)))
        self.assertTrue(f(slot('filling', mode='copy', total=30, done=9),
                          slot('filling', mode='copy', total=30, done=1)))
        # a copy or compare waiting for its data bitmap (nothing done yet): the answer, or a
        # write marked meanwhile, changes its total; the same fill
        self.assertFalse(f(slot('filling', mode='copy', total=0, done=0),
                           slot('filling', mode='copy', total=2, done=1)))
        self.assertFalse(f(slot('filling', mode='compare', total=1, done=0),
                           slot('filling', mode='compare', total=7, done=0)))
        # a catch-up never waits; a mode that changed is a new fill
        self.assertTrue(f(slot('filling', mode='catchup', total=3, done=0),
                          slot('filling', mode='catchup', total=5, done=0)))
        self.assertTrue(f(slot('filling', mode='copy', total=3, done=0),
                          slot('filling', mode='compare', total=5, done=0)))
        for a, b in ((slot('healthy'), slot('healthy')), (slot('out'), slot('out')),
                     (slot('filling', mode='copy', total=3), slot('healthy')),
                     (slot('healthy'), slot('out')), (None, None), (slot('out'), None)):
            self.assertFalse(f(a, b), (a, b))

    def test_readings(self):
        fw = self.watch()
        fw.take(sample(1.0, slot('out', 8), surv=100, f3=[0, 1]))
        fw.take(sample(1.1, slot('filling', 8, 'catchup', 8), surv=160, f3=[0, 1, 2]))
        fw.take(sample(1.2, slot('filling', 8, 'catchup', 8, done=4), surv=200))
        fw.take(sample(1.3, slot('healthy'), surv=250))
        b = fw.brackets[self.LEG]
        self.assertEqual(len(b), 1)
        self.assertEqual((b[0]['surv_pre'], b[0]['surv_post'], b[0]['missed_pre'],
                          b[0]['total0'], b[0]['mode0'], b[0]['f3_pre'], b[0]['state_pre'],
                          b[0]['ms'], b[0]['event']),
                         (100, 160, 8, 8, 'catchup', [0, 1], 'out', 100.0, None))
        self.assertNotIn('counters_pre', b[0])
        self.assertEqual(fw.first_totals, {14: 8})
        self.assertEqual(fw.states[14], ['out', 'filling', 'healthy'])
        self.assertEqual((fw.modes, fw.samples), (['catchup'], 4))
        # the window: the start between the two samples around it, the end between the
        # survivor's readings around the new leg's
        self.assertEqual(legflows.survivor_window(100, 160, 900, 905), (740, 805))
        self.assertIsNone(legflows.survivor_window(None, 160, 900, 905))

    def test_restart_readings(self):
        # a fill started twice: the agent re-adds the leg, its fill fails (out again), a later
        # pass re-adds it; the later start keeps the counters and the new leg's bytes of the
        # sample before it
        fw = self.watch()
        fw.take(sample(1.0, slot('out', 12), surv=100))
        fw.take(sample(1.1, slot('filling', 12, 'catchup', 12), surv=160))
        fw.take(sample(2.0, slot('out', 12), surv=3000, counters={'copied_regions': 3},
                       new=5000))
        fw.take(sample(2.1, slot('filling', 12, 'catchup', 13), surv=3070))
        b = fw.brackets[self.LEG]
        self.assertEqual(len(b), 2)
        self.assertEqual((b[1]['surv_pre'], b[1]['surv_post'], b[1]['state_pre'],
                          b[1]['missed_pre'], b[1]['counters_pre'], b[1]['new_pre'],
                          b[1]['total0']),
                         (3000, 3070, 'out', 12, {'copied_regions': 3}, 5000, 13))
        self.assertEqual(fw.first_totals, {14: 13})
        # a later start whose fill ended between two samples: no total of its own
        fw = self.watch()
        for x in (sample(1.0, slot('out', 2)), sample(1.1, slot('filling', 2, 'catchup', 2)),
                  sample(1.2, slot('out', 2)), sample(1.3, slot('healthy'))):
            fw.take(x)
        self.assertEqual(len(fw.brackets[self.LEG]), 2)
        self.assertIsNone(fw.brackets[self.LEG][1]['total0'])
        self.assertEqual(fw.first_totals, {})

    def test_last_start(self):
        b0 = {'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': 12}
        b1 = {'event': 'leg_readd', 'state_pre': 'out', 'missed_pre': 13,
              'counters_pre': {'copied_regions': 2}, 'new_pre': 4000}
        b2 = {'event': 'leg_add', 'state_pre': 'removed', 'missed_pre': None,
              'counters_pre': {'copied_regions': 5, 'compared_regions': 1}, 'new_pre': 6000}
        ls = legflows.last_start([b0, b1, b2], {'copied_regions': 0}, {'copied_regions': 18,
                                                                         'compared_regions': 1},
                                 9000)
        self.assertEqual((ls['restarts'], ls['bytes_new'], ls['copied'], ls['compared']),
                         (2, 3000, 13, 0))
        self.assertEqual([(s['event'], s['state_pre'], s['missed_pre'], s['copied'],
                           s['compared']) for s in ls['starts']],
                         [('leg_readd', 'out', 12, 2, 0), ('leg_readd', 'out', 13, 3, 1),
                          ('leg_add', 'removed', None, 13, 0)])
        # started once: the watch's own readings serve
        self.assertIsNone(legflows.last_start([b0], {}, {}, 9000))
        self.assertIsNone(legflows.last_start([], {}, {}, 9000))
        # a reading missing: None in its place (the oracle names it)
        ls = legflows.last_start([b0, dict(b1, counters_pre=None, new_pre=None)], {}, {}, 9000)
        self.assertEqual((ls['bytes_new'], ls['copied'], ls['starts'][0]['copied']),
                         (None, None, None))
        self.assertIsNone(legflows.last_start([b0, b1], {}, {}, None)['bytes_new'])

    def test_dn_fault_before(self):
        tl = [{'event': 'fault', 'kind': 'drop', 'node': 'dn3', 'mono': 10.0, 't': 1},
              {'event': 'restore', 'mono': 20.0},
              {'event': 'fault', 'kind': 'fail_leg', 'leg': '0010', 'mono': 21.0},
              {'event': 'hold_bdev', 'node': 'dn3', 'mono': 22.0},
              {'event': 'fault', 'kind': 'kill', 'node': 'dn2', 'mono': 23.0},
              {'event': 'restart', 'node': 'dn3', 'mono': 30.0}]
        self.assertEqual(legflows.dn_fault_before(tl, 'dn3', 25.0),
                         {'event': 'fault', 'kind': 'drop', 'node': 'dn3', 'mono': 10.0})
        self.assertEqual(legflows.dn_fault_before(tl, 'dn3', 30.0)['event'], 'restart')
        self.assertIsNone(legflows.dn_fault_before(tl, 'dn3', 9.0))
        self.assertIsNone(legflows.dn_fault_before(tl, 'dn4', 99.0))
        self.assertIsNone(legflows.dn_fault_before(None, 'dn3', 99.0))
        for e in ({'event': 'cont'}, {'event': 'delay', 'write_us': 5000000},
                  {'event': 'delay', 'read_us': 1000}, {'event': 'fault', 'kind': 'stop'},
                  {'event': 'fault', 'kind': 'remove_listener'}):
            got = legflows.dn_fault_before([dict(e, node='dn1', mono=1)], 'dn1', 2)
            self.assertEqual((got['event'], got['kind']), (e['event'], e.get('kind')), e)
        # an injected error (the DN answers it, nothing resets), a delay cleared, and the
        # worker's other events on the node do not count
        for e in ({'event': 'inject', 'io_type': 'write'}, {'event': 'delay', 'write_us': 0,
                                                             'read_us': 0},
                  {'event': 'rogue_lineage'}, {'event': 'hold_bdev'}, {'event': 'restore'}):
            self.assertIsNone(legflows.dn_fault_before([dict(e, node='dn1', mono=1)], 'dn1', 2),
                              e)

    def test_the_agents_log(self):
        """Each start's RPC from the CN agent's timeline (a lineage wipe whose add comes next
        pass left out), the data-bitmap answers from its log, the answered set where F3 tells
        it."""
        evs = [{'event': 'leg_readd', 'mirror': 'm', 'leg': self.LEG},
               {'event': 'leg_add', 'mirror': 'other', 'leg': self.LEG},
               {'event': 'lineage_wiped', 'mirror': 'm', 'leg': self.LEG, 'add': 'next pass'},
               {'event': 'leg_add', 'mirror': 'm', 'leg': self.LEG},
               {'event': 'leg_add', 'mirror': 'm', 'leg': '0000000000000001'},
               {'event': 'mirrors_started', 'mirror': 'm'}]
        self.assertEqual(legflows.fill_events(evs, 'm', [self.LEG]),
                         {self.LEG: ['leg_readd', 'leg_add']})
        recs = [log_rec(5.0, 'cn data bitmap', mirror='m', token=7, regions=3, region_count=32,
                        how='used clusters'),
                log_rec(5.5, 'cn data bitmap', mirror='m', error='refused'),
                log_rec(6.0, 'cn data bitmap', mirror='other', token=2, regions=1),
                log_rec(7.0, 'cn data bitmap', mirror='m', token=9, regions=4, region_count=32)]
        a = legflows.answers_of(recs, 'm', OFFSET)
        self.assertEqual([(x['token'], x['regions']) for x in a], [(7, 3), (9, 4)])
        self.assertAlmostEqual(a[0]['mono'], 5.0, places=5)
        f = legflows.answered_set
        self.assertEqual(f('data', 32, {'regions': 3}, [0, 4, 9], [9, 0, 4]), [0, 4, 9])
        self.assertIsNone(f('data', 32, {'regions': 4}, [0, 4, 9], [0, 4, 9]))
        self.assertIsNone(f('data', 32, {'regions': 3}, [0, 4], [0, 4, 9]))
        self.assertIsNone(f('data', 32, {'regions': 3}, None, [0, 4, 9]))
        self.assertIsNone(f('data', 32, None, [0], [0]))
        self.assertEqual(f('meta', 4, {'regions': 4}, None, None), [0, 1, 2, 3])
        self.assertIsNone(f('meta', 4, {'regions': 3}, None, None))

    def done_of(self, brackets, io0=1000, io2=9000, surv=(5000, 5010), c0=None, c1=None,
                totals=None, timeline=None, records=()):
        """FillWatch.done() over stubbed readings: one new leg (14, on dn3), brackets as
        sampled."""
        fw = legflows.FillWatch.__new__(legflows.FillWatch)
        leg = types.SimpleNamespace(id=14)
        fw.w = types.SimpleNamespace(agent_records=lambda n, since=0: list(records))
        fw.w.worker_timeline = list(timeline or [])
        fw.mname, fw.pc, fw.kind, fw.region_count = 'm', 'cn_a', 'data', 32
        fw.new, fw.hexes, fw.survivor = [leg], {self.LEG: leg}, None
        fw.sides = {14: ('dn3', 'side')}
        fw.c0 = c0 or {'copied_regions': 0}
        fw.mark, fw.modes = 0, ['catchup']
        fw.io0, fw.f3_0 = {14: io0}, None
        fw.brackets = {self.LEG: brackets}
        fw.first_totals = dict(totals or {})
        fw.missed_before, fw.states = {14: 12}, {14: []}
        fw.t0, fw.t1, fw.passes, fw.polls, fw.samples = time.monotonic(), None, 1, 3, 30
        fw._stop, fw._thread = threading.Event(), threading.Thread(target=lambda: None)
        it = iter(surv)
        fw._surv_bytes = lambda: next(it)
        fw._bytes = lambda lid: io2
        fw._f3_regions = lambda: None
        st = {'counters': c1 or {'copied_regions': 12}, 'region_count': 32}
        q = type('Q', (), {'get_mirror': lambda self, n: st})()
        with mock.patch.object(legflows, 'quiet', lambda w, n: q), \
                mock.patch.object(legflows.fo, 'mono_offset', lambda: OFFSET):
            return fw.done()

    def test_done_measures_from_the_last_start(self):
        b0 = {'event': None, 'surv_pre': 100, 'surv_post': 110, 'missed_pre': 12,
              'state_pre': 'out', 'f3_pre': [1], 'ms': 5.0, 'total0': 12, 'pre_mono': 50.0}
        b1 = dict(b0, surv_pre=2000, surv_post=2010, f3_pre=[2], ms=6.0, total0=13,
                  counters_pre={'copied_regions': 1}, new_pre=3000, missed_pre=13,
                  pre_mono=60.0)
        b2 = dict(b0, surv_pre=3000, surv_post=3020, f3_pre=[3], ms=7.0, total0=14,
                  counters_pre={'copied_regions': 3}, new_pre=4000, missed_pre=14,
                  pre_mono=70.0)
        drop = {'event': 'fault', 'kind': 'drop', 'node': 'dn3', 'mono': 40.0}
        readds = [log_rec(50.0 + 10 * k, 'cn timeline', event='leg_readd', mirror='m',
                          leg=self.LEG, sp_id='0000000000000001', term=2) for k in range(3)]
        # started once: the watch's readings, nothing of a restart
        fr = self.done_of([dict(b0)], totals={14: 12}, timeline=[drop], records=readds[:1])
        self.assertEqual((fr['bytes_new'], fr['bytes_surv_lo'], fr['bytes_surv_hi'],
                          fr['missed_pre'], fr['total0'], fr['f3_before'], fr['copied']),
                         (8000, 4890, 4910, 12, 12, [1], 12))
        self.assertEqual(fr['per_leg'][self.LEG]['event'], 'leg_readd')
        for k in ('restarts', 'starts', 'last', 'restart_fault'):
            self.assertNotIn(k, fr)
        # started three times: the bytes, the window, missed, the total and F3 of the last
        # start; copied stays the watch's, last holds the counts since the last start, starts
        # each start's (its RPC from the agent's timeline); the worker's last fault on dn3
        # before the last start
        late = {'event': 'restart', 'node': 'dn3', 'mono': 80.0}
        fr = self.done_of([dict(b0), dict(b1), dict(b2)], c1={'copied_regions': 17},
                          totals={14: 14}, timeline=[drop, late], records=readds)
        self.assertEqual((fr['bytes_new'], fr['bytes_surv_lo'], fr['bytes_surv_hi'],
                          fr['missed_pre'], fr['total0'], fr['f3_before'], fr['copied']),
                         (5000, 1980, 2010, 14, 14, [3], 17))
        self.assertEqual((fr['restarts'], fr['last']),
                         (2, {'copied': 14, 'compared': 0, 'equalized': 0}))
        self.assertEqual([(s['event'], s['copied']) for s in fr['starts']],
                         [('leg_readd', 1), ('leg_readd', 2), ('leg_readd', 14)])
        self.assertEqual(fr['restart_fault'], drop)
        self.assertEqual(fr['per_leg'][self.LEG]['rpcs'], 3)
        self.assertEqual(fr['per_leg'][self.LEG]['bracket_ms'], 7.0)
        # no fault on the new leg's DN before the last start: none named
        fr = self.done_of([dict(b0), dict(b1), dict(b2)], c1={'copied_regions': 17},
                          timeline=[late])
        self.assertIsNone(fr['restart_fault'])
        # the fault looked up at the last start, not the first
        mid = {'event': 'fault', 'kind': 'kill', 'node': 'dn3', 'mono': 55.0}
        fr = self.done_of([dict(b0), dict(b1), dict(b2)], c1={'copied_regions': 17},
                          timeline=[mid, late])
        self.assertEqual(fr['restart_fault'], mid)

    def test_the_answer_in_the_result(self):
        recs = [log_rec(5.0, 'cn data bitmap', mirror='m', token=7, regions=3, region_count=32)]
        fr = self.done_of([], records=recs)
        self.assertEqual((fr['token'], fr['answer_count'], fr['answers'], fr['answer_sizes']),
                         (7, 3, 1, [3]))
        # F3 not read by the lab: the set is not known
        self.assertIsNone(fr['answered'])
        self.assertEqual(fr['answer_sets'], [])
        fr = self.done_of([])
        self.assertEqual((fr['token'], fr['answer_count'], fr['answers']), (None, None, 0))


def record(dns=4, cns=2):
    r = model.Record(None, creation_epoch=1765000000)
    for i in range(dns):
        r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.%d' % (i + 2), '/img/dn%d' % i, 4 * sz.GiB)
    for i in range(cns):
        r.add_cn('cn_%s' % 'abcd'[i], 4430 + i, '127.0.1.%d' % (i + 1))
    return r


def world():
    r = record()
    p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
    w = types.SimpleNamespace(record=r, c=r.cluster, cut_cns=set(), alive=lambda n: True,
                              agent_alive=lambda n: True, cn_names=lambda: ['cn_a', 'cn_b'],
                              dn_names=lambda: ['dn1', 'dn2', 'dn3', 'dn4'])
    return w, p


def rows(*statuses):
    out = goagents.Rows()
    for i, st in enumerate(statuses):
        out.append({'object': 'o%d' % i, 'status': st, 'text': st, 'field': 'f'})
    return out


class Steps(unittest.TestCase):
    """The worker's leg steps over stand-ins of the agents' calls."""

    def test_converge(self):
        """A round: the live CNs (primaries first), the reachable DNs, the primaries again when a
        side's confirmation changed, then a check round of each live CN; an error row of the
        syncups fails unless allowed, a check round's problems are recorded."""
        w, p = world()
        q = w.record.create_pool('p2', ['cn_b'], legs=1, data_size=64 * sz.MiB)
        w.record.promote(p, 'cn_b')             # cn_a holds a standby only
        calls = []
        changed = {'dn2'}
        status = {'cn_a': 'ok', 'cn_b': 'ok'}

        def push_cn(w_, n):
            calls.append(('cn', n))
            return rows(status[n]), 0

        def push_dn(w_, n):
            calls.append(('dn', n))
            return rows('ok'), 0, n in changed

        def push_cntlr(w_, p_, ct, rs=None):
            calls.append(('cntlr', w.record.cn(ct.cn).name, p_.name))
            return rs, 0

        def check_round(w_, n):
            calls.append(('check', n))
            return rows('pending')
        w.cut_cns.add('dn4')
        with mock.patch.object(goagents, 'push_cn', push_cn), \
                mock.patch.object(goagents, 'push_dn', push_dn), \
                mock.patch.object(goagents, 'push_cntlr', push_cntlr), \
                mock.patch.object(legflows.fo, 'check_round', check_round):
            out = legflows.converge(w)
            self.assertEqual(calls, [('cn', 'cn_b'), ('cn', 'cn_a'), ('dn', 'dn1'),
                                     ('dn', 'dn2'), ('dn', 'dn3'),
                                     ('cntlr', 'cn_b', 'p1'), ('cntlr', 'cn_b', 'p2'),
                                     ('check', 'cn_b'), ('check', 'cn_a')])
            self.assertIn('cn_a watch', out)
            # an error row fails the round, unless allowed
            del calls[:]
            changed.clear()
            status['cn_b'] = 'error'
            with self.assertRaises(common.TestFail):
                legflows.converge(w, watch=False)
            self.assertNotIn('check', [c[0] for c in calls])
            legflows.converge(w, allow=lambda row: True, watch=False)
        self.assertEqual(q.name, 'p2')

    def test_typed_statuses(self):
        w, p = world()
        self.assertEqual(legflows.typed_statuses(w, p), {})
        S = pbconv.schema()
        rep = S.CheckCntlrReply(revision=p.revision)
        g = w.record.groups(p)[0][1]
        mi = rep.cntlr_info.grp_id_to_mirror_info[g.id]
        mi.state = ev('MirrorState', 'MIRROR_STATE_RUNNING')
        mi.slot_list.add(slot=0, leg_id=g.legs[0].id,
                         state=ev('MirrorSlotState', 'MIRROR_SLOT_STATE_HEALTHY'))
        goagents.apply_cntlr_reply(w.record, goagents.relay_of(w), p, w.record.primary(p), rep)
        sts = legflows.typed_statuses(w, p)
        name = names.group_mirror(w.record.cluster, w.record.cn('cn_a').id, p.id, g.id)
        self.assertEqual(sts[name]['state'], 'running')
        self.assertEqual(len([v for v in sts.values() if v is None]), len(sts) - 1)
        # the predicates read the slots by leg id
        legs = [g.legs[0]]
        self.assertTrue(legflows.legs_healthy(w, p, legs)(w.record, sts))
        self.assertFalse(legflows.legs_healthy(w, p, g.legs)(w.record, sts))

    def test_confirm_forced_start(self):
        """The forced start guard by every cntlr's fresh typed report (fresh_cntlr_info, never GetCntlrInfo's
        latest observation), a joining leg refused, the loss guard by the primary's InspectGrp
        dry run; a confirmation keeps its overrides for the start and promotes the primary under
        a new term."""
        w, p = world()
        r = w.record
        g = r.groups(p)[1][1]
        S = pbconv.schema()
        legs = [g.legs[0].id]
        running = {'cn_b'}
        asked = []

        def info(w_, p_, ct, **_kw):
            out = S.CntlrInfo()
            if r.cn(ct.cn).name in running:
                out.grp_id_to_mirror_info[g.id].state = ev('MirrorState',
                                                           'MIRROR_STATE_RUNNING')
            return out

        def stale(*_a, **_kw):
            raise AssertionError('the guard read the latest observation (GetCntlrInfo)')
        older = ev('ForcedStartOverride', 'FORCED_START_OVERRIDE_OLDER_LEG')

        def inspect(w_, p_, g_, leg=None, extra=(), overrides=()):
            asked.append((leg, list(extra), list(overrides)))
            rep = S.InspectGrpReply()
            rep.dry_run.refusal_list.add(override=older, text='leg left out holds newer',
                                         overridden='older_leg' in overrides)
            return rep
        term0 = p.term
        with mock.patch.object(goagents, 'fresh_cntlr_info', info), \
                mock.patch.object(goagents, 'get_cntlr_info', stale), \
                mock.patch.object(goagents, 'inspect_group', inspect):
            with self.assertRaises(model.RecordError) as cm:
                legflows.confirm_forced_start(w, p, g, legs)
            self.assertIn('runs on cn_b', str(cm.exception))
            self.assertEqual(asked, [])
            running.clear()
            with self.assertRaises(model.RecordError) as cm:
                legflows.confirm_forced_start(w, p, g, legs)
            self.assertIn('OLDER_LEG: leg left out holds newer', str(cm.exception))
            self.assertEqual((p.term, g.force), (term0, None))
            joining = r.add_leg(p, g.id, 'dn3')
            with self.assertRaises(model.RecordError) as cm:
                legflows.confirm_forced_start(w, p, g, [joining.id])
            self.assertIn('is joining', str(cm.exception))
            r.leave_leg(p, joining)
            term = legflows.confirm_forced_start(w, p, g, legs + [g.legs[1].id],
                                                 accept_loss=True)
        self.assertEqual(asked[-1], (legs[0], [g.legs[1].id], ['older_leg']))
        self.assertEqual((term, p.term, g.force['term'], g.force['legs']),
                         (term0 + 1, term0 + 1, term0 + 1, legs + [g.legs[1].id]))
        relay = goagents.relay_of(w)
        self.assertEqual(relay.force_overrides[(p.id, g.id)], ['older_leg'])
        req = pbconv.syncup_cntlr(r, p, r.primary(p), relay)
        fs = [x for s in req.id_to_slice.values() for x in s.data_grp_list
              if x.grp_id == g.id][0].forced_start
        self.assertEqual((fs.leg_id, list(fs.override_list)), (legs[0], [older]))

    def test_forced_start_silent_cn(self):
        """A CN that gives no fresh report refuses the confirmation (its agent does not
        run, or its read does not come), unless it is cut from the lab or its machine is
        down."""
        w, p = world()
        r = w.record
        g = r.groups(p)[1][1]
        S = pbconv.schema()
        silent = {'cn_b'}

        def info(w_, p_, ct, **_kw):
            if r.cn(ct.cn).name in silent:
                raise TimeoutError('a fresh read: no observation after the call began')
            return S.CntlrInfo()

        def inspect(w_, p_, g_, leg=None, extra=(), overrides=()):
            return S.InspectGrpReply()
        term0 = p.term
        with mock.patch.object(goagents, 'fresh_cntlr_info', info), \
                mock.patch.object(goagents, 'inspect_group', inspect):
            with self.assertRaises(model.RecordError) as cm:
                legflows.confirm_forced_start(w, p, g, [g.legs[0].id])
            self.assertIn('cn_b gives no fresh report', str(cm.exception))
            self.assertEqual(legflows.mirror_runs(w, p, g),
                             ([], {'cn_b': 'a fresh read: no observation after the call began'}))
            # its agent killed, dnv_tgt still up: its mirror may run unseen
            silent.clear()
            w.agent_alive = lambda n: n != 'cn_b'
            self.assertEqual(legflows.mirror_runs(w, p, g),
                             ([], {'cn_b': 'its agent does not run'}))
            # cut from the lab: not read (the new term's fence takes its legs)
            w.cut_cns.add('cn_b')
            self.assertEqual(legflows.mirror_runs(w, p, g), ([], {}))
            w.cut_cns.clear()
            # its machine down: no mirror runs there
            w.alive = lambda n: n != 'cn_b'
            self.assertEqual(legflows.mirror_runs(w, p, g), ([], {}))
            self.assertEqual(p.term, term0)
            self.assertEqual(legflows.confirm_forced_start(w, p, g, [g.legs[0].id]), term0 + 1)

    def test_confirm_lineage_wipe(self):
        w, p = world()
        r = w.record
        g = r.groups(p)[0][1]
        lg = g.legs[1]
        S = pbconv.schema()
        bare = S.CntlrInfo()
        held = S.CntlrInfo()
        held.held_leg_list.add(leg_id=lg.id, grp_id=g.id, forced_term=1000,
                               forced_generation=3)

        def until(w_, p_, ct, pred, timeout, what, every=1.0):
            self.assertIs(ct, r.primary(p))
            self.assertFalse(pred(bare))
            self.assertTrue(pred(held))
            return held
        with mock.patch.object(legflows.fo, 'cntlr_until', until):
            got = legflows.confirm_lineage_wipe(w, p, g)
        self.assertEqual(got, [(lg.id, 1000, 3)])
        self.assertEqual(g.lineage_ok['legs'], [{'id': lg.id, 'forced_term': 1000,
                                                 'forced_generation': 3}])
        # the next SyncupCntlr carries it
        req = pbconv.syncup_cntlr(r, p, r.primary(p), goagents.relay_of(w))
        mg = [x for s in req.id_to_slice.values() for x in s.meta_grp_list][0]
        self.assertEqual([(x.leg_id, x.forced_term) for x in mg.lineage_ok_list],
                         [(lg.id, 1000)])
        with mock.patch.object(legflows.fo, 'cntlr_until',
                               mock.Mock(side_effect=TimeoutError('none held'))):
            with self.assertRaises(common.TestFail):
                legflows.confirm_lineage_wipe(w, p, g)

    def test_scrub_request(self):
        """A scrub through the group's scrub request: the request epoch in the primary's
        SyncupCntlr until the typed report names it done, the result read then, the request
        ended."""
        w, p = world()
        r = w.record
        g = r.groups(p)[1][1]
        relay = goagents.relay_of(w)
        S = pbconv.schema()
        seen = []

        def until(w_, p_, pred, timeout, what, every=1.0):
            epoch = relay.scrub[(p.id, g.id)]
            req = pbconv.syncup_cntlr(r, p, r.primary(p), relay)
            grp = [x for s in req.id_to_slice.values() for x in s.data_grp_list
                   if x.grp_id == g.id][0]
            seen.append((epoch, grp.scrub.request_epoch))
            info = S.CntlrInfo()
            sc = info.grp_id_to_mirror_info[g.id].scrub
            sc.done_epoch = epoch - 1
            self.assertFalse(pred(info))
            sc.done_epoch = epoch
            sc.mismatches = 1
            sc.mismatch_region_list.append(5)
            self.assertTrue(pred(info))
            return info
        with mock.patch.object(legflows.fo, '_primary_until', until), \
                mock.patch.object(goagents, 'push_cntlr', lambda *a, **k: (None, 0)):
            sc = legflows.scrub(w, p, g)
            sc2 = legflows.scrub(w, p, g)
        self.assertEqual((sc['mismatches'], sc['regions']), (1, [5]))
        self.assertEqual(seen[0][0], seen[0][1])
        self.assertGreater(sc2['epoch'], sc['epoch'])
        self.assertEqual(relay.scrub, {})

    def test_new_leg_side(self):
        """The side made unprovisioned, wrapped and prefilled, then provisioned from the DN's
        report (the worker's read of SideInfo.ready), its leg joining."""
        w, p = world()
        r = w.record
        g = r.groups(p)[1][1]
        old = g.legs[0]
        calls = []

        def sync_dns(w_, names_=None, provision=True, what='', **kw):
            calls.append(('sync_dns', tuple(names_), provision))
            if provision:
                for _s, _g, x in r.legs(p):
                    if x.role == model.JOINING:
                        r.set_provisioned(p, x.side)
            return {}
        with mock.patch.object(legflows.flows, 'sync_dns', sync_dns), \
                mock.patch.object(faults_m6, 'wrap_sides',
                                  lambda w_, p_, lgs, kind: calls.append(('wrap', kind))), \
                mock.patch.object(legflows.flows, '_prefill_leg',
                                  lambda w_, p_, lg: calls.append(('prefill',)) or {'dn3': 9}):
            lg, seed = legflows.new_leg_side(w, p, g, 'dn3', replaces=old, wrap='error')
        self.assertEqual(calls, [('sync_dns', ('dn3',), False), ('wrap', 'error'), ('prefill',),
                                 ('sync_dns', ('dn3',), True)])
        self.assertEqual((seed, lg.role, lg.replaces, lg.side.provisioned),
                         (9, model.JOINING, old.id, True))
        with mock.patch.object(legflows.flows, 'sync_dns', lambda *a, **k: {}):
            with self.assertRaises(common.TestFail):
                legflows.new_leg_side(w, p, g, 'dn4', prefill=False)


class Restore(unittest.TestCase):
    """faults_m6.restore: the problems faults.Firewall.restore reports (a table it made still
    listed after the delete) fail the case; none, and the worker's timeline has the restore."""

    class _Fw:
        def __init__(self, probs):
            self.probs = probs
            self.calls = 0

        def restore(self):
            self.calls += 1
            return list(self.probs)

    def world(self, probs):
        w = type('W', (), {})()
        w._m6_firewall = self._Fw(probs)
        w.worker_timeline = []
        return w

    def test_restored(self):
        w = self.world([])
        faults_m6.restore(w)
        self.assertEqual(w._m6_firewall.calls, 1)
        self.assertEqual([e['event'] for e in w.worker_timeline], ['restore'])

    def test_a_table_left_fails(self):
        w = self.world(['nft delete table inet dnvtest failed (1): busy; the table is still '
                        'there with 2 rules'])
        with self.assertRaises(common.TestFail):
            faults_m6.restore(w)


if __name__ == '__main__':
    unittest.main()
