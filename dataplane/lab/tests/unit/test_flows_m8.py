# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the flows at several slices (stripe/design/DESIGN.md 13.4): the flows'
predictions by the stripe's map (a volume cluster's slice and member cluster, the clusters that
fill one slice, what each discard of lab.discard frees per slice, the spread of host_io's
isolation writes), the teardown pattern with the stripes, a promotion's build order, the ladder
at four slices, the take's calls over several slices, the hidden snapshots read in volume order,
the leg ranges over several slices, lab.status's stripe break at four slices (a stand-in
primary's stripes and gates), lab.auto_grow's
reaction (the slice that crossed the mark is the one grown), and lab.stripe_no_space's write
across a unit end and its error counts. One slice gives what a pool without a stripe gives. No
socket, no SPDK, no device."""

import os
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

from dnvlab import bitmap, flows, flows_m5, flows_m7, flows_m8, model, names  # noqa: E402
from dnvlab import failover as fo  # noqa: E402
from dnvlab import inspect as lin  # noqa: E402
from dnvlab import loads, status, stripes  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
CPB = sz.CLUSTER_SIZE // BLOCK


def pool(slices, unit=None):
    """A model pool of `slices` slices (only what the pure helpers read)."""
    return types.SimpleNamespace(name='p1', slices=[types.SimpleNamespace(id=10 + i, idx=i)
                                                    for i in range(slices)],
                                 stripe_unit=unit or sz.fit_stripe(slices),
                                 cluster_size=sz.CLUSTER_SIZE)


class Placement(unittest.TestCase):
    """Where a volume cluster lands, by the stripe's map (DESIGN 2.2) with the unit one
    cluster."""

    def test_one_slice_is_the_volume_itself(self):
        p = pool(1)
        for vc in (0, 1, 7, 300):
            self.assertEqual(flows.locate_cluster(p, vc), (0, vc))
            self.assertEqual(flows.volume_cluster(p, 0, vc), vc)
        self.assertEqual(flows.slice_clusters(p, 0, 5), [0, 1, 2, 3, 4])
        self.assertEqual(flows.by_slice(p, [3, 1, 3]), {0: {1, 3}})

    def test_four_slices_round_robin(self):
        p = pool(4)
        self.assertEqual([flows.locate_cluster(p, vc) for vc in range(9)],
                         [(0, 0), (1, 0), (2, 0), (3, 0), (0, 1), (1, 1), (2, 1), (3, 1), (0, 2)])
        for vc in range(200):
            i, m = flows.locate_cluster(p, vc)
            self.assertEqual(flows.volume_cluster(p, i, m), vc)
            # the stripe's own byte map agrees for every block of the cluster's first unit
            self.assertEqual(stripes.locate(vc * sz.CLUSTER_SIZE + 4096 * 5, 4, MiB),
                             (i, m * sz.CLUSTER_SIZE + 4096 * 5))
        self.assertEqual(flows.slice_clusters(p, 2, 4), [2, 6, 10, 14])
        self.assertEqual(flows.slice_clusters(p, 3, 2, first=5), [23, 27])
        self.assertEqual(flows.by_slice(p, range(10)), {0: {0, 1, 2}, 1: {0, 1, 2}, 2: {0, 1},
                                                       3: {0, 1}})

    def test_two_slices(self):
        p = pool(2)
        self.assertEqual(flows.slice_clusters(p, 1, 3), [1, 3, 5])
        self.assertEqual(flows.locate_cluster(p, 5), (1, 2))

    def test_a_unit_other_than_the_cluster_is_refused(self):
        with self.assertRaises(ValueError):
            flows.locate_cluster(pool(8), 3)            # FitStripe: 512 KiB at 8 slices
        with self.assertRaises(ValueError):
            flows.check_unit(pool(4, unit=256 * 1024))
        flows.check_unit(pool(1, unit=256 * 1024))     # no stripe at one slice

    def test_the_flows_slice_counts(self):
        """FLOW_SLICES: their volume sizes (multiples of 4 MiB) fit, and the unit is a
        cluster."""
        self.assertEqual(flows.FLOW_SLICES, (1, 2, 4))
        for n in flows.FLOW_SLICES:
            flows.check_unit(pool(n))
            for mib in (16, 64, 96, 128, 192):
                sz.check_volume_size(mib * MiB, n, sz.fit_stripe(n))

    def test_isolation_spread(self):
        """host_io's 16 isolation writes: every slice in turn over several slices, each a new
        member cluster; the single-slice step at one slice."""
        self.assertEqual(flows.spread_step(1), 4)
        for n in (2, 4):
            p = pool(n)
            first = 192 * 2 // 3
            vcs = [first + flows.spread_step(n) * i for i in range(flows.ISOLATION_CLUSTERS)]
            self.assertLess(vcs[-1], 192)
            places = [flows.locate_cluster(p, vc) for vc in vcs]
            self.assertEqual(len(set(places)), len(places))
            per = flows.by_slice(p, vcs)
            self.assertEqual(sorted(len(v) for v in per.values()),
                             [flows.ISOLATION_CLUSTERS // n] * n)
            # consecutive writes change slice
            self.assertTrue(all(a[0] != b[0] for a, b in zip(places, places[1:])))


class Discards(unittest.TestCase):
    """lab.discard's plan and what each discard frees per slice (DESIGN 2.3, 2.4)."""

    def test_one_slice_is_m4s(self):
        p = pool(1)
        written, plan = flows.discard_plan(1)
        self.assertEqual(written, list(range(8)))
        self.assertEqual([(o // BLOCK, n // BLOCK) for _w, o, n in plan],
                         [(0, 4 * CPB), (4 * CPB + 64, 128)])
        steps = flows.discard_expect(p, written, plan)
        self.assertEqual([len(f[0]) for _w, f, _l in steps], [4, 0])
        self.assertEqual(steps[-1][2], {0: {4, 5, 6, 7}})

    def test_four_slices_as_the_design_says(self):
        """An aligned discard of 4 x 1 MiB frees one cluster per slice; one unit short frees on
        slices 0 to 2 only; an aligned 1 MiB one cluster on one slice; 512 KiB nothing."""
        p = pool(4)
        written, plan = flows.discard_plan(4)
        self.assertEqual(flows.by_slice(p, written), {i: {0, 1, 2, 3} for i in range(4)})
        steps = flows.discard_expect(p, written, plan)
        freed = [{i: sorted(v) for i, v in f.items()} for _w, f, _l in steps]
        self.assertEqual(freed[0], {0: [0], 1: [0], 2: [0], 3: [0]})
        self.assertEqual(freed[1], {0: [1], 1: [1], 2: [1], 3: []})
        self.assertEqual(freed[2], {0: [2], 1: [], 2: [], 3: []})
        self.assertEqual(freed[3], {0: [], 1: [], 2: [], 3: []})
        self.assertEqual(steps[-1][2], {0: {3}, 1: {2, 3}, 2: {2, 3}, 3: {1, 2, 3}})
        self.assertEqual([w for w, _o, _n in plan], ['aligned 4 x 1 MiB', 'one unit short',
                                                     'aligned 1 MiB', '512 KiB'])

    def test_two_slices(self):
        p = pool(2)
        written, plan = flows.discard_plan(2)
        steps = flows.discard_expect(p, written, plan)
        self.assertEqual([{i: sorted(v) for i, v in f.items()} for _w, f, _l in steps],
                         [{0: [0], 1: [0]}, {0: [1], 1: []}, {0: [2], 1: []}, {0: [], 1: []}])

    def test_discard_frees_against_brute_force(self):
        """Every range on cluster boundaries and halves in 3 rows of 4 slices: a member
        cluster is freed exactly when all its bytes lie in the range."""
        p = pool(4)
        step = MiB // 2
        for a in range(0, 12 * MiB, step):
            for b in range(a + step, 12 * MiB + 1, step):
                got = flows.discard_frees(p, a, b - a)
                want = {i: set() for i in range(4)}
                for vc in range(12):
                    if a <= vc * MiB and (vc + 1) * MiB <= b:
                        i, m = flows.locate_cluster(p, vc)
                        want[i].add(m)
                self.assertEqual(got, want, (a, b))


class Teardowns(unittest.TestCase):
    def test_the_pattern_with_stripes(self):
        pat = fo.teardown_pattern(True, gates=1, stores=4, concats=4, mirrors=8, ctrlrs=24,
                                  stripes=1)
        # a planned handover's HOLD: the gate suspended with its queue, the stripe, the
        # stores unloaded clean, the mirrors stopped in order
        have = (['dnv_gate_suspend', 'dnv_stripe_delete'] + ['bdev_lvol_unload_lvstore'] * 4
                + ['dnv_concat_delete'] * 4 + ['dnv_mirror_stop'] * 8
                + ['bdev_nvme_detach_controller'] * 24)
        self.assertEqual(fo.match_sequence(have, pat), [])
        # a stripe deleted after the stores, or not at all, does not match
        late = [x for x in have if x != 'dnv_stripe_delete'] + ['dnv_stripe_delete']
        self.assertTrue(fo.match_sequence(late, pat))
        self.assertTrue(fo.match_sequence([x for x in have if x != 'dnv_stripe_delete'], pat))
        # one slice: the pattern without stripes
        self.assertEqual(fo.teardown_pattern(True), fo.teardown_pattern(True, stripes=0))

    def test_slice_counts(self):
        p = types.SimpleNamespace(slices=[1, 2, 3, 4], volumes=[
            types.SimpleNamespace(created={'a': True, 'b': True}),
            types.SimpleNamespace(created={'a': True, 'b': False})])
        self.assertEqual(flows_m5.slice_counts(p), {'stores': 4, 'concats': 4, 'stripes': 1})
        p.slices = [1]
        self.assertEqual(flows_m5.slice_counts(p), {'stores': 1, 'concats': 1, 'stripes': 0})


class BuildOrder(unittest.TestCase):
    """A promotion over several slices: every store, then the stripes, then the gates."""

    def ev(self, *names_):
        return [{'sp': 'p', 'event': e, 'stripe': s} for e, s in names_]

    def test_order(self):
        good = self.ev(('store_loaded', None), ('store_loaded', None), ('token0', None),
                       ('stripe_created', 's1'), ('stripe_created', 's2'),
                       ('gates_attached', None), ('stripe_created', 's3'))
        self.assertEqual(fo.build_order_problems(good, 'p', 2, ['s1', 's2']), [])
        early = self.ev(('store_loaded', None), ('stripe_created', 's1'),
                        ('store_loaded', None), ('gates_attached', None))
        self.assertIn('before the last store loaded',
                      fo.build_order_problems(early, 'p', 2, ['s1'])[0])
        late = self.ev(('store_loaded', None), ('store_loaded', None), ('gates_attached', None),
                       ('stripe_created', 's1'))
        self.assertIn('not made before the gates attached',
                      fo.build_order_problems(late, 'p', 2, ['s1'])[0])
        short = self.ev(('store_loaded', None), ('stripe_created', 's1'),
                        ('gates_attached', None))
        self.assertIn('want 2', fo.build_order_problems(short, 'p', 2, ['s1'])[0])
        self.assertTrue(fo.build_order_problems([], 'p', 2, ['s1']))
        # a pool that serves no namespace: no gate to attach, every store loaded
        bare = self.ev(('store_loaded', None), ('store_loaded', None))
        self.assertEqual(fo.build_order_problems(bare, 'p', 2, []), [])
        self.assertTrue(fo.build_order_problems(bare[:1], 'p', 2, []))
        other = [dict(e, sp='q') for e in good]
        self.assertTrue(fo.build_order_problems(other, 'p', 2, ['s1']))


class LadderAtFourSlices(unittest.TestCase):
    def test_counts(self):
        rw = flows_m5.ladder_expect('readwrite', 8, 24, 1, 4)
        self.assertEqual({k: rw['primary'][k] for k in ('mirrors', 'concats', 'stores', 'lvols',
                                                         'stripes', 'ctrlrs')},
                         {'mirrors': 8, 'concats': 4, 'stores': 4, 'lvols': 4, 'stripes': 1,
                          'ctrlrs': 24})
        nt = flows_m5.ladder_expect('no_thinpool', 8, 24, 1, 4)
        self.assertEqual((nt['primary']['stripes'], nt['primary']['stores'],
                          nt['primary']['mirrors']), (0, 0, 8))
        self.assertEqual(rw['standby']['stripes'], 0)
        one = flows_m5.ladder_expect('readwrite')
        self.assertEqual((one['primary']['stripes'], one['primary']['concats'],
                          one['primary']['lvols']), (0, 1, 1))


class Takes(unittest.TestCase):
    def test_take_counts(self):
        calls = ['suspend', 'snapshot', 'snapshot', 'snapshot', 'snapshot', 'get', 'resume',
                 'clone', 'clone', 'clone', 'clone']
        self.assertEqual(flows_m7.take_count_problems(calls, 4), [])
        self.assertEqual(flows_m7.in_order(calls, 'suspend', 'snapshot', 'get', 'resume',
                                           'clone'), [])
        self.assertTrue(flows_m7.take_count_problems(calls[:4] + calls[5:], 4))
        two = ['suspend', 'snapshot'] + calls[1:]
        self.assertTrue(flows_m7.take_count_problems(two, 4))   # a second suspend
        self.assertEqual(flows_m7.take_count_problems(['suspend'], 1), [])
        # the gets of the agent's own reads (after the suspend, after the resume) do not count
        real = ['suspend', 'get', 'snapshot', 'snapshot', 'snapshot', 'snapshot', 'get',
                'resume', 'get', 'clone', 'clone', 'clone', 'clone']
        self.assertEqual(flows_m7.take_count_problems(real, 4), [])

    def test_one_barrier_across_the_slices(self):
        """Slices 1 to 3 snapshotted after the resume (outside the barrier), or a clone before
        it: the counts and in_order's first-of-each order pass, the take's check does not."""
        late = ['suspend', 'snapshot', 'get', 'resume', 'snapshot', 'snapshot', 'snapshot',
                'clone', 'clone', 'clone', 'clone']
        self.assertEqual(flows_m7.in_order(late, 'suspend', 'snapshot', 'get', 'resume',
                                           'clone'), [])
        probs = flows_m7.take_count_problems(late, 4)
        self.assertEqual(len(probs), 3, probs)
        self.assertTrue(all('outside the barrier' in x for x in probs), probs)
        early = ['snapshot', 'suspend', 'snapshot', 'snapshot', 'snapshot', 'get', 'resume',
                 'clone', 'clone', 'clone', 'clone']
        self.assertIn('snapshot 1 of 4 at call 0', flows_m7.take_count_problems(early, 4)[0])
        clone = ['suspend', 'snapshot', 'snapshot', 'snapshot', 'snapshot', 'clone', 'get',
                 'resume', 'clone', 'clone', 'clone']
        self.assertEqual(flows_m7.in_order(clone, 'suspend', 'snapshot', 'get', 'resume',
                                           'clone'), [])
        self.assertEqual(flows_m7.take_count_problems(clone, 4),
                         ['clone 1 of 4 at call 5, before the resume at 7'])

    def test_hidden_image_in_volume_order(self):
        """The hidden snapshots of four slices read raw and decoded by the volume LBA the
        stripe's map gives each block: the volume's image, whatever the order of the reads."""
        n = 4 * 256 * 2                 # two rows of 1 MiB units, 4 KiB blocks
        seed = 77

        def block(x):
            return loads.pattern_block(x, seed) if x % 3 else bytes(BLOCK)
        p = pool(4)
        p.slices = [types.SimpleNamespace(id=10 + i, idx=i) for i in range(4)]
        w = types.SimpleNamespace(record=types.SimpleNamespace(pool=lambda _p: p))
        cbs = ['lvs%d/cb-9' % i for i in range(4)]

        def read_raw(cl, bdev, m0, k):
            i = cbs.index(bdev)
            return b''.join(block(stripes.stripe_block(i, m0 + j, 4, 256)) for j in range(k))
        v = types.SimpleNamespace(id=9, name='s1')
        with mock.patch.object(flows_m7.flows, 'clients', return_value=lambda name: None), \
                mock.patch.object(flows_m7.flows, 'prim_name', return_value='cn_a'), \
                mock.patch.object(flows_m7.flows, 'close_bdev'), \
                mock.patch.object(flows_m7, 'slice_aliases',
                                  return_value=[('c3', cb) for cb in cbs]), \
                mock.patch.object(flows_m7.sbdecode, 'read_raw', side_effect=read_raw):
            img = flows_m7.hidden_image(w, 'p1', v, n, raw_lbas=[5, 300, 2047])
        self.assertEqual(img['runs'], [(x, seed if x % 3 else 0) for x in range(n)])
        self.assertEqual(img['raw'], {x: block(x) for x in (5, 300, 2047)})


class LegRangesOverSlices(unittest.TestCase):
    def test_per_slice_is_the_union_of_each_slice(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        p = r.create_pool('p1', ['cn_a', 'cn_b'], slices=2)
        w = types.SimpleNamespace(record=r)
        cid = r.cn('cn_a').id
        sizes = r.sizes(p)
        lays = []
        for s in p.slices:
            mems = [names.group_mirror(r.cluster, cid, p.id, g.id) for g in s.groups()]
            lays.append([bitmap.Member(k, b, off, size, 'present') for k, (b, (off, size))
                         in enumerate(zip(mems, sizes.member_offsets(len(s.data_groups))))])
        md = p.md_size // p.cluster_size
        k0, k1 = [md, md + 1, md + 5], [md + 2]
        both = lin.leg_ranges(w, p, cn_name='cn_a', per_slice=[(k0, lays[0], ()),
                                                               (k1, lays[1], [md + 9])])
        one0 = lin.leg_ranges(w, p, k0, lays[0], cn_name='cn_a')
        one1 = lin.leg_ranges(w, p, k1, lays[1], cn_name='cn_a', extra=[md + 9])
        for lid in both:
            self.assertEqual(both[lid], sorted(set(one0[lid]) | set(one1[lid]),
                                               key=both[lid].index), lid)
        data = [lg.id for s, g, lg in r.legs(p) if g.kind == model.DATA]
        self.assertTrue(all(any(x.label.startswith('c') for x in both[lid]) for lid in data))
        # one slice: the single-slice arguments give what per_slice of one does
        self.assertEqual(lin.leg_ranges(w, p, k0, lays[0], cn_name='cn_a', extra=[md + 7]),
                         lin.leg_ranges(w, p, cn_name='cn_a',
                                        per_slice=[(k0, lays[0], [md + 7])]))


class _Primary:
    """The primary's stripes and gates as dnv_stripe_get and dnv_gate_get answer them, changed
    by the calls the flow makes (its client) and by repair() (what the CN agent's converge
    does: the stripe made again, same name, UUID and members; the gate resumed on it)."""

    def __init__(self, r, p, v, ns, cn='cn_a'):
        c, cid = r.cluster, r.cn(cn).id
        self.sname = names.stripe(c, cid, p.id, v.id)
        self.gname = names.ns_gate(c, cid, p.id, ns.id)
        self.stripe = {'name': self.sname, 'state': 'online', 'unit': p.stripe_unit,
                       'size': v.size, 'uuid': names.stripe_uuid(c, p.id, v.id),
                       'members': [{'index': i, 'state': 'present',
                                    'bdev': names.volume_alias(c, p.id, s.id, v.id)}
                                   for i, s in enumerate(p.slices)]}
        self.gate = {'name': self.gname, 'state': 'active', 'mode': {'mode': 'pass'},
                     'base': {'name': self.sname}, 'num_blocks': v.size // BLOCK,
                     'uuid': ns.uuid, 'queued': 0, 'lease': {}}
        self.stripes = {self.sname: dict(self.stripe)}
        self.gates = {self.gname: dict(self.gate)}
        self.writes = []

    def call(self, method, params=None):
        if method == 'dnv_stripe_get':
            return [dict(x) for x in self.stripes.values()]
        if method == 'dnv_gate_get':
            return [dict(x) for x in self.gates.values()]
        return []

    def close(self):
        pass

    def dnv_gate_suspend(self, name, timeout_ms, action, nvme_sct=None, nvme_sc=None):
        self.writes.append('dnv_gate_suspend')
        g = self.gates[name]
        g.update(state='suspended', closed_base=g['base'], base=None, hold={'action': action})

    def dnv_stripe_delete(self, name):
        self.writes.append('dnv_stripe_delete')
        del self.stripes[name]

    def repair(self):
        self.writes += ['dnv_stripe_create', 'dnv_gate_resume']
        self.stripes[self.sname] = dict(self.stripe)
        self.gates[self.gname] = dict(self.gate)


class _Empty:
    def call(self, method, params=None):
        return []

    def close(self):
        pass


class _World:
    def __init__(self, r, prim, name='cn_a'):
        self.record, self.prim, self.name = r, prim, name

    def alive(self, name):
        return True

    def client(self, name, actor=None):
        return self.prim if name == self.name else _Empty()


class StatusMissingStripe(unittest.TestCase):
    """lab.status's sixth break over several slices, flows.missing_stripe at four slices: the
    primary's gate suspended with the fail action (its base closed) and the volume's stripe
    deleted; "pool sound" names the stripe missing and the gate's base not the stripe, as the
    flow's needles say; the repair makes the stripe again and resumes the gate on it, and the
    pool is sound again. Only the CNs' stripe and gate problems are read here."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = self.r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        p = self.p = r.create_pool('p1', ['cn_a', 'cn_b'], slices=4)
        v = r.add_volume(p, 'v1', 64 * MiB)
        for x in p.slices:
            r.report(p, 'volume', v.id, x.id)
        ss = r.add_subsystem(p, hosts=[names.KERNEL_HOST_NQN])
        self.ns = r.add_namespace(p, ss, v)
        self.prim = _Primary(r, p, v, self.ns)
        self.w = _World(r, self.prim)
        self.real = status.pool_sound

    def cn_problems(self, w_, pool):
        return [x for x in self.real(w_, pool)
                if x.startswith('cn_a') and ('stripe' in x or 'gate of' in x)]

    def test_named_and_repaired(self):
        exp = flows.exp_of(self.w, self.p, self.ns)
        self.assertEqual((exp.stripes['cn_a'], exp.gates['cn_a'], exp.volume),
                         (self.prim.sname, self.prim.gname, 'v1'))
        self.assertEqual(self.cn_problems(self.w, self.p), [])
        with mock.patch.object(flows.lstatus, 'pool_sound', self.cn_problems):
            out = flows.missing_stripe(self.w, self.p, exp, self.prim, self.prim.repair)
        self.assertEqual(out['named'], ['cn_a: stripe of volume v1: missing'])
        self.assertEqual(out['also_named'], ['cn_a: gate of namespace %d: base None, want the '
                                             'stripe %s' % (self.ns.idx, self.prim.sname)])
        self.assertEqual(self.prim.writes, ['dnv_gate_suspend', 'dnv_stripe_delete',
                                            'dnv_stripe_create', 'dnv_gate_resume'])
        self.assertEqual(self.cn_problems(self.w, self.p), [])

    def test_a_needle_not_named_fails(self):
        """The check is live: a break the predicate does not name fails the flow."""
        exp = flows.exp_of(self.w, self.p, self.ns)
        with mock.patch.object(flows.lstatus, 'pool_sound', lambda w_, pool: []):
            with self.assertRaises(common.TestFail):
                flows.missing_stripe(self.w, self.p, exp, self.prim, lambda: None)


class GrowReaction(unittest.TestCase):
    """lab.auto_grow's reaction over several slices: the slice that crossed the mark is the one
    grown (grow_slice gets its index), one slice of a pool per pass; each phase grows every
    slice once, and at the pool's limit each slice gets its refusal and nothing grows. The
    record is the lab's; the primary's store usage (flows.store_usage: its typed StoreInfo) and
    grow_slice are stand-ins: a phase's load puts a slice past the mark while it has the phase's
    number of data groups (the range of AUTO_GROW_ENDS), and grow_slice appends the record's
    data group."""

    def world(self, slices):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        p = r.create_pool('p1', ['cn_a', 'cn_b'], slices=slices,
                          max_data_groups=flows.AUTO_GROW_GROUPS)
        return types.SimpleNamespace(record=r), p

    def phases(self, slices):
        """[(phase, [slices grown per pass], the last pass's rows)] of AUTO_GROW_GROUPS
        phases, slices + 1 passes each."""
        w, p = self.world(slices)
        r = w.record
        phase = [0]

        def store_usage(w_, pool_):
            # a slice past the mark while it has the phase's number of data groups
            q = r.pool(pool_)
            return [{'store': names.slice_store(r.cluster, q.id, s.id), 'slice': s.id,
                     'idx': s.idx, 'used_pct': 60.0 if len(s.data_groups) == phase[0] else 10.0,
                     'md_used_pct': 1.0, 'used_md_pages': 1, 'total_md_pages': 100}
                    for s in q.slices]

        def grow_slice(w_, pool_, timeout=120.0, slc=0):
            r.add_data_group(pool_, pool_.slices[slc].id)
            return flows.Result(slice=slc)
        out = []
        with mock.patch.object(flows, 'store_usage', side_effect=store_usage), \
                mock.patch.object(flows, 'grow_slice', side_effect=grow_slice):
            for k in range(1, flows.AUTO_GROW_GROUPS + 1):
                phase[0] = k
                got, rows = [], None
                for _ in range(slices + 1):
                    grown, rows = flows.grow_reaction(w)
                    got.append([g.slice for g in grown])
                out.append((k, got, rows))
        return r, r.pool(p.id), out

    def test_each_slice_grows_in_turn(self):
        for n in (1, 2, 4):
            r, p, out = self.phases(n)
            for k, got, rows in out:
                limit = [x['object'] for x in rows if 'the pool\'s limit' in x['text']]
                if k < flows.AUTO_GROW_GROUPS:
                    # every slice once, in slice order, one per pass; then nothing
                    self.assertEqual(got, [[i] for i in range(n)] + [[]], (n, k))
                    self.assertEqual(limit, [], (n, k))
                else:
                    # at the limit: nothing grows, each slice refused by its own store
                    self.assertEqual(got, [[]] * (n + 1), (n, k))
                    self.assertEqual(sorted(limit), sorted(
                        names.slice_store(r.cluster, p.id, s.id) for s in p.slices), (n, k))
            self.assertEqual([len(s.data_groups) for s in p.slices],
                             [flows.AUTO_GROW_GROUPS] * n)


class CnIoAcrossAHandover(unittest.TestCase):
    """lab.snapshot_delete_order's CnIo (single IOs on the primary CN, no gate): over several
    slices the volume's bdev there is its stripe, whose name holds the primary's CN id, so after
    the tree round's planned handover the IOs and the verify go to the new primary's stripe; at
    one slice the bdev is the volume's lvol in slice 0, the same on every CN."""

    def world(self, slices):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        p = r.create_pool('p1', ['cn_a', 'cn_b'], slices=slices)
        v = r.add_volume(p, 'o0', 4 * slices * MiB)
        return types.SimpleNamespace(record=r, dir=tmp.name), p, v

    def verified(self, w, p, v):
        """(the CN, the bdev) of a verify of CnIo, before and after the pool's promotion of
        cn_b."""
        io = flows_m7.CnIo(w, p, v, os.path.join(w.dir, 'o.journal'))
        seen = []

        def verify_on_cn(w_, cn_name, bdev, *_a, **_k):
            seen.append((cn_name, bdev))
            return {'checked': 0}
        with mock.patch.object(flows_m7, 'verify_on_cn', side_effect=verify_on_cn):
            io.verify()
            w.record.promote(p, 'cn_b')
            io.verify()
        return seen

    def test_four_slices(self):
        w, p, v = self.world(4)
        c = w.record.cluster
        self.assertEqual(self.verified(w, p, v), [
            ('cn_a', names.stripe(c, w.record.cn('cn_a').id, p.id, v.id)),
            ('cn_b', names.stripe(c, w.record.cn('cn_b').id, p.id, v.id))])

    def test_one_slice(self):
        w, p, v = self.world(1)
        lvol = names.volume_alias(w.record.cluster, p.id, p.slices[0].id, v.id)
        self.assertEqual(self.verified(w, p, v), [('cn_a', lvol), ('cn_b', lvol)])


class StripeNoSpace(unittest.TestCase):
    def test_cross_write(self):
        """The 128 KiB write: its first half is the last 64 KiB of member 2's unit in the row,
        its second the first 64 KiB of member 3's unit in the same row."""
        p = pool(4)
        lba, n = flows_m8.cross_write(p, 7)
        self.assertEqual(n * BLOCK, 128 * 1024)
        first = stripes.locate(lba * BLOCK, 4, MiB)
        last = stripes.locate((lba + n - 1) * BLOCK, 4, MiB)
        self.assertEqual(first, (2, 7 * MiB + MiB - 64 * 1024))
        self.assertEqual(last, (3, 7 * MiB + 64 * 1024 - BLOCK))
        with self.assertRaises(common.TestFail):
            flows_m8.cross_write(p, 7, full=3)

    def test_error_counts(self):
        st0 = {'members': [{'index': i, 'errors': 0, 'refused': 0, 'last_error': None}
                           for i in range(4)]}
        ce = {'status': 'nvme_error', 'nvme_sct': 0, 'nvme_sc': 0x81}
        st1 = {'members': [dict(m) for m in st0['members']]}
        st1['members'][2].update(errors=2, last_error=ce)
        e0, e1 = flows_m8.member_errors(st0), flows_m8.member_errors(st1)
        self.assertEqual(flows_m8.error_problems(e0, e1), [])
        bad = flows_m8.member_errors({'members': [dict(m) for m in st1['members']]})
        bad[3] = (1, 0, ce)
        self.assertIn('member 3: errors 0 -> 1', flows_m8.error_problems(e0, bad)[0])
        bad = dict(e1)
        bad[1] = (0, 1, None)
        self.assertIn('refused', flows_m8.error_problems(e0, bad)[0])
        self.assertIn('want more', flows_m8.error_problems(e0, e0)[0])
        other = dict(e1)
        other[2] = (2, 0, {'status': 'failed'})
        self.assertIn('want NVMe 0/0x81', flows_m8.error_problems(e0, other)[0])

    def test_world_needs(self):
        self.assertEqual(flows_m8.stripe_no_space.world_needs, {'slices': 4})
        self.assertEqual(flows_m8.NO_SPACE_SLICES, 4)
        sz.check_volume_size(4 * flows_m8.NO_SPACE_DATA_MIB * 4 * MiB, 4, sz.fit_stripe(4))


if __name__ == '__main__':
    unittest.main()
