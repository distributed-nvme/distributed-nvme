# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the pure parts of the leg operations' building blocks (dnvlab.legflows,
dnvlab.faults_m6): fill timeouts, slot lookups, the forced start's loss guard and running check,
the gates' check, the fault RPCs' parameters, the AllocWriter's budget (with a fake host client).
No socket, no SPDK."""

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

from dnvlab import faults_m6, hostcheck, legflows  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import checker  # noqa: E402  (mirror/test/harness, via dnvlab)
import common  # noqa: E402  (mirror/test/harness, via dnvlab)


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

    def test_loss_guard(self):
        # P-24 (b): B1 out (older) while A1 healthy; A1 unreadable (its DN dead)
        states = {'A1': 'healthy', 'B1': 'out', 'C': 'absent'}
        probs = legflows.loss_problems({'B1': (1, 7)}, {'A1': None}, states)
        self.assertEqual(len(probs), 1)
        self.assertIn('was healthy while a given leg was out', probs[0])
        # A1 back and given: nothing left out
        self.assertEqual(legflows.loss_problems({'A1': (1, 9), 'B1': (1, 7)}, {}, states), [])
        # a readable leg left out with a newer superblock
        probs = legflows.loss_problems({'B1': (1, 7)}, {'A1': (1, 9)}, states)
        self.assertIn('newer superblock', probs[0])
        # an older one may be left out
        self.assertEqual(legflows.loss_problems({'A1': (1, 9)}, {'B1': (1, 7)}, states), [])
        # unreadable, but it was out: no loss
        self.assertEqual(legflows.loss_problems({'A1': (1, 9)}, {'B1': None}, states), [])

    def test_running_elsewhere(self):
        u = 'aaaa-bb'
        sts = {'cn_a': [{'uuid': 'AAAA-BB', 'state': 'running'}],
               'cn_b': [{'uuid': u, 'state': 'frozen'}, {'uuid': 'x', 'state': 'running'}]}
        self.assertEqual(legflows.running_elsewhere(sts, u), ['cn_a'])
        self.assertEqual(legflows.running_elsewhere({'cn_b': sts['cn_b']}, u), [])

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
        self.assertEqual(legflows.REPLACE_DEADLINE_S, 600)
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


class Brackets(unittest.TestCase):
    """FillWatch's readings around the agent's RPC that starts a fill (the hooks right before
    and right after it), the survivor's window from them, and the agent's dispatch to every
    watch registered."""

    LEG = '000000000000000e'

    def watch(self, surv, slots, f3=(0, 1)):
        fw = legflows.FillWatch.__new__(legflows.FillWatch)
        fw.mname = 'm'
        fw.hexes = {self.LEG: type('Leg', (), {'id': 14})()}
        fw._pre, fw.brackets, fw.first_totals = {}, {}, {}
        it, sl = iter(surv), iter(slots)
        fw._surv_bytes = lambda: next(it)
        fw._slot_now = lambda lg: next(sl)
        fw._f3_regions = lambda: list(f3)
        return fw

    def test_readings(self):
        fw = self.watch([100, 160], [{'state': 'out', 'missed_regions': 8},
                                     {'state': 'filling', 'missed_regions': 8,
                                      'fill': {'mode': 'catchup', 'done': 0, 'total': 8}}])
        e = {'sp': '01', 'event': 'leg_readd', 'mirror': 'm', 'leg': self.LEG}
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        b = fw.brackets[self.LEG]
        self.assertEqual(len(b), 1)
        self.assertEqual((b[0]['surv_pre'], b[0]['surv_post'], b[0]['missed_pre'],
                          b[0]['total0'], b[0]['mode0'], b[0]['f3_pre']),
                         (100, 160, 8, 8, 'catchup', [0, 1]))
        self.assertEqual(fw.first_totals, {14: 8})
        # another mirror's or leg's event, and a lineage's add that comes next pass: nothing
        fw.hook('before_leg_add', dict(e, mirror='other'))
        fw.hook('leg_add', dict(e, leg='0000000000000001'))
        fw.hook('lineage_wiped', dict(e, add='next pass'))
        self.assertEqual(len(fw.brackets[self.LEG]), 1)
        self.assertEqual(fw._pre, {})
        # the window: the start between the readings around the RPC, the end between the
        # survivor's readings around the new leg's
        self.assertEqual(legflows.survivor_window(100, 160, 900, 905), (740, 805))
        self.assertIsNone(legflows.survivor_window(None, 160, 900, 905))

    def restart_watch(self, first_post):
        """A watch over two starts of the leg, every reading logged in calls in its order."""
        calls = []
        slots = iter([{'state': 'out', 'missed_regions': 12}, first_post,
                      {'state': 'out', 'missed_regions': 12},
                      {'state': 'filling', 'missed_regions': 12,
                       'fill': {'mode': 'catchup', 'done': 0, 'total': 13}}])
        surv = iter([100, 160, 3000, 3070])
        fw = self.watch([], [])
        fw._slot_now = lambda lg: calls.append('slot') or next(slots)
        fw._surv_bytes = lambda: calls.append('surv') or next(surv)
        fw._f3_regions = lambda: calls.append('f3') or [0, 1]
        fw._counters_now = lambda: calls.append('counters') or {'copied_regions': 3}
        fw._bytes = lambda lid: calls.append(('bytes', lid)) or 5000
        e = {'sp': '01', 'event': 'leg_readd', 'mirror': 'm', 'leg': self.LEG}
        return fw, calls, e

    def test_restart_readings(self):
        # leg_deadline (e) can start a fill twice: the agent re-adds the leg in the moment its
        # controller reads "enabled" between a failed reset and the reconnect timer; the fill's
        # first write fails (the agent's own status 19 ms later: out, no fill), the leg goes
        # out; two leg steps read the controller reconnecting and wait, the third re-adds it.
        # The later start also reads the counters and the new leg's bytes, first, so that the
        # slot's missed_regions and the survivor's bytes stay nearest the RPC; the first start
        # reads nothing more.
        fw, calls, e = self.restart_watch({'state': 'out', 'missed_regions': 12})
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        self.assertEqual(calls, ['slot', 'f3', 'surv', 'surv', 'slot'])
        self.assertNotIn('counters_pre', fw.brackets[self.LEG][0])
        self.assertEqual(fw.first_totals, {})
        del calls[:]
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        self.assertEqual(calls, ['counters', ('bytes', 14), 'slot', 'f3', 'surv', 'surv', 'slot'])
        b = fw.brackets[self.LEG]
        self.assertEqual(len(b), 2)
        self.assertEqual((b[1]['surv_pre'], b[1]['surv_post'], b[1]['state_pre'],
                          b[1]['missed_pre'], b[1]['counters_pre'], b[1]['new_pre'],
                          b[1]['total0']),
                         (3000, 3070, 'out', 12, {'copied_regions': 3}, 5000, 13))
        self.assertEqual(fw.first_totals, {14: 13})
        # a first start whose post reading saw its fill: the later start's total replaces it
        fw, calls, e = self.restart_watch({'state': 'filling', 'missed_regions': 12,
                                           'fill': {'mode': 'catchup', 'done': 0, 'total': 12}})
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        self.assertEqual(fw.first_totals, {14: 12})
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        self.assertEqual(fw.first_totals, {14: 13})
        # ... and so does a later start whose post reading saw no fill (a poll sets it)
        fw, calls, e = self.restart_watch({'state': 'filling', 'missed_regions': 12,
                                           'fill': {'mode': 'catchup', 'done': 0, 'total': 12}})
        slots = iter([{'state': 'out', 'missed_regions': 12},
                      {'state': 'filling', 'missed_regions': 12,
                       'fill': {'mode': 'catchup', 'done': 0, 'total': 12}},
                      {'state': 'out', 'missed_regions': 12}, {'state': 'out'}])
        fw._slot_now = lambda lg: next(slots)
        for _ in range(2):
            fw.hook('before_leg_readd', dict(e))
            fw.hook('leg_readd', dict(e))
        self.assertEqual(fw.first_totals, {})

    def test_restart_readings_per_leg(self):
        # a watch of two legs: the second leg's first start reads nothing more, though the
        # first leg has started already
        fw, calls, e = self.restart_watch({'state': 'out', 'missed_regions': 12})
        other = '0000000000000010'
        fw.hexes[other] = type('Leg', (), {'id': 16})()
        fw.hook('before_leg_readd', dict(e))
        fw.hook('leg_readd', dict(e))
        del calls[:]
        fw.hook('before_leg_readd', dict(e, leg=other))
        self.assertEqual(calls, ['slot', 'f3', 'surv'])

    def test_failed_readings(self):
        # the status RPC failed: the slot reads 'unread' (not "no slot"), the counters None
        fw = legflows.FillWatch.__new__(legflows.FillWatch)
        fw.w, fw.pc, fw.mname = object(), 'cn_a', 'm'
        fw.bdevs = {14: 'b'}

        def boom(w, n):
            raise RuntimeError('no answer')
        with mock.patch.object(legflows, 'quiet', boom):
            self.assertEqual(fw._slot_now(type('Leg', (), {'id': 14, 'uuid': 'u'})()),
                             {'state': 'unread'})
            self.assertIsNone(fw._counters_now())
        q = type('Q', (), {'get_mirror': lambda self, n: {'legs': [], 'counters': {'x': 1}}})()
        with mock.patch.object(legflows, 'quiet', lambda w, n: q):
            self.assertIsNone(fw._slot_now(type('Leg', (), {'id': 14, 'uuid': 'u'})()))
            self.assertEqual(fw._counters_now(), {'x': 1})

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

    def done_of(self, brackets, io0=1000, io2=9000, surv=(5000, 5010), c0=None, c1=None,
                totals=None, timeline=None):
        """FillWatch.done() over stubbed readings: one new leg (14, on dn3), brackets as
        recorded."""
        fw = legflows.FillWatch.__new__(legflows.FillWatch)
        leg = type('Leg', (), {'id': 14})()
        fw.w = type('W', (), {'responder': lambda self, m: None})()
        fw.w.worker_timeline = list(timeline or [])
        fw.mname, fw.pc, fw.kind, fw.region_count = 'm', 'cn_a', 'data', 32
        fw.new, fw.hexes, fw.survivor = [leg], {self.LEG: leg}, None
        fw.sides = {14: ('dn3', 'side')}
        fw.c0 = c0 or {'copied_regions': 0}
        fw.resp0, fw.tokens0, fw.modes = None, set(), ['catchup']
        fw.io0, fw.f3_0 = {14: io0}, None
        fw.brackets = {self.LEG: brackets}
        fw.first_totals = dict(totals or {})
        fw.missed_before, fw.states = {14: 12}, {14: []}
        fw.t0, fw.t1, fw.passes, fw.polls = time.monotonic(), None, 1, 3
        fw._reg = [fw]
        it = iter(surv)
        fw._surv_bytes = lambda: next(it)
        fw._bytes = lambda lid: io2
        fw._f3_regions = lambda: None
        st = {'counters': c1 or {'copied_regions': 12}, 'region_count': 32}
        q = type('Q', (), {'get_mirror': lambda self, n: st})()
        with mock.patch.object(legflows, 'quiet', lambda w, n: q):
            return fw.done()

    def test_done_measures_from_the_last_start(self):
        b0 = {'event': 'leg_readd', 'surv_pre': 100, 'surv_post': 110, 'missed_pre': 12,
              'state_pre': 'out', 'f3_pre': [1], 'ms': 5.0, 'total0': 12, 'pre_mono': 50.0}
        b1 = dict(b0, surv_pre=2000, surv_post=2010, f3_pre=[2], ms=6.0, total0=13,
                  counters_pre={'copied_regions': 1}, new_pre=3000, missed_pre=13,
                  pre_mono=60.0)
        b2 = dict(b0, surv_pre=3000, surv_post=3020, f3_pre=[3], ms=7.0, total0=14,
                  counters_pre={'copied_regions': 3}, new_pre=4000, missed_pre=14,
                  pre_mono=70.0)
        drop = {'event': 'fault', 'kind': 'drop', 'node': 'dn3', 'mono': 40.0}
        # started once: the watch's readings, nothing of a restart
        fr = self.done_of([b0], totals={14: 12}, timeline=[drop])
        self.assertEqual((fr['bytes_new'], fr['bytes_surv_lo'], fr['bytes_surv_hi'],
                          fr['missed_pre'], fr['total0'], fr['f3_before'], fr['copied']),
                         (8000, 4890, 4910, 12, 12, [1], 12))
        for k in ('restarts', 'starts', 'last', 'restart_fault'):
            self.assertNotIn(k, fr)
        # started three times: the bytes, the window, missed, the total and F3 of the last
        # start; copied stays the watch's, last holds the counts since the last start, starts
        # each start's; the worker's last fault on dn3 before the last start
        late = {'event': 'restart', 'node': 'dn3', 'mono': 80.0}
        fr = self.done_of([b0, b1, b2], c1={'copied_regions': 17}, totals={14: 14},
                          timeline=[drop, late])
        self.assertEqual((fr['bytes_new'], fr['bytes_surv_lo'], fr['bytes_surv_hi'],
                          fr['missed_pre'], fr['total0'], fr['f3_before'], fr['copied']),
                         (5000, 1980, 2010, 14, 14, [3], 17))
        self.assertEqual((fr['restarts'], fr['last']),
                         (2, {'copied': 14, 'compared': 0, 'equalized': 0}))
        self.assertEqual([s['copied'] for s in fr['starts']], [1, 2, 14])
        self.assertEqual(fr['restart_fault'], drop)
        self.assertEqual(fr['per_leg'][self.LEG]['rpcs'], 3)
        self.assertEqual(fr['per_leg'][self.LEG]['bracket_ms'], 7.0)
        # no fault on the new leg's DN before the last start: none named
        fr = self.done_of([b0, b1, b2], c1={'copied_regions': 17}, timeline=[late])
        self.assertIsNone(fr['restart_fault'])
        # the fault looked up at the last start, not the first
        mid = {'event': 'fault', 'kind': 'kill', 'node': 'dn3', 'mono': 55.0}
        fr = self.done_of([b0, b1, b2], c1={'copied_regions': 17}, timeline=[mid, late])
        self.assertEqual(fr['restart_fault'], mid)

    def test_a_failed_reading_never_breaks_the_agent(self):
        fw = self.watch([], [])
        e = {'sp': '01', 'event': 'leg_add', 'mirror': 'm', 'leg': self.LEG}
        fw.hook('before_leg_add', e)            # next() of an empty iterator: logged
        self.assertEqual(fw.brackets, {})

    def test_dispatch(self):
        class Agent:
            def __init__(self):
                self.hooks = {'leg_add': lambda e: seen.append(('test', e['event']))}
        seen = []

        class W:
            def __init__(self, name):
                self.name = name

            def hook(self, key, e):
                seen.append((self.name, key))
        a = Agent()
        reg = legflows.watch_hooks(a)
        self.assertIs(legflows.watch_hooks(a), reg)
        reg.extend([W('x'), W('y')])
        a.hooks['before_leg_add']({'event': 'leg_add'})
        a.hooks['leg_add']({'event': 'leg_add'})
        self.assertEqual(seen, [('x', 'before_leg_add'), ('y', 'before_leg_add'),
                                ('x', 'leg_add'), ('y', 'leg_add'), ('test', 'leg_add')])
        self.assertEqual(sorted(k for k in a.hooks), sorted(
            ['before_leg_readd', 'before_leg_add', 'before_leg_replace', 'leg_readd',
             'leg_add', 'leg_replace', 'lineage_wiped']))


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
