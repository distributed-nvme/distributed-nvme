# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.legs: the leg step as a pure planner, every row of its decision table,
the add-then-remove and remove-then-add orders, holds, stray slots, the start refusal parser,
the re-add refusals; and the step, the start's retries and the forced start issued by an agent
against test_cn's pretend CN target, its mirror calls added (no SPDK, no socket)."""

import errno
import os
import sys
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

import test_cn  # noqa: E402  (FakeTarget, Base)
from dnvlab import cn, legs, names, node  # noqa: E402
import dnv_rpc  # noqa: E402

E = dnv_rpc.RpcError


def status(*slots, rate=0):
    """A dnv_mirror_get object: slots are (bdev, uuid, state[, fill]); the rest empty."""
    out = []
    for i, x in enumerate(slots):
        fill = x[3] if len(x) > 3 else None
        out.append({'slot': i, 'bdev': x[0], 'uuid': x[1], 'state': x[2], 'fill': fill})
    for i in range(len(slots), 4):
        out.append({'slot': i, 'bdev': None, 'uuid': None, 'state': 'empty', 'fill': None})
    return {'name': 'm', 'legs': out, 'rate_mib_s': rate}


def leg(lid, role='member', replaces=None, hold=False, uuid=None, state='healthy'):
    return {'id': lid, 'role': role, 'replaces': replaces, 'hold': hold, 'uuid': uuid,
            'state': state}


def bdev_of(lid):
    return 'b' + lid


class Reach:
    """reachable(): the legs given; records which legs were asked about."""

    def __init__(self, ok=None):
        self.ok = set(ok or ())
        self.asked = []

    def __call__(self, lid):
        self.asked.append(lid)
        return lid in self.ok


def plan(st, lgs, attached=None, reach=None):
    attached = {x['id'] for x in lgs} if attached is None else set(attached)
    return legs.plan(st, lgs, bdev_of, attached, reach or Reach({x['id'] for x in lgs}))


def ops(ds):
    return [(d.op, d.leg) for d in ds]


def by_leg(ds):
    return {d.leg: d for d in ds}


FILL = {'mode': 'copy', 'done': 1, 'total': 4}


class Members(unittest.TestCase):
    def test_healthy_filling_failing(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'filling', FILL),
                    ('bC', 'uC', 'failing'))
        r = Reach()
        d = by_leg(plan(st, [leg('A'), leg('B'), leg('C')], reach=r))
        self.assertEqual((d['A'].op, d['B'].op, d['C'].op), ('ok', 'ok', 'pending'))
        self.assertIn('copy 1/4', d['B'].text)
        self.assertEqual(r.asked, [])           # nothing out: no controller asked about

    def test_out_reachable_readds(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('B')]))
        self.assertEqual((d['B'].op, d['B'].args['bdev'], d['B'].slot.uuid),
                         ('readd', 'bB', 'uB'))

    def test_out_unreachable_waits(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('B')], reach=Reach({'A'})))
        self.assertEqual(d['B'].op, 'pending')
        self.assertIn('unreachable', d['B'].text)

    def test_closed_after_a_remove_event(self):
        # the controller was lost: the slot keeps its uuid, its bdev is null
        st = status(('bA', 'uA', 'healthy'), (None, 'uB', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('B', uuid='uB')]))
        self.assertEqual((d['B'].op, d['B'].slot.slot, d['B'].args['bdev']), ('readd', 1, 'bB'))

    def test_no_slot_at_all(self):
        st = status(('bA', 'uA', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('B')]))
        self.assertEqual((d['B'].op, d['B'].slot), ('readd', None))

    def test_not_attached(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('B')], attached={'A'}))
        self.assertEqual(d['B'].op, 'pending')
        self.assertIn('not attached', d['B'].text)

    def test_hold(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'))
        r = Reach({'A', 'B'})
        d = by_leg(plan(st, [leg('A'), leg('B', hold=True)], reach=r))
        self.assertEqual(d['B'].op, 'held')
        self.assertEqual(r.asked, [])


class Joining(unittest.TestCase):
    def test_add_below_three(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('B'), leg('C', 'joining')]))
        self.assertEqual((d['C'].op, d['C'].args['bdev']), ('add', 'bC'))

    def test_remove_then_add_at_three(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'healthy'), ('bC', 'uC', 'out'))
        ds = plan(st, [leg('A'), leg('B'), leg('C', 'leaving'), leg('Y', 'joining')])
        d = by_leg(ds)
        self.assertEqual((d['Y'].op, d['Y'].args['target'], d['Y'].args['leg']),
                         ('remove', 'C', 'uC'))
        self.assertEqual(d['C'].op, 'ok')               # one remove only
        self.assertEqual([x.op for x in ds].count('remove'), 1)

    def test_three_healthy_legs_need_a_replace(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'healthy'), ('bC', 'uC', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('B'), leg('C', 'leaving'), leg('Y', 'joining')]))
        self.assertEqual(d['Y'].op, 'error')
        self.assertIn('only by replace', d['Y'].text)
        self.assertEqual(d['C'].op, 'pending')          # waits for the joining leg
        d = by_leg(plan(st, [leg('A'), leg('B'), leg('C'), leg('Y', 'joining')]))
        self.assertEqual(d['Y'].op, 'error')

    def test_add_then_remove_below_three(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'), ('bC', 'uC', 'filling', FILL))
        d = by_leg(plan(st, [leg('A'), leg('B', 'leaving'), leg('C', 'joining')]))
        self.assertEqual((d['C'].op, d['B'].op), ('ok', 'pending'))
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'out'), ('bC', 'uC', 'healthy'))
        ds = plan(st, [leg('A'), leg('B', 'leaving'), leg('C', 'joining')])
        self.assertEqual(ops(ds), [('member', 'C'), ('ok', 'A'), ('remove', 'B')])
        self.assertIsNone(by_leg(ds)['C'].args['gone'])

    def test_a_failed_fill_is_removed(self):
        st = status(('bA', 'uA', 'healthy'), ('bC', 'uC', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('C', 'joining')]))
        self.assertEqual((d['C'].op, d['C'].args['leg']), ('remove', 'uC'))
        d = by_leg(plan(st, [leg('A'), leg('C', 'joining')], reach=Reach({'A'})))
        self.assertEqual(d['C'].op, 'pending')

    def test_replace(self):
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'healthy'))
        lgs = [leg('A'), leg('X'), leg('Y', 'joining', replaces='X')]
        d = by_leg(plan(st, lgs))
        self.assertEqual((d['Y'].op, d['Y'].args['old'], d['Y'].args['new']),
                         ('replace', 'uX', 'bY'))
        self.assertEqual(d['X'].op, 'ok')
        self.assertIn('being replaced', d['X'].text)
        # the old leg out (a dead DN's): still a replace, by its uuid
        st = status(('bA', 'uA', 'healthy'), (None, 'uX', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('X', uuid='uX'), leg('Y', 'joining', replaces='X')],
                        reach=Reach({'A', 'Y'})))
        self.assertEqual((d['Y'].op, d['Y'].args['old']), ('replace', 'uX'))
        self.assertEqual(d['X'].op, 'ok')               # not re-added while replaced

    def test_replace_waits_for_a_failing_old_leg(self):
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'failing'))
        d = by_leg(plan(st, [leg('A'), leg('X'), leg('Y', 'joining', replaces='X')]))
        self.assertEqual(d['Y'].op, 'pending')

    def test_replace_filling_then_done(self):
        lgs = [leg('A'), leg('X'), leg('Y', 'joining', replaces='X')]
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'healthy'),
                    ('bY', 'uY', 'filling', FILL))
        self.assertEqual(by_leg(plan(st, lgs))['Y'].op, 'ok')
        # the 4th slot during a replace of a 3-leg mirror
        st4 = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'healthy'), ('bX', 'uX', 'healthy'),
                     ('bY', 'uY', 'filling', FILL))
        lgs4 = [leg('A'), leg('B'), leg('X'), leg('Y', 'joining', replaces='X')]
        self.assertEqual([d.op for d in plan(st4, lgs4)], ['ok', 'ok', 'ok', 'ok'])
        # healthy while the old leg is still a slot: the agent finishes the replace
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'healthy'), ('bY', 'uY', 'healthy'))
        d = by_leg(plan(st, lgs))
        self.assertEqual((d['Y'].op, d['Y'].args['target'], d['Y'].args['leg']),
                         ('remove', 'X', 'uX'))
        # the old leg gone: a member, and X gone
        st = status(('bA', 'uA', 'healthy'), ('bY', 'uY', 'healthy'))
        d = by_leg(plan(st, lgs))
        self.assertEqual((d['Y'].op, d['Y'].args['gone']), ('member', 'X'))

    def test_replace_again_after_a_drop(self):
        # the replace dropped Y (a deadline, a fill error): its slot is empty again
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('X'), leg('Y', 'joining', replaces='X')]))
        self.assertEqual(d['Y'].op, 'replace')

    def test_replace_target_gone_is_an_add(self):
        st = status(('bA', 'uA', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('Y', 'joining', replaces='X')]))
        self.assertEqual(d['Y'].op, 'add')

    def test_held_join_and_its_target(self):
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'out'))
        d = by_leg(plan(st, [leg('A'), leg('X'), leg('Y', 'joining', replaces='X', hold=True)]))
        self.assertEqual((d['Y'].op, d['X'].op), ('held', 'readd'))

    def test_not_attached(self):
        st = status(('bA', 'uA', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('Y', 'joining')], attached={'A'}))
        self.assertEqual(d['Y'].op, 'pending')


class Leaving(unittest.TestCase):
    def test_filling_is_failed(self):
        st = status(('bA', 'uA', 'healthy'), ('bX', 'uX', 'healthy'),
                    ('bY', 'uY', 'filling', FILL))
        d = by_leg(plan(st, [leg('A'), leg('X'), leg('Y', 'leaving')]))
        self.assertEqual((d['Y'].op, d['Y'].args['leg']), ('fail', 'bY'))

    def test_removed_now_or_later(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'healthy'))
        d = by_leg(plan(st, [leg('A'), leg('B', 'leaving')]))
        self.assertEqual((d['B'].op, d['B'].args['leg']), ('remove', 'uB'))
        for gone in (status(('bA', 'uA', 'healthy')),
                     status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'removed'))):
            d = by_leg(plan(gone, [leg('A'), leg('B', 'leaving')]))
            self.assertEqual(d['B'].op, 'gone')

    def test_failing(self):
        st = status(('bA', 'uA', 'healthy'), ('bB', 'uB', 'failing'))
        self.assertEqual(by_leg(plan(st, [leg('A'), leg('B', 'leaving')]))['B'].op, 'pending')


class Strays(unittest.TestCase):
    def test_a_slot_no_leg_names(self):
        st = status(('bA', 'uA', 'healthy'), ('bZ', 'uZ', 'out'))
        ds = plan(st, [leg('A')])
        self.assertEqual(ops(ds), [('ok', 'A'), ('stray', None)])
        self.assertEqual(ds[-1].slot.slot, 1)


class Pure(unittest.TestCase):
    def test_parse_refused_leg(self):
        self.assertEqual(legs.parse_refused_leg('start refused: no valid superblock: leg x-n1'),
                         ('no valid superblock', 'x-n1'))
        self.assertIsNone(legs.parse_refused_leg('start refused: healthy legs missing: u1'))
        self.assertIsNone(legs.parse_refused_leg(
            'start refused: a forced start needs a fresh term, larger than every term on its '
            'legs (and taken from etcd, larger than any term ever used): term 1 given, leg '
            'x-n1 holds term 3'))
        self.assertIsNone(legs.parse_refused_leg(None))

    def test_readd_refusal(self):
        self.assertEqual(legs.readd_refusal(E(-errno.EBUSY, 'busy')), 'busy')
        self.assertEqual(legs.readd_refusal(E(-errno.EALREADY, 'x')), 'done')
        self.assertEqual(legs.readd_refusal(E(-116, 'newer term')), 'lineage')
        self.assertEqual(legs.readd_refusal(E(-errno.EINVAL, 'bdev b has no usable superblock '
                                              '(x); add it as a new leg')), 'new')
        for code in (errno.ENOTSUP, errno.EPERM, errno.ENOENT):
            self.assertEqual(legs.readd_refusal(E(-code, 'x')), 'new')
        self.assertEqual(legs.readd_refusal(E(-errno.EINVAL, 'bdev b belongs to another '
                                              'array')), 'foreign')
        self.assertEqual(legs.readd_refusal(E(-errno.EIO, 'x')), 'error')

    def test_slots_and_reports(self):
        st = status(('bA', 'uA', 'healthy'), (None, 'uB', 'out'))
        self.assertEqual(legs.used_slots(st), 2)
        self.assertEqual([x.slot for x in legs.slots_of(st)], [0, 1])
        reps = legs.state_reports(st, [leg('A', uuid='uA'), leg('B', uuid='uB'),
                                       leg('C', 'joining', state='absent'),
                                       leg('D', state='healthy')], bdev_of)
        self.assertEqual(reps, [('B', {'state': 'out'}), ('D', {'state': 'absent'})])
        reps = legs.state_reports(st, [leg('A')], bdev_of)
        self.assertEqual(reps, [('A', {'uuid': 'uA'})])
        self.assertEqual(legs.slot_ref(legs.slots_of(st)[1]), 'uB')
        self.assertEqual(legs.slot_ref(None, 'bQ'), 'bQ')


# -- issued by an agent ----------------------------------------------------------------------------

class LegTarget(test_cn.FakeTarget):
    """test_cn's FakeTarget with the mirror's leg calls (slots by uuid or bdev), its rate and
    scrub."""

    def _m(self, name):
        if name not in self.mirrors:
            raise E(-errno.ENODEV, 'not found')
        return self.mirrors[name]

    def _slot(self, st, ref):
        for x in st['legs']:
            if x['state'] != 'empty' and ref in (x.get('uuid'), x.get('bdev')):
                return x
        return None

    def _free(self, st):
        used = [x for x in st['legs'] if x['state'] != 'empty']
        if len(used) >= 3:
            raise E(-errno.ENOSPC, 'mirror %s already has 3 legs (use replace)' % st['name'])
        x = next(x for x in st['legs'] if x['state'] == 'empty')
        return x

    def m_dnv_mirror_start(self, name, legs, term, lease_group, force=None, **kw):
        if force:
            # a forced start skips the start rule (mirror DESIGN 7.4): fewer legs than S's
            sb = self.disks.sb[self._leg_nqn(legs[0])]
            n = sb['nlegs']
            sb['nlegs'] = len(legs)
            try:
                # force: never a clean start (dnv_start_decide)
                st = test_cn.FakeTarget.m_dnv_mirror_start(self, name, legs, term, lease_group,
                                                           force=True, **kw)
            finally:
                sb['nlegs'] = n
            st['forced'] = True
            st['warning'] = 'a forced start may lose writes'
            return st
        return test_cn.FakeTarget.m_dnv_mirror_start(self, name, legs, term, lease_group, **kw)

    def m_dnv_mirror_readd_leg(self, name, bdev):
        x = self._slot(self._m(name), bdev)
        if x is None:
            raise E(-errno.ENOENT, 'bdev %s is not a member of mirror %s' % (bdev, name))
        x['state'] = 'filling'
        x['fill'] = {'mode': 'catchup', 'done': 0, 'total': 1}
        return True

    def m_dnv_mirror_add_leg(self, name, bdev, wipe=None):
        st = self._m(name)
        x = self._free(st)
        x.update(bdev=bdev, uuid=self.uuid(), state='filling',
                 fill={'mode': 'copy', 'done': 0, 'total': 2})
        return True

    def m_dnv_mirror_replace_leg(self, name, old, new, deadline_s, wipe=None):
        st = self._m(name)
        if self._slot(st, old) is None:
            raise E(-errno.ENOENT, 'mirror %s has no leg %s' % (name, old))
        x = next(x for x in st['legs'] if x['state'] == 'empty')
        x.update(bdev=new, uuid=self.uuid(), state='filling',
                 fill={'mode': 'copy', 'done': 0, 'total': 2})
        return True

    def m_dnv_mirror_remove_leg(self, name, leg):
        x = self._slot(self._m(name), leg)
        if x is None:
            raise E(-errno.ENOENT, 'mirror %s has no leg %s' % (name, leg))
        x.update(bdev='', uuid=None, state='empty', fill=None)
        return True

    def m_dnv_mirror_fail_leg(self, name, leg):
        x = self._slot(self._m(name), leg)
        x.update(state='out', fill=None)
        return True

    def m_dnv_mirror_set_options(self, name, rate_mib_s=None, deadline_ms=None):
        self._m(name)['rate_mib_s'] = rate_mib_s
        return True

    def m_dnv_mirror_scrub(self, name, action, rate_mib_s=None, regions=None):
        self._m(name)['scrub'] = {'action': action, 'regions': regions}
        return True


class Agent(test_cn.Base):
    """Pool p1 up on CN A (three legs per mirror); the leg step of its data mirror issued
    directly (legs.step)."""

    def setUp(self):
        test_cn.Base.setUp(self)
        self.fakes['cn_a'] = LegTarget(self.disks)
        self.a = self.up()
        self.sync(self.a, 'cn_a')
        self.f = self.fakes['cn_a']
        self.g = self.p.slices[0].data_groups[0]

    def run_step(self):
        a = self.a
        self.sync(a, 'cn_a')
        s = a.syncups()[0]
        g = next(x for x in s['slices'][0]['groups'] if x['id'] == names.hex16(self.g.id))
        P = cn.Probe(a.c)
        mname = names.group_mirror(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.g.id)
        bd = {lg['id']: names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id,
                                       lg['id']) for lg in g['legs']
              if P.ctrlr(names.leg_ctrlr(self.r.cluster, self.r.cn('cn_a').id, self.p.id,
                                         lg['id']))}
        rows = node.Rows()
        n = len(a.reports)
        ds = legs.step(a, s, g, mname, P.mirror(mname), P, rows, bd)
        return ds, rows, a.reports[n:], mname

    def slot(self, mname, leg_id):
        b = names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id, leg_id)
        return next(x for x in self.f.mirrors[mname]['legs'] if x.get('bdev') == b)

    def test_nothing_to_do_reads_only(self):
        mark = self.logs['cn_a'].mark()
        ds, rows, reps, _m = self.run_step()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.logs['cn_a'].writes_since(mark), [])
        self.assertEqual(reps, [])

    def test_readd_and_report(self):
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[1]
        self.slot(mname, lg.id)['state'] = 'out'
        ds, rows, reps, _m = self.run_step()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.slot(mname, lg.id)['state'], 'filling')
        self.assertIn(('leg_readd'), [e['event'] for e in self.a.timeline])
        self.assertEqual(lg.state, 'filling')           # reported after the re-add

    def test_hooks_around_the_rpc(self):
        # a test's hook right before the RPC (no timeline entry) and the event's right after
        # it: legflows.FillWatch reads both sides' counters there
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[1]
        self.slot(mname, lg.id)['state'] = 'out'
        seen = []

        def hook(when):
            def fn(e):
                seen.append((when, e['event'], e['mirror'], e['leg'],
                             [m for m, _ in self.f.calls].count('dnv_mirror_readd_leg')))
            return fn
        self.a.hooks.update(before_leg_readd=hook('before'), leg_readd=hook('after'))
        n = len(self.a.timeline)
        self.run_step()
        h = names.hex16(lg.id)
        self.assertEqual(seen, [('before', 'leg_readd', mname, h, 0),
                                ('after', 'leg_readd', mname, h, 1)])
        self.assertEqual([e['event'] for e in self.a.timeline[n:]], ['leg_readd'])
        # an add after a lineage's remove: the hook before the add
        lg2 = self.g.legs[2]
        self.slot(mname, lg2.id)['state'] = 'out'
        self.forced_leg(0)              # a superblock without a forced-start record
        self.f.fail['dnv_mirror_readd_leg'] = E(-116, 'bdev x was written by a newer term '
                                                '(1000 > 3)')
        adds = []
        self.a.hooks['before_leg_add'] = lambda e: adds.append(
            [m for m, _ in self.f.calls].count('dnv_mirror_add_leg'))
        self.run_step()
        self.assertEqual(adds, [0])
        self.assertEqual([m for m, _ in self.f.calls].count('dnv_mirror_add_leg'), 1)

    def test_stale_lineage_is_removed_and_added_with_wipe(self):
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        self.slot(mname, lg.id)['state'] = 'out'
        self.forced_leg(0)              # a superblock without a forced-start record
        self.f.fail['dnv_mirror_readd_leg'] = E(-116, 'bdev x was written by a newer term '
                                                '(1000 > 3)')
        ds, rows, reps, _m = self.run_step()
        self.assertTrue(rows.all_ok(), rows.problems())
        # the agent reads the leg's superblock (a forced-start record?) between them
        calls = [m for m, _ in self.f.calls if m != 'dnvtest_read_raw']
        i = calls.index('dnv_mirror_readd_leg')
        self.assertEqual(calls[i + 1:i + 3], ['dnv_mirror_remove_leg', 'dnv_mirror_add_leg'])
        add = [p for m, p in self.f.calls if m == 'dnv_mirror_add_leg'][-1]
        self.assertTrue(add['wipe'])
        self.assertIn('lineage_wiped', [e['event'] for e in self.a.timeline])
        self.assertIn('another lineage', rows.of('%s leg %s' % (mname, names.hex16(lg.id)))[-1]
                      ['text'])

    def forced_leg(self, forced_term, forced_generation=2):
        """The fake answers dnvtest_read_raw of any leg with a superblock (slot A) whose
        forced-start record has forced_term and forced_generation (term 0: none)."""
        import base64
        import sbdecode
        sb = sbdecode.Superblock()
        sb.major = sbdecode.MAJOR
        sb.array_uuid = sb.leg_uuid = sb.instance = '11111111-2222-4333-8444-555555555555'
        sb.term, sb.generation = 1000, 3
        sb.block_size, sb.region_blocks, sb.data_offset_blocks = 4096, 256, 256
        sb.data_blocks, sb.map_area_bytes = 256 * 62, 6 * 4096
        sb.members = [(sb.leg_uuid, sbdecode.HEALTHY)]
        sb.forced_term, sb.forced_generation = forced_term, forced_generation if forced_term else 0
        sb.forced_left_out_mask = 0x2 if forced_term else 0
        raw = sbdecode.encode(sb) + bytes(4096)

        def read_raw(bdev, offset_blocks, num_blocks):
            data = raw[offset_blocks * 4096:(offset_blocks + num_blocks) * 4096]
            return {'status': 'success', 'data': base64.b64encode(data).decode('ascii')}
        self.f.m_dnvtest_read_raw = read_raw

    def test_stale_lineage_with_a_forced_record_waits_for_a_person(self):
        """Another lineage wrote the leg and its superblock carries a forced-start record: no
        remove, no add with wipe, a pending row and the event lineage_held, until a person's
        confirmation (Record.confirm_lineage_wipe) of that record for the term; then the remove
        and the add with wipe, and the confirmation is used up."""
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        self.slot(mname, lg.id)['state'] = 'out'
        self.forced_leg(1000)
        stale = E(-116, 'bdev x was written by a newer term (1000 > 3)')
        self.f.fail['dnv_mirror_readd_leg'] = stale
        mark = len(self.f.calls)
        ds, rows, reps, _m = self.run_step()
        label = '%s leg %s' % (mname, names.hex16(lg.id))
        row = rows.of(label)[-1]
        self.assertEqual(row['status'], 'pending')
        self.assertIn('forced-start record (term 1000, generation 2)', row['text'])
        self.assertNotIn('dnv_mirror_remove_leg', [m for m, _ in self.f.calls[mark:]])
        self.assertNotIn('dnv_mirror_add_leg', [m for m, _ in self.f.calls[mark:]])
        held = [e for e in self.a.timeline if e['event'] == 'lineage_held']
        self.assertEqual([(e['leg'], e['forced_term'], e['forced_generation']) for e in held],
                         [(names.hex16(lg.id), 1000, 2)])
        self.r.confirm_lineage_wipe(self.p, self.g, [(lg.id, 1000, 2)])
        self.f.fail['dnv_mirror_readd_leg'] = stale
        mark = len(self.f.calls)
        ds, rows, reps, _m = self.run_step()
        self.assertIn('another lineage', rows.of(label)[-1]['text'])
        calls = [m for m, _ in self.f.calls[mark:] if m != 'dnvtest_read_raw']
        i = calls.index('dnv_mirror_readd_leg')
        self.assertEqual(calls[i + 1:i + 3], ['dnv_mirror_remove_leg', 'dnv_mirror_add_leg'])
        # used once: the record dropped it, and the next syncup carries none
        self.assertIsNone(self.g.lineage_ok)
        self.assertIn((names.hex16(self.p.id), 'lineage_wiped', names.hex16(self.g.id), None),
                      [tuple(x) for x in reps])

    def stale_with_record(self, mname, lg, forced_term=1000, forced_generation=2):
        """Leg lg out, its re-add refused -ESTALE, its superblock carrying that record; the
        step's (rows, label, the mirror RPCs it wrote)."""
        self.slot(mname, lg.id)['state'] = 'out'
        self.forced_leg(forced_term, forced_generation)
        self.f.fail['dnv_mirror_readd_leg'] = E(-116, 'bdev x was written by a newer term '
                                                '(1000 > 3)')
        mark = len(self.f.calls)
        _ds, rows, _reps, _m = self.run_step()
        label = '%s leg %s' % (mname, names.hex16(lg.id))
        return rows, label, [m for m, _ in self.f.calls[mark:]
                             if m.startswith('dnv_mirror_') and m != 'dnv_mirror_get']

    def test_lineage_confirmation_of_another_record_is_not_used(self):
        """The confirmation names the record the person saw; the leg now holds another one
        (another generation, another term): held again."""
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        for ft, fg in ((1000, 3), (999, 2)):
            self.r.confirm_lineage_wipe(self.p, self.g, [(lg.id, ft, fg)])
            rows, label, writes = self.stale_with_record(mname, lg, 1000, 2)
            self.assertEqual(rows.of(label)[-1]['status'], 'pending', (ft, fg))
            self.assertEqual(writes, ['dnv_mirror_readd_leg'], (ft, fg))

    def test_lineage_confirmation_of_another_leg_is_not_used(self):
        _ds, _rows, _r, mname = self.run_step()
        lg, other = self.g.legs[2], self.g.legs[1]
        self.r.confirm_lineage_wipe(self.p, self.g, [(other.id, 1000, 2)])
        rows, label, writes = self.stale_with_record(mname, lg)
        self.assertEqual(rows.of(label)[-1]['status'], 'pending')
        self.assertEqual(writes, ['dnv_mirror_readd_leg'])
        self.assertEqual([x['id'] for x in self.g.lineage_ok['legs']], [other.id])

    def test_lineage_confirmation_of_an_older_term_is_not_used(self):
        """A confirmation given before a promotion is not handed to the new term."""
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        self.r.confirm_lineage_wipe(self.p, self.g, [(lg.id, 1000, 2)])
        self.sync(self.a, 'cn_a')
        s = self.a.syncups()[0]
        g = next(x for x in s['slices'][0]['groups'] if x['id'] == names.hex16(self.g.id))
        self.assertTrue(legs.lineage_confirmed(g, int(s['term']), names.hex16(lg.id),
                                               (1000, 2)))
        self.assertFalse(legs.lineage_confirmed(g, int(s['term']) + 1, names.hex16(lg.id),
                                                (1000, 2)))
        self.r.promote(self.p, 'cn_a')
        self.sync(self.a, 'cn_a')
        s = self.a.syncups()[0]
        g = next(x for x in s['slices'][0]['groups'] if x['id'] == names.hex16(self.g.id))
        self.assertNotIn('lineage_ok', g)

    def test_lineage_unreadable_superblock_holds_the_leg(self):
        """Fail closed. The superblock read fails (here: no dnvtest_read_raw) or no slot decodes:
        a pending row, nothing removed or wiped; once it reads without a record, the leg is
        wiped and added."""
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        label = '%s leg %s' % (mname, names.hex16(lg.id))
        self.slot(mname, lg.id)['state'] = 'out'
        stale = E(-116, 'bdev x was written by a newer term (1000 > 3)')
        for read in (None, 'zeros'):
            if read == 'zeros':
                import base64
                self.f.m_dnvtest_read_raw = lambda bdev, offset_blocks, num_blocks: {
                    'status': 'success',
                    'data': base64.b64encode(bytes(4096 * num_blocks)).decode('ascii')}
            self.f.fail['dnv_mirror_readd_leg'] = stale
            mark = len(self.f.calls)
            _ds, rows, _reps, _m = self.run_step()
            row = rows.of(label)[-1]
            self.assertEqual(row['status'], 'pending', read)
            self.assertIn('could not be read', row['text'])
            self.assertEqual([m for m, _ in self.f.calls[mark:] if m.startswith('dnv_mirror_')
                              and m != 'dnv_mirror_get'], ['dnv_mirror_readd_leg'], read)
        held = [e for e in self.a.timeline if e['event'] == 'lineage_held']
        self.assertTrue(held and all(e.get('unreadable') for e in held), held)
        self.forced_leg(0)
        self.f.fail['dnv_mirror_readd_leg'] = stale
        _ds, rows, _reps, _m = self.run_step()
        self.assertIn('another lineage', rows.of(label)[-1]['text'])

    def test_lineage_held_once_per_hold(self):
        """A held leg is refused on every pass, its event is written once."""
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        for _ in range(3):
            rows, label, _w = self.stale_with_record(mname, lg)
            self.assertEqual(rows.of(label)[-1]['status'], 'pending')
        self.assertEqual([e['event'] for e in self.a.timeline].count('lineage_held'), 1)
        rows, label, _w = self.stale_with_record(mname, lg, 1000, 5)    # another record
        self.assertEqual([e['event'] for e in self.a.timeline].count('lineage_held'), 2)

    def test_stale_lineage_without_a_forced_record_is_wiped_at_once(self):
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        self.slot(mname, lg.id)['state'] = 'out'
        self.forced_leg(0)
        self.f.fail['dnv_mirror_readd_leg'] = E(-116, 'written by a newer term')
        ds, rows, reps, _m = self.run_step()
        self.assertIn('another lineage', rows.of('%s leg %s' % (mname, names.hex16(lg.id)))[-1]
                      ['text'])

    def test_an_add_right_after_the_remove_waits(self):
        # the mirror answers the remove before the slot is empty: the add -ENOSPC at 3 legs is
        # pending, and the next pass re-adds (refused: no slot) and adds
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        label = '%s leg %s' % (mname, names.hex16(lg.id))
        self.slot(mname, lg.id)['state'] = 'out'
        self.forced_leg(0)              # a superblock without a forced-start record
        self.f.fail['dnv_mirror_readd_leg'] = E(-116, 'bdev x was written by a newer term')
        self.f.fail['dnv_mirror_add_leg'] = E(-errno.ENOSPC, 'mirror x already has 3 legs '
                                              '(use replace)')
        ds, rows, reps, _m = self.run_step()
        self.assertEqual([x['status'] for x in rows.problems()], ['pending'])
        self.assertIn('the add next pass', rows.of(label)[-1]['text'])
        self.assertIn('lineage_wiped', [e['event'] for e in self.a.timeline])
        mark = len(self.f.calls)
        ds, rows, reps, _m = self.run_step()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual([m for m, _ in self.f.calls[mark:] if m.startswith('dnv_mirror_')
                          and m != 'dnv_mirror_get'],
                         ['dnv_mirror_readd_leg', 'dnv_mirror_add_leg'])
        self.assertEqual(self.slot(mname, lg.id)['state'], 'filling')

    def test_no_slot_and_no_room_is_an_error(self):
        # no slot was removed: -ENOSPC is no passing state
        _ds, _rows, _r, mname = self.run_step()
        lg = self.g.legs[2]
        self.slot(mname, lg.id).update(bdev='', uuid=None, state='empty')
        self.f.fail['dnv_mirror_add_leg'] = E(-errno.ENOSPC, 'mirror x already has 3 legs')
        ds, rows, reps, _m = self.run_step()
        self.assertEqual([x['status'] for x in rows.problems()], ['error'])

    def test_another_array_writes_nothing(self):
        _ds, _rows, _r, mname = self.run_step()
        self.slot(mname, self.g.legs[2].id)['state'] = 'out'
        self.f.fail['dnv_mirror_readd_leg'] = E(-errno.EINVAL, 'bdev x belongs to another '
                                                'array')
        mark = len(self.f.calls)
        ds, rows, reps, _m = self.run_step()
        self.assertEqual([x['status'] for x in rows.problems()], ['error'])
        self.assertEqual([m for m, _ in self.f.calls[mark:] if m.startswith('dnv_mirror_')
                          and m != 'dnv_mirror_get'], ['dnv_mirror_readd_leg'])

    def test_replace_through_to_the_end(self):
        r, p = self.r, self.p
        _ds, _rows, _r, mname = self.run_step()
        x = self.g.legs[2]
        y = r.add_leg(p, self.g, 'dn1', replaces=x)
        r.provision_all(p)
        self.sync(self.a, 'cn_a')
        rows = self.a.converge()                # attaches Y; its leg step starts the replace
        self.assertTrue(rows.all_ok(), rows.problems())
        ds, rows, reps, _m = self.run_step()
        self.assertEqual([d.op for d in ds if d.leg == names.hex16(y.id)], ['ok'])   # filling
        rp = [p_ for m, p_ in self.f.calls if m == 'dnv_mirror_replace_leg'][-1]
        self.assertEqual((rp['old'], rp['deadline_s'], rp['wipe']),
                         (self.slot(mname, x.id).get('uuid') or self.slot(mname, x.id)['bdev'],
                          legs.REPLACE_DEADLINE_S, True))
        # the copy ends, the mirror removes X: Y a member, X gone from the record
        ys = self.slot(mname, y.id)
        ys.update(state='healthy', fill=None)
        self.slot(mname, x.id).update(bdev='', uuid=None, state='empty')
        ds, rows, reps, _m = self.run_step()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(y.role, 'member')
        self.assertNotIn(x, self.g.legs)
        self.assertEqual([k for _sp, k, _o, _s in reps].count('leg_gone'), 1)

    def test_rate(self):
        self.r.set_rate(self.p, 8)
        ds, rows, reps, mname = self.run_step()
        self.assertEqual([p['rate_mib_s'] for m, p in self.f.calls
                          if m == 'dnv_mirror_set_options'], [8])
        self.assertEqual(self.f.mirrors[mname]['rate_mib_s'], 8)

    def test_refresh_and_scrub(self):
        out = legs.refresh_bitmaps(self.a, self.p.id)
        self.assertEqual(len(out), 2)
        self.assertTrue(all(t == 0 for _m, t, _n in self.f.given))
        mark = len(self.f.given)
        legs.scrub(self.a, self.p.id, self.g.id, 'start', rate_mib_s=4)
        mname = names.group_mirror(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.g.id)
        self.assertEqual([m for m, _t, _n in self.f.given[mark:]], [mname])
        self.assertEqual(self.f.mirrors[mname]['scrub'], {'action': 'start', 'regions': None})
        legs.scrub(self.a, self.p.id, self.g.id, 'repair', regions=[3])
        self.assertEqual(self.f.mirrors[mname]['scrub'], {'action': 'repair', 'regions': [3]})
        self.assertEqual(len(self.f.given), mark + 1)


class Start(test_cn.Base):
    """legs.start: the retry without a refused joining leg, and the forced start."""

    def setUp(self):
        test_cn.Base.setUp(self)
        self.a = self.up()
        self.f = self.fakes['cn_a']
        self.g = self.p.slices[0].data_groups[0]

    def call(self, fails=(), force=None):
        a = self.a
        self.sync(a, 'cn_a')
        s = a.syncups()[0]
        g = dict(next(x for x in s['slices'][0]['groups'] if x['id'] == names.hex16(self.g.id)))
        if force is not None:
            g['force'] = force
        cid = self.r.cn('cn_a').id
        bd = {lg['id']: names.leg_bdev(self.r.cluster, cid, self.p.id, lg['id'])
              for lg in g['legs']}
        calls = []

        def fake_start(name, legs_, term, lease_group, **kw):
            calls.append((list(legs_), kw))
            if fails:
                raise fails.pop(0)
            return {'name': name, 'warning': 'writes may have been lost' if kw.get('force')
                    else None, 'forced': bool(kw.get('force'))}
        a.c.dnv_mirror_start = fake_start
        rows = node.Rows()
        n = len(a.reports)
        res = legs.start(a, s, g, 'mname', bd, rows, {'lease_ms': 10000})
        return res, rows, calls, a.reports[n:], bd

    def test_without_a_refused_joining_leg(self):
        y = self.r.add_leg(self.p, self.g, 'dn1')
        (res, given), rows, calls, _r, bd = self.call(
            fails=[E(-errno.EIO, 'start refused: no valid superblock: leg %s'
                     % names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id, y.id))])
        self.assertEqual(len(calls), 2)
        self.assertEqual(len(calls[0][0]), 4)
        self.assertEqual(len(calls[1][0]), 3)
        self.assertNotIn(names.hex16(y.id), given)
        self.assertTrue(rows.all_ok(), rows.problems())

    def test_a_refused_member_with_joining_legs_given(self):
        # a joining side holding another array's superblock wins the reference-leg tie: the
        # member is refused as foreign; started again without every joining leg
        y = self.r.add_leg(self.p, self.g, 'dn1')
        lg = self.g.legs[0]
        b = names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id, lg.id)
        (res, given), rows, calls, _r, bd = self.call(
            fails=[E(-errno.EINVAL, 'start refused: leg belongs to another array: leg %s' % b)])
        self.assertEqual(len(calls), 2)
        self.assertEqual(len(calls[0][0]), 4)
        self.assertEqual(len(calls[1][0]), 3)
        self.assertIn(b, calls[1][0])
        self.assertNotIn(bd[names.hex16(y.id)], calls[1][0])
        self.assertNotIn(names.hex16(y.id), given)
        self.assertTrue(rows.all_ok(), rows.problems())
        # refused again without them: an error row, no more tries
        (res, given), rows, calls, _r, bd = self.call(
            fails=[E(-errno.EINVAL, 'start refused: leg belongs to another array: leg %s' % b)
                   for _ in range(2)])
        self.assertIsNone(res)
        self.assertEqual(len(calls), 2)
        self.assertEqual(rows[-1]['status'], 'error')

    def test_a_refused_member_is_an_error(self):
        lg = self.g.legs[0]
        b = names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id, lg.id)
        (res, given), rows, calls, _r, _bd = self.call(
            fails=[E(-errno.EIO, 'start refused: no valid superblock: leg %s' % b)])
        self.assertIsNone(res)
        self.assertEqual(len(calls), 1)
        self.assertEqual([x['status'] for x in rows], ['error'])

    def test_missing_legs_pending(self):
        (res, given), rows, calls, _r, _bd = self.call(
            fails=[E(-errno.EAGAIN, 'start refused: healthy legs missing: '
                     '11111111-2222-4333-8444-555555555555')])
        self.assertIsNone(res)
        self.assertEqual(rows[-1]['status'], 'pending')

    def test_forced_start(self):
        a1, b1 = self.g.legs[0], self.g.legs[1]
        t = self.r.confirm_forced_start(self.p, self.g, [a1, b1])
        f = self.r.syncup_cntlr(self.p, 'cn_a')['slices'][0]['groups'][1]['force']
        (res, given), rows, calls, reps, bd = self.call(force=f)
        self.assertEqual(calls[0][1].get('force'), True)
        self.assertEqual(calls[0][0], [bd[names.hex16(a1.id)], bd[names.hex16(b1.id)]])
        self.assertEqual(given, [names.hex16(a1.id), names.hex16(b1.id)])
        self.assertEqual([k for _sp, k, _o, _s in reps], ['forced'])
        self.assertIsNone(self.g.force)                 # consumed
        self.assertIn('writes may have been lost', rows[-1]['text'])
        self.assertEqual(self.r.pool(self.p).term, t)

    def test_forced_start_refused_is_consumed(self):
        self.r.confirm_forced_start(self.p, self.g, [self.g.legs[0]])
        f = self.r.syncup_cntlr(self.p, 'cn_a')['slices'][0]['groups'][1]['force']
        (res, given), rows, calls, reps, bd = self.call(
            force=f, fails=[E(-116, 'start refused: a forced start needs a fresh term')])
        self.assertIsNone(res)
        self.assertEqual(len(calls), 1)
        self.assertEqual(rows[-1]['status'], 'error')
        self.assertIsNone(self.g.force)

    def test_forced_start_waits_for_its_legs(self):
        self.r.confirm_forced_start(self.p, self.g, [self.g.legs[0]])
        f = dict(self.r.syncup_cntlr(self.p, 'cn_a')['slices'][0]['groups'][1]['force'])
        f['legs'] = ['00000000000000ff']
        (res, given), rows, calls, reps, bd = self.call(force=f)
        self.assertEqual((res, calls, reps), (None, [], []))
        self.assertEqual(rows[-1]['status'], 'pending')


if __name__ == '__main__':
    unittest.main()
