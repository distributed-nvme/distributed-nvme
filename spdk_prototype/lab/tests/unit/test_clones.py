# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The record's transfers and clones, the names, and the hydration's pure helpers."""

import os
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import clones, model, names, node  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
from dnvlab import host as lhost  # noqa: E402
from dnvlab import rpc as lrpc  # noqa: E402


class Helpers(unittest.TestCase):

    def test_subtract(self):
        self.assertEqual(clones.subtract([[0, 10]], []), [[0, 10]])
        self.assertEqual(clones.subtract([[0, 10]], [[0, 10]]), [])
        self.assertEqual(clones.subtract([[0, 10]], [[2, 3]]), [[0, 2], [5, 5]])
        self.assertEqual(clones.subtract([[0, 4], [8, 4]], [[3, 6]]), [[0, 3], [9, 3]])
        self.assertEqual(clones.subtract([[5, 5]], [[0, 100]]), [])
        self.assertEqual(clones.subtract([[0, 2], [2, 2]], [[1, 1]]), [[0, 1], [2, 2]])
        self.assertEqual(clones.count([[0, 3], [9, 3]]), 6)

    def test_next_batch(self):
        self.assertEqual(clones.next_batch([[7, 10]], 4), (7, 4))
        self.assertEqual(clones.next_batch([[7, 2], [20, 5]], 4), (7, 2))

    def test_levels(self):
        self.assertTrue(clones.active_level('readwrite'))
        self.assertTrue(clones.active_level('readonly'))
        for lv in ('no_clone', 'no_thinpool', 'disable'):
            self.assertFalse(clones.active_level(lv))

    def test_names(self):
        c, cn, sp, td = 0x11, 0x22, 0x33, 0x44
        self.assertEqual(names.parse_dm(names.xfer_gate(c, cn, sp, 9)).kind, names.KIND_XFER)
        self.assertEqual(names.parse_dm(names.clone_src_ctrlr(c, cn, sp, td)).kind,
                         names.KIND_CLONE_SRC)
        self.assertTrue(names.clone_src_bdev(c, cn, sp, td, 2).endswith('n2'))
        v = names.parse_dm(names.clone_view(c, cn, sp, td, 3))
        self.assertEqual((v.kind, v.ids), (names.KIND_VIEW, (sp, td, 3)))
        self.assertEqual(names.view_uuid(c, sp, td, 1), names.view_uuid(c, sp, td, 1))
        self.assertNotEqual(names.view_uuid(c, sp, td, 1), names.view_uuid(c, sp, td, 2))
        ss = {'id': names.hex16(9), 'transfer': names.hex16(td)}
        self.assertEqual(names.gate_of(c, cn, sp, ss, {'id': names.hex16(5)}),
                         names.xfer_gate(c, cn, sp, 9))
        self.assertEqual(names.gate_of(c, cn, sp, {'id': names.hex16(9)}, {'id': names.hex16(5)}),
                         names.ns_gate(c, cn, sp, 5))


class Record(unittest.TestCase):

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.dir.name, 'etcd.json'), creation_epoch=1)
        for i in range(3):
            self.r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1',
                          os.path.join(self.dir.name, 'd%d.img' % i), 4 << 30)
        self.r.add_cn('cn_a', 4420, '127.0.0.1')
        self.r.add_cn('cn_b', 4430, '127.0.0.1')
        self.src = self.r.create_pool('p1', ['cn_a', 'cn_b'], data_size=64 * sz.MiB)
        self.dst = self.r.create_pool('p2', ['cn_b', 'cn_a'], data_size=64 * sz.MiB)

    def tearDown(self):
        self.dir.cleanup()

    def made(self, pool, name, mib=16):
        v = self.r.add_volume(pool, name, mib * sz.MiB)
        for k in v.created:
            v.created[k] = True
        return v

    def test_transfer(self):
        v = self.made(self.src, 'v1')
        hosts = [self.r.host_nqn(self.dst, ct) for ct in self.dst.cntlrs]
        x = self.r.add_transfer(self.src, v.id, hosts)
        self.assertEqual(x.transfer, v.id)
        self.assertEqual(x.nqn, names.xfer_nqn(self.r.cluster, self.src.id, x.id))
        self.assertEqual(x.serial, names.serial(x.id))
        self.assertEqual(x.hosts, hosts)
        (n,) = x.namespaces
        self.assertEqual((n.idx, n.td), (1, v.id))
        self.assertEqual((n.uuid, n.nguid), names.xfer_ns_identity(self.r.cluster, self.src.id,
                                                                    x.id))
        # the pool's host-facing subsystem is still "the" subsystem
        ss = self.r.add_subsystem(self.src)
        self.assertIs(self.r.subsystem(self.src), ss)
        s = self.r.syncup_cntlr(self.src, self.src.cntlrs[0])
        tr = [d for d in s['subsystems'] if d.get('transfer')]
        self.assertEqual([d['nqn'] for d in tr], [x.nqn])
        self.assertEqual(tr[0]['transfer'], names.hex16(v.id))
        # a round trip keeps it
        r2 = model.Record.load(self.r.path)
        self.assertEqual(r2.subsystem('p1', x.id).transfer, v.id)
        with self.assertRaises(model.RecordError):
            self.r.remove_volume(self.src, v.id)        # a namespace of the transfer
        self.r.remove_transfer(self.src, x.id)
        self.assertEqual(self.r.transfers(self.src), [])

    def test_a_transfer_with_a_clone_in_progress(self):
        """The transfer of a clone not detached stays (its source would go under it), and its
        parked origin stays parked while the transfer exists (P-41)."""
        v = self.made(self.src, 'v1')
        ss = self.r.add_subsystem(self.src)
        ns = self.r.add_namespace(self.src, ss, v.id)
        self.r.set_parked(self.src, ns.id)
        x = self.r.add_transfer(self.src, v.id, [])
        c = self.r.add_clone(self.dst, 'c1', 'p1', x.id, {'0': [[0, 4]]})
        self.assertEqual(self.r.clones_of_transfer(self.src, x.id), [(self.dst, c)])
        with self.assertRaises(model.RecordError):
            self.r.remove_transfer(self.src, x.id)
        with self.assertRaises(model.RecordError):
            self.r.set_parked(self.src, ns.id, False)
        self.r.set_clone_detached(self.dst, c.id)
        self.r.remove_transfer(self.src, x.id)
        self.r.set_parked(self.src, ns.id, False)
        self.assertFalse(ns.parked)

    def test_transfer_refusals(self):
        v = self.r.add_volume(self.src, 'v0', 16 * sz.MiB)
        with self.assertRaises(model.RecordError):
            self.r.add_transfer(self.src, v.id)         # not created
        with self.assertRaises(model.RecordError):
            self.r.remove_transfer(self.src, self.r.add_subsystem(self.src).id)

    def test_clone(self):
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        d = self.r.add_clone(self.dst, 'c1', self.src, x.id, {0: [[0, 3], [8, 2]]})
        self.assertEqual(d.size, v.size)
        cl = d.clone
        self.assertEqual((cl['nqn'], cl['nsid'], cl['detached']), (x.nqn, 1, False))
        self.assertEqual(cl['paths'], [{'addr': '127.0.0.1', 'port': 4420},
                                       {'addr': '127.0.0.1', 'port': 4430}])
        self.assertEqual(cl['has_data'], {'0': [[0, 3], [8, 2]]})
        self.assertTrue(self.r.is_clone_destination(self.dst, d.id))
        s = self.r.syncup_cntlr(self.dst, self.dst.cntlrs[0])
        (sv,) = [x for x in s['volumes'] if x['id'] == names.hex16(d.id)]
        self.assertEqual(sv['clone']['has_data'], {'0': [[0, 3], [8, 2]]})
        # a snapshot of it is recorded, its take waits (snapshots.take_blockers)
        for k in d.created:
            d.created[k] = True
        self.r.add_volume(self.dst, 's1', 0, snapshot_of=d.id)
        # no transfer of a volume that hydrates still
        with self.assertRaises(model.RecordError):
            self.r.add_transfer(self.dst, d.id)
        self.r.report(self.dst, 'clone_detached', d.id)
        self.assertFalse(self.r.is_clone_destination(self.dst, d.id))
        self.assertTrue(model.Record.load(self.r.path).volume('p2', d.id).clone['detached'])
        self.r.add_transfer(self.dst, d.id)

    def test_clone_refusals(self):
        v = self.made(self.src, 'v1')
        x = self.r.add_transfer(self.src, v.id)
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.src, 'c1', self.src, x.id, {})
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.dst, 'c1', self.src, x.id, {3: [[0, 1]]})
        with self.assertRaises(model.RecordError):
            self.r.add_clone(self.dst, 'c1', self.src, self.r.add_subsystem(self.src).id, {})

    def test_same_nqn_and_slots(self):
        r = self.r
        p3 = r.create_pool('p3', ['cn_a'], data_size=64 * sz.MiB)
        p4 = r.create_pool('p4', ['cn_b'], data_size=64 * sz.MiB, slot_base=1)
        self.assertEqual([c.slot for c in p4.cntlrs], [1])
        with self.assertRaises(model.RecordError):
            r.create_pool('p5', ['cn_a', 'cn_b'], data_size=64 * sz.MiB, slot_base=7)
        src = r.add_subsystem(p3)
        v = self.made(p3, 'v1')
        n = r.add_namespace(p3, src, v.id)
        dst = r.add_subsystem(p4, same_as=(p3, src.id))
        self.assertEqual((dst.nqn, dst.serial), (src.nqn, src.serial))
        dv = self.made(p4, 'v1')
        dn = r.add_namespace(p4, dst, dv.id, idx=n.idx, identity=(n.uuid, n.nguid), parked=True)
        self.assertEqual((dn.uuid, dn.nguid, dn.parked), (n.uuid, n.nguid, True))
        # the same slots: refused
        p5 = r.create_pool('p5', ['cn_b'], data_size=64 * sz.MiB)
        with self.assertRaises(model.RecordError):
            r.add_subsystem(p5, same_as=(p3, src.id))
        # without same_as the NQN of another pool is still refused
        with self.assertRaises(model.RecordError):
            r.add_subsystem(p5, nqn=src.nqn)


class FinalCheck(unittest.TestCase):
    """The agent detaches a clone only once its hydrator reports it hydrated and the final check
    finds every has-data cluster mapped (the detach trusts its caller: an early one loses data
    silently). DNV_LAB_MUTANT=clone_no_final_check fails these tests."""

    class Agent:
        cluster, cn = 0x11, 0x22

        def __init__(self, mapped):
            self.mapped = mapped            # {alias: [[start, n]]} that F4 answers
            self.calls = []
            self.reports = []
            self.events = []
            outer = self

            class C:
                def call(self_, method, params):
                    outer.calls.append((method, dict(params)))
                    if method == 'bdev_lvol_get_allocated_clusters':
                        return {'uuid': 'u', 'alias': params['name'], 'cluster_size': 1 << 20,
                                'num_clusters': 64, 'allocated_clusters': 0,
                                'ranges': outer.mapped.get(params['name'], []), 'more': False,
                                'external_snapshot': 'src-uuid'}
                    return True

                def bdev_lvol_detach_parent_bdev(self_, name, parent=None):
                    return self_.call('bdev_lvol_detach_parent_bdev',
                                      dict({'name': name}, **({'parent': parent} if parent
                                                              else {})))

                def dnv_gate_suspend(self_, *a):
                    outer.calls.append(('dnv_gate_suspend', a))
                    FinalCheck.suspended.add(a[0])

                def dnv_gate_resume(self_, *a):
                    outer.calls.append(('dnv_gate_resume', a))
                    FinalCheck.suspended.discard(a[0])

                def twin(self_):
                    return self_

                def close(self_):
                    pass
            self.c = C()

        def _report(self, sp, kind, obj):
            self.reports.append((kind, obj))

        def _event(self, sp, event, **kw):
            self.events.append(event)

        def _detach(self, name, P, rows):
            self.calls.append(('detach', name))
            return True

    suspended = set()           # the gates the fake client suspended

    def setUp(self):
        FinalCheck.suspended = set()

    class P:
        gates = {}

        def gate(self, name, refresh=False):
            return {'state': 'suspended' if name in FinalCheck.suspended else 'active'}

        def bdev(self, name, refresh=False):
            return None

        def lvols(self, lvs):
            return {}

        def stripe(self, name):
            return None

    def syncup(self):
        td = names.hex16(5)
        return {'sp': names.hex16(3), 'slices': [{'id': names.hex16(7), 'idx': 0}],
                'volumes': [{'id': td, 'clone': {'has_data': {'0': [[0, 4]]}, 'nsid': 1,
                                                 'detached': False}}],
                'subsystems': [{'id': names.hex16(9), 'namespaces': [{'id': names.hex16(10),
                                                                      'td': td}]}]}, td

    def converge(self, a, state_):
        s, td = self.syncup()
        rows = node.Rows()
        with mock.patch.object(clones.Hydrator, 'start'):
            st = clones.state(a)
            h = clones.Hydrator(a, s['sp'])
            st.hydrators[s['sp']] = h
            h.set_jobs({td: clones.jobs_of(a, s, s['volumes'][0])})
            h.status[td]['state'] = state_
            out = clones.converge(a, s, self.P(), rows, {td: 'base'})
        return out, rows

    def detaches(self, a):
        return [c for c in a.calls if c[0] == 'bdev_lvol_detach_parent_bdev']

    def test_no_detach_while_hydrating(self):
        a = self.Agent({})
        out, rows = self.converge(a, 'hydrating')
        self.assertEqual((out, self.detaches(a), a.reports), ([], [], []))
        self.assertIn('hydrating', rows.problems()[0]['text'])

    def test_the_final_check_refuses_an_unfinished_copy(self):
        alias = names.volume_alias(0x11, 3, 7, 5)
        a = self.Agent({alias: [[0, 3]]})          # cluster 3 of the has-data set not mapped
        out, rows = self.converge(a, 'hydrated')
        self.assertEqual((out, self.detaches(a)), ([], []))
        self.assertIn('final check failed', rows.problems()[0]['text'])

    def test_a_finished_copy_is_detached_under_the_suspend(self):
        alias = names.volume_alias(0x11, 3, 7, 5)
        a = self.Agent({alias: [[0, 4]]})
        out, rows = self.converge(a, 'hydrated')
        self.assertEqual(out, [names.hex16(5)])
        (d,) = self.detaches(a)
        self.assertEqual(d[1], {'name': alias, 'parent': 'src-uuid'})
        names_ = [m for m, *_ in a.calls]
        self.assertLess(names_.index('dnv_gate_suspend'), names_.index('bdev_lvol_detach_parent_bdev'))
        self.assertLess(names_.index('bdev_lvol_detach_parent_bdev'), names_.index('dnv_gate_resume'))
        self.assertEqual(a.reports, [('clone_detached', names.hex16(5))])

    def test_a_detach_cut_short_is_finished(self):
        """A clone with a slice detached already (a detach cut short by a kill or an error, or
        one whose report was lost), and a host discard since in that slice: the final check
        skips it, the detach detaches the others and reports the clone."""
        alias = names.volume_alias(0x11, 3, 7, 5)
        a = self.Agent({alias: [[0, 2]]})           # clusters 2-3 discarded since
        real = a.c.call

        def call(method, params):
            res = real(method, params)
            if method == 'bdev_lvol_get_allocated_clusters':
                res = dict(res, external_snapshot=None)     # no parent any more
            return res
        a.c.call = call
        out, rows = self.converge(a, 'hydrated')
        self.assertEqual(out, [names.hex16(5)])
        self.assertEqual(self.detaches(a), [])
        self.assertEqual(a.reports, [('clone_detached', names.hex16(5))])

    def test_a_gate_reopened_stops_the_detach(self):
        """The guard window: a gate whose suspend reached its deadline (state active again)
        stops the detach before the next slice; nothing reported."""
        alias = names.volume_alias(0x11, 3, 7, 5)
        a = self.Agent({alias: [[0, 4]]})
        real = a.c.dnv_gate_suspend

        def suspend(*x):
            real(*x)
            FinalCheck.suspended.discard(x[0])      # its deadline came at once
        a.c.dnv_gate_suspend = suspend
        out, rows = self.converge(a, 'hydrated')
        self.assertEqual((out, self.detaches(a), a.reports), ([], [], []))
        self.assertIn('no longer suspended', rows.problems()[0]['text'])

    def test_a_dropped_namespaces_gate_is_suspended_too(self):
        """Decision row 71: every gate that can read the clone's lvol, not only the gates of
        the namespaces the syncup names: a gate of a namespace the record dropped, which the
        sweep has not released yet, on the same lvol (the snapshot take's scan by base,
        snapshots._origin_gates)."""
        alias = names.volume_alias(0x11, 3, 7, 5)
        a = self.Agent({alias: [[0, 4]]})
        stale = 'dnv-stale-gate'

        class P(self.P):
            gates = {stale: {'state': 'active', 'base': {'name': alias}}}
        self.P, saved = P, self.P
        try:
            out, rows = self.converge(a, 'hydrated')
        finally:
            self.P = saved
        self.assertEqual(out, [names.hex16(5)])
        suspended = [c[1][0] for c in a.calls if c[0] == 'dnv_gate_suspend']
        self.assertIn(stale, suspended)


class SilentSource(unittest.TestCase):
    """Decision row 73: a hydrate call with no answer within clones.SRC_KATO_S (the source's
    path silent: SPDK's initiator acts on no missed keep-alive) makes the agent abort its
    connections to every path of the clone's source (conn_reset), record source_reset, and back
    off; the next call goes on."""

    def agent(self, answers):
        resets, events = [], []

        class C:
            timeout = None

            mapped = []
            external = 'src-uuid'

            def call(self_, method, params):
                if method == 'bdev_lvol_get_allocated_clusters':
                    return {'uuid': 'u', 'alias': params['name'], 'cluster_size': 1 << 20,
                            'num_clusters': 64, 'allocated_clusters': 0,
                            'ranges': list(self_.mapped), 'more': False,
                            'external_snapshot': self_.external}
                x = answers.pop(0)
                if callable(x):
                    x = x(self_)
                if isinstance(x, BaseException):
                    raise x
                return x

            def bdev_lvol_hydrate(self_, name, start_cluster, num_clusters):
                return self_.call('bdev_lvol_hydrate', {'name': name,
                                                        'start_cluster': start_cluster,
                                                        'num_clusters': num_clusters})

        class A:
            name = 'cn_x'

            def conn_reset(self_, addr, port):
                resets.append((addr, port))
                return {'ports': [40000]}

            def _event(self_, sp, event, **kw):
                events.append((event, kw))

            def log(self_, *a):
                pass
        return A(), C(), resets, events

    def hydrator(self, a):
        h = clones.Hydrator(a, names.hex16(3))
        h.set_jobs({'td': [('alias', [[0, 4]])]},
                   paths={'td': [('127.0.0.1', 4420), ('127.0.0.1', 4430)]})
        h.stop_ev.wait = lambda *x: None        # no back-off, no pause
        return h

    def test_a_silent_source_is_reset_and_tried_again(self):
        a, c, resets, events = self.agent([TimeoutError('no answer'), True])
        h = self.hydrator(a)
        st = clones.state(a)
        self.assertFalse(h._one(c, 'td', h.jobs['td'], st))
        self.assertEqual(resets, [('127.0.0.1', 4420), ('127.0.0.1', 4430)])
        self.assertEqual([e for e, _kw in events], ['source_reset'])
        self.assertEqual(events[0][1]['failed'], [])
        self.assertEqual((h.status['td']['state'], h.status['td']['errors']), ('waiting', 1))
        self.assertIn('silent source', h.status['td']['last_error'])
        self.assertTrue(h._one(c, 'td', h.jobs['td'], st))      # the next call goes on
        self.assertEqual(h.status['td']['state'], 'hydrating')

    def test_an_error_answer_is_no_silence(self):
        a, c, resets, events = self.agent([lrpc.RpcError(-5, 'Input/output error')])
        h = self.hydrator(a)
        self.assertFalse(h._one(c, 'td', h.jobs['td'], clones.state(a)))
        self.assertEqual((resets, events), ([], []))
        self.assertEqual(h.status['td']['state'], 'waiting')

    def test_a_slow_source_is_not_reset(self):
        """A call with no answer in time while the lvol mapped a cluster of its range since (a
        healthy source, slowly; a large batch): no reset, the back-off only."""
        def slow(c):
            c.mapped.append([0, 1])         # the call's first cluster mapped meanwhile
            return TimeoutError('no answer')
        a, c, resets, events = self.agent([slow])
        h = self.hydrator(a)
        self.assertFalse(h._one(c, 'td', h.jobs['td'], clones.state(a)))
        self.assertEqual(resets, [])
        self.assertEqual([e for e, _kw in events], ['source_slow'])
        self.assertIn('slow source', h.status['td']['last_error'])

    def test_a_detached_slice_is_not_hydrated(self):
        """A slice whose lvol has no parent any more (a detach cut short) is done: no call."""
        a, c, resets, events = self.agent([])
        c.external = None
        h = self.hydrator(a)
        self.assertFalse(h._one(c, 'td', h.jobs['td'], clones.state(a)))
        self.assertEqual(h.status['td']['state'], 'hydrated')

    def test_the_hydrate_call_times_out_at_the_keep_alive(self):
        self.assertEqual(clones.SRC_KATO_S, lhost.SPDK_KATO_S)


class DegradedBack(unittest.TestCase):
    """A clone lvol that loaded degraded (its source missing at the store's load) is opened only
    by a load of the store (the CN examines no new bdev): once its source bdev is there,
    degraded_back names it and the agent re-stacks the slice."""

    class Agent:
        cluster, cn = 0x11, 0x22

    def setUp(self):
        self.a = self.Agent()
        self.td = names.hex16(5)
        self.v = {'id': self.td, 'clone': {'has_data': {'0': [[0, 4]]}, 'nsid': 1,
                                          'xfer': names.hex16(9), 'src_sp': names.hex16(2),
                                          'detached': False}}
        self.s = {'sp': names.hex16(3), 'slices': [{'id': names.hex16(7), 'idx': 0}],
                  'volumes': [self.v]}
        self.alias = names.volume_alias(0x11, 3, 7, 5)
        self.src = clones.esnap_bdev(self.a, self.s, self.v, 0)

    def probe(self, lvols, bdevs, store=True):
        class P:
            def store(self_, n, refresh=False):
                return {'name': n} if store else None

            def lvols(self_, lvs, refresh=False):
                return {x: {} for x in lvols}

            def bdev(self_, n, refresh=False):
                return {'name': n} if n in bdevs else None
        return P()

    def back(self, P):
        return clones.degraded_back(self.a, self.s, self.s['slices'][0], P)

    def test_degraded_with_its_source_back(self):
        self.assertEqual(self.back(self.probe([self.alias], [self.src])), [self.alias])

    def test_degraded_with_its_source_still_missing(self):
        self.assertEqual(self.back(self.probe([self.alias], [])), [])

    def test_not_degraded(self):
        self.assertEqual(self.back(self.probe([self.alias], [self.alias, self.src])), [])

    def test_detached_or_not_made_or_no_store(self):
        self.assertEqual(self.back(self.probe([], [self.src])), [])
        self.assertEqual(self.back(self.probe([self.alias], [self.src], store=False)), [])
        self.v['clone']['detached'] = True
        self.assertEqual(self.back(self.probe([self.alias], [self.src])), [])


if __name__ == '__main__':
    unittest.main()
