# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.hazard (the hazard case, decision row 142): the parts and their leases,
the timer rule at part 1's 15 s lease, a read's kind, the check over the reads and the write's
completion, the summary of the reads, the part verdicts (part 1n holds only with its violation),
the lease event and the promotion's times from a timeline, the part's out.log line; the threads
against stand-ins (the reads through a stand-in RPC client, the write through a stand-in kernel
host's head into a file), and run_part's sequence of each part against stand-ins of the lab's
failover steps and of the agents' logs. No socket, no SPDK."""

import json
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

from dnvlab import faults, flows, goagents, hazard as hz, hostcheck, loads, model  # noqa: E402
from dnvlab import names  # noqa: E402
from dnvlab import failover as fo  # noqa: E402
from dnvlab import rpc as lrpc  # noqa: E402
from dnvlab import status as lstatus  # noqa: E402

GiB = 1 << 30
F = 1000.0                          # the fault's mono in the scripted reads and timelines
STOP_MIRRORS = hz.stop_mirrors      # the module's own (Sequence stands it in)


def rd(start, kind, dur=0.01, nvme=(3, 2)):
    """A read through the old primary as read_record makes it."""
    out = {'start': start, 'end': start + dur, 'kind': kind}
    if kind == 'failed':
        out['status'] = 'failed'
        if nvme is not None:
            out['sct'], out['sc'] = nvme
    elif kind in ('zeros', 'data'):
        out['status'] = 'success'
    elif kind == 'timeout':
        out['status'] = 'timeout'
    else:
        out['error'] = 'RpcError: gone'
    return out


def series(t_from, t_to, kind, step=0.1, **kw):
    out = []
    t = t_from
    while t < t_to - 1e-9:
        out.append(rd(round(t, 6), kind, **kw))
        t += step
    return out


def ok_write(done):
    return {'ok': True, 'done': done, 'error': None}


BACK = {'ok': True, 'seed': 7}


def gate_status(state='active', mode='pass', base=True, lost=False):
    """The old gate's status as dnv_gate_get reports it (gate/module/dnv_gate_rpc.c): its
    state, mode, base (None: no base; 'removed': being removed) and lease (lost None: no
    lease)."""
    out = {'name': 'g0', 'state': state, 'attaching': False,
           'mode': {'mode': mode, 'by': 'rpc'},
           'base': None, 'lease': None, 'queued': 0}
    if mode != 'pass':
        out['mode'].update(nvme_sct=3, nvme_sc=2)
    if base:
        out['base'] = {'name': 'lvs/v0', 'uuid': 'u', 'read_only': False,
                       'removed': base == 'removed'}
    if lost is not None:
        out['lease'] = {'group': 'g', 'term': 1, 'lost': lost}
    return out


class Parts(unittest.TestCase):

    def test_the_parts_and_their_leases(self):
        """Parts 1, 1n, 2, 3 in that order; 1 and 1n on a pool of a 15 s lease (the old primary
        answers zeros long enough to make the negative run certain), the others the World's."""
        self.assertEqual(hz.PARTS, ('1', '1n', '2', '3'))
        self.assertEqual([hz.part_lease_ms(x) for x in hz.PARTS], [15000, 15000, None, None])
        self.assertEqual(set(hz.WHAT), set(hz.PARTS))
        with self.assertRaises(ValueError):
            hz.part_lease_ms('4')

    def test_the_timer_rule_holds_at_the_long_lease(self):
        """The figures at a 15 s lease with the lab's deadline, hold and margin: 15 + 10
        below 30, 2.1 below 10.3, 3 at least 1.44; the rule as check_timers makes it."""
        t = fo.timers_of(hz.LONG_LEASE_MS, model.DEADLINE_MS, model.HOLD_MS, hz.LEASE_MARGIN_S,
                         (fo.RELEASE_DEADLINE_MS, fo.HOLD_DEADLINE_MS, fo.RESTACK_DEADLINE_MS)
                         + fo.WORKER_SUSPEND_MS, 30000)
        self.assertEqual(fo.timer_problems(t) + fo.at_target_problems(t), [])
        self.assertLess(t['lease_ms'] + t['hold_ms'], 30000)
        self.assertLess(t['deadline_ms'] + 100, 11 * t['lease_ms'] / 16.0)
        self.assertAlmostEqual(11 * t['lease_ms'] / 16000.0, 10.3125)
        self.assertGreaterEqual(t['lease_margin_s'], t['lease_ms'] / 16000.0 + 0.5)
        # part_timers: the pool's own timers, the lab's margin, 30 s without a kernel host
        p = types.SimpleNamespace(name='stale1', lease_ms=15000, deadline_ms=model.DEADLINE_MS,
                                  hold_ms=model.HOLD_MS)
        self.assertEqual(hz.part_timers(None, p), t)
        with mock.patch.object(hostcheck, 'host_params', lambda: {'io_timeout_ms': 30000}):
            self.assertEqual(hz.part_timers(None, p, kh='KH'), t)
        # a host timeout of 20 s does not carry a 15 s lease and a 10 s hold
        with mock.patch.object(hostcheck, 'host_params', lambda: {'io_timeout_ms': 20000}):
            with self.assertRaises(hz.common.TestFail) as cm:
                hz.part_timers(None, p, kh='KH')
        self.assertIn('lease + hold 25000 ms is not below the host IO timeout 20000 ms',
                      str(cm.exception))

    def test_the_negative_run_waits_less_than_the_old_lease(self):
        """Part 1n's new primary is given the lab's default lease and a 1 ms margin (the least
        the CN agent takes): its wait from its receipt of the last confirmation (one lease and
        the margin) ends 10.999 s before the old primary's 15 s lease; a part's lease that leaves
        no such window is refused."""
        t = hz.negative_timers(15000)
        self.assertEqual(t, {'lease_ms': 4000, 'margin_ms': 1})
        self.assertEqual(t['lease_ms'], model.LEASE_MS)
        self.assertAlmostEqual(15.0 - (t['lease_ms'] + t['margin_ms']) / 1000.0, 10.999)
        with self.assertRaises(ValueError):
            hz.negative_timers(4001)

    def test_the_tail_passes_the_old_primarys_lease_loss(self):
        """The reads go on one lease and the lab's margin after the write: past the old
        primary's latest flag (one lease and a lease poll after a confirmation that came
        before the write)."""
        self.assertEqual(hz.tail_s(15000), 15.0 + hz.LEASE_MARGIN_S)
        self.assertEqual(hz.LEASE_MARGIN_S, 3.0)
        self.assertGreater(hz.tail_s(15000), 15.0 + 15.0 / fo.LEASE_POLLS)
        self.assertEqual(hz.tail_s(4000, 1.0), 5.0)


class Reads(unittest.TestCase):

    def test_a_reads_kind(self):
        z = {'status': 'success', 'nvme_sct': 0, 'nvme_sc': 0, 'runs': [[5, 1, 0]]}
        self.assertEqual(hz.read_kind(z), 'zeros')
        self.assertEqual(hz.read_kind(dict(z, runs=[[5, 1, 1001]])), 'data')
        self.assertEqual(hz.read_kind(dict(z, runs=[[5, 1, -1]])), 'data')
        self.assertEqual(hz.read_kind(dict(z, runs=[[4, 1, 0], [5, 1, 7]])), 'data')
        self.assertEqual(hz.read_kind(dict(z, runs=[])), 'data')
        self.assertEqual(hz.read_kind({'status': 'failed', 'nvme_sct': 3, 'nvme_sc': 2}),
                         'failed')
        self.assertEqual(hz.read_kind({'status': 'timeout'}), 'timeout')
        self.assertEqual(hz.read_kind(None, 'RpcError: x'), 'error')
        self.assertEqual(hz.read_kind(z, 'OSError: x'), 'error')

    def test_a_read_record(self):
        r = hz.read_record(1.0000004, 1.25, {'status': 'failed', 'nvme_sct': 3, 'nvme_sc': 2})
        self.assertEqual(r, {'start': 1.0, 'end': 1.25, 'kind': 'failed', 'status': 'failed',
                             'sct': 3, 'sc': 2})
        self.assertEqual(hz.nvme_text(r), '3/0x02')
        e = hz.read_record(2.0, 3.0, None, 'TimeoutError: ' + 'x' * 400)
        self.assertEqual((e['kind'], len(e['error'])), ('error', 300))
        self.assertEqual(hz.nvme_text(e), '?')

    def test_the_check(self):
        """No read that STARTED after the write COMPLETED may be a success with zeros: a read in
        flight at the completion, or one that started at its very time, is not one; failures
        and data are not; without a completed write there is no check."""
        reads = [rd(9.0, 'zeros', dur=1.5), rd(10.0, 'zeros'), rd(10.1, 'zeros'),
                 rd(10.2, 'failed'), rd(10.3, 'data')]
        self.assertEqual(hz.stale_reads(reads, 10.0), [reads[2]])
        self.assertEqual(hz.stale_reads(reads, 10.15), [])
        self.assertEqual(hz.stale_reads(reads, None), [])

    def test_the_summary_and_the_reads_around(self):
        reads = series(F - 1.0, F + 2.0, 'zeros') + series(F + 2.0, F + 4.0, 'failed') + \
            [rd(F + 4.0, 'failed', nvme=(0, 6))]
        s = hz.summary(reads, F, F + 3.0)
        self.assertEqual(s['n'], 51)
        self.assertEqual(s['kinds'], {'zeros': 30, 'failed': 21})
        self.assertEqual(s['failures'], {'3/0x02': 20, '0/0x06': 1})
        self.assertEqual((s['first_start_s'], s['last_end_s']), (-1.0, 4.01))
        self.assertEqual(s['last_zeros'], {'start_s': 1.9, 'end_s': 1.91, 'kind': 'zeros'})
        self.assertEqual(s['first_failure_after_zeros'],
                         {'start_s': 2.0, 'end_s': 2.01, 'kind': 'failed', 'nvme': '3/0x02'})
        self.assertEqual(s['after_write'], {'failed': 10})
        self.assertAlmostEqual(s['longest_ms'], 10.0, places=3)
        self.assertEqual(hz.summary([], F)['n'], 0)
        ar = hz.around(reads, F + 2.0, F, n=2)
        self.assertEqual([(x['start_s'], x['kind']) for x in ar],
                         [(1.8, 'zeros'), (1.9, 'zeros'), (2.0, 'failed'), (2.1, 'failed')])
        self.assertEqual(hz.around(reads, None, F), [])
        self.assertEqual(hz.kinds_text(reads), 'zeros 30, failed 21')
        self.assertEqual(hz.kinds_text([rd(1.0, 'timeout'), rd(2.0, 'zeros')]),
                         'zeros 1, timeout 1')


def takeover_reads(zeros_to, fail_to=40.0):
    """The old primary's reads of an unclean takeover: zeros from before the fault to zeros_to
    (its lease loss), then ANA Inaccessible."""
    return series(F - 1.0, F + zeros_to, 'zeros') + series(F + zeros_to, F + fail_to, 'failed')


class Verdicts(unittest.TestCase):
    """hazard.judge: the expectations of each part, part 1n's inverted check, and what
    every part owes (the module's docstring, "The verdict")."""

    def judge(self, part, reads, write=None, back=BACK, lease=None, clean=None, switch=None,
              gate=None, fault=F):
        lease = lease or {'1': 'waited', '1n': 'waited'}.get(part, 'skipped')
        if clean is None:
            v = part in ('2', '3')
            clean = {'md': v, 'd0': v}
        return hz.judge(part, reads, fault, write or ok_write(F + 19.0), back, lease, clean,
                        switch, gate)

    def test_part_1_holds(self):
        """Zeros until the lease loss (+15.9 s), then 3/0x02; the new primary waited (lease
        and margin: +18.8 s) and wrote at +19.0 s; unclean starts."""
        v, probs = self.judge('1', takeover_reads(15.9))
        self.assertEqual((v, probs), ([], []))

    def test_part_1_with_a_stale_read(self):
        reads = takeover_reads(19.5)
        v, probs = self.judge('1', reads)
        self.assertEqual(len(v), 4)
        self.assertEqual(probs, ['4 read(s) through the old primary started after the write '
                                 'completed (+19.000 s) and returned zeros, the first at '
                                 '+19.100 s: the stale read the lease wait must prevent'])

    def test_part_1_wants_the_wait_and_unclean_starts(self):
        _v, probs = self.judge('1', takeover_reads(15.9), lease='skipped',
                               clean={'md': False, 'd0': True})
        self.assertEqual(probs, ['the new primary\'s lease wait: skipped, want waited',
                                 'mirror(s) d0 report clean_start True on the new primary, '
                                 'want false'])
        _v, probs = hz.judge('1', takeover_reads(15.9), F, ok_write(F + 19.0), BACK, None, {})
        self.assertEqual(probs, ['the new primary\'s lease wait: no lease event, want waited',
                                 'the new primary reported no mirror of the pool'])

    def test_part_1n_holds_only_with_its_violation(self):
        """The negative run: the new primary opened at once and wrote at +3.4 s, the old one
        answered zeros to its lease loss at +12 s: the violation is the part's pass; without
        one the part does not hold. Its lease event and clean starts are not judged."""
        w = ok_write(F + 3.4)
        v, probs = self.judge('1n', takeover_reads(12.0), write=w, lease='skipped',
                              clean={'md': True})
        self.assertEqual(len(v), 85)           # +3.5 s to +11.9 s
        self.assertEqual(probs, [])
        v, probs = self.judge('1n', takeover_reads(3.0), write=w)
        self.assertEqual(v, [])
        self.assertEqual(probs, ['the check reported no violation: no read through the old '
                                 'primary that started after the write completed (+3.400 s) '
                                 'returned zeros (its last zeros ended at +2.910 s): the '
                                 'negative run must show the stale read'])
        # what every part owes still holds for 1n
        _v, probs = self.judge('1n', takeover_reads(12.0), write=w, back={'ok': False})
        self.assertEqual(len(probs), 1)
        self.assertIn('the read back through the same host did not return the pattern',
                      probs[0])

    def test_part_2_fails_every_read_after_the_release(self):
        reads = (series(F - 1.0, F + 0.3, 'zeros') + series(F + 0.3, F + 10.0, 'failed'))
        v, probs = self.judge('2', reads, write=ok_write(F + 1.6), switch=F + 0.4)
        self.assertEqual((v, probs), ([], []))
        # a read after the release that did not fail, though before the write
        bad = reads[:15] + [rd(F + 0.55, 'zeros')] + reads[15:]
        bad.sort(key=lambda r: r['start'])
        _v, probs = self.judge('2', bad, write=ok_write(F + 1.6), switch=F + 0.4)
        self.assertIn('1 read(s) through the old primary that started after the release '
                      '(+0.400 s) did not fail (zeros 1), the first at +0.550 s', probs)
        self.assertIn('the old primary answered zeros at +0.550 s after a failed read at '
                      '+0.300 s: it stopped and served again', probs)
        _v, probs = self.judge('2', reads, write=ok_write(F + 1.6), switch=None, lease='waited',
                               clean={'md': True, 'd0': False})
        self.assertEqual(probs, ['the new primary\'s lease wait: waited, want skipped',
                                 'mirror(s) d0 report clean_start False on the new primary, '
                                 'want true', 'no time of the release'])
        _v, probs = self.judge('2', reads, write=ok_write(F + 1.6), switch=F + 20.0)
        self.assertEqual(probs, ['no read through the old primary started after the release '
                                 '(+20.000 s)'])

    def test_part_3_wants_the_flag_not_serving(self):
        """After the last stop every read fails, and the old gate is active with its base, in
        pass mode, its lease not lost: the failures are the flag's "not serving" (decision row
        139)."""
        reads = series(F - 1.0, F + 1.0, 'zeros') + series(F + 1.0, F + 8.0, 'failed')
        v, probs = self.judge('3', reads, write=ok_write(F + 2.5), switch=F + 0.98,
                              gate=gate_status())
        self.assertEqual((v, probs), ([], []))
        why = 'its failures do not show the flag\'s "not serving"'
        _v, probs = self.judge('3', reads, write=ok_write(F + 2.5), switch=F + 0.98,
                               gate=gate_status(lost=True))
        self.assertEqual(probs, ['the old gate reads its lease lost after the stops (lost '
                                 'True): ' + why])
        _v, probs = self.judge('3', reads, write=ok_write(F + 2.5), switch=F + 0.98)
        self.assertEqual(probs, ['the old gate was not read after the stops (or it was gone)'])
        _v, probs = self.judge('3', reads, write=ok_write(F + 2.5), switch=F + 0.5,
                               gate=gate_status())
        self.assertEqual(probs, ['4 read(s) through the old primary that started after the last '
                                 'mirror stop (+0.500 s) did not fail (zeros 4), the first at '
                                 '+0.600 s'])

    def test_part_3_wants_the_gate_active_with_its_base(self):
        """A gate with no base, suspended, failing by its mode, its base being removed, or with
        no lease also fails every read with 3/0x02 and reports its lease not lost: the reads
        then do not show the flag's "not serving", and the part does not hold."""
        reads = series(F - 1.0, F + 1.0, 'zeros') + series(F + 1.0, F + 8.0, 'failed')
        why = 'its failures do not show the flag\'s "not serving"'

        def probs_of(gate):
            return self.judge('3', reads, write=ok_write(F + 2.5), switch=F + 0.98,
                              gate=gate)[1]
        self.assertEqual(probs_of(gate_status()), [])
        self.assertEqual(probs_of(gate_status('no_base', base=False)),
                         ['the old gate\'s state after the stops is no_base, want active: '
                          + why, 'the old gate has no base after the stops: ' + why])
        self.assertEqual(probs_of(gate_status('no_base')),
                         ['the old gate\'s state after the stops is no_base, want active: '
                          + why])
        self.assertEqual(probs_of(gate_status('suspended')),
                         ['the old gate\'s state after the stops is suspended, want active: '
                          + why])
        self.assertEqual(probs_of(gate_status(mode='fail_all')),
                         ['the old gate\'s mode after the stops is fail_all, want pass: ' + why])
        self.assertEqual(probs_of(gate_status(base='removed')),
                         ['the old gate\'s base lvs/v0 is being removed after the stops: '
                          + why])
        self.assertEqual(probs_of(gate_status(lost=None)),
                         ['the old gate has no lease after the stops: ' + why])
        self.assertEqual(probs_of({'state': 'active', 'lease': {'lost': False}}),
                         ['the old gate\'s mode after the stops is None, want pass: ' + why,
                          'the old gate has no base after the stops: ' + why])
        # the other parts do not read the gate
        r2 = series(F - 1.0, F + 0.3, 'zeros') + series(F + 0.3, F + 10.0, 'failed')
        _v, probs = self.judge('2', r2, write=ok_write(F + 1.6), switch=F + 0.4,
                               gate=gate_status('no_base', base=False))
        self.assertEqual(probs, [])

    def test_what_every_part_owes(self):
        good = takeover_reads(15.9)
        # the write
        v, probs = self.judge('1', good, write={'ok': False, 'done': None,
                                               'error': 'no write: the promotion failed'})
        self.assertEqual(v, [])
        self.assertEqual(probs, ['the write through the new primary did not complete (no write: '
                                 'the promotion failed): the check has no write time'])
        _v, probs = self.judge('1', good, back=None)
        self.assertEqual(probs, ['the read back through the same host did not return the '
                                 'pattern written (None)'])
        # the positive control
        _v, probs = self.judge('1', series(F, F + 40.0, 'failed'))
        self.assertEqual(probs[0], 'the old primary answered no read with zeros before the '
                                   'fault (no read): the reads show nothing')
        _v, probs = self.judge('1', good, fault=None)
        self.assertEqual(probs, ['no fault was recorded'])
        # the check not empty
        _v, probs = self.judge('1', takeover_reads(15.9, fail_to=18.0))
        self.assertEqual(probs, ['no read through the old primary started after the write '
                                 'completed (+19.000 s) and got an answer: the check saw '
                                 'nothing'])
        # reads with no answer, data, another status
        reads = good[:5] + [rd(F - 0.45, 'timeout'), rd(F - 0.44, 'error')] + good[5:]
        _v, probs = self.judge('1', reads)
        self.assertEqual(probs, ['2 read(s) through the old primary got no answer (error 1, '
                                 'timeout 1), the first at -0.450 s: timeout'])
        reads = good + [rd(F + 40.5, 'data')]
        _v, probs = self.judge('1', reads)
        self.assertEqual(probs, ['1 read(s) through the old primary returned data that is not '
                                 'zeros, the first at +40.500 s: nothing wrote the block '
                                 'through it'])
        reads = good + [rd(F + 40.5, 'failed', nvme=(0, 4)), rd(F + 40.6, 'failed', nvme=None)]
        _v, probs = self.judge('1', reads)
        self.assertEqual(probs, ['2 failed read(s) through the old primary were not ANA '
                                 'Inaccessible (3/0x02): 0/0x04, ?, the first at +40.500 s'])
        with self.assertRaises(ValueError):
            hz.judge('4', good, F, ok_write(F + 1), BACK, None, {})


class Timeline(unittest.TestCase):

    def events(self, term=2, step13='lease_waited'):
        sp = '0000000000000001'
        return [{'sp': sp, 'event': 'term', 'term': 1, 'mono': 10.0},
                {'sp': sp, 'event': 'fence_confirmed', 'last': 10.4, 'all': True, 'mono': 10.5},
                {'sp': sp, 'event': 'lease_skipped', 'mono': 10.6},
                {'sp': sp, 'event': 'ana_optimized', 'mono': 10.7},
                {'sp': sp, 'event': 'term', 'term': term, 'mono': F + 0.5},
                {'sp': sp, 'event': 'fence_confirmed', 'last': F + 0.7, 'all': True,
                 'mono': F + 0.75},
                {'sp': sp, 'event': step13, 'mono': F + 18.7},
                {'sp': sp, 'event': 'ana_optimized', 'mono': F + 18.8},
                {'sp': sp, 'event': 'fence_confirmed', 'last': F + 30.0, 'mono': F + 30.0}]

    def test_the_lease_event_and_the_promotions_times(self):
        ev = self.events()
        self.assertEqual(hz.lease_event(ev, 2), 'waited')
        self.assertEqual(hz.lease_event(ev, 1), 'skipped')
        self.assertEqual(hz.lease_event(self.events(step13='gates_attached'), 2), None)
        self.assertEqual(hz.promotion_times(ev, 2), (F + 18.8, F + 0.7))
        self.assertEqual(hz.promotion_times(ev, 1), (10.7, 10.4))
        self.assertEqual(hz.promotion_times([], 2), (None, None))
        self.assertEqual([e['mono'] for e in hz.term_events(list(reversed(ev)), 2)][:2],
                         [F + 0.5, F + 0.75])


class Line(unittest.TestCase):

    def test_the_parts_line(self):
        rec = {'part': '1n', 'what': hz.WHAT['1n'], 'holds': True, 'switch': None,
               'times': {'fence': 0.7, 'optimized': 3.2, 'write_done': 3.4, 'last_zeros': 12.0,
                         'reads_end': 21.5, 'switch': None},
               'reads': hz.summary(takeover_reads(12.0, 21.4), F, F + 3.4), 'violations': 85,
               'lease': 'waited', 'clean_start': {'md': False, 'd0': False}, 'problems': []}
        line = hz.part_line(rec)
        self.assertTrue(line.startswith('stale read part 1n (the negative run: the new primary '
                                        'waits a lease shorter than the old one\'s): HOLDS; s '
                                        'after the fault: fence 0.700, '
                                        'new primary optimized 3.200, write done 3.400, old '
                                        'primary\'s last zeros 12.000, reads end 21.500'), line)
        self.assertIn('reads 224 (failed 94, zeros 130), then 3/0x02', line)
        self.assertIn('stale reads 85 (the negative run must show some); lease waited; clean '
                      'starts 0 of 2', line)
        rec.update(part='2', holds=False, problems=['a', 'b'], switch='release')
        rec['times']['switch'] = 0.4
        line = hz.part_line(rec)
        self.assertIn('DOES NOT HOLD; s after the fault: fence 0.700, release 0.400', line)
        self.assertTrue(line.endswith('; problems: a | b'), line)


# -- the threads against stand-ins -----------------------------------------------------------------

class RpcClient:
    """An RPC client of the old primary: dnvtest_io answers from script (then the last one
    again), an exception for an answer that is one; dnvtest_close recorded."""

    def __init__(self, script, calls):
        self.script = script
        self.calls = calls
        self.closed = False

    def call(self, method, params=None):
        self.calls.append((method, dict(params or {})))
        if method == 'dnvtest_close':
            return True
        a = self.script.pop(0) if len(self.script) > 1 else self.script[0]
        if isinstance(a, Exception):
            raise a
        return a

    def close(self):
        self.closed = True


class Threads(unittest.TestCase):

    def test_the_reads_through_the_old_primary(self):
        """One read after the other on the gate at block lba, each recorded with its kind; an
        RPC that raised is a read without an answer and the client is made again; the reads
        end at stop_at's time; dnvtest's descriptor of the gate is closed at the end."""
        z = {'status': 'success', 'nvme_sct': 0, 'nvme_sc': 0, 'runs': [[77, 1, 0]]}
        f = {'status': 'failed', 'nvme_sct': 3, 'nvme_sc': 2}
        script = [z, z, lrpc.RpcError(-19, 'gone'), z, f]
        calls, made = [], []

        def make():
            c = RpcClient(script, calls)
            made.append(c)
            return c
        t = hz.OldReads(make, 'gate0', 77, timeout_ms=5000, gap_s=0.001)
        t.start()
        self.assertTrue(t.wait_answers(6, 10.0))
        t.stop_at(time.monotonic())
        t.join(10.0)
        self.assertFalse(t.is_alive())
        reads = t.snapshot()
        self.assertEqual([r['kind'] for r in reads[:6]],
                         ['zeros', 'zeros', 'error', 'zeros', 'failed', 'failed'])
        self.assertTrue(all(r['kind'] == 'failed' for r in reads[4:]))
        self.assertTrue(all(a['start'] <= a['end'] <= b['start']
                            for a, b in zip(reads, reads[1:])))
        self.assertIn('gone', reads[2]['error'])
        io = [p for m, p in calls if m == 'dnvtest_io']
        self.assertEqual(io[0], {'bdev': 'gate0', 'op': 'read', 'offset_blocks': 77,
                                 'num_blocks': 1, 'timeout_ms': 5000})
        self.assertEqual(calls[-1], ('dnvtest_close', {'bdev': 'gate0'}))
        self.assertEqual(len(made), 2)              # made again after the RPC that raised
        self.assertTrue(made[0].closed and made[1].closed)
        self.assertIs(t.closed, True)

    def test_the_reads_halt(self):
        z = {'status': 'success', 'runs': [[1, 1, 0]]}
        t = hz.OldReads(lambda: RpcClient([z], []), 'g', 1, gap_s=0.001)
        t.start()
        self.assertTrue(t.wait_answers(2, 10.0))
        t.halt()
        t.join(10.0)
        self.assertFalse(t.is_alive())
        self.assertFalse(t.wait_answers(10 ** 6, 0.1))

    def head(self, path, port, state):
        return {'dev': path, 'paths': [{'trsvcid': port, 'ana_state': state}]}

    def test_the_write_waits_for_the_path_optimized(self):
        """No write while the head is missing (the kernel adds it once a path is live) or its
        path through the new primary is not optimized; then one write of the pattern at block
        lba, and its read back through the same device."""
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'head')
            with open(path, 'wb') as f:
                f.truncate(8 * 4096)
            states = [None, None, 'inaccessible', 'inaccessible', 'optimized']
            seen = []

            def head(nqn, nsid):
                seen.append((nqn, nsid))
                s = states.pop(0) if len(states) > 1 else states[0]
                if s == 'inaccessible' and len(seen) == 3:
                    raise OSError(2, 'a path disk went away')
                return None if s is None else self.head(path, 4430, s)
            data = loads.pattern_block(5, 4242)
            t = hz.HostWrite(types.SimpleNamespace(head=head), 'nqn.x', 1, 4430, 5, data,
                             poll_s=0.001)
            t.DIRECT = False
            t.start()
            t.join(10.0)
            out = t.out
            self.assertFalse(t.is_alive())
            self.assertTrue(out['ok'], out)
            self.assertEqual(seen[0], ('nqn.x', 1))
            self.assertEqual(len(seen), 5)
            self.assertTrue(out['seen'] <= out['issued'] <= out['done'] == out['ended'])
            self.assertEqual((out['dev'], out['read_back']), (path, {'ok': True, 'seed': 4242}))
            with open(path, 'rb') as f:
                f.seek(5 * 4096)
                self.assertEqual(f.read(4096), data)

    def test_no_write_without_the_path_optimized(self):
        t = hz.HostWrite(types.SimpleNamespace(head=lambda nqn, nsid: self.head(
            '/nonexistent', 4430, 'inaccessible')), 'nqn.x', 1, 4430, 5, b'x' * 4096,
            poll_s=0.001)
        t.start()
        time.sleep(0.02)
        t.cancel('the promotion failed')
        t.join(10.0)
        self.assertEqual(t.out['error'], 'no write: the promotion failed before the host saw '
                                         'the new primary\'s path optimized')
        self.assertIsNone(t.out['issued'])
        t = hz.HostWrite(types.SimpleNamespace(head=lambda nqn, nsid: self.head(
            '/nonexistent', 4420, 'optimized')), 'nqn.x', 1, 4430, 5, b'x' * 4096,
            poll_s=0.001)
        t.give_up_at(time.monotonic())
        t.start()
        t.join(10.0)
        self.assertEqual(t.out['error'], 'no write: the host did not see the new primary\'s '
                                         'path (port 4430) optimized in time')
        self.assertFalse(t.out['ok'])


# -- run_part's sequence against stand-ins ---------------------------------------------------------

class Agent:
    """A CN agent's log, as faults.agent_events reads it: its timeline events in order (a mark
    is their count)."""

    def __init__(self):
        self.timeline = []


class Client:
    def __init__(self, w, name):
        self.w = w
        self.name = name

    def dnv_mirror_stop(self, m):
        self.w.calls.append(('dnv_mirror_stop', self.name, m))
        return True

    def close(self):
        pass


class World:
    def __init__(self, r, d, agents=None):
        self.record = r
        self.c = r.cluster
        self.dir = d
        self.calls = []
        self.agents_ = agents or {}

    def client(self, name, actor=lrpc.TEST, log_reads=True, timeout=60.0):
        return Client(self, name)

    def on_close(self, fn, what):
        pass

    def agent_mark(self, name):
        return len(self.agents_[name].timeline)


class Kh:
    """The kernel host: one controller of cn_a at the start (dropped), the connect to cn_b."""

    def __init__(self, w):
        self.w = w
        self.have = [{'name': 'nvme0', 'traddr': '127.0.0.1', 'trsvcid': 4420}]

    def ctrls(self, nqn):
        return list(self.have)

    def disconnect_ctrl(self, name):
        self.w.calls.append(('disconnect_ctrl', name))
        self.have = [c for c in self.have if c['name'] != name]

    def connect(self, nqn, addr, port, extra=()):
        self.w.calls.append(('connect', nqn, addr, port, list(extra)))
        self.have.append({'name': 'nvme1', 'traddr': addr, 'trsvcid': port, 'state': 'live'})
        return 'nvme1'

    def ctrl_at(self, nqn, addr, port):
        return next((c for c in self.have if (c['traddr'], c['trsvcid']) == (addr, port)), None)


class FakeReads:
    script = []

    def __init__(self, make_client, gate, lba):
        self.gate, self.lba = gate, lba
        self.until = None
        self.closed = True
        FakeReads.made = self

    def start(self):
        pass

    def wait_answers(self, n, timeout):
        return True

    def stop_at(self, mono):
        self.until = mono

    def join(self, timeout=None):
        pass

    def is_alive(self):
        return False

    def halt(self):
        pass

    def snapshot(self):
        return list(FakeReads.script)


class FakeWrite:
    out = {}

    def __init__(self, kh, nqn, nsid, port, lba, data):
        self.args = (nqn, nsid, port, lba)
        self.data = data
        self.cancelled = None
        self.out = dict(FakeWrite.out)
        FakeWrite.made = self

    def start(self):
        pass

    def cancel(self, why='cancelled'):
        if self.cancelled is None:
            self.cancelled = why

    def give_up_at(self, mono):
        pass

    def join(self, timeout=None):
        pass

    def is_alive(self):
        return False


def write_out(done, seed=0):
    return {'seen': done - 0.1, 'dev': '/dev/nvme1n1', 'issued': done - 0.05, 'ended': done,
            'done': done, 'ok': True, 'errno': None, 'error': None,
            'read_back': {'ok': True, 'seed': seed}}


class Sequence(unittest.TestCase):
    """run_part of each part over a real record (pool stale<part>: 2 legs on dn1 and dn2,
    cntlrs on cn_a (primary, term 1) and cn_b, one namespace of a 1 GiB thin volume) with the
    lab's failover steps, the agents, the threads and the restore's reads stood in: the steps in
    order with their arguments, the record and its verdict."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        d = self.tmp.name
        r = model.Record(os.path.join(d, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2')):
            r.add_dn(n, 4421 + i, '127.0.0.1', os.path.join(d, n + '.img'), 4 * GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.r = r
        self.agents = {'cn_a': Agent(), 'cn_b': Agent()}
        self.w = World(r, d, self.agents)
        self.sound = []
        p = self.patch
        p(hostcheck, 'host_params', lambda: {'io_timeout_ms': 30000})
        p(hz, 'OldReads', FakeReads)
        p(hz, 'HostWrite', FakeWrite)
        p(faults, 'agent_events', self.agent_events)
        p(goagents, 'sync_cn', lambda w, name, passes=2: self.call('sync', name) or [])
        p(fo, 'cut', self.cut)
        p(fo, 'uncut', lambda w, name: self.call('uncut', name))
        p(fo, 'takeover', self.takeover)
        p(fo, 'handover', self.handover)
        p(fo, 'watch', lambda w, ns, until, every=1.0, bound=120.0: self.call('watch', ns))
        p(fo, 'legs_back', lambda w, pool: self.call('legs_back') or {'out_legs': 0,
                                                                       'filling': 0, 's': 0.1})
        p(fo, 'wait_resync', lambda w, pool: self.call('resync') or 0.2)
        p(fo, 'mirror_statuses', lambda w, pool, name: {
            m: {'clean_start': v} for m, v in self.clean.items()})
        p(fo, 'gate_get', lambda w, name, g: self.gate_after)
        p(hz, 'stop_mirrors', lambda w, pool, name: self.call('stop_mirrors', name) or [
            {'mirror': 'md', 'start': F + 0.2, 'end': F + 0.5},
            {'mirror': 'd0', 'start': F + 0.5, 'end': F + 1.0}])
        p(lstatus, 'pool_sound', lambda w, pool: list(self.sound))
        self.gate_after = gate_status()

    def patch(self, obj, name, new):
        pt = mock.patch.object(obj, name, new)
        pt.start()
        self.addCleanup(pt.stop)

    def call(self, *what):
        self.w.calls.append(what)

    def agent_events(self, w, node, since=0, sp=None):
        key = names.hex16(sp) if isinstance(sp, int) else sp
        return [e for e in self.agents[node].timeline[since:] if sp is None or e['sp'] == key]

    def pool(self, part):
        r = self.r
        p = r.create_pool('stale' + part, ['cn_a', 'cn_b'], dns=['dn1', 'dn2'], legs=2,
                          data_size=GiB, lease_ms=hz.part_lease_ms(part) or model.LEASE_MS)
        v = r.add_volume(p, 'v0', GiB)
        ss = r.add_subsystem(p, hosts=[names.KERNEL_HOST_NQN])
        r.add_namespace(p, ss, v.id)
        self.p = p
        return p

    # the lab's steps, stood in

    def promotion(self, term, step13, opt):
        """A promotion's events: the worker's fence round confirmed at +0.7 s (its timeline);
        the new primary's agent's term, its serve step's event and optimized at opt (after
        the fault)."""
        sp = names.hex16(self.p.id)
        a = self.agents['cn_b']
        faults.event(self.w, 'fence_confirmed', mono=F + 0.7, term=term)
        for ev, mono, kw in (('term', F + 0.5, {'term': term}),
                             (step13, F + opt - 0.05, {'term': term}),
                             ('ana_optimized', F + opt, {})):
            a.timeline.append(dict({'sp': sp, 'event': ev, 'mono': mono}, **kw))

    def cut(self, w, name, pool=None):
        self.call('cut', name)
        return faults.event(w, 'fault', mono=F, kind='cut', node=name)

    def takeover(self, w, pool, to_cn=None, kill=True, what='takeover', checks=True,
                 expect='wait'):
        self.call('takeover', to_cn, {'kill': kill, 'checks': checks, 'expect': expect,
                                      'lease_ms': pool.lease_ms,
                                      'margin_ms': getattr(pool, 'margin_ms', None)})
        term = self.r.promote(pool, to_cn)
        self.promotion(term, self.step13, self.opt)
        return flows.Result(pool=self.p.name, term=term, old='cn_a', new=to_cn, fault_mono=F,
                            total_s=self.opt, lease_wait_s=self.opt - 1.0,
                            timing={'steps': {'ana_optimized': self.opt}})

    def handover(self, w, pool, to_cn=None, what='handover', after_release=None, allow=None):
        self.call('handover', to_cn)
        faults.event(w, 'fault', mono=F, kind='handover', node='cn_a')
        self.agents['cn_a'].timeline.append({'sp': names.hex16(self.p.id),
                                             'event': 'released', 'mono': F + 0.4})
        term = self.r.promote(pool, to_cn)
        self.promotion(term, 'lease_skipped', 1.5)
        return flows.Result(pool=self.p.name, term=term, old='cn_a', new=to_cn, fault_mono=F,
                            release_s=0.4, total_s=1.5, lease_wait_s=0.01,
                            timing={'steps': {}})

    def run_part(self, part, reads, write_done, step13='lease_waited', opt=18.8, clean=False):
        p = self.pool(part)
        self.step13, self.opt = step13, opt
        self.clean = {'md': clean, 'd0': clean}
        FakeReads.script = reads
        FakeWrite.out = write_out(write_done)
        return hz.run_part(self.w, p, part, Kh(self.w), 131072,
                           connect_extra=['--nr-io-queues=1'])

    def names_(self):
        return [c[0] for c in self.w.calls]

    def test_part_1(self):
        """The host's other path dropped and the new primary's connected (its options) before
        the fault; the cut, the takeover by cn_b without a kill, with the lab's checks
        expecting the wait; the old primary back (uncut, its converge), its gates released,
        the out legs and the resync; the reads stopped one lease and the margin after the
        write; the record."""
        rec = self.run_part('1', takeover_reads(15.9), F + 19.0)
        self.assertEqual(self.names_(), ['disconnect_ctrl', 'connect', 'cut', 'takeover',
                                         'sync', 'uncut', 'sync', 'watch', 'legs_back',
                                         'resync'])
        c = self.w.calls
        self.assertEqual(c[1], ('connect', self.p.subsystems[0].nqn, '127.0.0.1', 4430,
                                ['--nr-io-queues=1']))
        self.assertEqual(c[2], ('cut', 'cn_a'))
        self.assertEqual(c[3], ('takeover', 'cn_b', {'kill': False, 'checks': True,
                                                     'expect': 'wait', 'lease_ms': 15000,
                                                     'margin_ms': None}))
        self.assertEqual((c[4], c[6]), (('sync', 'cn_b'), ('sync', 'cn_a')))
        self.assertEqual(c[7], ('watch', []))
        self.assertEqual(FakeReads.made.until, F + 19.0 + 15.0 + hz.LEASE_MARGIN_S)
        self.assertEqual(FakeReads.made.lba, 131072)
        self.assertEqual(FakeWrite.made.args, (self.p.subsystems[0].nqn, 1, 4430, 131072))
        self.assertEqual(loads.pattern_decode(FakeWrite.made.data, 131072), rec['seed'])
        self.assertEqual(rec['problems'], [])
        self.assertTrue(rec['holds'])
        self.assertEqual((rec['old'], rec['new'], rec['term'], rec['lease_ms']),
                         ('cn_a', 'cn_b', 2, 15000))
        self.assertEqual(rec['gate'], fo.gate_name(self.w, self.p, self.p.subsystems[0]
                                                   .namespaces[0], 'cn_a'))
        self.assertEqual(rec['times'], {'fence': 0.7, 'switch': None, 'optimized': 18.8,
                                        'host_optimized': 18.9, 'write_issued': 18.95,
                                        'write_done': 19.0, 'last_zeros': 15.81,
                                        'reads_end': 39.91})
        self.assertEqual((rec['lease'], rec['clean_start']), ('waited', {'md': False,
                                                                         'd0': False}))
        self.assertEqual(rec['violations'], 0)
        self.assertEqual(rec['promotion']['total_s'], 18.8)
        self.assertEqual(rec['after']['pool_sound'], [])
        self.assertTrue(rec['line'].startswith('stale read part 1 (an unclean takeover, the old '
                                               'primary alive): HOLDS'), rec['line'])
        with open(os.path.join(self.tmp.name, rec['reads_file'])) as f:
            saved = json.load(f)
        self.assertEqual((saved['fault_mono'], saved['write_done_mono'], len(saved['reads'])),
                         (F, F + 19.0, len(takeover_reads(15.9))))
        self.assertEqual(rec['timers']['lease_ms'], 15000)

    def test_part_1n(self):
        """The cut, then the pool's lease and margin for the new primary set to the lab's
        default lease and 1 ms (its SyncupCntlr's lease_conf), the takeover without the lab's
        checks; the part holds with its violation."""
        rec = self.run_part('1n', takeover_reads(12.0), F + 3.4, opt=3.2)
        self.assertEqual(self.names_(), ['disconnect_ctrl', 'connect', 'cut', 'takeover',
                                         'sync', 'uncut', 'sync', 'watch', 'legs_back',
                                         'resync'])
        c = self.w.calls
        self.assertEqual(c[3][2], {'kill': False, 'checks': False, 'expect': 'wait',
                                   'lease_ms': 4000, 'margin_ms': 1})
        self.assertEqual((c[4], c[6]), (('sync', 'cn_b'), ('sync', 'cn_a')))
        self.assertEqual((rec['margin_s'], rec['new_lease_ms'], rec['lease_ms']),
                         (0.001, 4000, 15000))
        self.assertEqual(rec['violations'], 85)
        self.assertEqual(len(rec['violation_reads']), hz.VIOLATIONS_KEPT)
        self.assertEqual(rec['violation_reads'][0], {'start_s': 3.5, 'end_s': 3.51,
                                                     'kind': 'zeros'})
        self.assertEqual(rec['problems'], [])
        self.assertTrue(rec['holds'])
        self.assertEqual(rec['times']['optimized'], 3.2)
        # without the violation it does not hold
        self.setUp()
        rec = self.run_part('1n', takeover_reads(3.0), F + 3.4, opt=3.2)
        self.assertFalse(rec['holds'])
        self.assertIn('the negative run must show the stale read', rec['problems'][0])

    def test_part_2(self):
        """The handover to cn_b; the release from the old agent's released event; the old
        primary is a standby already (no uncut), its gates released."""
        reads = series(F - 1.0, F + 0.3, 'zeros') + series(F + 0.3, F + 9.0, 'failed')
        rec = self.run_part('2', reads, F + 1.6, step13='lease_skipped', opt=1.5, clean=True)
        self.assertEqual(self.names_(), ['disconnect_ctrl', 'connect', 'handover', 'sync',
                                         'watch', 'legs_back', 'resync'])
        self.assertEqual(rec['problems'], [])
        self.assertEqual((rec['times']['switch'], rec['switch'], rec['lease'], rec['lease_ms']),
                         (0.4, 'release', 'skipped', model.LEASE_MS))
        self.assertEqual(rec['promotion']['release_s'], 0.4)
        self.assertEqual(FakeReads.made.until, F + 1.6 + model.LEASE_MS / 1000.0
                         + hz.LEASE_MARGIN_S)

    def test_part_3(self):
        """The cut, the mirrors stopped on cn_a (by the test), the old gate read, then the
        takeover expecting the skip; the last stop is the switch; the old gate's lease not
        lost."""
        reads = series(F - 1.0, F + 1.0, 'zeros') + series(F + 1.0, F + 9.0, 'failed')
        rec = self.run_part('3', reads, F + 2.5, step13='lease_skipped', opt=2.3, clean=True)
        self.assertEqual(self.names_(), ['disconnect_ctrl', 'connect', 'cut', 'stop_mirrors',
                                         'takeover', 'sync', 'uncut', 'sync', 'watch',
                                         'legs_back', 'resync'])
        self.assertEqual(self.w.calls[4][2], {'kill': False, 'checks': True, 'expect': 'skip',
                                              'lease_ms': model.LEASE_MS, 'margin_ms': None})
        self.assertEqual(rec['problems'], [])
        self.assertEqual(rec['times']['switch'], 1.0)
        self.assertEqual(rec['stops'], [{'mirror': 'md', 'start_s': 0.2, 'end_s': 0.5},
                                        {'mirror': 'd0', 'start_s': 0.5, 'end_s': 1.0}])
        self.assertEqual(rec['gate_after_stops'], {k: gate_status()[k] for k in
                                                   ('state', 'mode', 'base', 'lease')})
        # a lost lease after the stops proves nothing about "not serving"
        self.setUp()
        self.gate_after = gate_status(lost=True)
        rec = self.run_part('3', reads, F + 2.5, step13='lease_skipped', opt=2.3, clean=True)
        self.assertFalse(rec['holds'])
        # nor does a gate with no base whose lease is not lost: it fails every read too
        self.setUp()
        self.gate_after = gate_status('no_base', base=False)
        rec = self.run_part('3', reads, F + 2.5, step13='lease_skipped', opt=2.3, clean=True)
        self.assertFalse(rec['holds'])
        self.assertEqual(rec['gate_after_stops']['state'], 'no_base')
        self.assertIn('the old gate has no base after the stops: its failures do not show the '
                      'flag\'s "not serving"', rec['problems'])

    def test_a_promotion_that_fails(self):
        """The promotion's exception is the part's first problem: the writer is told, the reads
        still end and are judged, the restore runs."""
        def bad(*a, **k):
            self.call('takeover')
            raise hz.common.TestFail('takeover: cn_b (primary, term 2): converge stopped')
        self.patch(fo, 'takeover', bad)
        p = self.pool('1')
        self.clean = {}
        FakeReads.script = takeover_reads(15.9)
        FakeWrite.out = dict(write_out(0.0), ok=False, done=None, seen=None, issued=None,
                             ended=None, error='no write: the promotion failed before ...')
        rec = hz.run_part(self.w, p, '1', Kh(self.w), 131072)
        self.assertEqual(FakeWrite.made.cancelled, 'the promotion failed')
        self.assertFalse(rec['holds'])
        self.assertEqual(rec['problems'][0], 'the promotion: TestFail: takeover: cn_b (primary, '
                                             'term 2): converge stopped')
        self.assertIn('uncut', self.names_())

    def test_a_pool_that_is_not_sound_after(self):
        self.sound = ['cn_b: mirror 0002 (data): resync active']
        rec = self.run_part('2', series(F - 1.0, F + 0.3, 'zeros')
                            + series(F + 0.3, F + 9.0, 'failed'), F + 1.6,
                            step13='lease_skipped', opt=1.5, clean=True)
        self.assertFalse(rec['holds'])
        self.assertEqual(rec['problems'], ['after the part, the pool is not sound: cn_b: '
                                           'mirror 0002 (data): resync active'])

    def test_the_parts_preconditions(self):
        p = self.pool('1')
        with self.assertRaises(hz.common.TestFail):
            hz.run_part(self.w, p, '4', Kh(self.w), 1)
        with self.assertRaises(hz.common.TestFail) as cm:
            hz.run_part(self.w, p, '1', Kh(self.w), GiB // 4096)
        self.assertIn('outside volume v0', str(cm.exception))
        p2 = self.r.create_pool('short', ['cn_a', 'cn_b'], dns=['dn1', 'dn2'], legs=2,
                                data_size=GiB)
        v = self.r.add_volume(p2, 'v0', GiB)
        self.r.add_namespace(p2, self.r.add_subsystem(p2), v.id)
        with self.assertRaises(hz.common.TestFail) as cm:
            hz.run_part(self.w, p2, '1', Kh(self.w), 1)
        self.assertIn('the part wants 15000 ms', str(cm.exception))
        self.assertEqual(self.w.calls, [])

    def test_the_mirrors_stopped_by_the_test(self):
        """Part 3's stops: dnv_mirror_stop of every mirror of the pool on the old primary, the
        metadata group's first, through the test's client (a fault, not the worker's)."""
        p = self.pool('3')
        out = STOP_MIRRORS(self.w, p, 'cn_a')
        want = [flows.mirror_name(self.w, p, g, 'cn_a') for _s, g in self.r.groups(p)]
        self.assertEqual([c[2] for c in self.w.calls], want)
        self.assertEqual({c[1] for c in self.w.calls}, {'cn_a'})
        self.assertEqual([x['mirror'] for x in out], want)
        self.assertTrue(all(x['start'] <= x['end'] for x in out))
        self.assertEqual(self.w._flow_clients[lrpc.TEST].actor, lrpc.TEST)


if __name__ == '__main__':
    unittest.main()
