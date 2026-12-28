# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the World's topology for the leg-operation cases: a case's own options over
the runner's (World(ctx, needs={'dn4': True}), a flow's world_needs) and dn4's core. No process
is started; the images' folder is a temporary one."""

import argparse
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import world  # noqa: E402


class Overrides(unittest.TestCase):

    def setUp(self):
        self.quiet = mock.patch.object(world, 'log')
        self.quiet.start()
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.quiet.stop()
        self.tmp.cleanup()

    def world(self, name, args=None, **needs):
        ctx = mock.Mock(tdir=os.path.join(self.tmp.name, name), args=args, procs={})
        with mock.patch.object(world, 'IMG_ROOT', os.path.join(self.tmp.name, 'img')):
            return world.World(ctx, epoch=1765000000, needs=needs or None)

    def test_default_has_three_dns(self):
        w = self.world('a')
        self.assertEqual(w.dn_names(), ('dn1', 'dn2', 'dn3'))
        self.assertEqual([d.name for d in w.record.dns], ['dn1', 'dn2', 'dn3'])

    def test_dn4_override(self):
        w = self.world('b', dn4=True)
        self.assertEqual(w.dn_names(), ('dn1', 'dn2', 'dn3', 'dn4'))
        self.assertEqual([d.name for d in w.record.dns], ['dn1', 'dn2', 'dn3', 'dn4'])
        self.assertEqual(w.record.dn('dn4').port, 4424)

    def test_override_wins_over_the_runner(self):
        args = argparse.Namespace(dn4=False, cn_cores=2)
        w = self.world('c', args=args, dn4=True)
        self.assertTrue(w.args.dn4)
        self.assertEqual(w.args.cn_cores, 2)
        self.assertFalse(args.dn4)          # the runner's options are not changed

    def test_unknown_override(self):
        with self.assertRaises(ValueError):
            self.world('d', no_such_option=1)

    def test_dn4_core(self):
        w = self.world('e', dn4=True)
        self.assertEqual(w.spec('dn4').cores, world.DN4_CORES_SINGLE)
        self.assertEqual(w.spec('dn3').cores, '0x40')
        taken = {int(w.spec(n).cores, 16) for n in ('cn_a', 'cn_b', 'dn1', 'dn2', 'dn3',
                                                    'host')}
        self.assertNotIn(int(world.DN4_CORES_SINGLE, 16), taken)
        w2 = self.world('f', args=argparse.Namespace(cn_cores=2), dn4=True)
        self.assertEqual(w2.spec('dn4').cores, '0x40')      # shared with dn3


if __name__ == '__main__':
    unittest.main()
