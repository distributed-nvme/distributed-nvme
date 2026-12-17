# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the CN agent at several slices (stripe/design/DESIGN.md 11 and 13.4) against
test_cn's pretend CN target, whose dnv_stripe calls take the module's parameters and refusals
(stripe/module/dnv_stripe_rpc.c, dnv_stripe.c): a volume over four slices on its stripe (made,
adopted, never adopted or healed when it differs), the gate's base, the teardown order (gates,
stripes, lvols, stores) in a volume delete, the sweep, a release, the deposed teardowns (a
stripe a gate kept is the old stack: nothing is built under a new term, or as a standby, before
it goes) and the teardown ladder's no_thinpool rung; the fence once per DN and pass; a
takeover's order (every store, the stripes, the gates); a slice re-stacked under its stripes;
the snapshots at four slices (one barrier, a snapshot per slice, the snapshot volume a stripe
over its clones, a take torn between slices, a gate on the origin's stripe in the barrier). At
one slice no dnv_stripe call is ever sent. No socket, no SPDK."""

import errno
import os
import sys
import threading
import time
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

from dnvlab import cn, names, rpc, snapshots, status, stripes  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402
import test_cn as tcn  # noqa: E402  (its classes are used by attribute: none is collected here)
import test_snapshots as tsn  # noqa: E402

E = dnv_rpc.RpcError
S = snapshots
MiB = sz.MiB
SLICES = 4


def stripe_calls(f, mark=0):
    return [(m, p) for m, p in f.calls[mark:] if m.startswith('dnv_stripe')]


class Base4(tcn.Base):
    """test_cn's world with pool p1 over four slices."""

    def setUp(self):
        tcn.Base.setUp(self)
        self.r.delete_pool(self.p)
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'], slices=SLICES)
        self.r.provision_all(self.p)

    def n4(self, cn_name, td=None):
        c, p = self.r.cluster, self.p
        cid = self.r.cn(cn_name).id
        td = (td if td is not None else self.vol).id
        return {
            'stores': [names.slice_store(c, p.id, s.id) for s in p.slices],
            'concats': [names.slice_concat(c, cid, p.id, s.id) for s in p.slices],
            'lvols': [names.volume_alias(c, p.id, s.id, td) for s in p.slices],
            'stripe': names.stripe(c, cid, p.id, td),
            'uuid': names.stripe_uuid(c, p.id, td)}

    def gate(self, cn_name='cn_a', ns=None):
        return names.ns_gate(self.r.cluster, self.r.cn(cn_name).id, self.p.id, (ns or self.ns).id)

    def writes(self, f, mark=0):
        return [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]


class BringUp(Base4):
    def test_a_volume_on_its_stripe(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        st = f.stripes[n['stripe']]
        # members: the volume's lvols in slice-index order; the pool's unit; the record's UUID
        self.assertEqual([m['bdev'] for m in st['members']], n['lvols'])
        self.assertEqual([s.idx for s in self.p.slices], [0, 1, 2, 3])
        self.assertEqual((st['unit'], st['size'], st['uuid']), (MiB, self.vol.size, n['uuid']))
        self.assertEqual([m['size'] for m in st['members']], [self.vol.size // SLICES] * SLICES)
        create = [p for m, p in stripe_calls(f) if m == 'dnv_stripe_create']
        self.assertEqual(create, [{'name': n['stripe'], 'members': n['lvols'], 'unit': MiB,
                                   'uuid': n['uuid']}])
        # the gate's base is the stripe
        g = f.gates[self.gate()]
        self.assertEqual((g['state'], g['base']['name']), ('active', n['stripe']))
        self.assertEqual(g['num_blocks'], self.vol.size // 4096)
        # every store, then the lvols, then the stripe, then the gate
        w = self.writes(f)
        first = {m: w.index(m) for m in reversed(w)}
        last = {m: i for i, m in enumerate(w)}
        self.assertEqual(w.count('bdev_lvol_create_lvstore'), SLICES)
        self.assertEqual(w.count('bdev_lvol_create'), SLICES)
        self.assertLess(last['bdev_lvol_create_lvstore'], first['bdev_lvol_create'])
        self.assertLess(last['bdev_lvol_create'], first['dnv_stripe_create'])
        self.assertLess(first['dnv_stripe_create'], first['dnv_gate_attach'])
        ev = [e['event'] for e in a.timeline]
        self.assertLess(ev.index('stripe_created'), ev.index('gates_attached'))
        self.assertTrue(all(self.vol.created.values()))
        # nothing to do: reads only (dnv_stripe_get is one)
        mark = len(f.calls)
        self.assert_ok(a.converge())
        self.assertEqual(self.writes(f, mark), [])
        self.assertIn(('dnv_stripe_get', {'name': n['stripe']}), f.calls[mark:])
        st = a.status()[names.hex16(self.p.id)]
        self.assertEqual(st['stripes'][n['stripe']]['members'],
                         [(x, 'present') for x in n['lvols']])
        self.assertEqual(len(st['stores']), SLICES)
        self.assertEqual(sorted(a.io_counters(self.p.id)['stripes']), [n['stripe']])

    def test_adopted_by_a_new_agent(self):
        self.up()
        f = self.fakes['cn_a']
        b = self.agent('cn_a')
        mark = len(f.calls)
        rows = b.converge()
        self.assert_ok(rows)
        self.assertEqual(self.writes(f, mark), [])
        self.assertIn('present', rows.of(self.n4('cn_a')['stripe'])[-1]['text'])

    def test_a_stripe_that_differs_is_not_adopted(self):
        """DESIGN 15, point 13: another unit (or order) under the lab's name is an error row;
        nothing is deleted, the gate gets no base."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        g = f.gates[self.gate()]
        g['state'], g['base'] = 'no_base', None              # its gate gone by hand
        f.m_dnv_stripe_delete(n['stripe'])
        f.m_dnv_stripe_create(n['stripe'], list(reversed(n['lvols'])), unit=512 * 1024)
        mark = len(f.calls)
        rows = a.converge()
        bad = rows.of(n['stripe'])[-1]
        self.assertEqual(bad['status'], 'error')
        self.assertIn('not adopted, nothing deleted', bad['text'])
        self.assertIn('unit 524288', bad['text'])
        self.assertIn('members', bad['text'])
        self.assertEqual(rows.of(self.gate())[-1]['status'], 'pending')
        self.assertEqual(self.writes(f, mark), [])
        self.assertEqual(f.stripes[n['stripe']]['unit'], 512 * 1024)

    def test_a_closed_member_is_not_healed(self):
        """A store unloaded and loaded again under a live stripe (by hand): the stripe keeps
        a closed member (a hole); the converge names it and leaves it (DESIGN 15, point 13)."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        f.m_bdev_lvol_unload_lvstore(n['stores'][2])
        f.m_bdev_lvol_load_lvstore(n['concats'][2])
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['present', 'present', 'closed', 'present'])
        mark = len(f.calls)
        rows = a.converge()
        bad = rows.of(n['stripe'])[-1]
        self.assertEqual(bad['status'], 'error')
        self.assertIn('member 2 (%s) closed' % n['lvols'][2], bad['text'])
        self.assertNotIn('dnv_stripe_delete', self.writes(f, mark))

    def test_no_unit_in_the_syncup(self):
        self.vol, self.ss, self.ns = self.volume()
        a = self.agent('cn_a')
        self.sync(a, 'cn_a')
        s = self.r.syncup_cntlr(self.p, 'cn_a')
        del s['stripe_unit']
        s['revision'] += 1
        a.apply_cntlr(s)
        rows = a.converge()
        n = self.n4('cn_a')
        self.assertEqual(rows.of(n['stripe'])[-1]['status'], 'error')
        self.assertIn('no stripe unit', rows.of(n['stripe'])[-1]['text'])
        self.assertEqual(self.fakes['cn_a'].stripes, {})

    def test_a_refused_create(self):
        self.vol, self.ss, self.ns = self.volume()
        a = self.agent('cn_a')
        self.sync(a, 'cn_a')
        f = self.fakes['cn_a']
        f.fail['dnv_stripe_create'] = E(-errno.ENOMEM, 'out of memory')
        rows = a.converge()
        n = self.n4('cn_a')
        self.assertEqual(rows.of(n['stripe'])[-1]['status'], 'error')
        self.assertEqual(rows.of(self.gate())[-1]['status'], 'pending')
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[self.gate()]['base']['name'], n['stripe'])

    def test_wanted_objects(self):
        self.vol, self.ss, self.ns = self.volume()
        c = self.r.cluster
        w = cn.wanted_objects(c, self.r.cn('cn_a').id, self.r.syncup_cntlr(self.p, 'cn_a'))
        self.assertEqual(w['stripes'], {self.n4('cn_a')['stripe']})
        self.assertEqual(len(w['lvols']), SLICES)
        self.assertEqual(len(w['stores']), SLICES)
        wb = cn.wanted_objects(c, self.r.cn('cn_b').id, self.r.syncup_cntlr(self.p, 'cn_b'))
        self.assertEqual(wb['stripes'], set())
        self.r.set_level(self.p, 'no_thinpool')
        w2 = cn.wanted_objects(c, self.r.cn('cn_a').id, self.r.syncup_cntlr(self.p, 'cn_a'))
        self.assertEqual(w2['stripes'], set())
        self.assertEqual(cn.KINDS[:3], ('gates', 'stripes', 'lvols'))


class Fences(Base4):
    """Step 5 over several slices: one fence call per DN holding legs of the pool and pass, for
    the DN's first provisioned leg; every leg on that DN takes the DN's answer (the DN fences
    every leg subsystem of the pool it lists in that one call). At one slice the calls stay one
    per leg (test_cn.Primary.test_bring_up counts them)."""

    def setUp(self):
        Base4.setUp(self)
        self.answer = {}        # DN id (16 hex digits) -> the confirmation time it answers
        self.refuse = set()     # DN ids (16 hex digits) whose fence raises

    def fence(self, dn_node, leg, term, new_host, old_host):
        self.fences.append((dn_node, leg, term, new_host, old_host))
        if dn_node in self.refuse:
            raise RuntimeError('the fence is held by the test')
        return self.answer.get(dn_node, time.monotonic())

    def legs_by_dn(self):
        out = {}
        for _s, _g, lg in self.r.legs(self.p):
            out.setdefault(names.hex16(lg.side.dn), []).append(names.hex16(lg.id))
        return out

    def test_one_call_per_dn(self):
        by_dn = self.legs_by_dn()
        self.assertEqual(len(by_dn), 3)
        self.assertTrue(all(len(x) == 2 * SLICES for x in by_dn.values()))     # 8 legs a DN
        for k, d in enumerate(sorted(by_dn)):
            self.answer[d] = 1000.0 + k
        a = self.up()
        # one call per DN, for its first leg in the pool's order; term 1, this cntlr's host
        self.assertEqual(sorted((x[0], x[1]) for x in self.fences),
                         sorted((d, legs[0]) for d, legs in by_dn.items()))
        self.assertEqual({(x[2], x[3]) for x in self.fences},
                         {(1, self.r.host_nqn(self.p, 'cn_a'))})
        # every leg confirmed with its DN's answer, and attached
        for d, legs in by_dn.items():
            for lid in legs:
                rs = a.rows.of('leg %s fence' % lid)
                self.assertEqual([r['status'] for r in rs], ['ok'], rs)
                self.assertIn('confirmed by dn %s for term 1' % d, rs[0]['text'])
        ev = [e for e in a.timeline if e['event'] == 'fence_confirmed']
        self.assertEqual((ev[0]['legs'], ev[0]['all'], ev[0]['last']),
                         (3 * 2 * SLICES, True, 1002.0))
        self.assertEqual(len(self.fakes['cn_a'].ctrlrs), 3 * 2 * SLICES)
        # every pass fences again, once per DN
        del self.fences[:]
        self.assert_ok(a.converge())
        self.assertEqual(len(self.fences), 3)

    def test_a_dn_that_does_not_confirm(self):
        """P-63 per DN: one call to the DN whose fence fails, each of its legs an error row and
        not attached, the other DNs' legs attached; once the DN confirms, the stack is built."""
        by_dn = self.legs_by_dn()
        held = sorted(by_dn)[2]
        self.refuse.add(held)
        self.vol, self.ss, self.ns = self.volume()
        a = self.agent('cn_a')
        self.sync(a, 'cn_a')
        rows = a.converge()
        self.assertEqual([x[0] for x in self.fences].count(held), 1)
        self.assertEqual(len(self.fences), 3)
        for lid in by_dn[held]:
            r = rows.of('leg %s fence' % lid)[-1]
            self.assertEqual(r['status'], 'error')
            self.assertIn('dn %s: ' % held, r['text'])
            self.assertIn('held by the test', r['text'])
        bad = [x for x in rows.problems() if x['object'].endswith(' fence')]
        self.assertEqual(sorted(x['object'] for x in bad),
                         sorted('leg %s fence' % lid for lid in by_dn[held]))
        f = self.fakes['cn_a']
        c, cid = self.r.cluster, self.r.cn('cn_a').id
        self.assertEqual(sorted(f.ctrlrs), sorted(
            names.leg_ctrlr(c, cid, self.p.id, lg.id) for _s, _g, lg in self.r.legs(self.p)
            if names.hex16(lg.side.dn) != held))
        self.assertFalse([e for e in a.timeline if e['event'] == 'fence_confirmed' and e['all']])
        # released: every leg confirmed and the stack built
        self.refuse.clear()
        self.assert_ok(a.converge())
        self.assertEqual(len(f.ctrlrs), 3 * 2 * SLICES)


class Parallel(Base4):
    """The parallel option (the World's agents): over several slices the fences at the DNs,
    the leg attaches and steps 7 to 10 of every slice overlap their calls, each helper over a
    twin of the agent's client; the bookkeeping runs one helper at a time. The result is the
    serial pass's; at one slice the option changes nothing."""

    def setUp(self):
        Base4.setUp(self)
        self.twins = []
        self.held = {}
        orig = rpc.RecordingClient.twin
        tw = self.twins

        def twin(client, unlock=None):
            t = orig(client, unlock)
            t.fake = client.fake
            tw.append(t)
            return t
        mu = threading.Lock()
        count_mu = threading.Lock()
        handle = tcn.FakeTarget.handle
        held = self.held

        def locked(fake, method, params):
            # two calls of a held method must be in flight at once, or the first one fails:
            # what proves that the calls overlap
            b = held.get(method)
            wait = False
            if b is not None:
                with count_mu:
                    wait = b['n'] < 2
                    b['n'] += int(wait)
            if wait:
                b['barrier'].wait()
            with mu:
                return handle(fake, method, params)
        self.p_twin = mock.patch.object(rpc.RecordingClient, 'twin', twin)
        self.p_handle = mock.patch.object(tcn.FakeTarget, 'handle', locked)
        self.p_twin.start()
        self.p_handle.start()

    def tearDown(self):
        self.p_handle.stop()
        self.p_twin.stop()
        Base4.tearDown(self)

    def hold(self, method):
        self.held[method] = {'n': 0, 'barrier': threading.Barrier(2, timeout=5.0)}

    def bring_up(self, **kw):
        self.vol, self.ss, self.ns = self.volume()
        a = self.agent('cn_a', **kw)
        self.sync(a, 'cn_a')
        rows = a.converge()
        return a, rows

    def test_overlapped_bring_up(self):
        self.hold('bdev_nvme_attach_controller')
        self.hold('bdev_lvol_create_lvstore')
        a, rows = self.bring_up(parallel=True)
        self.assert_ok(rows)
        for b in self.held.values():
            self.assertEqual((b['n'], b['barrier'].broken), (2, False))
        self.assertTrue(self.twins)
        self.assertLessEqual(len(self.twins), 2 * cn.PARALLEL_WIDTH)
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        # one fence per DN, every leg attached, every store made, the stripe on the lvols in
        # slice order, the gate on the stripe
        self.assertEqual(len(self.fences), 3)
        self.assertEqual(len(f.ctrlrs), len(list(self.r.legs(self.p))))
        self.assertEqual(sorted(f.stores), sorted(n['stores']))
        st = f.stripes[n['stripe']]
        self.assertEqual([m['bdev'] for m in st['members']], n['lvols'])
        self.assertEqual(f.gates[self.gate()]['base']['name'], n['stripe'])
        # per slice: its mirrors, then its concat, then its store; every store before the
        # lvols, the lvols before the stripe, the stripe before the gate
        w = [(m, q) for m, q in f.calls if m not in rpc.READ_METHODS]
        at = {}
        for i, (m, q) in enumerate(w):
            at.setdefault((m, q.get('name') or q.get('lvs_name') or q.get('bdev_name')), i)
        for k, sl in enumerate(self.p.slices):
            mir = [at[('dnv_mirror_create', names.group_mirror(self.r.cluster, self.r.cn(
                'cn_a').id, self.p.id, g.id))] for g in sl.groups()]
            conc = at[('dnv_concat_create', n['concats'][k])]
            store = at[('bdev_lvol_create_lvstore', n['stores'][k])]
            self.assertLess(max(mir), conc)
            self.assertLess(conc, store)
        ms = [m for m, _ in w]
        last_store = max(i for i, m in enumerate(ms) if m == 'bdev_lvol_create_lvstore')
        self.assertLess(last_store, ms.index('bdev_lvol_create'))
        self.assertLess(max(i for i, m in enumerate(ms) if m == 'bdev_lvol_create'),
                        ms.index('dnv_stripe_create'))
        self.assertLess(ms.index('dnv_stripe_create'), ms.index('dnv_gate_attach'))
        # the same writes as the serial pass, in another order
        serial = Parallel.serial_writes(self)
        self.assertEqual(sorted(ms), sorted(serial))
        # the next converge: reads only, also over the twins
        mark = len(f.calls)
        with a.c.reads_only():
            self.assert_ok(a.converge())
        self.assertEqual(self.writes(f, mark), [])

    def serial_writes(self):
        """The write methods of the same bring-up by a serial agent, in a world of its own
        (this test's patches stopped meanwhile)."""
        mine = (self.p_handle, self.p_twin, self.patch)
        for x in mine:
            x.stop()
        t = Base4('run')
        t.setUp()
        try:
            t.vol, t.ss, t.ns = t.volume()
            a = t.agent('cn_a')
            t.sync(a, 'cn_a')
            t.assert_ok(a.converge())
            return [m for m, _ in t.fakes['cn_a'].calls if m not in rpc.READ_METHODS]
        finally:
            t.tearDown()
            for x in reversed(mine):
                x.start()

    def test_a_refusal_in_one_slice(self):
        """A write refused in a helper (the client's read-only mode) leaves the converge as it
        does in the converge's own thread."""
        a, rows = self.bring_up(parallel=True)
        self.assert_ok(rows)
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        f.m_bdev_lvol_unload_lvstore(lvs_name=n['stores'][2])
        n_twins = len(self.twins)
        with a.c.reads_only():
            with self.assertRaises(rpc.WriteRefused):
                a.converge()
        self.assertGreater(len(self.twins), n_twins)
        self.assertTrue(all(t.read_only for t in self.twins[n_twins:]))
        self.assertNotIn(n['stores'][2], f.stores)

    def test_every_slices_load_waits_with_the_metadata(self):
        """Decision row 64: each slice's store load, sent over a helper's twin, waits
        store_load_timeout(that slice's md_size), not the 60 s the twin copied from the agent's
        client; the agent's client keeps its 60 s. The slices are given md_sizes of
        their own in the syncup the loads read, so that a load timed by another slice's size
        shows; the checks after the load read the store and the concat, so they still agree."""
        a, rows = self.bring_up(parallel=True)
        self.assert_ok(rows)
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        for lvs in n['stores']:
            f.m_bdev_lvol_unload_lvstore(lvs_name=lvs)
        cts = self.r.syncup_cntlrs_on('cn_a')
        want = {}
        for ct in cts:
            for k, slc in enumerate(ct['slices']):
                slc['md_size'] += k * (1 << 20)
                want[n['concats'][k]] = cn.store_load_timeout(slc['md_size'])
        self.assertEqual(len(set(want.values())), SLICES)
        a.apply(self.r.syncup_cn('cn_a'), cts)
        seen = []

        def rec(cl, method, params=None):
            if method == 'bdev_lvol_load_lvstore':
                seen.append((cl is a.c, params['bdev_name'], cl.timeout))
            return tcn._handle(cl, method, params)
        self.patch.stop()
        self.patch = mock.patch.object(dnv_rpc.Client, 'call', autospec=True, side_effect=rec)
        self.patch.start()
        a.converge()                # every store loaded again (the stripes over them: not here)
        self.assertEqual(len(seen), SLICES)
        self.assertEqual([mine for mine, _, _ in seen], [False] * SLICES)  # each over a twin
        self.assertEqual({b: t for _, b, t in seen}, want)
        self.assertEqual(a.c.timeout, 60.0)

    def test_the_fences_at_once(self):
        """The fences at the three DNs run at once (each a thread of its own); every leg
        confirmed with its DN's answer."""
        bar = threading.Barrier(3, timeout=5.0)
        seen = []

        def fence(dn_node, leg, term, new_host, old_host):
            seen.append(dn_node)
            bar.wait()          # the three calls in flight at once, or BrokenBarrierError
            return 1000.0 + sorted(set(seen)).index(dn_node)
        a, rows = self.bring_up(parallel=True, fence=fence)
        self.assert_ok(rows)
        self.assertEqual((len(seen), bar.broken), (3, False))
        ev = [e for e in a.timeline if e['event'] == 'fence_confirmed']
        self.assertEqual((ev[0]['legs'], ev[0]['all']), (3 * 2 * SLICES, True))

    def test_a_restack_keeps_the_slices_in_order(self):
        """A slice that re-stacks (a member of its concat gone) suspends the pool's gates and
        deletes its stripes: that pass runs the slices one after the other, in the converge's
        thread (no twin), with the serial pass's writes (Restack's first test); the next pass
        overlaps them again."""
        a, rows = self.bring_up(parallel=True)
        self.assert_ok(rows)
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        cid = self.r.cn('cn_a').id
        f.m_dnv_mirror_stop(names.group_mirror(self.r.cluster, cid, self.p.id,
                                               self.p.slices[2].data_groups[0].id))
        n_twins = len(self.twins)
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual([r['object'] for r in rows.problems()], [n['concats'][2]])
        # the attaches' helpers (every pass), none for the slices
        self.assertEqual(len(self.twins), n_twins + cn.PARALLEL_WIDTH)
        self.assertEqual(self.writes(f, mark),
                         ['dnv_gate_suspend', 'dnv_stripe_delete', 'bdev_lvol_unload_lvstore',
                          'dnv_concat_delete', 'dnv_mirror_start', 'dnv_concat_create',
                          'bdev_lvol_load_lvstore', 'dnv_mirror_set_data_regions',
                          'dnv_stripe_create', 'dnv_gate_resume'])
        n_twins = len(self.twins)
        self.assert_ok(a.converge())
        self.assertEqual(len(self.twins), n_twins + cn.PARALLEL_WIDTH + SLICES)

    def test_one_slice_in_place(self):
        """At one slice the option changes nothing: no twin, the serial pass's RPCs, the
        fence once per leg."""
        self.r.delete_pool(self.p)
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'])
        self.r.provision_all(self.p)
        a, rows = self.bring_up(parallel=True)
        self.assert_ok(rows)
        self.assertEqual(self.twins, [])
        self.assertEqual(len(self.fences), 6)


class PerSlice(Base4):
    """Growth, the store usage and the data bitmaps per slice; the record's reports per slice."""

    def test_growth_of_one_slice(self):
        """A data group appended to slice 0 only: its concat and store grow, the other slices
        and the stripe do not change (the stripe's members keep their size)."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        g = self.r.add_data_group(self.p, self.p.slices[0])
        self.r.provision_all(self.p)
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = self.writes(f, mark)
        self.assertEqual(w, ['bdev_nvme_attach_controller'] * 3
                         + ['dnv_mirror_create', 'dnv_concat_append', 'bdev_lvol_grow_lvstore'])
        self.assertIn(('bdev_lvol_grow_lvstore', {'lvs_name': n['stores'][0]}), f.calls[mark:])
        self.assertTrue(g.created)
        totals = [f.m_bdev_lvol_get_lvstores(x)[0]['total_data_clusters'] for x in n['stores']]
        self.assertEqual(totals, [512, 256, 256, 256])
        usage = a.store_usage(names.hex16(self.p.id))
        self.assertEqual([u['store'] for u in usage], n['stores'])
        self.assertEqual([u['data_groups'] for u in usage], [2, 1, 1, 1])
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['present'] * SLICES)

    def test_reports_and_bitmaps_per_slice(self):
        """Every slice's group, store and lvol reported to the record; at a takeover token 0
        goes to each slice's mirrors from that slice's store, and a responder serves each."""
        self.up()
        for s in self.p.slices:
            self.assertTrue(s.store_created)
            self.assertTrue(all(g.created for g in s.groups()))
        self.assertEqual(sorted(self.vol.created), sorted(names.hex16(s.id)
                                                          for s in self.p.slices))
        self.assertTrue(all(self.vol.created.values()))
        b = self.agent('cn_b')
        self.r.promote(self.p, 'cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        cid = self.r.cn('cn_b').id
        mirrors = sorted(names.group_mirror(self.r.cluster, cid, self.p.id, g.id)
                         for _, g in self.r.groups(self.p))
        self.assertEqual(len(mirrors), 2 * SLICES)
        self.assertEqual(sorted(m for m, t, _ in f.given if t == 0), mirrors)
        self.assertEqual(sorted(b.responders), mirrors)
        for s in self.p.slices:
            cname = names.slice_concat(self.r.cluster, cid, self.p.id, s.id)
            self.assertEqual([m['bdev'] for m in f.concats[cname]['members']],
                             [names.group_mirror(self.r.cluster, cid, self.p.id, g.id)
                              for g in s.groups()])


class Status(Base4):
    """status.pool_sound over four slices: the stripe of every created volume on the primary,
    as the record has it, and the gates on it (the DNs answer nothing here: their rows are not
    this test's)."""

    class _World:
        def __init__(self, r, fakes):
            self.record, self.fakes = r, fakes

        def alive(self, name):
            return True

        def client(self, name, actor=None):
            fake = self.fakes.get(name)

            class C:
                def call(self, method, params=None):
                    return fake.handle(method, params) if fake is not None else []

                def close(self):
                    pass
            return C()

    def problems(self):
        w = self._World(self.r, self.fakes)
        return [x for x in status.pool_sound(w, self.p) if 'stripe' in x]

    def test_sound_and_broken(self):
        self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.assertEqual(self.problems(), [])
        f.m_bdev_lvol_unload_lvstore(n['stores'][2])
        f.m_bdev_lvol_load_lvstore(n['concats'][2])
        self.assertEqual(self.problems(), ['cn_a: stripe of volume v1: member 2 (%s) closed'
                                           % n['lvols'][2]])
        g = f.gates[self.gate()]
        g['base'] = {'name': 'elsewhere', 'uuid': None}
        f.m_dnv_stripe_delete(n['stripe'])
        self.assertEqual(sorted(self.problems()), sorted([
            'cn_a: stripe of volume v1: missing',
            'cn_a: gate of namespace 1: base elsewhere, want the stripe %s' % n['stripe']]))


class OneSlice(tcn.Base):
    """At one slice the agent sends no dnv_stripe call, whatever it does."""

    def test_no_stripe_call(self):
        a = self.up()
        f = self.fakes['cn_a']
        self.assertNotIn('stripe_unit', self.r.syncup_cntlr(self.p, 'cn_a'))
        g = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[g]['base']['name'],
                         f._find_bdev(names.volume_alias(self.r.cluster, self.p.id,
                                                         self.p.slices[0].id,
                                                         self.vol.id))['name'])
        self.assert_ok(a.converge())
        a.status()
        a.io_counters(self.p.id)
        self.assertNotIn('stripes', a.io_counters(self.p.id))
        self.r.set_level(self.p, 'no_thinpool')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.r.set_level(self.p, 'readwrite')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        ct = self.r.cntlr(self.p, 'cn_a')
        self.r.delete_pool(self.p)
        a.drop_cntlr(names.hex16(self.p.id), names.hex16(ct.id))
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual(stripe_calls(f), [])
        self.assertEqual((f.stores, f.concats, f.mirrors), ({}, {}, {}))


class Teardowns(Base4):
    def test_volume_delete_order(self):
        """Gate released and deleted, then the stripe, then the lvols (DESIGN 11)."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_gate_delete'), w.index('dnv_stripe_delete'))
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_delete'))
        self.assertEqual(w.count('bdev_lvol_delete'), SLICES)
        self.assertEqual(f.stripes, {})
        self.assertEqual([lv for s in n['stores'] for lv in f._img(s)['lvols']], [])

    def test_a_stripe_a_gate_holds_stays(self):
        """The sweep deletes no stripe a gate holds, no lvol a stripe holds, and unloads no
        store of one; once the gate lets go, all go."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        g = f.gates[self.gate()]
        g['state'], g['base'] = 'no_base', None
        f.m_dnv_gate_create('foreign-gate', self.vol.size // 4096)
        f.m_dnv_gate_attach('foreign-gate', n['stripe'])
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        rows = a.converge()
        self.assertEqual(rows.of(n['stripe'])[-1]['status'], 'pending')
        self.assertIn('foreign-gate', rows.of(n['stripe'])[-1]['text'])
        for alias in n['lvols']:
            self.assertIn('kept: a member of stripe', rows.of(alias)[-1]['text'])
        w = self.writes(f, mark)
        self.assertNotIn('dnv_stripe_delete', w)
        self.assertNotIn('bdev_lvol_delete', w)
        f.m_dnv_gate_delete('foreign-gate')
        self.assert_ok(a.converge())
        self.assertEqual(f.stripes, {})

    def test_pool_delete(self):
        a = self.up()
        f = self.fakes['cn_a']
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        ct = self.r.cntlr(self.p, 'cn_a')
        self.r.delete_pool(self.p)
        a.drop_cntlr(names.hex16(self.p.id), names.hex16(ct.id))
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual((f.stripes, f.stores, f.concats, f.mirrors, f.ctrlrs),
                         ({}, {}, {}, {}, {}))
        self.assertEqual([b for b in f.bdevs if stripes.is_stripe_bdev(f.bdevs[b])], [])

    def test_release(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        mark = len(f.calls)
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        w = self.writes(f, mark)
        self.assertEqual(w[:4], ['nvmf_subsystem_listener_set_ana_state', 'dnv_gate_set_mode',
                                 'dnv_gate_suspend', 'dnv_stripe_delete'])
        self.assertEqual(w[4:4 + SLICES], ['bdev_lvol_unload_lvstore'] * SLICES)
        for lvs in n['stores']:
            self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': lvs}), f.calls[mark:])
        self.assertEqual(f.stripes, {})
        ev = [e['event'] for e in a.timeline]
        self.assertLess(ev.index('stripes_deleted'), ev.index('unloaded'))

    def test_deposed(self):
        """The fence watch: freeze, gates released, the stripes deleted, abandoned unloads."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        mark = len(f.calls)
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        rows = a.check()
        self.assertTrue(rows.problems())
        w = self.writes(f, mark)
        self.assertEqual(w[:5], ['dnv_mirror_freeze', 'nvmf_subsystem_listener_set_ana_state',
                                 'dnv_gate_set_mode', 'dnv_gate_suspend', 'dnv_stripe_delete'])
        for lvs in n['stores']:
            self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': lvs, 'abandon': True}),
                          f.calls[mark:])
        self.assertEqual((f.stripes, f.stores, f.concats, f.mirrors, f.ctrlrs),
                         ({}, {}, {}, {}, {}))

    def test_deposed_with_a_gate_that_stays(self):
        """A gate whose release fails keeps the stripe (-EBUSY); the abandoned unloads go on and
        the stripe lets its members go."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        f.fail['dnv_gate_suspend'] = E(-errno.EIO, 'Input/output error')
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        mark = len(f.calls)
        rows = a.check()
        self.assertEqual(rows.of(n['stripe'])[-1]['status'], 'pending')
        self.assertIn('claimed', rows.of(n['stripe'])[-1]['text'])
        for lvs in n['stores']:
            self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': lvs, 'abandon': True}),
                          f.calls[mark:])
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['closed'] * SLICES)
        self.assertEqual((f.stores, f.concats, f.mirrors, f.ctrlrs), ({}, {}, {}, {}))

    def old_stack(self, rows, status):
        return [r['text'] for r in rows if r['object'] == 'pool p1 old stack'
                and r['status'] == status]

    def served(self, a, term):
        """The volume served again: its stripe over present members, the gate on it, the
        pool's term file at term."""
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['present'] * SLICES)
        g = f.gates[self.gate()]
        self.assertEqual((g['state'], g['base']['name']), ('active', n['stripe']))
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assertEqual(a.store.term(names.hex16(self.p.id), names.hex16(ct.id)), term)
        self.assert_ok(a.converge())

    def test_a_new_term_while_a_gate_stays(self):
        """The same cntlr under a new term (a takeover by the same cntlr): a gate whose
        release fails at the deposed teardown keeps the stripe, and the teardown is not done:
        nothing is built under the new term. The next pass's old-stack step runs the deposed
        teardown again (the gate released, the stripe deleted), then builds: the stripe made
        again, the gate on it. (At one slice the abandoned unload takes the gate's base, the
        lvol, so there is nothing to wait for.)"""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        self.r.promote(self.p, 'cn_a')
        self.sync(a, 'cn_a')
        f.fail['dnv_gate_suspend'] = E(-errno.EIO, 'Input/output error')
        mark = len(f.calls)
        rows = a.converge()
        self.assertIn('not torn down: nothing built under term 2', self.old_stack(rows, 'error'))
        w = self.writes(f, mark)
        self.assertNotIn('bdev_lvol_load_lvstore', w)
        self.assertNotIn('dnv_stripe_create', w)
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['closed'] * SLICES)
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assertEqual(a.store.term(names.hex16(self.p.id), names.hex16(ct.id)), 1)
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual(self.old_stack(rows, 'pending'),
                         ['built under term 1: deposed teardown first'])
        self.assertEqual([r for r in rows.problems() if r['status'] != 'pending'], [])
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_gate_suspend'), w.index('dnv_stripe_delete'))
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_load_lvstore'))
        self.assertLess(w.index('bdev_lvol_load_lvstore'), w.index('dnv_stripe_create'))
        self.served(a, 2)

    def test_a_new_term_after_the_fence_watch(self):
        """The fence watch's teardown left the stripe (its gate's release failed); the same
        cntlr promoted under a new term: the stripe alone is the old stack, torn down before the
        bring-up of the same pass."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        f.fail['dnv_gate_suspend'] = E(-errno.EIO, 'Input/output error')
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        a.check()
        self.assertEqual(list(f.stripes), [n['stripe']])
        self.assertEqual((f.stores, f.concats, f.mirrors, f.ctrlrs), ({}, {}, {}, {}))
        self.r.promote(self.p, 'cn_a')
        self.sync(a, 'cn_a')
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual(self.old_stack(rows, 'pending'),
                         ['built under term 1: deposed teardown first'])
        self.assertEqual([r for r in rows.problems() if r['status'] != 'pending'], [])
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_load_lvstore'))
        self.served(a, 2)

    def test_a_standby_after_the_fence_watch(self):
        """The same left-over stripe on a CN made a standby: its old-stack step releases the
        gate and deletes the stripe."""
        a = self.up()
        f = self.fakes['cn_a']
        f.fail['dnv_gate_suspend'] = E(-errno.EIO, 'Input/output error')
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        a.check()
        self.r.promote(self.p, 'cn_b')
        self.sync(a, 'cn_a')
        rows = a.converge()
        self.assertEqual(len(self.old_stack(rows, 'pending')), 1)
        self.assertIn('a standby holds 1 stack objects', self.old_stack(rows, 'pending')[0])
        self.assertEqual(f.stripes, {})
        g = f.gates[self.gate()]
        self.assertEqual((g['state'], g['action'], g['base']), ('suspended', 'fail', None))
        self.assert_ok(a.converge())

    def test_term_file_lost(self):
        """The old-stack teardown deletes the stripe too, and the bring-up makes it again."""
        a = self.up()
        f = self.fakes['cn_a']
        ct = self.r.cntlr(self.p, 'cn_a')
        a.store.drop_term(names.hex16(self.p.id), names.hex16(ct.id))
        mark = len(f.calls)
        a.converge()
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_unload_lvstore'))
        self.assertLess(w.index('bdev_lvol_load_lvstore'), w.index('dnv_stripe_create'))
        self.assertEqual(f.gates[self.gate()]['base']['name'], self.n4('cn_a')['stripe'])

    def test_no_thinpool_and_back(self):
        """The ladder's no_thinpool rung: gates released, stripes deleted, stores unloaded;
        back up: stores loaded, the stripe made again, the gate on it."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        self.r.set_level(self.p, 'no_thinpool')
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_gate_suspend'), w.index('dnv_stripe_delete'))
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_unload_lvstore'))
        self.assertEqual(w.count('bdev_lvol_unload_lvstore'), SLICES)
        self.assertEqual((f.stripes, f.stores, f.concats), ({}, {}, {}))
        self.assertEqual(len(f.mirrors), 2 * SLICES)
        self.r.set_level(self.p, 'readwrite')
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = self.writes(f, mark)
        self.assertEqual(w.count('bdev_lvol_load_lvstore'), SLICES)
        self.assertLess(max(i for i, m in enumerate(w) if m == 'bdev_lvol_load_lvstore'),
                        w.index('dnv_stripe_create'))
        g = f.gates[self.gate()]
        self.assertEqual((g['state'], g['base']['name']), ('active', n['stripe']))


class Takeover(Base4):
    def test_every_store_then_the_stripes_then_the_gates(self):
        self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.assertEqual(stripe_calls(self.fakes['cn_b']), [])         # a standby: none
        self.r.promote(self.p, 'cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        n = self.n4('cn_b')
        w = self.writes(f)
        self.assertEqual(w.count('bdev_lvol_load_lvstore'), SLICES)
        self.assertNotIn('bdev_lvol_create', w)
        self.assertLess(max(i for i, m in enumerate(w) if m == 'bdev_lvol_load_lvstore'),
                        w.index('dnv_stripe_create'))
        self.assertLess(w.index('dnv_stripe_create'), w.index('dnv_gate_attach'))
        ev = [e['event'] for e in b.timeline]
        loads = [i for i, e in enumerate(ev) if e == 'store_loaded']
        self.assertEqual(len(loads), SLICES)
        self.assertLess(loads[-1], ev.index('stripe_created'))
        self.assertLess(ev.index('stripe_created'), ev.index('gates_attached'))
        self.assertLess(ev.index('gates_attached'), ev.index('lease_waited'))
        st = f.stripes[n['stripe']]
        self.assertEqual(([m['bdev'] for m in st['members']], st['uuid']), (n['lvols'], n['uuid']))
        self.assertEqual(f.gates[self.gate('cn_b')]['base']['name'], n['stripe'])
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'optimized')


class Restack(Base4):
    def test_a_slice_restacked_under_its_stripes(self):
        """A data mirror of slice 2 stopped under its concat: the gate suspended, the stripe
        deleted, the slice re-stacked, the stripe made again (same name and UUID), the gate
        resumed on it."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        cid = self.r.cn('cn_a').id
        s2 = self.p.slices[2]
        f.m_dnv_mirror_stop(names.group_mirror(self.r.cluster, cid, self.p.id,
                                               s2.data_groups[0].id))
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual([r['object'] for r in rows.problems()], [n['concats'][2]])
        w = self.writes(f, mark)
        self.assertEqual(w, ['dnv_gate_suspend', 'dnv_stripe_delete', 'bdev_lvol_unload_lvstore',
                             'dnv_concat_delete', 'dnv_mirror_start', 'dnv_concat_create',
                             'bdev_lvol_load_lvstore', 'dnv_mirror_set_data_regions',
                             'dnv_stripe_create', 'dnv_gate_resume'])
        self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': n['stores'][2]}),
                      f.calls[mark:])
        g = f.gates[self.gate()]
        self.assertEqual((g['state'], g['base']['name']), ('active', n['stripe']))
        self.assertEqual([m['state'] for m in f.stripes[n['stripe']]['members']],
                         ['present'] * SLICES)
        self.assertEqual(f.stripes[n['stripe']]['uuid'], n['uuid'])
        self.assert_ok(a.converge())

    def test_a_stripe_that_will_not_go_keeps_the_store(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.n4('cn_a')
        cid = self.r.cn('cn_a').id
        f.m_dnv_mirror_stop(names.group_mirror(self.r.cluster, cid, self.p.id,
                                               self.p.slices[1].data_groups[0].id))
        f.fail['dnv_stripe_delete'] = E(-errno.EBUSY, 'claimed')
        mark = len(f.calls)
        rows = a.converge()
        w = self.writes(f, mark)
        self.assertNotIn('bdev_lvol_unload_lvstore', w)
        self.assertIn('not re-stacked', ' '.join(r['text'] for r in rows.of(n['concats'][1])))
        self.assertIn('takeover', rows.of(n['concats'][1])[-1]['text'])
        self.assertEqual(f.gates[self.gate()]['mode']['mode'], 'fail_all')


class Snap4(Base4):
    """The snapshots at four slices: test_snapshots' target (gates report their hold and suspend
    counter, stores take snapshots and clones)."""

    def setUp(self):
        Base4.setUp(self)
        for n in ('cn_a', 'cn_b'):
            self.fakes[n] = tsn.SnapFake(self.disks)
        self.a = self.up()
        self.f = self.fakes['cn_a']
        self.sp = names.hex16(self.p.id)

    def snap(self, name, origin=None):
        return self.r.add_volume(self.p, name, 0, snapshot_of=(origin or self.vol).id)

    def converge(self, a=None):
        a = a or self.a
        self.sync(a, 'cn_a')
        return a.converge()

    def alias(self, i, lvol):
        return '%s/%s' % (self.n4('cn_a')['stores'][i], lvol)

    def test_one_barrier_across_the_slices(self):
        f = self.f
        s1 = self.snap('s1')
        mark = len(f.calls)
        self.assert_ok(self.converge())
        w = self.writes(f, mark)
        self.assertEqual(w, ['dnv_gate_suspend'] + ['bdev_lvol_snapshot'] * SLICES
                         + ['dnv_gate_resume'] + ['bdev_lvol_clone'] * SLICES
                         + ['dnv_stripe_create'])
        snaps = [p for m, p in f.calls[mark:] if m == 'bdev_lvol_snapshot']
        self.assertEqual([p['lvol_name'] for p in snaps], self.n4('cn_a')['lvols'])
        self.assertTrue(self.r.volume_created(self.r.volume(self.p, s1.id)))
        ns = self.n4('cn_a', s1)
        st = f.stripes[ns['stripe']]
        self.assertEqual([m['bdev'] for m in st['members']], ns['lvols'])
        self.assertEqual((st['unit'], st['size']), (MiB, self.vol.size))
        for i in range(SLICES):
            self.assertEqual(f.parent_of(self.alias(i, names.volume_lvol(s1.id))),
                             names.snapshot_lvol(s1.id))
        made = [e for e in self.a.timeline if e['event'] == S.EV['made']]
        self.assertEqual(len(made[0]['snapshot_ms']), SLICES)
        self.assertEqual(made[0]['gates'], [self.gate()])
        # exported: its gate on its stripe
        ns2 = self.r.add_namespace(self.p, self.ss, self.r.volume(self.p, s1.id))
        self.assert_ok(self.converge())
        self.assertEqual(f.gates[self.gate(ns=ns2)]['base']['name'], ns['stripe'])
        mark = len(f.calls)
        self.assert_ok(self.converge())
        self.assertEqual(self.writes(f, mark), [])

    def test_torn_between_slices(self):
        """A take cut between slice 1 and slice 2: hidden snapshots in slices 0 and 1 only.
        Torn: deleted (merged into the origin's lvol), then taken again."""
        f = self.f
        s1 = self.snap('s1')
        for i in (0, 1):
            f.m_bdev_lvol_snapshot(self.n4('cn_a')['lvols'][i], names.snapshot_lvol(s1.id))
        seen = {}
        self.a.hooks[S.EV['torn']] = lambda e: seen.update(e)
        mark = len(f.calls)
        self.assert_ok(self.converge())
        ids = [names.hex16(s.id) for s in self.p.slices]
        self.assertEqual(seen['found'], {ids[0]: ['cb'], ids[1]: ['cb']})
        dels = [p['name'] for m, p in f.calls[mark:] if m == 'bdev_lvol_delete']
        self.assertEqual(dels, [self.alias(i, names.snapshot_lvol(s1.id)) for i in (0, 1)])
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)
        self.assertTrue(self.r.volume_created(self.r.volume(self.p, s1.id)))
        self.assertIn(self.n4('cn_a', s1)['stripe'], f.stripes)

    def test_torn_with_a_stripe_over_its_clones(self):
        """A stripe over a torn volume's clones (by hand) goes before them."""
        f = self.f
        s1 = self.snap('s1')
        ns = self.n4('cn_a', s1)
        for i in range(SLICES):
            f.m_bdev_lvol_snapshot(self.n4('cn_a')['lvols'][i], names.snapshot_lvol(s1.id))
            f.m_bdev_lvol_clone(self.alias(i, names.snapshot_lvol(s1.id)),
                                names.volume_lvol(s1.id))
        f.m_dnv_stripe_create(ns['stripe'], ns['lvols'], unit=MiB, uuid=ns['uuid'])
        mark = len(f.calls)
        self.assert_ok(self.converge())
        w = self.writes(f, mark)
        self.assertLess(w.index('dnv_stripe_delete'), w.index('bdev_lvol_delete'))
        self.assertEqual(self.r.volume(self.p, s1.id).torn, 1)
        st = f.stripes[ns['stripe']]
        self.assertEqual([m['state'] for m in st['members']], ['present'] * SLICES)

    def test_a_gate_on_the_origins_stripe_is_in_the_barrier(self):
        """_origin_gates: a gate of a dropped namespace on the origin's stripe is a gate of the
        origin."""
        f = self.f
        n = self.n4('cn_a')
        g = f.gates[self.gate()]
        g['state'], g['base'] = 'no_base', None
        f.m_dnv_gate_create('foreign-gate', self.vol.size // 4096)
        f.m_dnv_gate_attach('foreign-gate', n['stripe'])
        f.gates['foreign-gate']['hold'] = None
        f.gates['foreign-gate']['counters'] = {'suspends': 0, 'replayed': 0}
        self.snap('s1')
        self.sync(self.a, 'cn_a')
        P = cn.Probe(self.a.c)
        s = self.a.store.get_cntlr(self.sp, names.hex16(self.r.cntlr(self.p, 'cn_a').id))
        stores = {x['id']: names.slice_store(self.r.cluster, self.p.id, x['id'])
                  for x in s['slices']}
        gates = S._origin_gates(self.a, s, P, names.hex16(self.vol.id), stores, s['slices'])
        self.assertEqual(gates, [self.gate(), 'foreign-gate'])

    def test_delete_the_origin_first(self):
        """The origin deleted before its snapshot volume: its gate, its stripe, its lvols, then
        the GC merges each hidden snapshot into the snapshot volume's clone, under that volume's
        live stripe."""
        f = self.f
        s1 = self.snap('s1')
        self.assert_ok(self.converge())
        n = self.n4('cn_a')
        ns = self.n4('cn_a', s1)
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        mark = len(f.calls)
        self.assert_ok(self.converge())
        dels = [p for m, p in f.calls[mark:] if m in ('dnv_stripe_delete', 'bdev_lvol_delete')]
        self.assertEqual(dels[0], {'name': n['stripe']})
        self.assertEqual([p['name'] for p in dels[1:1 + SLICES]], n['lvols'])
        self.assertEqual([p['name'] for p in dels[1 + SLICES:]],
                         [self.alias(i, names.snapshot_lvol(s1.id)) for i in range(SLICES)])
        self.assertEqual(sorted(f.stripes), [ns['stripe']])
        self.assertEqual([m['state'] for m in f.stripes[ns['stripe']]['members']],
                         ['present'] * SLICES)


if __name__ == '__main__':
    unittest.main()
