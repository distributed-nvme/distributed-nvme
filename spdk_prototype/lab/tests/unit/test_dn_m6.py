# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the DN agent's test wrappers: an error or delay bdev the converge makes over a
side before its export and exports instead, again after a restart of the target, and deletes
before the side's lvol. Against test_dn's in-memory DN target, with the error and delay bdev
methods added (no SPDK, no socket)."""

import errno
import os
import sys
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

import test_dn  # noqa: E402  (the fake DN target and the agent's set-up)
from dnvlab import dn, names  # noqa: E402


class WrapTarget(test_dn.FakeTarget):
    """test_dn's FakeTarget with bdev_error_* and bdev_delay_*: a wrapper claims its base, so
    the base lvol cannot be deleted while it exists."""

    def _wrap(self, name, base, kind):
        b = self._bdev(base)
        if b is None:
            raise test_dn._enoent(base)
        if name in self.bdevs:
            raise test_dn._err(-errno.EEXIST, os.strerror(errno.EEXIST))
        self.bdevs[name] = {'name': name, 'aliases': [], 'block_size': 4096,
                            'num_blocks': b['num_blocks'], 'uuid': name, 'base': b['name'],
                            'driver_specific': {kind: {}}}
        return name

    def m_bdev_error_create(self, base_name, uuid=None):
        self._wrap('EE_' + base_name, base_name, 'error')
        return True

    def m_bdev_error_delete(self, name):
        if name not in self.bdevs:
            raise test_dn._enoent(name)
        del self.bdevs[name]
        return True

    def m_bdev_delay_create(self, name, base_bdev_name, avg_read_latency, p99_read_latency,
                            avg_write_latency, p99_write_latency, uuid=None):
        return self._wrap(name, base_bdev_name, 'delay')

    def m_bdev_delay_delete(self, name):
        return self.m_bdev_error_delete(name)

    def m_bdev_lvol_delete(self, name):
        b = self._bdev(name)
        if b is not None and any(x.get('base') == b['name'] for x in self.bdevs.values()):
            raise test_dn._err(-errno.EBUSY, os.strerror(errno.EBUSY))
        return test_dn.FakeTarget.m_bdev_lvol_delete(self, name)


class Pure(unittest.TestCase):
    def test_names_and_params(self):
        self.assertEqual(dn.wrap_name('error', 'dnv-x/d4-1-2', 1, 2), 'EE_dnv-x/d4-1-2')
        self.assertEqual(dn.wrap_name('delay', 'a', 1, 2),
                         'dnvlab-dl-0000000000000001-0000000000000002')
        m, p = dn.wrap_create('delay', 'a', 1, 2)
        self.assertEqual(m, 'bdev_delay_create')
        self.assertEqual((p['base_bdev_name'], p['avg_write_latency'], p['p99_read_latency']),
                         ('a', 0, 0))
        self.assertEqual(dn.wrap_create('error', 'a', 1, 2), ('bdev_error_create',
                                                               {'base_name': 'a'}))
        self.assertEqual(dn.wrap_delete('error', 'EE_a'), ('bdev_error_delete', {'name': 'EE_a'}))
        self.assertEqual(dn.wrap_delete('delay', 'x')[0], 'bdev_delay_delete')
        with self.assertRaises(ValueError):
            dn.wrap_name('passthru', 'a', 1, 2)


class Wrappers(unittest.TestCase):
    """test_dn.Agent's set-up (pool p1, its sides on dn1; its tests are not run again here)
    over WrapTarget."""

    tearDown = test_dn.Agent.tearDown
    agent = test_dn.Agent.agent
    push = test_dn.Agent.push
    legs = test_dn.Agent.legs

    def setUp(self):
        test_dn.Agent.setUp(self)
        self.fake = WrapTarget({'/img/dn1.img': 4 * 1024 ** 3})

    def sides(self):
        """{leg id: side alias} of dn1's sides."""
        return {lg.id: names.side_alias(self.c, self.d.id, self.p.id, side.id)
                for lg, side in self.legs()}

    def wrap_all(self, kind):
        """Sides made but not provisioned yet: their wrappers asked for, then the export."""
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        for alias in self.sides().values():
            self.a.test_wrap[alias] = {'kind': kind}
        dn.apply_reports(self.r, rows.reports, provision=True)
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        return rows

    def ns_bdev(self, leg_id):
        s = self.fake.subs[names.leg_nqn(self.c, self.p.id, leg_id)]
        return s['namespaces'][0]['bdev_name']

    def test_made_before_the_export(self):
        self.wrap_all('error')
        calls = [m for m, _ in self.fake.calls]
        self.assertLess(calls.index('bdev_error_create'), calls.index('nvmf_subsystem_add_ns'))
        for lid, alias in self.sides().items():
            self.assertEqual(self.ns_bdev(lid), 'EE_' + alias)
            self.assertEqual(self.a.export_bdev[alias], 'EE_' + alias)
        # nothing to do: reads only
        mark = self.log.mark()
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.log.writes_since(mark), [])

    def test_made_again_after_a_restart(self):
        self.wrap_all('delay')
        self.fake.restart()                 # the process: bdevs, subsystems gone; disks kept
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        calls = self.fake.calls
        last_load = max(i for i, (m, _) in enumerate(calls) if m == 'bdev_lvol_load_lvstore')
        made = {p['name']: i for i, (m, p) in enumerate(calls)
                if m == 'bdev_delay_create' and i > last_load}
        self.assertEqual(len(made), len(self.sides()))
        added = {p['namespace']['bdev_name']: i for i, (m, p) in enumerate(calls)
                 if m == 'nvmf_subsystem_add_ns' and i > last_load}
        for name, i in made.items():
            self.assertLess(i, added[name])         # each wrapper before its own export
        for lid in self.sides():
            self.assertTrue(self.ns_bdev(lid).startswith(dn.WRAP_DELAY_PREFIX))

    def test_deleted_before_the_side(self):
        self.wrap_all('error')
        md = self.p.slices[0].md_group.legs[0]
        alias = self.sides()[md.id]
        sides = [s for s in self.r.syncup_sides('dn1') if s['leg'] != names.hex16(md.id)]
        self.a.syncup(sides=sides)
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        calls = [m for m, p in self.fake.calls]
        i_del = calls.index('bdev_error_delete')
        i_sub = calls.index('nvmf_delete_subsystem')
        i_lv = calls.index('bdev_lvol_delete')
        self.assertLess(i_sub, i_del)
        self.assertLess(i_del, i_lv)
        self.assertNotIn('EE_' + alias, self.fake.bdevs)
        self.assertNotIn(alias, self.a.test_wrap)
        self.assertNotIn(alias, self.a.export_bdev)
        self.assertEqual(len(self.store.sides()), 1)

    def test_a_wrapper_that_cannot_be_made(self):
        self.push()
        rows = self.a.converge()
        for alias in self.sides().values():
            self.a.test_wrap[alias] = {'kind': 'error'}
        dn.apply_reports(self.r, rows.reports, provision=True)
        self.fake.m_bdev_error_create = lambda base_name, uuid=None: (_ for _ in ()).throw(
            test_dn._err(-errno.ENOMEM, 'no memory'))
        self.push()
        rows = self.a.converge()
        errs = [x for x in rows.problems() if x['status'] == 'error']
        self.assertEqual(len(errs), len(self.sides()))
        self.assertEqual(self.fake.subs, {})        # nothing exported without its wrapper


if __name__ == '__main__':
    unittest.main()
