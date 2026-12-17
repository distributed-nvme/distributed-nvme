# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the CN agent's converge with the leg step and the start forms hooked in (cn.py
step 7; legs.py): an out leg re-added and reported, a held one left alone, a joining leg added and
made a member, the rate set, a forced start from a confirmation, a start again without a
refused joining leg, and a converge with nothing to do issuing reads only. Against
test_legs' pretend CN target (no SPDK, no socket)."""

import errno
import os
import sys
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

import test_cn  # noqa: E402
import test_legs  # noqa: E402  (LegTarget)
from dnvlab import names  # noqa: E402

E = test_cn.E


class Converge(test_cn.Base):
    def setUp(self):
        test_cn.Base.setUp(self)
        self.fakes['cn_a'] = test_legs.LegTarget(self.disks)
        self.a = self.up()
        self.f = self.fakes['cn_a']
        self.g = self.p.slices[0].data_groups[0]
        self.cid = self.r.cn('cn_a').id
        self.mname = names.group_mirror(self.r.cluster, self.cid, self.p.id, self.g.id)
        self.again()

    def again(self):
        self.sync(self.a, 'cn_a')
        return self.a.converge()

    def bdev(self, lg):
        return names.leg_bdev(self.r.cluster, self.cid, self.p.id, lg.id)

    def slot(self, lg):
        return next(x for x in self.f.mirrors[self.mname]['legs'] if x.get('bdev') == self.bdev(lg))

    def mirror_writes(self, mark):
        return [m for m, _ in self.f.calls[mark:] if m.startswith('dnv_mirror_')
                and m != 'dnv_mirror_get']

    def test_nothing_to_do(self):
        mark = self.logs['cn_a'].mark()
        rows = self.again()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.logs['cn_a'].writes_since(mark), [])

    def test_out_leg_readded(self):
        lg = self.g.legs[1]
        self.slot(lg)['state'] = 'out'
        mark = len(self.f.calls)
        rows = self.again()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.mirror_writes(mark), ['dnv_mirror_readd_leg'])
        self.assertEqual(lg.state, 'filling')

    def test_held_leg_left_alone(self):
        lg = self.g.legs[1]
        self.r.hold_leg(self.p, lg)
        self.slot(lg)['state'] = 'out'
        mark = len(self.f.calls)
        rows = self.again()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.mirror_writes(mark), [])
        self.assertEqual(lg.state, 'out')
        self.r.hold_leg(self.p, lg, False)
        self.again()
        self.assertEqual(self.mirror_writes(mark), ['dnv_mirror_readd_leg'])

    def test_unreachable_leg_pending(self):
        lg = self.g.legs[1]
        self.slot(lg)['state'] = 'out'
        cname = names.leg_ctrlr(self.r.cluster, self.cid, self.p.id, lg.id)
        self.f.ctrlrs[cname]['ctrlrs'][0]['state'] = 'resetting'
        mark = len(self.f.calls)
        rows = self.again()
        self.assertEqual([x['status'] for x in rows.problems()], ['pending'])
        self.assertEqual(self.mirror_writes(mark), [])

    def test_joining_leg_added_then_member(self):
        # a 2-leg data group: remove its third leg from the record and the mirror first
        x = self.g.legs[2]
        self.r.leave_leg(self.p, x)
        self.again()                            # removed
        self.assertEqual(x.state, 'absent')
        self.again()                            # reported gone
        self.assertNotIn(x, self.g.legs)
        y = self.r.add_leg(self.p, self.g, 'dn3')
        self.r.provision_all(self.p)
        mark = len(self.f.calls)
        rows = self.again()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertIn('dnv_mirror_add_leg', self.mirror_writes(mark))
        add = [p for m, p in self.f.calls if m == 'dnv_mirror_add_leg'][-1]
        self.assertTrue(add['wipe'])
        self.slot(y).update(state='healthy', fill=None)
        self.again()
        self.assertEqual((y.role, y.state), ('member', 'healthy'))
        self.assertEqual(self.slot(y)['uuid'], y.uuid)

    def test_rate(self):
        self.r.set_rate(self.p, 4)
        self.again()
        self.assertEqual({st['rate_mib_s'] for st in self.f.mirrors.values()}, {4})
        mark = len(self.f.calls)
        self.again()
        self.assertEqual(self.mirror_writes(mark), [])


class Starts(test_cn.Base):
    """Pool p1 made on CN A; a new term for the same cntlr (its old stack torn down first,
    then every mirror started)."""

    def setUp(self):
        test_cn.Base.setUp(self)
        self.fakes['cn_a'] = test_legs.LegTarget(self.disks)
        self.a = self.up()
        self.g = self.p.slices[0].data_groups[0]

    def test_forced_start_through_the_converge(self):
        a1 = self.g.legs[0]
        t = self.r.confirm_forced_start(self.p, self.g, [a1])
        f = self.fakes['cn_a']
        self.sync(self.a, 'cn_a')
        self.a.converge()
        starts = [p for m, p in f.calls if m == 'dnv_mirror_start']
        forced = [p for p in starts if p.get('force')]
        self.assertEqual(len(forced), 1)
        self.assertEqual(forced[0]['term'], t)
        self.assertEqual(len(forced[0]['legs']), 1)
        self.assertIsNone(self.g.force)
        self.assertIn('forced_start', [e['event'] for e in self.a.timeline])

    def test_a_forced_start_waits_one_lease(self):
        """A forced start is never clean (step 13's evidence): the pool released in order, so
        the metadata mirror starts clean, and the data group's forced start of the fresh term
        still keeps the lease wait."""
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(self.a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        t = self.r.confirm_forced_start(self.p, self.g, list(self.g.legs))
        f = self.fakes['cn_a']
        n = len(self.sleeps)
        self.sync(self.a, 'cn_a')
        self.assert_ok(self.a.converge())
        forced = [p for m, p in f.calls if m == 'dnv_mirror_start' and p.get('force')]
        self.assertEqual([p['term'] for p in forced], [t])
        md = names.group_mirror(self.r.cluster, self.r.cn('cn_a').id, self.p.id,
                                self.p.slices[0].md_group.id)
        dm = names.group_mirror(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.g.id)
        self.assertEqual((f.mirrors[md]['clean_start'], f.mirrors[dm]['clean_start'],
                          f.mirrors[dm]['forced']), (True, False, True))
        self.assertEqual(len(self.sleeps), n + 1)
        ev = [e for e in self.a.timeline if e['event'] in ('lease_skipped', 'lease_waited')
              and e.get('term') == t]
        self.assertEqual([e['event'] for e in ev], ['lease_waited'])
        self.assertEqual(ev[0]['evidence'], ['mirror %s: a forced start' % dm])

    def test_start_again_without_a_joining_leg(self):
        y = self.r.add_leg(self.p, self.g, 'dn1')
        self.r.provision_all(self.p)
        self.r.promote(self.p, 'cn_a')
        f = self.fakes['cn_a']
        yb = names.leg_bdev(self.r.cluster, self.r.cn('cn_a').id, self.p.id, y.id)
        real = f.m_dnv_mirror_start

        def start(name, legs, term, lease_group, **kw):
            if yb in legs:
                raise E(-errno.EIO, 'start refused: no valid superblock: leg %s' % yb)
            return real(name, legs, term, lease_group, **kw)
        f.m_dnv_mirror_start = start
        self.sync(self.a, 'cn_a')
        rows = self.a.converge()
        mname = names.group_mirror(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.g.id)
        self.assertIn(mname, f.mirrors)
        self.assertIn('without it', rows.of('%s leg %s' % (mname, names.hex16(y.id)))[0]['text'])


if __name__ == '__main__':
    unittest.main()
