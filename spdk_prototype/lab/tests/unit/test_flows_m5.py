# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows_m5's pure helpers: the parameter subset check of a standby's RPCs,
call order checks, the stale-stack order (P-62), an unload's retries, the teardown ladder's
expected sets and their comparison. The agreement of the suite's cases with the flows is in
test_flows.py. No socket, no SPDK."""

import errno
import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import cn, flows_m5 as f5, model  # noqa: E402


class Helpers(unittest.TestCase):
    def test_subset_problems(self):
        have = {'nqn': 'q', 'namespace': {'bdev_name': 'g', 'nsid': 1, 'uuid': 'u'}, 'x': 1}
        self.assertEqual(f5.subset_problems(have, {'nqn': 'q', 'namespace': {'nsid': 1}}), [])
        self.assertEqual(f5.subset_problems(have, {'namespace': {'nsid': 2}}, 'add_ns '),
                         ['add_ns namespace.nsid 1, want 2'])
        self.assertEqual(f5.subset_problems(None, {'a': 1}), ['a None, want 1'])

    def test_order_problems(self):
        ms = ['a', 'set_mode', 'attach', 'set_mode']
        self.assertEqual(f5.order_problems(ms, 'a', 'attach'), [])
        self.assertTrue(f5.order_problems(ms, 'set_mode', 'attach'))
        self.assertEqual(f5.order_problems(ms, 'zz', 'attach'), [])

    def test_teardown_before_attach(self):
        good = ['dnv_mirror_freeze', 'nvmf_subsystem_listener_set_ana_state',
                'bdev_lvol_unload_lvstore', 'dnv_mirror_delete', 'bdev_nvme_detach_controller',
                'bdev_nvme_attach_controller', 'dnv_mirror_start']
        self.assertEqual(f5.teardown_before_attach(good), [])
        late = good[:5] + ['bdev_nvme_attach_controller', 'bdev_nvme_detach_controller']
        self.assertIn('after the first attach', f5.teardown_before_attach(late)[0])
        self.assertIn('no dnv_mirror_freeze', f5.teardown_before_attach(good[1:])[0])
        self.assertIn('no bdev_nvme_attach_controller',
                      f5.teardown_before_attach(good[:5])[0])

    def test_unload_retry_problems(self):
        def rec(lvs, error=None, result=None):
            x = {'method': 'bdev_lvol_unload_lvstore', 'params': {'lvs_name': lvs}}
            if error is not None:
                x['error'] = {'code': error, 'message': 'x'}
            else:
                x['result'] = result
            return x
        busy, nomem, eio = -errno.EBUSY, -errno.ENOMEM, -errno.EIO
        self.assertEqual(f5.unload_retry_problems([]), [])
        self.assertEqual(f5.unload_retry_problems([rec('s', result=True)]), [])
        self.assertEqual(f5.unload_retry_problems([rec('s', busy), rec('s', nomem),
                                                   rec('s', result=True)]), [])
        # an abandoned unload may end with -EIO (its clean state not written)
        self.assertEqual(f5.unload_retry_problems([rec('s', busy), rec('s', eio)]), [])
        self.assertEqual(f5.unload_retry_problems([rec('a', busy), rec('b', result=True),
                                                   rec('a', result=True)]), [])
        p = f5.unload_retry_problems([rec('s', result=True), rec('s', result=True)])
        self.assertEqual(len(p), 1)
        self.assertIn('sent again after True', p[0])
        p = f5.unload_retry_problems([rec('s', busy)])
        self.assertIn('the last unload answered', p[0])


class Ladder(unittest.TestCase):
    def test_expect_matches_the_agent_layers(self):
        """The expected sets agree with the CN agent's layers per level (cn.layers_of)."""
        for level in model.LEVELS:
            e = f5.ladder_expect(level)
            lay = cn.layers_of(cn.PRIMARY, level)
            self.assertEqual(e['primary']['subsystem'], cn.SUBSYSTEM in lay, level)
            self.assertEqual(e['primary']['ctrlrs'] > 0, cn.LEGS in lay, level)
            self.assertEqual(e['primary']['mirrors'] > 0, cn.MIRRORS in lay, level)
            self.assertEqual(e['primary']['concats'] > 0, cn.CONCATS in lay, level)
            self.assertEqual(e['primary']['stores'] > 0, cn.STORES in lay, level)
            self.assertEqual(e['primary']['gate'] == 'active', cn.BASES in lay, level)
            self.assertEqual(e['primary']['listener'] == 'optimized', cn.OPTIMIZED in lay, level)
            self.assertEqual(e['primary']['gate_mode'], cn.gate_mode_of(level), level)
            self.assertEqual(e['standby']['subsystem'],
                             cn.SUBSYSTEM in cn.layers_of(cn.STANDBY, level), level)

    def test_table(self):
        rw = f5.ladder_expect('readwrite')
        self.assertEqual((rw['primary']['ctrlrs'], rw['primary']['mirrors'], rw['dn']['exports']),
                         (6, 2, 6))
        ns = f5.ladder_expect('no_side')
        self.assertEqual((ns['primary']['ctrlrs'], ns['primary']['gate'], ns['dn']['exports'],
                          ns['dn']['sides']), (0, 'no_base', 0, 6))
        dis = f5.ladder_expect('disable')
        self.assertEqual((dis['primary']['subsystem'], dis['standby']['gate'], dis['dn']['sides']),
                         (False, None, 6))

    def test_problems(self):
        want = f5.ladder_expect('no_redund')
        have = {'primary': dict(want['primary']), 'standby': dict(want['standby']),
                'dn': {'dn1': {'sides': 2, 'exports': 2}, 'dn2': {'sides': 2, 'exports': 2},
                       'dn3': {'sides': 2, 'exports': 2}}}
        have['primary']['gate_mode'] = 'fail_all'       # a released gate's mode is not judged
        self.assertEqual(f5.ladder_problems(have, want), [])
        have['primary']['mirrors'] = 2
        have['dn']['dn3']['exports'] = 0
        probs = f5.ladder_problems(have, want)
        self.assertEqual(probs, ['primary: mirrors 2, want 0', 'DNs: exports 4, want 6'])


if __name__ == '__main__':
    unittest.main()
