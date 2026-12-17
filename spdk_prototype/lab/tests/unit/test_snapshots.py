# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the snapshots: the CN agent's snapshot barrier, which a converge respects; the
record's rules for snapshot volumes and the made note's snapshots; snapshots.py's pure rules
(the classifier over every row of its table, the GC planner over clone graphs, the metadata
margin, the window predicate) and the agent's step 11b (takes, torn deletes, the GC, refusals,
aborts, an agent stopped in the window) against test_cn's pretend CN target. Here that target's
gates also report the suspend's hold and the suspend counter as dnv_gate_get does
(gate/design/DESIGN.md 8), and its stores take lvol snapshots and clones as the fork's
blobstore does (the origin keeps its lvol and becomes a clone of the new read-only snapshot; a
clone is a thin lvol over a read-only parent; deleting a snapshot with two clones is refused,
with one it is merged into that clone). Also owners.py's cluster-owner check, over
bsinspect.py's synthetic image, and flows_m7's pure helpers (the barrier's journal cut,
replayed: a seed after the cut is "unexpected", an "I" without "W" at the cut either value)
and its Barrier over the agent's event. No socket, no SPDK."""

import errno
import inspect
import os
import struct
import sys
import tempfile
import time
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

from dnvlab import loads, model, names, node, owners, rpc, snapshots  # noqa: E402
from dnvlab import flows_m7 as f7  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402
import test_cn as tcn  # noqa: E402  (its classes are used by attribute: none is collected here)

E = dnv_rpc.RpcError
S = snapshots


def _strerr(e):
    """An lvol RPC's error as the stock RPCs answer it: -32602 with the errno's text."""
    return E(-32602, os.strerror(e))


def _delete_err(e):
    """bdev_lvol_delete's answer to a failed delete: -32603 with the errno's text
    (rpc_bdev_lvol_delete_cb, module/bdev/lvol/vbdev_lvol_rpc.c)."""
    return E(-32603, os.strerror(e))


class SnapFake(tcn.FakeTarget):
    """test_cn's target whose gates report hold {reason, action, deadline_in_ms} and
    counters.suspends."""

    def m_dnv_gate_create(self, name, num_blocks, **kw):
        res = tcn.FakeTarget.m_dnv_gate_create(self, name, num_blocks, **kw)
        self.gates[name]['hold'] = None
        self.gates[name]['counters'] = {'suspends': 0, 'replayed': 0}
        return res

    def m_dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct=None, nvme_sc=None):
        res = tcn.FakeTarget.m_dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct,
                                                nvme_sc)
        g = self.gates[name]
        g['hold'] = {'reason': 'suspend', 'action': action, 'deadline_in_ms': deadline_ms}
        g['counters']['suspends'] += 1
        return res

    def m_dnv_gate_resume(self, name, base=None, read_only=None):
        res = tcn.FakeTarget.m_dnv_gate_resume(self, name, base, read_only)
        self.gates[name]['hold'] = None
        return res

    def deadline(self, name):
        """The gate's suspend deadline fires (action resume): active on its old base."""
        g = self.gates[name]
        g['state'], g['base'], g['hold'] = 'active', g['closed_base'], None

    # -- lvol snapshots and clones --------------------------------------------------------------

    md_used = None                  # used_md_pages to report (None: 3 + 2 per lvol)
    esnap = {}                      # lvol alias -> the external snapshot F4 names
    busy = ()                       # lvol aliases whose delete answers -EBUSY (in progress)

    def _lv(self, name):
        for lvs in self.stores:
            img = self._img(lvs)
            for alias, lv in img['lvols'].items():
                if name in (alias, lv['uuid']):
                    return lvs, img, alias, lv
        return None

    @staticmethod
    def _clones(img, alias):
        return sorted(a for a, lv in img['lvols'].items() if lv.get('parent') == alias)

    def _new_lvol(self, lvs, img, name, size, parent, ro, allocated=0):
        alias = '%s/%s' % (lvs, name)
        if alias in img['lvols']:
            raise _strerr(errno.EEXIST)
        u = self.uuid()
        img['lvols'][alias] = {'alias': alias, 'uuid': u, 'name': name,
                               'num_allocated_clusters': allocated, 'size': size,
                               'is_thin_provisioned': True, 'lvs': {'name': lvs},
                               'parent': parent, 'ro': ro}
        self._reg(u, size // 4096, u, [alias])
        return u

    def m_bdev_lvol_snapshot(self, lvol_name, snapshot_name):
        f = self._lv(lvol_name)
        if f is None:
            raise _strerr(errno.ENODEV)
        lvs, img, alias, lv = f
        if lv.get('ro'):
            raise _strerr(errno.EINVAL)
        u = self._new_lvol(lvs, img, snapshot_name, lv['size'], lv.get('parent'), True,
                           lv['num_allocated_clusters'])
        lv['parent'] = '%s/%s' % (lvs, snapshot_name)
        lv['num_allocated_clusters'] = 0
        return u

    def m_bdev_lvol_clone(self, snapshot_name, clone_name):
        f = self._lv(snapshot_name)
        if f is None:
            raise _strerr(errno.ENODEV)
        lvs, img, alias, lv = f
        if not lv.get('ro'):
            raise _strerr(errno.EINVAL)
        return self._new_lvol(lvs, img, clone_name, lv['size'], alias, False)

    def m_bdev_lvol_delete(self, name):
        f = self._lv(name)
        if f is None:
            raise E(-errno.ENODEV, 'No such device')
        lvs, img, alias, lv = f
        if alias in self.busy or \
                any((g.get('base') or {}).get('name') == lv['uuid'] for g in self.gates.values()):
            raise _delete_err(errno.EBUSY)
        clones = self._clones(img, alias)
        if len(clones) >= 2:
            raise _delete_err(errno.EPERM)
        if clones:
            c = img['lvols'][clones[0]]
            c['parent'] = lv.get('parent')
            c['num_allocated_clusters'] += lv['num_allocated_clusters']
        del img['lvols'][alias]
        self.bdevs.pop(lv['uuid'], None)
        return True

    def m_bdev_get_bdevs(self, name=None, timeout_ms=None):
        out = []
        for b in tcn.FakeTarget.m_bdev_get_bdevs(self, name, timeout_ms):
            b = dict(b)
            f = self._lv(b['name']) if b['name'] not in self.gates else None
            if f is not None:
                lvs, img, alias, lv = f
                clones = self._clones(img, alias)
                d = {'snapshot': bool(clones), 'clone': lv.get('parent') is not None,
                     'esnap_clone': False, 'thin_provision': True,
                     'num_allocated_clusters': lv['num_allocated_clusters']}
                if lv.get('parent'):
                    d['base_snapshot'] = lv['parent'].split('/', 1)[1]
                if clones:
                    d['clones'] = [a.split('/', 1)[1] for a in clones]
                b['driver_specific'] = {'lvol': d}
            out.append(b)
        return out

    def m_bdev_lvol_get_allocated_clusters(self, name, start_cluster=None, max_ranges=None):
        if self._lv(name) is None:
            raise E(-errno.ENODEV, 'No such device')
        return {'name': name, 'cluster_size': sz.MiB, 'num_clusters': 64,
                'allocated_clusters': 0, 'ranges': [], 'more': False,
                'external_snapshot': self.esnap.get(name)}

    def m_bdev_lvol_get_lvstores(self, lvs_name=None, uuid=None):
        out = tcn.FakeTarget.m_bdev_lvol_get_lvstores(self, lvs_name, uuid)
        for st in out:
            n = len(self._img(st['name'])['lvols'])
            st['used_md_pages'] = self.md_used if self.md_used is not None else 3 + 2 * n
        return out

    def lvol_names(self, lvs=None):
        return sorted(a.split('/', 1)[1] for n in self.stores if lvs in (None, n)
                      for a in self._img(n)['lvols'])

    def parent_of(self, name):
        """The parent's lvol name of lvol name (a name, alias or UUID), or None."""
        f = self._lv(name)
        if f is None:
            for lvs in self.stores:
                f = self._lv('%s/%s' % (lvs, name)) or f
        p = f[3].get('parent') if f else None
        return p.split('/', 1)[1] if p else None


class SnapBase(tcn.Base):
    def setUp(self):
        tcn.Base.setUp(self)
        for n in ('cn_a', 'cn_b'):
            self.fakes[n] = SnapFake(self.disks)

    def gate_a(self, ns=None):
        return names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id,
                             (ns or self.ns).id)

    def writes(self, f, mark):
        return [(m, p) for m, p in f.calls[mark:] if m not in rpc.READ_METHODS]


class Barrier(SnapBase):
    """cn.CnAgent.barriers: step 12 leaves a gate in this agent's snapshot barrier alone."""

    def barrier(self, a, g, until=10.0):
        st = self.fakes['cn_a'].gates[g]
        a.barriers[g] = {'until': time.monotonic() + until,
                         'suspends': st['counters']['suspends'], 'td': names.hex16(self.vol.id)}

    def test_a_converge_does_not_end_the_barrier(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.barrier(a, g)
        mark = len(f.calls)
        rows = a.converge()
        self.assertNotIn('dnv_gate_resume', [m for m, _ in self.writes(f, mark)])
        self.assertEqual(f.gates[g]['state'], 'suspended')
        pend = [r for r in rows.problems() if r['object'] == g]
        self.assertEqual([r['status'] for r in pend], ['pending'])
        self.assertIn('snapshot barrier', pend[0]['text'])
        self.assertIn(g, a.barriers)

    def test_a_barrier_past_its_deadline_is_dropped(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.barrier(a, g, until=-1.0)
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[g]['state'], 'active')
        self.assertNotIn(g, a.barriers)

    def test_another_suspend_is_not_the_barrier(self):
        """The counter moved: a suspend that is not the barrier's (the barrier's own deadline
        resumed the gate, then a test or a re-stack suspended it again)."""
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.barrier(a, g)
        f.deadline(g)
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[g]['state'], 'active')
        self.assertNotIn(g, a.barriers)

    def test_a_new_agent_holds_no_barrier(self):
        """The agent that opened the barrier is gone (an agent crash, its process alive): a new
        agent over the same files resumes the gate in step 12, as it resumes any suspended gate
        outside its own barrier."""
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.barrier(a, g)
        b = self.agent('cn_a')
        mark = len(f.calls)
        self.assert_ok(b.converge())
        self.assertIn(('dnv_gate_resume', {'name': g}), self.writes(f, mark))
        self.assertEqual(f.gates[g]['state'], 'active')

    def test_no_barrier_m4_resumes(self):
        a = self.up()
        f = self.fakes['cn_a']
        g = self.gate_a()
        f.m_dnv_gate_suspend(g, 10000, 'resume')
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[g]['state'], 'active')


class Classify(unittest.TestCase):
    """snapshot_action over every row of its table (snapshots.py, step 11b's classify)."""

    SL = ['%016x' % 3, '%016x' % 9]

    def v(self, created):
        return {'id': '%016x' % 20, 'snapshot_of': '%016x' % 10,
                'created': dict(zip(self.SL, created))}

    def act(self, created, pieces, made=None, term=2):
        return S.snapshot_action(self.v(created), self.SL, dict(zip(self.SL, pieces)),
                                 made or {}, term)

    def test_created(self):
        self.assertEqual(self.act([True, True], [{'c3', 'cb'}, {'c3'}]), ('ok', None))
        self.assertEqual(self.act([True, True], [{'c3'}, {'cb'}]), ('missing', [self.SL[1]]))
        self.assertEqual(self.act([True, True], [set(), set()])[0], 'missing')

    def test_adopt_only_under_the_same_term(self):
        made = {'%016x' % 20: 2}
        both = [{'c3', 'cb'}, {'c3', 'cb'}]
        self.assertEqual(self.act([False, False], both, made, 2), ('adopt', None))
        self.assertEqual(self.act([False, False], both, made, 3)[0], 'torn')
        self.assertEqual(self.act([False, False], both, None, 2)[0], 'torn')
        # noted, but a clone is missing in a slice: torn (conservative)
        self.assertEqual(self.act([False, False], [{'c3', 'cb'}, {'cb'}], made, 2)[0], 'torn')

    def test_torn_and_take(self):
        self.assertEqual(self.act([False, False], [{'cb'}, set()]),
                         ('torn', {self.SL[0]: ['cb']}))
        self.assertEqual(self.act([False, False], [{'cb', 'c3'}, {'cb'}]),
                         ('torn', {self.SL[0]: ['c3', 'cb'], self.SL[1]: ['cb']}))
        self.assertEqual(self.act([False, False], [set(), set()]), ('take', None))

    def test_a_partial_created_set_is_not_created(self):
        self.assertEqual(self.act([True, False], [set(), set()]), ('take', None))
        self.assertEqual(self.act([True, False], [{'c3', 'cb'}, set()])[0], 'torn')


class GraphModel:
    """A store's lvols as a clone graph {name: parent} with the blobstore's delete rules: a
    hidden snapshot with two clones refused, with one merged (its clone takes its parent)."""

    def __init__(self, parents):
        self.parents = dict(parents)
        self.deleted = []

    def clones(self, n):
        return [m for m, p in self.parents.items() if p == n]

    def read(self):
        hidden, c3s = {}, set()
        for n in self.parents:
            kind, td = S.lvol_of(n)
            if kind == 'cb':
                hidden[td] = len(self.clones(n))
            else:
                c3s.add(td)
        return hidden, c3s

    def delete(self, td):
        n = names.snapshot_lvol(int(td, 16))
        cl = self.clones(n)
        if len(cl) >= 2:
            return 'retry'
        for m in cl:
            self.parents[m] = self.parents[n]
        del self.parents[n]
        self.deleted.append(n)
        return 'deleted'

    def run(self, vols):
        return S.gc_run(self.read, self.delete, lambda: None, vols)


def c3(i):
    return names.volume_lvol(i)


def cb(i):
    return names.snapshot_lvol(i)


def h(i):
    return names.hex16(i)


class Gc(unittest.TestCase):
    """gc_plan and gc_run over clone graphs: chains, 0, 1 and 2 clones, the two protections,
    the fixed point."""

    def test_plan(self):
        hidden = {h(1): 0, h(2): 1, h(3): 2, h(4): 1, h(5): 0}
        vols = {h(4): {'snapshot': True, 'created': False},
                h(5): {'snapshot': True, 'created': True}}
        dele, kept, errors = S.gc_plan(hidden, {h(9)}, vols)
        self.assertEqual(dele, [h(1), h(2)])
        self.assertEqual(sorted(kept), [h(3), h(4)])
        self.assertIn('not created', kept[h(4)])
        self.assertEqual(list(errors), [h(5)])
        self.assertIn('left for an operator', errors[h(5)])

    def test_origin_deleted(self):
        g = GraphModel({c3(2): cb(2), cb(2): None})          # o (1) gone: v (2) alone
        res = g.run({h(2): {'snapshot': True, 'created': True}})
        self.assertEqual(res['deleted'], [h(2)])
        self.assertEqual(g.parents, {c3(2): None})

    def test_snapshot_volume_deleted(self):
        g = GraphModel({c3(1): cb(2), cb(2): None})          # v (2) gone: its cb into o
        g.run({h(1): {'snapshot': False, 'created': True}})
        self.assertEqual(g.parents, {c3(1): None})

    def test_both_kept_while_both_live(self):
        g = GraphModel({c3(1): cb(2), c3(2): cb(2), cb(2): None})
        res = g.run({})
        self.assertEqual((res['deleted'], res['kept']), ([], {h(2): '2 clones'}))

    def test_chain_to_a_fixed_point(self):
        """o (1); s2 and s3 of o; s4 of s2; then every visible volume but s4 deleted: the
        hidden snapshots go one by one, each round making the next deletable."""
        g = GraphModel({cb(2): None, cb(3): cb(2), c3(2): cb(4), cb(4): cb(2),
                        c3(4): cb(4), c3(1): cb(3), c3(3): cb(3)})
        for n in (c3(1), c3(2), c3(3)):
            del g.parents[n]
        vols = {h(4): {'snapshot': True, 'created': True}}
        res = g.run(vols)
        self.assertEqual(sorted(res['deleted']), [h(2), h(3), h(4)])
        self.assertEqual(g.parents, {c3(4): None})
        self.assertGreaterEqual(res['rounds'], 2)

    def test_a_protected_cb_stops_nothing_else(self):
        g = GraphModel({cb(5): None, c3(1): cb(5), cb(6): None})
        vols = {h(5): {'snapshot': True, 'created': False}}
        res = g.run(vols)
        self.assertEqual(res['deleted'], [h(6)])
        self.assertIn(cb(5), g.parents)

    def test_errors_and_busy_are_not_retried_in_the_pass(self):
        calls = []

        def delete(td):
            calls.append(td)
            return 'busy' if td == h(1) else 'delete: Input/output error (code -5)'
        res = S.gc_run(lambda: ({h(1): 0, h(2): 1}, set()), delete, lambda: None, {})
        self.assertEqual((res['busy'], list(res['errors'])), ([h(1)], [h(2)]))
        self.assertEqual(sorted(calls), [h(1), h(2)])


class Rules(unittest.TestCase):
    def test_md_margin(self):
        self.assertEqual(S.md_pages_needed(0), 10)
        self.assertEqual(S.md_pages_needed(1), 12)
        self.assertEqual(S.md_pages_needed(512), 12)
        self.assertEqual(S.md_pages_needed(513), 14)
        self.assertIsNone(S.md_room_problem({'total_md_pages': 100, 'used_md_pages': 88}, 192))
        self.assertIn('needs 12', S.md_room_problem({'total_md_pages': 100,
                                                      'used_md_pages': 89}, 192))

    def test_window(self):
        ok = {'state': 'suspended', 'hold': {'reason': 'suspend'}, 'counters': {'suspends': 4}}
        self.assertEqual(S.window_problems({'g': ok}, {'g': 4}), [])
        self.assertEqual(S.window_problems({}, {'g': 4}), ['g: gone'])
        resumed = {'state': 'active', 'hold': None, 'counters': {'suspends': 4}}
        self.assertEqual(S.window_problems({'g': resumed}, {'g': 4}),
                         ['g: state active', 'g: hold reason None'])
        again = dict(ok, counters={'suspends': 5})
        self.assertEqual(S.window_problems({'g': again}, {'g': 4}), ['g: suspends 5, was 4'])
        held = dict(ok, hold={'reason': 'error'})
        self.assertEqual(S.window_problems({'g': held}, {'g': 4}), ['g: hold reason error'])

    def test_lvol_of_and_clones(self):
        self.assertEqual(S.lvol_of('s/' + cb(7)), ('cb', h(7)))
        self.assertEqual(S.lvol_of(c3(7)), ('c3', h(7)))
        self.assertIsNone(S.lvol_of('d4-%s-%s' % (h(1), h(2))))
        self.assertIsNone(S.lvol_of('foreign'))
        self.assertEqual(S.clones_of({'driver_specific': {'lvol': {'clones': ['a', 'b']}}}),
                         ['a', 'b'])
        self.assertEqual(S.clones_of({'driver_specific': {'lvol': {'snapshot': False}}}), [])
        self.assertEqual(S.clones_of(None), [])

    def test_base_of_gate(self):
        lv = {'uuid': 'AB12CD34-0000-4000-8000-000000000001', 'name': 'c3-0000000000000002'}
        alias = 'dnv-x/c3-0000000000000002'
        u = lv['uuid'].lower()
        self.assertTrue(S.base_of_gate({'base': {'name': u, 'uuid': u}}, alias, lv))
        self.assertTrue(S.base_of_gate({'base': {'name': 'x', 'uuid': lv['uuid']}}, alias, lv))
        self.assertTrue(S.base_of_gate({'base': alias}, alias, None))
        self.assertTrue(S.base_of_gate({'base': None, 'closed_base': {'name': u}}, alias, lv))
        # the bare lvol name is not enough (another pool's store may hold one so named)
        self.assertFalse(S.base_of_gate({'base': {'name': lv['name']}}, alias, lv))
        self.assertFalse(S.base_of_gate({'base': {'name': 'other'}}, alias, lv))
        self.assertFalse(S.base_of_gate({'state': 'no_base', 'base': None}, alias, lv))

    def test_tree_problems(self):
        tree = {cb(2): {'kind': 'cb', 'clones': [c3(1), c3(2)], 'clone': False},
                c3(1): {'kind': 'c3', 'clones': [], 'clone': True, 'base_snapshot': cb(2)},
                c3(2): {'kind': 'c3', 'clones': [], 'clone': True, 'base_snapshot': cb(2)}}
        self.assertEqual(S.tree_problems(tree), [])
        tree[cb(2)]['clones'] = [c3(1)]
        tree[c3(2)]['base_snapshot'] = c3(9)
        p = S.tree_problems(tree)
        self.assertEqual(len(p), 2)

    def test_lvol_errno(self):
        """bdev_lvol_delete answers a failed delete as -32603 with the errno's text, which
        rpc.errno_of does not read; the snapshot and clone RPCs answer -32602 with it."""
        self.assertIsNone(rpc.errno_of(_delete_err(errno.EPERM)))
        self.assertEqual(S.lvol_errno(_delete_err(errno.EPERM)), errno.EPERM)
        self.assertEqual(S.lvol_errno(_delete_err(errno.EBUSY)), errno.EBUSY)
        self.assertEqual(S.lvol_errno(_delete_err(errno.EIO)), errno.EIO)
        self.assertEqual(S.lvol_errno(_strerr(errno.EINVAL)), errno.EINVAL)
        self.assertEqual(S.lvol_errno(E(-errno.ENODEV, 'No such device')), errno.ENODEV)
        self.assertIsNone(S.lvol_errno(E(-32603, 'spdk_json_decode_object failed')))
        self.assertIsNone(S.lvol_errno(E(-32603, None)))
        self.assertIsNone(S.lvol_errno(ValueError('not an RPC error')))

    def test_configure(self):
        class A:
            pass
        a = A()
        st = S.configure(a, deadline_ms=5000, retry_s=1)
        self.assertEqual((st.deadline_ms, st.retry_s), (5000, 1.0))
        self.assertIs(S.state(a), st)
        with self.assertRaises(ValueError):
            S.configure(a, deadline_ms=30000)


class Step11b(SnapBase):
    """The agent's step 11b against the pretend target."""

    def setUp(self):
        SnapBase.setUp(self)
        self.a = self.up()
        self.f = self.fakes['cn_a']
        self.g = self.gate_a()
        self.sp = names.hex16(self.p.id)
        self.sl = self.p.slices[0]
        self.lvs = names.slice_store(self.r.cluster, self.p.id, self.sl.id)

    def alias(self, lvol):
        return '%s/%s' % (self.lvs, lvol)

    def snap(self, name, origin=None):
        return self.r.add_volume(self.p, name, 0, snapshot_of=(origin or self.vol).id)

    def converge(self, a=None):
        a = a or self.a
        self.sync(a, 'cn_a')
        return a.converge()

    def plain(self, name, mib=64):
        """A volume with no namespace, made by a converge."""
        v = self.r.add_volume(self.p, name, mib * sz.MiB)
        self.assert_ok(self.converge())
        return v

    def methods(self, mark, f=None):
        return [m for m, _ in self.writes(f or self.f, mark)]

    def created(self, v):
        return model.Record.volume_created(self.r.volume(self.p, v.id))

    def test_take_under_a_barrier(self):
        f, g, a = self.f, self.g, self.a
        seen = {}
        s1 = self.snap('s1')
        a.hooks[S.EV['suspended']] = lambda e: seen.update(
            state=f.gates[g]['state'], note=a.store.torn(self.sp, s1.id), e=e)
        mark = len(f.calls)
        self.assert_ok(self.converge())
        calls = f.calls[mark:]
        w = self.methods(mark)
        self.assertEqual(w, ['dnv_gate_suspend', 'bdev_lvol_snapshot', 'dnv_gate_resume',
                             'bdev_lvol_clone'])
        by = {m: p for m, p in self.writes(f, mark)}
        self.assertEqual(by['dnv_gate_suspend'], {'name': g, 'deadline_ms': 10000,
                                                  'action': 'resume'})
        self.assertEqual(by['bdev_lvol_snapshot'],
                         {'lvol_name': self.alias(c3(self.vol.id)), 'snapshot_name': cb(s1.id)})
        self.assertEqual(by['bdev_lvol_clone'],
                         {'snapshot_name': self.alias(cb(s1.id)), 'clone_name': c3(s1.id)})
        ms = [m for m, p in calls]
        i_snap, i_res = ms.index('bdev_lvol_snapshot'), ms.index('dnv_gate_resume')
        self.assertIn(('dnv_gate_get', {'name': g}), calls[i_snap:i_res])
        # the barrier held the gate; the torn file was written before it
        self.assertEqual(seen['state'], 'suspended')
        self.assertEqual((seen['note']['state'], seen['note']['slices']), ('taking', []))
        self.assertEqual(seen['e']['gates'], [g])
        # done: one report for every slice, noted under the term, no torn file, no barrier
        self.assertTrue(self.created(s1))
        self.assertEqual(a.store.snapshots_made(self.sp), {names.hex16(s1.id): 1})
        self.assertIsNone(a.store.torn(self.sp, s1.id))
        self.assertEqual(a.barriers, {})
        self.assertEqual(f.gates[g]['state'], 'active')
        self.assertEqual(f.gates[g]['counters']['suspends'], 1)
        self.assertEqual(f.parent_of(c3(self.vol.id)), cb(s1.id))
        self.assertEqual(f.parent_of(c3(s1.id)), cb(s1.id))
        made = [e for e in a.timeline if e['event'] == S.EV['made']]
        self.assertEqual(len(made), 1)
        self.assertEqual(sorted(made[0]['snapshot_ms']), [names.hex16(self.sl.id)])
        # nothing to do: reads only
        mark = len(f.calls)
        self.assert_ok(self.converge())
        self.assertEqual(self.methods(mark), [])

    def test_the_barrier_oracle_reads_the_journal_at_the_suspend(self):
        """flows_m7.Barrier: the journal's size before the converge (t1) and at the
        snapshot_suspended event (t2): a line appended once the gate is suspended is after t2."""
        f, g = self.f, self.g
        j = os.path.join(self.d, 'load.journal')
        with open(j, 'w') as fh:
            fh.write('I 0 1 1001\nW 0 1 1001\n')
        w = types.SimpleNamespace(agents={'cn_a': self.a})
        bar = f7.Barrier(w, 'cn_a', {'o': j})

        def after_suspend(e):
            self.assertEqual(f.gates[g]['state'], 'suspended')
            with open(j, 'a') as fh:
                fh.write('I 8 1 1002\n')
        self.a.hooks[S.EV['snapshot']] = after_suspend
        self.snap('s1')
        self.assert_ok(self.converge())
        bar.close()
        self.assertEqual((bar.t1['o'], bar.t2['o']), (22, 22))
        self.assertEqual(f7.journal_size(j), 33)
        self.assertEqual(bar.event['gates'], [g])
        self.assertNotIn(S.EV['suspended'], self.a.hooks)

    def test_no_gate_no_barrier(self):
        o = self.plain('o2')
        s = self.snap('s2', o)
        mark = len(self.f.calls)
        self.assert_ok(self.converge())
        self.assertEqual(self.methods(mark), ['bdev_lvol_snapshot', 'bdev_lvol_clone'])
        self.assertTrue(self.created(s))

    def test_the_snapshot_volume_exported(self):
        s1 = self.snap('s1')
        self.assert_ok(self.converge())
        ns2 = self.r.add_namespace(self.p, self.ss, s1)
        self.assert_ok(self.converge())
        g2 = self.gate_a(ns2)
        b = self.f._find_bdev(self.alias(c3(s1.id)))
        self.assertEqual((self.f.gates[g2]['state'], self.f.gates[g2]['base']['name']),
                         ('active', b['name']))

    def test_snapshot_of_a_snapshot_volume(self):
        s1 = self.snap('s1')
        self.assert_ok(self.converge())
        s3 = self.snap('s3', s1)
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s3))
        self.assertEqual(self.f.parent_of(c3(s1.id)), cb(s3.id))
        self.assertEqual(self.f.parent_of(cb(s3.id)), cb(s1.id))

    def test_torn_hidden_snapshot_only(self):
        f, a = self.f, self.a
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))      # a crash's left
        seen = {}
        a.hooks[S.EV['torn']] = lambda e: seen.update(note=a.store.torn(self.sp, s1.id),
                                                      writes=self.methods(mark))
        mark = len(f.calls)
        self.assert_ok(self.converge())
        self.assertEqual(seen['note']['state'], 'torn')
        self.assertEqual(seen['note']['found'], {names.hex16(self.sl.id): ['cb']})
        self.assertEqual(seen['writes'], [])           # written before the first delete
        self.assertEqual(self.methods(mark), ['bdev_lvol_delete', 'dnv_gate_suspend',
                                              'bdev_lvol_snapshot', 'dnv_gate_resume',
                                              'bdev_lvol_clone'])
        v = self.r.volume(self.p, s1.id)
        self.assertEqual((v.torn, self.created(s1)), (1, True))
        self.assertIsNone(a.store.torn(self.sp, s1.id))

    def test_torn_with_its_clone_deletes_the_clone_first(self):
        f = self.f
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.m_bdev_lvol_clone(self.alias(cb(s1.id)), c3(s1.id))
        mark = len(f.calls)
        self.assert_ok(self.converge())
        dels = [p['name'] for m, p in self.writes(f, mark) if m == 'bdev_lvol_delete']
        self.assertEqual(dels, [self.alias(c3(s1.id)), self.alias(cb(s1.id))])
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)
        self.assertTrue(self.created(s1))

    def test_adopt_under_the_same_term(self):
        f, a = self.f, self.a
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.m_bdev_lvol_clone(self.alias(cb(s1.id)), c3(s1.id))
        a.store.add_snapshot_made(self.sp, s1.id, 1)
        mark = len(f.calls)
        rows = self.converge()
        self.assert_ok(rows)
        self.assertEqual(self.methods(mark), [])
        self.assertTrue(self.created(s1))
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 0)
        self.assertTrue(any('adopted' in r['text'] for r in rows))

    def test_a_note_of_another_term_is_torn(self):
        f, a = self.f, self.a
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.m_bdev_lvol_clone(self.alias(cb(s1.id)), c3(s1.id))
        a.store.add_snapshot_made(self.sp, s1.id, 7)
        self.assert_ok(self.converge())
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)

    def test_a_broken_window_calls_the_take_off(self):
        f, a, g = self.f, self.a, self.g
        s1 = self.snap('s1')
        a.hooks[S.EV['snapshot']] = lambda e: f.deadline(g)        # the deadline fired
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(self.methods(mark), ['dnv_gate_suspend', 'bdev_lvol_snapshot',
                                              'bdev_lvol_delete'])
        self.assertFalse(self.created(s1))
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 0)
        self.assertIn('window broke', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        self.assertNotIn(cb(s1.id), f.lvol_names())
        self.assertIsNone(a.store.torn(self.sp, s1.id))
        self.assertEqual(f.gates[g]['state'], 'active')
        del a.hooks[S.EV['snapshot']]
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(self.methods(mark), [])
        self.assertIn('a try failed', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        S.state(a).retry_at.clear()
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))

    def test_the_window_guard(self):
        """No snapshot call near the suspend deadline: called off past D - 2 s (half of a
        shorter D)."""
        f, a, g = self.f, self.a, self.g
        s1 = self.snap('s1')
        S.configure(a, deadline_ms=1000)
        self.assert_ok(self.converge())                 # 500 ms of guard: plenty of time
        self.assertTrue(self.created(s1))
        s2 = self.snap('s2')
        clock = [100.0]
        a.hooks[S.EV['suspended']] = lambda e: clock.__setitem__(0, clock[0] + 0.6)
        with mock.patch.object(S.time, 'monotonic', side_effect=lambda: clock[0]):
            rows = self.converge()
        self.assertIn('within 500 ms', rows.of(S._obj(names.hex16(s2.id)))[0]['text'])
        self.assertFalse(self.created(s2))
        self.assertEqual(f.gates[g]['state'], 'active')

    def test_a_refused_suspend(self):
        f = self.f
        s1 = self.snap('s1')
        f.fail['dnv_gate_suspend'] = E(-errno.EBUSY, 'Device or resource busy')
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(self.methods(mark), ['dnv_gate_suspend'])
        self.assertIn('the suspend of', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        self.assertFalse(self.created(s1))

    def test_an_unexpected_error_marks_the_store_suspect(self):
        f, a = self.f, self.a
        s1 = self.snap('s1')
        f.fail['bdev_lvol_snapshot'] = _strerr(errno.EIO)
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(self.methods(mark), ['dnv_gate_suspend', 'bdev_lvol_snapshot',
                                              'dnv_gate_resume'])
        self.assertIn(self.lvs, S.state(a).suspect)
        self.assertEqual(rows.of(S._obj(names.hex16(s1.id)))[0]['status'], 'pending')
        S.state(a).retry_at.clear()
        rows = self.converge()
        self.assertIn('suspect', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        a._event(self.sp, 'store_loaded', store=self.lvs)          # loaded again
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))
        self.assertNotIn(self.lvs, S.state(a).suspect)

    def test_a_suspect_store_stops_the_sweeps_deletes(self):
        """No lvol delete on a suspect store, the sweep's too (deleting an origin frees the
        extent pages a failed snapshot's leftover may still name): a pending row; deleted once
        the store is loaded again."""
        f, a = self.f, self.a
        o = self.plain('o2')
        self.snap('s1')
        f.fail['bdev_lvol_snapshot'] = _strerr(errno.EIO)
        self.converge()
        self.assertIn(self.lvs, S.state(a).suspect)
        self.r.remove_volume(self.p, o.id)
        mark = len(f.calls)
        rows = self.converge()
        self.assertNotIn('bdev_lvol_delete', self.methods(mark))
        row = rows.of(self.alias(c3(o.id)))
        self.assertEqual(row[0]['status'], 'pending')
        self.assertIn('suspect', row[0]['text'])
        self.assertIn(c3(o.id), f.lvol_names())
        a._event(self.sp, 'store_loaded', store=self.lvs)          # loaded again
        S.state(a).retry_at.clear()
        self.assert_ok(self.converge())
        self.assertNotIn(c3(o.id), f.lvol_names())
        self.assertEqual(S.state(a).suspect, {})

    def test_a_refusal_does_not_mark_the_store(self):
        f, a = self.f, self.a
        self.snap('s1')
        f.fail['bdev_lvol_snapshot'] = _strerr(errno.EBUSY)
        self.converge()
        self.assertEqual(S.state(a).suspect, {})

    def test_a_dropped_namespaces_gate_is_in_the_barrier(self):
        """A namespace the record no longer names keeps its gate on c3-{o} until the sweep (step
        15, after step 11b) releases it and removes the namespace, so a host may still write to
        the origin through it during the take: it is a gate of the origin, in the barrier,
        before the sweep touches it."""
        f, g, a = self.f, self.g, self.a
        self.r.remove_namespace(self.p, self.ns.id)
        s1 = self.snap('s1')
        seen = {}
        a.hooks[S.EV['suspended']] = lambda e: seen.update(gates=list(e['gates']),
                                                           state=f.gates[g]['state'])
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(seen, {'gates': [g], 'state': 'suspended'})
        on_g = [m for m, p in self.writes(f, mark) if (p or {}).get('name') == g]
        self.assertEqual(on_g[:2], ['dnv_gate_suspend', 'dnv_gate_resume'])
        self.assertTrue(self.created(s1))
        self.assertIn('a barrier on %s' % g, rows.of(S._obj(names.hex16(s1.id)))[-1]['text'])

    def test_a_dropped_namespaces_gate_past_the_agent_that_saw_it_go(self):
        """The same after an agent restart between the syncup and its converge: the new agent
        did not see the namespace go, so the sweep keeps its gate for the grace, pass after
        pass; every take meanwhile has that gate in its barrier."""
        f, g, a = self.f, self.g, self.a
        self.r.remove_namespace(self.p, self.ns.id)
        self.sync(a, 'cn_a')                         # applied, never converged
        b = self.agent('cn_a')
        s1 = self.snap('s1')
        rows = self.converge(b)
        self.assertTrue(self.created(s1))
        self.assertEqual(f.gates[g]['state'], 'active')                 # kept: the grace
        self.assertIn('not wanted', ' '.join(r['text'] for r in rows.of(g)))
        made = [e for e in b.timeline if e['event'] == S.EV['made']]
        self.assertEqual(made[-1]['gates'], [g])
        s2 = self.snap('s2')
        self.converge(b)
        self.assertTrue(self.created(s2))
        made = [e for e in b.timeline if e['event'] == S.EV['made']]
        self.assertEqual(made[-1]['gates'], [g])

    def test_a_dropped_namespaces_gate_suspended_waits(self):
        """A gate on c3-{o} that is not active (here suspended, as the sweep's release leaves
        it) holds the take, as a namespace's gate does."""
        f, g = self.f, self.g
        self.r.remove_namespace(self.p, self.ns.id)
        self.sync(self.a, 'cn_a')
        b = self.agent('cn_a')
        f.m_dnv_gate_suspend(g, 10000, 'fail')
        s1 = self.snap('s1')
        mark = len(f.calls)
        rows = self.converge(b)
        self.assertNotIn('bdev_lvol_snapshot', self.methods(mark))
        self.assertIn('%s of the origin is suspended' % g,
                      rows.of(S._obj(names.hex16(s1.id)))[0]['text'])

    def test_gate_states_that_wait(self):
        f, g = self.f, self.g
        s1 = self.snap('s1')
        f.gates[g]['state'] = 'suspending'
        mark = len(f.calls)
        rows = self.converge()
        self.assertNotIn('bdev_lvol_snapshot', self.methods(mark))
        self.assertIn('suspending', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        f.gates[g]['state'] = 'active'
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))

    def test_too_few_metadata_pages(self):
        f = self.f
        s1 = self.snap('s1')
        f.md_used = 2044 - 11                       # a 64-cluster volume needs 12
        rows = self.converge()
        self.assertIn('metadata pages', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        f.md_used = 2044 - 12
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))

    def test_an_esnap_chain_is_refused(self):
        f = self.f
        s1 = self.snap('s1')
        f.esnap = {self.alias(c3(self.vol.id)): 'source-bdev'}
        rows = self.converge()
        self.assertIn('P-71', rows.of(S._obj(names.hex16(s1.id)))[0]['text'])
        self.assertFalse(self.created(s1))

    def test_a_hydrating_clone_waits_for_its_detach(self):
        """Decision row 72: a snapshot of a clone that hydrates still waits with a pending row;
        once the clone is detached it is taken."""
        s1 = self.snap('s1')
        self.vol.clone = {'detached': False}
        self.r.touch(self.p)
        rows = self.converge()
        row = rows.of(S._obj(names.hex16(s1.id)))[0]
        self.assertEqual(row['status'], 'pending')
        self.assertIn('hydrates still', row['text'])
        self.assertFalse(self.created(s1))
        self.vol.clone['detached'] = True
        self.r.touch(self.p)
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))

    def test_an_agent_stopped_in_the_window(self):
        """The agent dies inside the window, its process alive; a new agent deletes the torn
        snapshot under the suspended gate, waits for the gate, which step 12 resumes, and takes
        it in the next pass with a window of its own."""
        f, a, g = self.f, self.a, self.g
        s1 = self.snap('s1')

        def stop(e):
            raise S.AgentStop('a test stops the agent')
        a.hooks[S.EV['snapshot']] = stop
        self.sync(a, 'cn_a')
        with self.assertRaises(S.AgentStop):
            a.converge()
        self.assertEqual(f.gates[g]['state'], 'suspended')
        self.assertEqual(a.barriers, {})
        note = a.store.torn(self.sp, s1.id)
        self.assertEqual((note['state'], note['slices']), ('taking', [names.hex16(self.sl.id)]))
        b = self.agent('cn_a')
        mark = len(f.calls)
        rows = self.converge(b)
        self.assertEqual(self.methods(mark)[:1], ['bdev_lvol_delete'])
        self.assertIn('suspended', rows.of(S._obj(names.hex16(s1.id)))[-1]['text'])
        self.assertEqual(f.gates[g]['state'], 'active')          # step 12 resumed it
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)
        mark = len(f.calls)
        self.assert_ok(self.converge(b))
        self.assertEqual(self.methods(mark), ['dnv_gate_suspend', 'bdev_lvol_snapshot',
                                              'dnv_gate_resume', 'bdev_lvol_clone'])
        self.assertTrue(self.created(s1))

    def test_gc_when_the_origin_goes(self):
        o = self.plain('o2')
        s2 = self.snap('s2', o)
        self.assert_ok(self.converge())
        self.r.remove_volume(self.p, o.id)
        mark = len(self.f.calls)
        self.assert_ok(self.converge())
        dels = [p['name'] for m, p in self.writes(self.f, mark) if m == 'bdev_lvol_delete']
        self.assertEqual(dels, [self.alias(c3(o.id)), self.alias(cb(s2.id))])
        self.assertIsNone(self.f.parent_of(c3(s2.id)))

    def test_gc_when_the_snapshot_volume_goes(self):
        o = self.plain('o2')
        s2 = self.snap('s2', o)
        self.assert_ok(self.converge())
        self.r.remove_volume(self.p, s2.id)
        mark = len(self.f.calls)
        self.assert_ok(self.converge())
        dels = [p['name'] for m, p in self.writes(self.f, mark) if m == 'bdev_lvol_delete']
        self.assertEqual(dels, [self.alias(c3(s2.id)), self.alias(cb(s2.id))])
        self.assertIsNone(self.f.parent_of(c3(o.id)))

    def test_a_torn_snapshot_with_an_unknown_clone_is_blocked(self):
        """-EPERM on cb-{v} (bdev_lvol_delete's -32603 "Operation not permitted": two clones, one
        unknown) is an error row naming its clones; nothing more for v or its origin in the
        pass; no store marked suspect, no torn report."""
        f, a = self.f, self.a
        s1 = self.snap('s1')
        s2 = self.snap('s2')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.m_bdev_lvol_clone(self.alias(cb(s1.id)), 'stray')
        mark = len(f.calls)
        rows = self.converge()
        self.assertEqual(self.methods(mark), ['bdev_lvol_delete'])
        bad = rows.of(self.alias(cb(s1.id)))
        self.assertEqual(bad[0]['status'], 'error')
        self.assertIn('it has the clones', bad[0]['text'])
        self.assertIn('stray', bad[0]['text'])
        self.assertEqual(S.state(a).suspect, {})
        for v in (s1, s2):
            self.assertFalse(self.created(v))
            self.assertEqual(rows.of(S._obj(names.hex16(v.id)))[-1]['status'], 'pending')
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 0)
        self.assertIn(cb(s1.id), f.lvol_names())
        f.m_bdev_lvol_delete(self.alias('stray'))                  # an operator's
        self.assert_ok(self.converge())
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)
        self.assertTrue(self.created(s1) and self.created(s2))

    def test_a_busy_torn_delete_waits(self):
        """-EBUSY on a torn delete (-32603 "Device or resource busy"): pending, no suspect
        store, deleted and taken again in a later pass."""
        f, a = self.f, self.a
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.busy = {self.alias(cb(s1.id))}
        rows = self.converge()
        self.assertEqual(rows.of(self.alias(cb(s1.id)))[0]['status'], 'pending')
        self.assertEqual(S.state(a).suspect, {})
        self.assertFalse(self.created(s1))
        f.busy = ()
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)

    def test_a_busy_gc_delete_waits(self):
        """The GC's -EBUSY (bdev_lvol_delete's -32603 text): pending, no suspect store; a
        later pass deletes the hidden snapshot."""
        f, a = self.f, self.a
        o = self.plain('o2')
        s2 = self.snap('s2', o)
        self.assert_ok(self.converge())
        self.r.remove_volume(self.p, s2.id)
        f.busy = {self.alias(cb(s2.id))}
        rows = self.converge()
        self.assertNotIn(c3(s2.id), f.lvol_names())
        self.assertIn(cb(s2.id), f.lvol_names())
        self.assertEqual(rows.of(self.alias(cb(s2.id)))[-1]['status'], 'pending')
        self.assertIn('busy', rows.of(self.alias(cb(s2.id)))[-1]['text'])
        self.assertEqual(S.state(a).suspect, {})
        f.busy = ()
        self.assert_ok(self.converge())
        self.assertNotIn(cb(s2.id), f.lvol_names())
        self.assertIsNone(f.parent_of(c3(o.id)))

    def test_a_clone_that_appears_stops_the_gc(self):
        """The GC's -EPERM (bdev_lvol_delete's -32603 text: a clone appeared between its read
        and its delete): retried, never a suspect store; kept while it has two clones."""
        f, a = self.f, self.a
        o = self.plain('o2')
        s2 = self.snap('s2', o)
        self.assert_ok(self.converge())
        self.r.remove_volume(self.p, s2.id)
        hv = self.alias(cb(s2.id))
        real = f.m_bdev_lvol_delete
        once = [True]

        def racing(name):
            if name == hv and once[0]:
                once[0] = False
                f.m_bdev_lvol_clone(hv, 'stray')
            return real(name)
        f.m_bdev_lvol_delete = racing
        self.assert_ok(self.converge())
        self.assertEqual(S.state(a).suspect, {})
        self.assertIn(cb(s2.id), f.lvol_names())
        rows = self.converge()
        self.assert_ok(rows)
        self.assertIn('2 clones', rows.of(hv)[-1]['text'])
        real(self.alias('stray'))
        self.assert_ok(self.converge())
        self.assertNotIn(cb(s2.id), f.lvol_names())

    def test_a_tree_deleted_in_any_order(self):
        for order in ((0, 1, 2, 3), (3, 0, 2, 1), (2, 3, 1, 0)):
            o = self.plain('o')
            s1 = self.snap('s1', o)
            s2 = self.snap('s2', o)
            self.assert_ok(self.converge())
            s3 = self.snap('s3', s1)
            self.assert_ok(self.converge())
            vols = [o, s1, s2, s3]
            for i in order:
                self.r.remove_volume(self.p, vols[i].id)
                self.assert_ok(self.converge())
                tree = S.snapshot_tree(self.a.c, self.lvs)
                self.assertEqual(S.tree_problems(tree), [], (order, i))
            self.assertEqual(self.f.lvol_names(), [c3(self.vol.id)], order)

    def test_gc_keeps_an_uncreated_volumes_hidden_snapshot(self):
        f = self.f
        s1 = self.snap('s1')
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(s1.id))
        f.fail['bdev_lvol_delete'] = _delete_err(errno.EBUSY)    # the torn delete waits
        rows = self.converge()
        self.assertIn(cb(s1.id), f.lvol_names())
        self.assertEqual(rows.of(self.alias(cb(s1.id)))[0]['status'], 'pending')
        self.assertFalse(self.created(s1))
        self.assert_ok(self.converge())
        self.assertTrue(self.created(s1))

    def test_gc_leaves_the_only_copy(self):
        f = self.f
        s1 = self.snap('s1')
        self.assert_ok(self.converge())
        f.m_bdev_lvol_delete(self.alias(c3(s1.id)))               # lost by hand
        rows = self.converge()
        self.assertEqual(rows.of(S._obj(names.hex16(s1.id)))[0]['status'], 'error')
        self.assertEqual(rows.of(self.alias(cb(s1.id)))[0]['status'], 'error')
        self.assertIn(cb(s1.id), f.lvol_names())

    def test_a_clone_is_never_adopted(self):
        """A plain volume's uncreated lvol that is a clone (no cluster of its own, its parent's
        data) is not adopted."""
        f = self.f
        f.m_bdev_lvol_snapshot(self.alias(c3(self.vol.id)), cb(0x777))
        p2 = self.r.add_volume(self.p, 'p2', 64 * sz.MiB)
        f.m_bdev_lvol_clone(self.alias(cb(0x777)), c3(p2.id))
        rows = self.converge()
        bad = rows.of(self.alias(c3(p2.id)))
        self.assertEqual(bad[0]['status'], 'error')
        self.assertIn('is a clone', bad[0]['text'])
        self.assertFalse(self.created(p2))

    def test_torn_files_of_unknown_volumes_go(self):
        a = self.a
        a.store.put_torn(self.sp, 0x999, {'state': 'torn'})
        self.assert_ok(self.converge())
        self.assertIsNone(a.store.torn(self.sp, 0x999))

    def test_no_take_below_the_store_levels(self):
        s1 = self.snap('s1')
        syncup = self.r.syncup_cntlr(self.p, 'cn_a')
        syncup['level'] = 'no_thinpool'
        rows = node.Rows()
        S.not_at_level(self.a, syncup, rows)
        self.assertEqual(rows.of(S._obj(names.hex16(s1.id)))[0]['status'], 'pending')
        self.assertIn('no_thinpool', rows[0]['text'])


BSINSPECT = os.path.join(HERE, '..', '..', '..', 'blobstore', 'spdk', 'test', 'lvol', 'dnv',
                         'bsinspect.py')


class Owners(unittest.TestCase):
    """owners.py: the cluster owners of a metadata image."""

    def test_pure(self):
        self.assertEqual(owners.owner_problems({1: [(0, 5), (1, 6)], 2: [(0, 7)]},
                                               {0, 5, 6, 7}, 1), [])
        p = owners.owner_problems({1: [(0, 5)], 2: [(3, 5)]}, {0, 5}, 1)
        self.assertEqual(len(p), 1)
        self.assertIn('cluster 5 mapped 2 times', p[0])
        p = owners.owner_problems({1: [(0, 5)]}, {0, 5, 9}, 1)
        self.assertIn('used but mapped by no blob: [9]', p[0])
        p = owners.owner_problems({1: [(0, 5), (1, 8)]}, {0, 5}, 1)
        self.assertIn('mapped but not marked used: [8]', p[0])
        p = owners.owner_problems({1: [(0, 0)]}, None, 1)
        self.assertIn('metadata cluster', p[0])

    def test_rle(self):
        payload = struct.pack('<IIII', 10, 2, 0, 3) + struct.pack('<II', 20, 1)
        self.assertEqual(owners._rle_clusters(payload), [(0, 10), (1, 11), (5, 20)])

    def test_bsinspect_synthetic_image(self):
        """bsinspect's own synthetic image: blob 1 maps cluster 7 at indexes 0 and 1024 of its
        two extent pages, which the check names; the mask is {0, 7}: one metadata cluster and
        cluster 7."""
        bs = owners.load_bsinspect(BSINSPECT)
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'img')
            bs.build_synthetic(path)
            m = owners.read_maps(path, bs)
            res = owners.check_image(path, bs)
        self.assertEqual((m['clean'], m['md_clusters'], m['mask']), (1, 1, {0, 7}))
        self.assertEqual(m['blobs'][bs.BLOBID_HIGH_BIT | 1]['map'], [(0, 7), (1024, 7)])
        self.assertEqual(m['blobs'][bs.BLOBID_HIGH_BIT | 0]['map'], [])
        self.assertEqual(res['problems'], ['cluster 7 mapped 2 times: blob 0x100000001 index 0, '
                                           'blob 0x100000001 index 1024'])
        self.assertEqual((res['blobs'], res['mapped'], res['used']), (2, 2, 2))


class FlowHelpers(unittest.TestCase):
    """flows_m7's pure helpers: the barrier's journal cut and its replay."""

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

    def test_the_kill_hook_cuts_after_the_kill(self):
        """kill_hook reads the journal once the process is gone: a write that reached the
        origin while the kill was under way (the gate active again at the clone and made
        events) is in the cut, so the next primary's take holding it is not "unexpected"."""
        with tempfile.TemporaryDirectory() as d:
            j = os.path.join(d, 'o.journal')
            with open(j, 'w') as f:
                f.write('I 0 1 1001\nW 0 1 1001\n')

            def kill(w, name):
                with open(j, 'a') as f:
                    f.write('I 8 1 1002\nW 8 1 1002\n')
                return 12.5
            held = {}
            hook = f7.kill_hook(None, 'cn_a', held, {'o': j}, at_slice='s0')
            with mock.patch.object(f7.faults, 'kill', side_effect=kill) as k:
                hook({'event': S.EV['clone'], 'slice': 's1'})       # another slice: nothing
                self.assertEqual((k.call_count, held), (0, {}))
                with self.assertRaises(S.AgentStop):
                    hook({'event': S.EV['clone'], 'slice': 's0'})
            self.assertEqual(held['cut'], {'o': f7.journal_size(j)})
            self.assertEqual((held['fault'], held['event']['slice']), (12.5, 's0'))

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
        td = 'x'
        made = {'event': S.EV['made'], 'v': td, 'gates': []}
        agent = types.SimpleNamespace(timeline=[made])
        tc = types.SimpleNamespace(w=None)
        to = f7.Result(new='cn_b')
        v = types.SimpleNamespace(id=1, name='k1')
        with mock.patch.object(f7.cn, 'agent', return_value=agent), \
                mock.patch.object(f7.names, 'hex16', return_value=td):
            self.assertEqual(f7._take_without_barrier(tc, to, v, 'K1'), made)
            made['gates'] = ['g']
            with self.assertRaises(f7.TestFail):
                f7._take_without_barrier(tc, to, v, 'K1')
            agent.timeline = []
            with self.assertRaises(f7.TestFail):
                f7._take_without_barrier(tc, to, v, 'K1')

    def test_the_barriers_gates(self):
        """Barrier.check_gates: the agent emits snapshot_suspended for a take with no gate too,
        whose t2 is no cut at a barrier."""
        agent = types.SimpleNamespace(hooks={}, timeline=[])
        w = types.SimpleNamespace(agents={'cn_a': agent})
        with mock.patch.object(f7.cn, 'agent', return_value=agent):
            bar = f7.Barrier(w, 'cn_a', {})
        with self.assertRaises(f7.TestFail):
            bar.check_gates(['g'], 'x')                              # no event
        agent.hooks[S.EV['suspended']]({'event': S.EV['suspended'], 'gates': []})
        with self.assertRaises(f7.TestFail):
            bar.check_gates(['g'], 'x')
        agent.hooks[S.EV['suspended']]({'event': S.EV['suspended'], 'gates': ['g']})
        bar.check_gates(['g'], 'x')
        bar.close()
        self.assertEqual(agent.hooks, {})

    def test_the_events_are_kept(self):
        """The agents' snapshot events go to flow.json (snapshot_events), those of an agent object
        replaced by cn.new_agent too when keep() ran before, each once."""
        saved, closers = {}, []
        a1 = types.SimpleNamespace(timeline=[{'event': 'snapshot_suspended', 'v': 'x'},
                                             {'event': 'store_loaded'}])
        agents = {'cn_a': a1, 'dn1': object()}
        w = types.SimpleNamespace(agents=agents, cn_names=lambda: ['cn_a', 'cn_b'],
                                  save_flow=lambda **kv: saved.update(kv),
                                  on_close=lambda fn, desc=None: closers.append(fn))
        ev = f7.Events(w)
        self.assertEqual(len(closers), 1)
        ev.keep()
        self.assertEqual(saved['snapshot_events'], {'cn_a': [{'event': 'snapshot_suspended',
                                                              'v': 'x'}]})
        a1.timeline.append({'event': 'snapshot_taken', 'v': 'x'})
        ev.keep()
        a2 = types.SimpleNamespace(timeline=[{'event': 'snapshot_made', 'v': 'x'}])
        agents['cn_a'] = a2                                         # cn.new_agent
        agents['cn_b'] = types.SimpleNamespace(timeline=[{'event': 'snapshot_gc'}])
        self.assertEqual(closers[0](), [])
        self.assertEqual([e['event'] for e in saved['snapshot_events']['cn_a']],
                         ['snapshot_suspended', 'snapshot_taken', 'snapshot_made'])
        self.assertEqual([e['event'] for e in saved['snapshot_events']['cn_b']],
                         ['snapshot_gc'])
        ev.keep()
        self.assertEqual(len(saved['snapshot_events']['cn_a']), 3)

    def test_the_discard_hits_the_origins_own_copy(self):
        """snapshot_diverge's discard (_discard_frees_nothing, the difference (14)) targets a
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
        class A:
            timeline = [{'event': 'snapshot_made', 'v': 'x'}, {'event': 'term', 'v': 'x'},
                        {'event': 'snapshot_torn', 'v': 'y'}]
        self.assertEqual([e['event'] for e in f7.take_events(A, 'x')], ['snapshot_made'])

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


class RecordRules(unittest.TestCase):
    """model.Record's snapshot rules and the made note's snapshots (node.CnStore)."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'),
                                  creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'])

    def tearDown(self):
        self.tmp.cleanup()

    def made_origin(self, name='o', mib=64):
        v = self.r.add_volume(self.p, name, mib * sz.MiB)
        self.r.report(self.p, 'volume', v.id, self.p.slices[0].id)
        return v

    def test_snapshot_needs_a_created_origin(self):
        o = self.r.add_volume(self.p, 'o', 64 * sz.MiB)
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        self.r.report(self.p, 'volume', o.id, self.p.slices[0].id)
        s = self.r.add_volume(self.p, 's1', 0, snapshot_of='o')
        self.assertEqual((s.size, s.snapshot_of, s.torn), (o.size, o.id, 0))
        self.assertFalse(any(s.created.values()))

    def test_snapshot_size_is_the_origins(self):
        o = self.made_origin()
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's1', 128 * sz.MiB, snapshot_of=o.id)
        self.assertEqual(self.r.add_volume(self.p, 's1', 64 * sz.MiB, snapshot_of=o.id).size,
                         o.size)

    def test_a_clone_destination_is_recorded(self):
        """Decision row 72: a snapshot of a clone's destination that still hydrates is recorded;
        the agent defers its take until the detach (take_blockers)."""
        o = self.made_origin()
        with mock.patch.object(model.Record, 'is_clone_destination', return_value=True):
            s = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        self.assertEqual((s.snapshot_of, s.size), (o.id, o.size))

    def test_snapshot_of_a_snapshot_once_created(self):
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        with self.assertRaises(model.RecordError):
            self.r.add_volume(self.p, 's3', 0, snapshot_of=s1.id)
        self.r.report(self.p, 'snapshot', s1.id)
        self.assertEqual(self.r.add_volume(self.p, 's3', 0, snapshot_of=s1.id).snapshot_of,
                         s1.id)

    def test_origin_kept_while_a_snapshot_is_not_created(self):
        """main's msgSnapshotNotCreated; a snapshot volume goes at any time; an origin goes once
        its snapshots are created."""
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        with self.assertRaises(model.RecordError):
            self.r.remove_volume(self.p, o.id)
        self.r.remove_volume(self.p, s1.id)
        s2 = self.r.add_volume(self.p, 's2', 0, snapshot_of=o.id)
        self.r.report(self.p, 'snapshot', s2.id)
        self.r.remove_volume(self.p, o.id)
        self.assertEqual([v.name for v in self.p.volumes], ['s2'])

    def test_reports(self):
        o = self.made_origin()
        s1 = self.r.add_volume(self.p, 's1', 0, snapshot_of=o.id)
        rev = self.p.revision
        self.r.report(self.p, 'torn', s1.id)
        self.r.report(self.p, 'torn', s1.id)
        self.assertEqual(s1.torn, 2)
        self.r.report(self.p, 'snapshot', s1.id)
        self.assertTrue(model.Record.volume_created(s1))
        self.assertEqual(self.p.revision, rev + 3)
        with self.assertRaises(model.RecordError):
            self.r.report(self.p, 'snapshot', o.id)
        back = model.Record.load(self.r.path)
        bs = back.volume('p1', 's1')
        self.assertEqual((bs.torn, bs.snapshot_of, model.Record.volume_created(bs)),
                         (2, o.id, True))
        vols = {v['name']: v for v in self.r.syncup_cntlr(self.p, 'cn_a')['volumes']}
        self.assertEqual(vols['s1']['snapshot_of'], names.hex16(o.id))

    def test_made_note_snapshots(self):
        st = node.CnStore(os.path.join(self.tmp.name, 'n'), self.r.cluster, 1, 'cn_a')
        st.add_made(5, 'lvols', 'a/c3-x')
        st.add_snapshot_made(5, 7, 3)
        st.add_made(5, 'groups', 'g1')
        self.assertEqual(st.snapshots_made(5), {names.hex16(7): 3})
        self.assertEqual(st.made(5), {'groups': ['g1'], 'stores': [], 'lvols': ['a/c3-x']})
        st.drop_made(5, 'lvols', 'a/c3-x')
        self.assertEqual(st.snapshots_made(5), {names.hex16(7): 3})
        st.add_snapshot_made(5, names.hex16(7), 4)
        self.assertEqual(st.snapshots_made(5), {names.hex16(7): 4})
        st.drop_snapshot_made(5, 7)
        self.assertEqual(st.snapshots_made(5), {})
        self.assertEqual(st.made(5)['groups'], ['g1'])


if __name__ == '__main__':
    unittest.main()
