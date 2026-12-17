# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the record's leg-operation parts: leg roles, replaces, holds, the agent's leg
reports, the forced-start confirmation and what the syncups carry; and the "pool sound" and
model checks counting legs by role. Files in a temporary folder."""

import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names  # noqa: E402
from dnvlab import status as lstatus  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

_h = names.hex16


class Roles(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.tmp.name, 'etcd.json')
        r = model.Record(self.path, creation_epoch=1765000000)
        for i in range(4):
            r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.r = r
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'], dns=['dn1', 'dn2', 'dn3'])
        self.md = self.p.slices[0].md_group
        self.d0 = self.p.slices[0].data_groups[0]

    def tearDown(self):
        self.tmp.cleanup()

    def leg_d(self, cn, leg):
        sy = self.r.syncup_cntlr(self.p, cn)
        for slc in sy['slices']:
            for g in slc['groups']:
                for lg in g['legs']:
                    if lg['id'] == _h(leg.id):
                        return g, lg
        raise AssertionError('leg %s not in the syncup' % leg.id)

    def test_defaults_and_round_trip(self):
        lg = self.md.legs[0]
        self.assertEqual((lg.role, lg.replaces, lg.hold, lg.uuid), ('member', None, False, None))
        self.assertEqual(model.member_legs(self.md), self.md.legs)
        y = self.r.add_leg(self.p, self.d0, 'dn4', replaces=self.d0.legs[2], hold=True)
        self.r.report(self.p, 'leg', lg.id, uuid='u-1', state='out')
        self.r.confirm_forced_start(self.p, self.md, [self.md.legs[1]])
        r2 = model.Record.load(self.path)
        self.assertEqual(r2.to_dict(), self.r.to_dict())
        y2 = r2.leg(r2.pool('p1'), y.id)
        self.assertEqual((y2.role, y2.replaces, y2.hold), ('joining', self.d0.legs[2].id, True))
        self.assertEqual(r2.group(r2.pool('p1'), self.md.id).force['legs'], [self.md.legs[1].id])
        self.assertEqual(r2.syncup_cntlr('p1', 'cn_a'), self.r.syncup_cntlr(self.p, 'cn_a'))

    def test_old_record_without_the_fields_loads(self):
        d = self.r.to_dict()
        for g in d['pools'][0]['slices'][0]['data_groups'] + [d['pools'][0]['slices'][0]
                                                              ['md_group']]:
            g.pop('force', None)
            for lg in g['legs']:
                for k in ('role', 'replaces', 'hold', 'uuid'):
                    lg.pop(k, None)
        p = model._pool(d['pools'][0])
        self.assertEqual({lg.role for _s, g in [(None, p.slices[0].md_group)]
                          for lg in g.legs}, {'member'})
        self.assertIsNone(p.slices[0].md_group.force)

    def test_add_leg_joining(self):
        r, p = self.r, self.p
        rev = p.revision
        y = r.add_leg(p, self.d0, 'dn4')
        self.assertEqual((y.role, y.state, y.replaces, y.hold), ('joining', 'absent', None,
                                                                 False))
        self.assertGreater(p.revision, rev)
        self.assertEqual(r.group_of_leg(p, y), self.d0)
        self.assertEqual(model.member_legs(self.d0), self.d0.legs[:3])
        self.assertEqual(y.side.size, sz.side_size(self.d0.data_size, p.region_size))
        # the leg as the agent sees it
        _g, d = self.leg_d('cn_a', y)
        self.assertEqual((d['role'], d['replaces'], d['hold'], d['uuid']),
                         ('joining', None, False, None))
        # a replace names a leg of the same group, never a joining one
        z = r.add_leg(p, self.d0, 'dn4', replaces=self.d0.legs[0].id)
        self.assertEqual(self.leg_d('cn_a', z)[1]['replaces'], _h(self.d0.legs[0].id))
        with self.assertRaises(model.RecordError):
            r.add_leg(p, self.d0, 'dn4', replaces=y)
        with self.assertRaises(model.RecordError):
            r.add_leg(p, self.d0, 'dn4', replaces=self.md.legs[0])

    def test_leave_and_hold(self):
        r, p = self.r, self.p
        lg = self.d0.legs[1]
        r.hold_leg(p, lg)
        self.assertTrue(self.leg_d('cn_a', lg)[1]['hold'])
        r.hold_leg(p, lg.id, False)
        self.assertFalse(lg.hold)
        y = r.add_leg(p, self.d0, 'dn4', replaces=lg)
        r.leave_leg(p, y)                       # a cancel: the replace no longer wanted
        self.assertEqual((y.role, y.replaces), ('leaving', None))
        r.leave_leg(p, lg)
        self.assertEqual(self.leg_d('cn_a', lg)[1]['role'], 'leaving')

    def test_leg_reports(self):
        r, p = self.r, self.p
        lg = self.md.legs[2]
        rev = p.revision
        r.report(p.id, 'leg', lg.id, uuid='abc', state='out')
        self.assertEqual((lg.uuid, lg.state), ('abc', 'out'))
        self.assertEqual(p.revision, rev + 1)
        r.report(p.id, 'leg', lg.id, uuid='abc', state='out')     # nothing new: no revision
        self.assertEqual(p.revision, rev + 1)
        with self.assertRaises(model.RecordError):
            r.report(p.id, 'leg', lg.id, state='bogus')
        r.report(p.id, 'leg', lg.id, role='member')       # a member already: nothing new
        self.assertEqual(p.revision, rev + 1)
        y = r.add_leg(p, self.md, 'dn4', replaces=lg)
        r.report(p.id, 'leg', y.id, state='healthy', role='member', uuid='y-u')
        self.assertEqual((y.role, y.replaces, y.state, y.uuid),
                         ('member', None, 'healthy', 'y-u'))
        with self.assertRaises(model.RecordError):
            r.report(p.id, 'leg', y.id, role='leaving')
        # gone: dropped, and a joining leg naming it no longer does
        z = r.add_leg(p, self.md, 'dn4', replaces=self.md.legs[0])
        gone = r.report(p.id, 'leg_gone', self.md.legs[0].id)
        self.assertNotIn(gone, self.md.legs)
        self.assertIsNone(z.replaces)
        self.assertIsNone(r.report(p.id, 'leg_gone', gone.id))     # repeated: nothing

    def test_member_report_of_a_leaving_leg(self):
        # role 'member' is only a joining leg's end: a leg the worker made leaving since the
        # agent's syncup stays leaving
        r, p = self.r, self.p
        lg = self.md.legs[0]
        r.leave_leg(p, lg)
        r.report(p.id, 'leg', lg.id, role='member', state='healthy')
        self.assertEqual((lg.role, lg.state), ('leaving', 'healthy'))

    def test_confirm_forced_start(self):
        r, p = self.r, self.p
        a1, b1 = self.d0.legs[0], self.d0.legs[1]
        t = p.term
        nt = r.confirm_forced_start(p, self.d0, [a1, b1.id])
        self.assertEqual(nt, t + 1)
        self.assertEqual(p.term, t + 1)
        self.assertEqual(r.primary(p).cn, r.cn('cn_a').id)
        f = self.d0.force
        self.assertEqual((f['term'], f['legs'], f['by']), (t + 1, [a1.id, b1.id], 'lab'))
        g, _ = self.leg_d('cn_a', a1)
        self.assertEqual(g['force']['term'], t + 1)
        self.assertEqual(g['force']['legs'], [_h(a1.id), _h(b1.id)])
        md_g = r.syncup_cntlr(p, 'cn_a')['slices'][0]['groups'][0]
        self.assertNotIn('force', md_g)
        # only for its term: a later promotion makes it stale
        r.promote(p, 'cn_a')
        self.assertNotIn('force', self.leg_d('cn_a', a1)[0])
        # consumed by the start's report (of its term only)
        r.promote(p, 'cn_a')
        r.confirm_forced_start(p, self.d0, [a1])
        r.report(p.id, 'forced', self.d0.id, term=1)
        self.assertIsNotNone(self.d0.force)
        r.report(p.id, 'forced', self.d0.id, term=p.term)
        self.assertIsNone(self.d0.force)

    def test_confirm_lineage_wipe(self):
        """A lineage confirmation names each leg with the forced-start record the person saw; it
        is handed only to its term; a second one in the same term adds its legs; each leg's
        entry is used once (report 'lineage_wiped')."""
        r, p = self.r, self.p
        a1, b1, c1 = self.d0.legs
        with self.assertRaises(model.RecordError):
            r.confirm_lineage_wipe(p, self.d0, [a1])            # no record named
        with self.assertRaises(model.RecordError):
            r.confirm_lineage_wipe(p, self.d0, [(a1, 0, 0)])    # no forced-start record
        with self.assertRaises(model.RecordError):
            r.confirm_lineage_wipe(p, self.d0, [(self.md.legs[0], 7, 2)])
        with self.assertRaises(model.RecordError):
            r.confirm_lineage_wipe(p, self.d0, [])
        self.assertIsNone(self.d0.lineage_ok)
        r.confirm_lineage_wipe(p, self.d0, [(a1, 7, 2)])
        r.confirm_lineage_wipe(p, self.d0, [(b1.id, 7, 3)])
        g, _ = self.leg_d('cn_a', a1)
        self.assertEqual(g['lineage_ok']['term'], p.term)
        self.assertEqual(g['lineage_ok']['legs'],
                         [{'id': _h(a1.id), 'forced_term': 7, 'forced_generation': 2},
                          {'id': _h(b1.id), 'forced_term': 7, 'forced_generation': 3}])
        r2 = model.Record.load(self.path)
        self.assertEqual(r2.syncup_cntlr('p1', 'cn_a'), self.r.syncup_cntlr(self.p, 'cn_a'))
        # used once: a1's entry dropped, b1's kept; a report for another leg changes nothing
        r.report(p.id, 'lineage_wiped', self.d0.id, leg=c1.id)
        self.assertEqual(len(self.d0.lineage_ok['legs']), 2)
        r.report(p.id, 'lineage_wiped', self.d0.id, leg=a1.id)
        self.assertEqual([x['id'] for x in self.d0.lineage_ok['legs']], [b1.id])
        r.report(p.id, 'lineage_wiped', self.d0.id, leg=b1.id)
        self.assertIsNone(self.d0.lineage_ok)
        # only for its term: after a promotion it is not handed, and the next one replaces it
        r.confirm_lineage_wipe(p, self.d0, [(a1, 7, 2)])
        r.promote(p, 'cn_a')
        self.assertNotIn('lineage_ok', self.leg_d('cn_a', a1)[0])
        r.confirm_lineage_wipe(p, self.d0, [(c1, 9, 1)])
        self.assertEqual([x['id'] for x in self.d0.lineage_ok['legs']], [c1.id])

    def test_confirm_refusals(self):
        r, p = self.r, self.p
        y = r.add_leg(p, self.d0, 'dn4')
        t = p.term
        with self.assertRaises(model.RecordError):
            r.confirm_forced_start(p, self.d0, [y])
        with self.assertRaises(model.RecordError):
            r.confirm_forced_start(p, self.d0, [self.md.legs[0]])
        with self.assertRaises(model.RecordError):
            r.confirm_forced_start(p, self.d0, [])
        r.demote_all(p)
        with self.assertRaises(model.RecordError):
            r.confirm_forced_start(p, self.d0, [self.d0.legs[0]])
        self.assertEqual(p.term, t)
        self.assertIsNone(self.d0.force)


class _Down(Exception):
    pass


class PoolSoundDnDown(unittest.TestCase):
    """status.pool_sound with a DN down (data_leg_fail_readd (d): a takeover served while dn1
    is dead): the DN is named, not raised as a connection error (ConnectionRefusedError from
    dn1's socket); the served checks still run."""

    class _Client:
        def __init__(self, name, down):
            self.name, self.down = name, down

        def call(self, method, params=None):
            if self.name in self.down:
                raise _Down('%s: connection refused' % self.name)
            return []

        def close(self):
            pass

    class _World:
        def __init__(self, r, down):
            self.record, self.down = r, down

        def alive(self, name):
            return name not in self.down

        def client(self, name, actor=None):
            return PoolSoundDnDown._Client(name, self.down)

    def test_a_dn_down_is_named(self):
        with tempfile.TemporaryDirectory() as d:
            r = model.Record(os.path.join(d, 'etcd.json'), creation_epoch=1765000000)
            for i in range(3):
                r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
            r.add_cn('cn_a', 4420, '127.0.0.1')
            r.add_cn('cn_b', 4430, '127.0.0.1')
            p = r.create_pool('p1', ['cn_a', 'cn_b'], dns=['dn1', 'dn2', 'dn3'])
            probs = lstatus.pool_sound(self._World(r, {'dn1'}), p)
            self.assertIn('dn1: not running (its leg exports not read)', probs)
            # the CNs' and the other DNs' checks ran (nothing listed on them here)
            self.assertTrue(any(x.startswith('cn_a: mirror') for x in probs), probs)
            self.assertTrue(any(x.startswith('dn2: leg') for x in probs), probs)


if __name__ == '__main__':
    unittest.main()
