# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the CN agent's failover behaviour against test_cn's pretend CN target: the
release of a gate suspended with the action resume, the lease waits of several pools taken over
in one converge, park, the timeline events and their hooks; and of the record's failover parts
(a parked namespace, a cntlr added and removed) and the status predicates that take them. No
socket, no SPDK."""

import errno
import os
import sys
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

from dnvlab import cn, model, names, rpc, sizes as sz, status  # noqa: E402
import test_cn as tcn  # noqa: E402  (its classes are used by attribute: none is collected here)


class HoldFake(tcn.FakeTarget):
    """test_cn's target, whose gates also report the suspend's hold (its action) as
    dnv_gate_get does (gate/module/dnv_gate_rpc.c: "hold" is null without one)."""

    def m_dnv_gate_create(self, name, num_blocks, **kw):
        res = tcn.FakeTarget.m_dnv_gate_create(self, name, num_blocks, **kw)
        self.gates[name]['hold'] = None
        return res

    def m_dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct=None, nvme_sc=None):
        res = tcn.FakeTarget.m_dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct,
                                                nvme_sc)
        self.gates[name]['hold'] = {'reason': 'suspend', 'action': action,
                                    'deadline_in_ms': deadline_ms}
        return res

    def m_dnv_gate_resume(self, name, base=None, read_only=None):
        res = tcn.FakeTarget.m_dnv_gate_resume(self, name, base, read_only)
        self.gates[name]['hold'] = None
        return res


class M5Base(tcn.Base):
    def setUp(self):
        tcn.Base.setUp(self)
        for n in ('cn_a', 'cn_b'):
            self.fakes[n] = HoldFake(self.disks)

    def gate_a(self):
        return names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)

    def writes(self, f, mark):
        return [(m, p) for m, p in f.calls[mark:] if m not in rpc.READ_METHODS]


class Clock:
    """cn's time for one test: monotonic() reads it; a fence takes 1 s; sleep() advances it."""

    def __init__(self, t=1000.0):
        self.t = t
        self.slept = []

    def monotonic(self):
        return self.t

    def time(self):
        return self.t

    def sleep(self, s):
        self.slept.append(round(s, 3))
        self.t += s


class LeaseWaits(M5Base):
    """A CN that takes several pools over in one converge fences and builds every pool first and
    then opens each one lease (and the margin) after its own last confirmation, earliest first,
    instead of fencing the next pool only after the previous pool's wait."""

    def test_two_pools_wait_together(self):
        p2 = self.r.create_pool('p2', ['cn_a', 'cn_b'])
        self.r.provision_all(p2)
        self.vol, self.ss, self.ns = self.volume()
        v2 = self.r.add_volume(p2, 'v1', 64 * sz.MiB)
        ss2 = self.r.add_subsystem(p2, hosts=[names.KERNEL_HOST_NQN])
        self.r.add_namespace(p2, ss2, v2)
        clock = Clock()
        fenced = []

        def fence(dn_node, leg, term, new_host, old_host):
            clock.t += 1.0
            fenced.append(clock.t)
            return clock.t
        with mock.patch.object(cn, 'time', clock):
            a = self.agent('cn_a', fence=fence, sleep=clock.sleep)
            self.sync(a, 'cn_a')
            self.assert_ok(a.converge())
        # every leg of both pools fenced before the first wait: p1's last confirmation at
        # 1006, p2's at 1012; each opens one lease and the margin after its own (7 s at the
        # lab's 4 s and 3 s: p1 at 1013, p2 at 1019), p1 still waiting when p2 is fenced
        wait = self.p.lease_ms / 1000.0 + cn.LEASE_MARGIN_S
        self.assertGreater(wait, 1012.0 - 1006.0)
        self.assertEqual(len(fenced), 12)
        self.assertEqual(clock.slept, [1006.0 + wait - 1012.0, 6.0])
        sps = {names.hex16(self.p.id): 'p1', names.hex16(p2.id): 'p2'}
        opened = [(sps[e['sp']], e['mono']) for e in a.timeline if e['event'] == 'ana_optimized']
        self.assertEqual(opened, [('p1', 1006.0 + wait), ('p2', 1012.0 + wait)])
        f = self.fakes['cn_a']
        w = [m for m, _ in f.calls if m not in rpc.READ_METHODS]
        last_attach = max(i for i, m in enumerate(w) if m == 'dnv_gate_attach')
        first_open = w.index('nvmf_subsystem_listener_set_ana_state', w.index('dnv_gate_attach'))
        self.assertLess(last_attach, first_open, w)
        # the next converge serves both: no wait
        with mock.patch.object(cn, 'time', clock):
            self.sync(a, 'cn_a')
            self.assert_ok(a.converge())
        self.assertEqual(clock.slept, [1006.0 + wait - 1012.0, 6.0])


class ReleaseOfASuspendedGate(M5Base):
    def release(self, a):
        ct = self.r.cntlr(self.p, 'cn_a')
        return a.release(names.hex16(self.p.id), names.hex16(ct.id))

    def test_suspended_with_resume_is_reopened_then_suspended_to_fail(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')        # a snapshot barrier, a test's suspend
        mark = len(f.calls)
        self.assert_ok(self.release(a))
        w = self.writes(f, mark)
        gate_calls = [(m, p) for m, p in w if p.get('name') == g]
        self.assertEqual([m for m, _ in gate_calls],
                         ['dnv_gate_set_mode', 'dnv_gate_resume', 'dnv_gate_suspend'])
        self.assertEqual(gate_calls[0][1], {'name': g, 'mode': 'fail_all', 'nvme_sct': 3,
                                            'nvme_sc': 2})
        self.assertEqual(gate_calls[1][1], {'name': g})
        self.assertEqual(gate_calls[2][1]['action'], 'fail')
        self.assertEqual((gate_calls[2][1]['nvme_sct'], gate_calls[2][1]['nvme_sc']), (3, 2))
        methods = [m for m, _ in w]
        self.assertLess(max(methods.index(m) for m, _ in gate_calls),
                        methods.index('bdev_lvol_unload_lvstore'))
        st = f.gates[g]
        self.assertEqual((st['state'], st['hold']['action'], st['mode']['mode']),
                         ('suspended', 'fail', 'fail_all'))

    def test_suspended_with_fail_is_left(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_set_mode(g, 'fail_all', 3, 2)
        f.m_dnv_gate_suspend(g, 5000, 'fail', 3, 2)        # an earlier release
        mark = len(f.calls)
        self.assert_ok(self.release(a))
        w = [m for m, p in self.writes(f, mark) if p.get('name') == g]
        self.assertEqual(w, [])

    def test_a_refused_resume_stops_the_orderly_release(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        f.fail['dnv_gate_resume'] = tcn.E(-19, 'No such device')
        mark = len(f.calls)
        rows = self.release(a)
        self.assertTrue([x for x in rows.problems() if x['object'] == g
                         and 'action resume' in x['text']])
        self.assertNotIn('bdev_lvol_unload_lvstore', [m for m, _ in self.writes(f, mark)])

    def test_restack_abort_with_the_closed_base_gone(self):
        """A re-stack whose store did not come back (test_cn's test_restack_abort, with the
        hold reported): the gate it suspended with the action resume has lost its closed base;
        the release sends no resume (it would answer -ENODEV), leaves the gate suspended in
        fail_all for its deadline to release, and reports no error of the gate."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        g = self.gate_a()
        f.m_dnv_mirror_stop(n['mirrors'][1])
        f.fail['dnv_mirror_start'] = tcn.E(-errno.EAGAIN, 'start refused: healthy legs missing: '
                                           '11111111-2222-4333-8444-555555555555')
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual(rows.of(n['concat'])[-1]['status'], 'error')
        self.assertEqual([x for x in rows.of(g) if x['status'] == 'error'], [])
        self.assertTrue([x for x in rows.of(g) if x['status'] == 'ok' and 'is gone' in x['text']])
        st = f.gates[g]
        self.assertEqual((st['state'], st['mode']['mode'], st['hold']['action']),
                         ('suspended', 'fail_all', 'resume'))
        self.assertNotIn('dnv_gate_resume',
                         [m for m, p in self.writes(f, mark) if p.get('name') == g])

    def test_a_resume_refused_for_a_base_gone_meanwhile(self):
        """The closed base goes between the read and the resume: -ENODEV, the base gone:
        released (no error row)."""
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        base = f.gates[g]['closed_base']['name']
        orig = f.m_dnv_gate_resume

        def resume(**kw):
            f.bdevs.pop(base, None)
            return orig(**kw)
        f.m_dnv_gate_resume = resume
        P = tcn.cn.Probe(a.c)
        rows = tcn.node.Rows()
        self.assertTrue(a._release_gate(g, P, rows))
        self.assertEqual(rows.problems(), [])
        self.assertIn('is gone', rows.of(g)[-1]['text'])


class Park(M5Base):
    def park(self, a, name, value=True):
        self.r.set_parked(self.p, self.ns, value)
        self.sync(a, name)
        self.assert_ok(a.converge())

    def test_park_and_unpark(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        mark = len(f.calls)
        self.park(a, 'cn_a')
        w = self.writes(f, mark)
        # P-41: after the mode change the gate's writes in flight drain (a suspend and
        # its resume), before the park is reported
        self.assertEqual([m for m, _ in w], ['nvmf_subsystem_listener_set_ana_state',
                                             'dnv_gate_set_mode', 'dnv_gate_suspend',
                                             'dnv_gate_resume'])
        self.assertEqual(w[0][1]['ana_state'], 'inaccessible')
        self.assertEqual(w[0][1]['anagrpid'], 1)
        self.assertEqual(w[1][1], {'name': g, 'mode': 'fail_all', 'nvme_sct': 3, 'nvme_sc': 2})
        self.assertEqual((w[2][1]['name'], w[2][1].get('action')), (g, 'resume'))
        self.assertEqual(w[3][1]['name'], g)
        self.assertEqual((f.gates[g]['state'], f.gates[g]['mode']['mode']), ('active', 'fail_all'))
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'inaccessible')
        # a second pass changes nothing
        mark = len(f.calls)
        self.assert_ok(a.converge())
        self.assertEqual(self.writes(f, mark), [])
        # unpark: the mode first, then the group optimized
        mark = len(f.calls)
        self.park(a, 'cn_a', False)
        w = [m for m, _ in self.writes(f, mark)]
        self.assertEqual(w, ['dnv_gate_set_mode', 'nvmf_subsystem_listener_set_ana_state'])
        self.assertEqual(f.gates[g]['mode']['mode'], 'pass')
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'optimized')

    def test_parked_wins_over_read_only(self):
        a = self.up()
        f = self.fakes['cn_a']
        self.park(a, 'cn_a')
        self.r.set_level(self.p, 'readonly')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[self.gate_a()]['mode']['mode'], 'fail_all')
        self.r.set_level(self.p, 'readwrite')
        self.park(a, 'cn_a', False)
        self.assertEqual(f.gates[self.gate_a()]['mode']['mode'], 'pass')

    def test_a_standby_changes_nothing(self):
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        mark = len(f.calls)
        self.park(a, 'cn_a')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.assertEqual(self.writes(f, mark), [])

    def test_parked_across_a_handover(self):
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.park(a, 'cn_a')
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        self.r.promote(self.p, 'cn_b')
        f = self.fakes['cn_b']
        mark = len(f.calls)
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        gb = names.ns_gate(self.r.cluster, self.r.cn('cn_b').id, self.p.id, self.ns.id)
        w = [(m, p) for m, p in self.writes(f, mark) if p.get('name') == gb]
        # fail_all before the attach: the parked gate never passes IO
        ms = [m for m, _ in w if m != 'dnv_gate_set_lease']
        self.assertEqual(ms[:2], ['dnv_gate_set_mode', 'dnv_gate_attach'])
        self.assertEqual(w[[m for m, _ in w].index('dnv_gate_set_mode')][1]['mode'], 'fail_all')
        self.assertEqual((f.gates[gb]['state'], f.gates[gb]['mode']['mode']),
                         ('active', 'fail_all'))
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'inaccessible')
        self.assertNotIn(('nvmf_subsystem_listener_set_ana_state', 'optimized'),
                         [(m, p.get('ana_state')) for m, p in self.writes(f, mark)])


class Timeline(M5Base):
    def test_release_events_and_hooks(self):
        a = self.up()
        seen = []
        a.hooks['detaching'] = lambda e: seen.append((e['event'], len(self.fakes['cn_a'].ctrlrs)))
        ct = self.r.cntlr(self.p, 'cn_a')
        sp = names.hex16(self.p.id)
        n = len(a.timeline)
        self.assert_ok(a.release(sp, names.hex16(ct.id)))
        ev = [e['event'] for e in a.timeline[n:]]
        self.assertEqual(ev, ['unloaded', 'mirrors_stopped', 'detaching', 'detached', 'released'])
        self.assertEqual(seen, [('detaching', 6)])        # the hook ran before any detach

    def test_bring_up_events(self):
        a = self.up()
        ev = [e['event'] for e in a.timeline]
        for x in ('term', 'fence_confirmed', 'legs_attached', 'concat', 'gates_attached',
                  'lease_waited', 'ana_optimized'):
            self.assertIn(x, ev)
        self.assertLess(ev.index('fence_confirmed'), ev.index('legs_attached'))
        self.assertLess(ev.index('legs_attached'), ev.index('concat'))

    def test_deposed_events(self):
        a = self.up()
        f = self.fakes['cn_a']
        frozen = []
        a.hooks['frozen'] = lambda e: frozen.append([m['state'] for m in f.mirrors.values()])
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        n = len(a.timeline)
        a.check()
        ev = [e['event'] for e in a.timeline[n:]]
        self.assertEqual(ev, ['frozen', 'unloaded', 'mirrors_deleted', 'detaching', 'detached',
                              'deposed'])
        self.assertEqual(len(frozen), 1)
        self.assertTrue(all(st == 'frozen' for st in frozen[0]))


class RecordM5(tcn.Base):
    def test_add_and_remove_cntlr(self):
        r, p = self.r, self.p
        rev = p.revision
        r.add_cn('cn_c', 4440, '127.0.0.1')
        ct = r.add_cntlr(p, 'cn_c')
        self.assertEqual((ct.slot, ct.role), (2, model.STANDBY))
        self.assertGreater(p.revision, rev)
        with self.assertRaises(model.RecordError):
            r.add_cntlr(p, 'cn_c')
        with self.assertRaises(model.RecordError):
            r.remove_cntlr(p, 'cn_a')                     # the primary
        r.remove_cntlr(p, 'cn_b')
        ct2 = r.add_cntlr(p, 'cn_b')                       # the lowest free slot again
        self.assertEqual(ct2.slot, 1)
        self.assertNotEqual(ct2.id, r.cntlr(p, 'cn_c').id)
        self.assertEqual(r.syncup_cntlr(p, 'cn_b')['cntlid'], list(names.cntlid_range(1)))

    def test_parked_round_trip_and_syncup(self):
        v, ss, ns = self.volume()
        self.r.set_parked(self.p, ns)
        s = self.r.syncup_cntlr(self.p, 'cn_a')
        self.assertTrue(s['subsystems'][0]['namespaces'][0]['parked'])
        r2 = model.Record.load(self.r.path)
        self.assertTrue(r2.namespace(r2.pool('p1'), ns.id).parked)
        self.r.set_parked(self.p, ns.id, False)
        self.assertFalse(self.r.syncup_cntlr(self.p, 'cn_b')['subsystems'][0]['namespaces'][0]
                         ['parked'])


class StatusM5(unittest.TestCase):
    def test_gate_problems_parked_and_no_clone(self):
        g = {'state': 'active', 'mode': {'mode': 'fail_all'}, 'queued': 0, 'lease': {}}
        self.assertEqual(status.gate_problems(g, 'primary', parked=True), [])
        self.assertEqual(status.gate_problems(g, 'primary'), ['mode fail_all, want pass'])
        g2 = dict(g, mode={'mode': 'fail_writes'})
        self.assertEqual(status.gate_problems(g2, 'primary', 'no_clone'), [])
        self.assertEqual(status.gate_problems(g2, 'primary', 'readonly', parked=True),
                         ['mode fail_writes, want fail_all'])


if __name__ == '__main__':
    unittest.main()
