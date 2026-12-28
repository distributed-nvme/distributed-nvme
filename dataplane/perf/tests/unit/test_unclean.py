# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/unclean_load.py's configurations with the base nvme (a real drive over
userspace NVMe): the same clusters and metadata pages as the aio base, so that the two compare
page for page; the default bases beside it; --nvme-blk4k (the base through dnv_blk4k: namespace,
adapter, split, store), its refusals and what its output says. Only the pure planning functions
and the nvme attach against a fake client are called: no process, no device."""

import os
import subprocess
import sys
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import unclean_load as U  # noqa: E402


def args(bases, **kw):
    a = dict(U.FULL)
    a.update({'bases': bases, 'ratios': [10, 25, 100], 'malloc_mib': 2048, 'mem_mb': 1024})
    a.update(kw)
    return types.SimpleNamespace(**a)


class NvmeBase(unittest.TestCase):

    def test_same_store_as_aio(self):
        cfgs = U.plan_configs(args(['aio', 'nvme']))
        aio = [c for c in cfgs if c['base'] == 'aio']
        nvme = [c for c in cfgs if c['base'] == 'nvme']
        self.assertEqual(len(nvme), 3)
        for x, y in zip(aio, nvme):
            for k in ('ratio', 'lvs_ratio', 'clusters', 'md_pages', 'mem_mb'):
                self.assertEqual(x[k], y[k], k)
        self.assertEqual(nvme[-1]['md_pages'], 262144)
        self.assertIsNone(U.check_plan(args(['nvme']), nvme))

    def test_names_and_defaults(self):
        self.assertIn('nvme', U.BASES)
        self.assertEqual(U.NVME_BASE, U.NVME_NS + 'p0')
        self.assertEqual(U.NVME_NS, U.NVME_CTRLR + 'n1')
        self.assertNotEqual(U.NVME_BASE, U.BASE)

    def test_the_kits_recovery_line(self):
        """The kit's x_unclean checks the same line of a dirty load."""
        from dnvperf.stacks import dnv
        self.assertEqual(dnv.RECOVERY_LINE, U.RECOVERY_LINE)

    def test_malloc_still_scales(self):
        cfgs = U.plan_configs(args(['nvme', 'malloc']))
        m = [c for c in cfgs if c['base'] == 'malloc']
        self.assertEqual(m[0]['lvs_ratio'], 10 * 262144 // 2048)


class NvmeBlk4k(unittest.TestCase):
    """--nvme-blk4k: the nvme base through the adapter, as the dnv stack's DNs have their
    stores on a drive of 512-byte blocks."""

    def test_names(self):
        self.assertEqual(U.NVME_BLK4K, U.NVME_CTRLR + '4k')
        self.assertEqual(U.NVME_BASE_BLK4K, U.NVME_BLK4K + 'p0')
        self.assertNotEqual(U.NVME_BASE_BLK4K, U.NVME_BASE)

    def test_the_option_needs_the_nvme_base(self):
        here = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..',
                            'unclean_load.py')
        r = subprocess.run([sys.executable, '-B', here, '--plan', '--nvme-blk4k'],
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.assertEqual(r.returncode, 2)
        self.assertIn('--nvme-blk4k puts the base nvme under dnv_blk4k: it needs nvme in '
                      '--bases', r.stderr)
        r = subprocess.run([sys.executable, '-B', here, '--plan', '--quick', '--bases',
                            'nvme,malloc', '--nvme-traddr', '0000:00:1f.0', '--nvme-blk4k'],
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn('nvme base ucnvme4kp0: the split over dnv_blk4k ucnvme4k over the '
                      'namespace ucnvmen1 of 512-byte blocks (--nvme-blk4k)', r.stdout)

    def test_the_namespaces_block_size(self):
        bdf = '0000:00:1f.0'
        self.assertIsNone(U.nvme_problem(512, True, bdf))
        self.assertIsNone(U.nvme_problem(4096, False, bdf))
        why = U.nvme_problem(4096, True, bdf)
        self.assertIn('owner\'s to decide: stop and ask', why)
        self.assertIn(bdf, why)
        self.assertIn('takes --nvme-blk4k', U.nvme_problem(512, False, bdf))
        self.assertIn('takes a namespace of 512-byte blocks', U.nvme_problem(1024, True, bdf))
        self.assertNotIn('--nvme-blk4k', U.nvme_problem(1024, False, bdf))

    def config(self, blk4k, ns_bs=512):
        a = types.SimpleNamespace(nvme_traddr='0000:00:1f.0', slice_gib=16, nvme_blk4k=blk4k)
        cfg = object.__new__(U.Config)
        cfg.a, cfg.out = a, {'samples': []}
        cfg.nvme, cfg.aio = True, False
        cfg.blk4k = blk4k
        cfg.base = U.NVME_BASE_BLK4K if blk4k else U.NVME_BASE
        calls = []
        nblocks = 3750 * 1024 ** 3 // ns_bs

        def call(method, params=None):
            calls.append((method, dict(params or {})))
            if method == 'bdev_get_bdevs':
                n = params['name']
                if n == U.NVME_NS:
                    return [{'name': n, 'block_size': ns_bs, 'num_blocks': nblocks}]
                return [{'name': n, 'block_size': 4096, 'num_blocks': 16 * 1024 ** 3 // 4096}]
            if method == 'dnv_blk4k_create':
                return {'name': params['name'], 'base': params['base'], 'block_size': 4096,
                        'base_block_size': ns_bs, 'factor': 8}
            return True
        cfg.c = types.SimpleNamespace(call=call)
        return cfg, calls

    def test_the_attach_under_the_adapter_made_again_at_each_start(self):
        cfg, calls = self.config(True)
        emitted = []
        with mock.patch.object(U, 'emit', emitted.append), mock.patch.object(U, 'log'):
            cfg.attach_nvme()
            self.assertEqual([m for m, _ in calls], [
                'bdev_nvme_attach_controller', 'bdev_get_bdevs', 'dnv_blk4k_create',
                'bdev_split_create', 'bdev_get_bdevs'])
            self.assertEqual(calls[2][1], {'name': U.NVME_BLK4K, 'base': U.NVME_NS})
            self.assertEqual(calls[3][1], {'base_bdev': U.NVME_BLK4K, 'split_count': 1,
                                           'split_size_mb': 16 * 1024})
            self.assertEqual(calls[4][1], {'name': U.NVME_BASE_BLK4K})
            self.assertEqual(cfg.out['nvme'], {
                'traddr': '0000:00:1f.0', 'ns_block_size': 512, 'adapter': 'dnv_blk4k',
                'base_bdev': U.NVME_BASE_BLK4K, 'store_block_size': 4096, 'attaches': 1})
            self.assertEqual(emitted, ['UNCLEAN-NVME traddr=0000:00:1f.0 ns_block_size=512 '
                                       'adapter=dnv_blk4k base=ucnvme4kp0 store_block_size=4096'])
            # a crash's restart attaches again: the adapter made again, the line not repeated
            del calls[:]
            cfg.attach_nvme()
            self.assertIn(('dnv_blk4k_create', {'name': U.NVME_BLK4K, 'base': U.NVME_NS}), calls)
            self.assertEqual(cfg.out['nvme']['attaches'], 2)
            self.assertEqual(len(emitted), 1)

    def test_the_attach_without_the_option(self):
        cfg, calls = self.config(False, ns_bs=4096)
        with mock.patch.object(U, 'emit'), mock.patch.object(U, 'log'):
            cfg.attach_nvme()
        self.assertNotIn('dnv_blk4k_create', [m for m, _ in calls])
        self.assertEqual(calls[2][1]['base_bdev'], U.NVME_NS)
        self.assertEqual(cfg.out['nvme']['adapter'], None)

    def test_the_refusals_make_nothing(self):
        for blk4k, bs, needle in ((True, 4096, 'owner'), (False, 512, '--nvme-blk4k')):
            cfg, calls = self.config(blk4k, ns_bs=bs)
            with mock.patch.object(U, 'emit'), mock.patch.object(U, 'log'):
                with self.assertRaises(U.TestFail) as cm:
                    cfg.attach_nvme()
            self.assertIn(needle, str(cm.exception))
            self.assertEqual([m for m, _ in calls], ['bdev_nvme_attach_controller',
                                                     'bdev_get_bdevs'])

    def test_its_output_says_so(self):
        s = {'ratio': 10, 'md_pages': 1638, 'kind': 'dirty', 'rep': 1, 'seconds': 0.5,
             'base': 'nvme', 'reads': 1, 'read_mib': 0.1, 'read_wait_s': 0.1, 'writes': 0,
             'recovery': 1, 'lvols_opened': 8, 'restart_s': 1.0, 'adapter': 'dnv_blk4k'}
        self.assertTrue(U.sample_line(s).endswith(' restart_s=1.00 adapter=dnv_blk4k'))
        self.assertIn(' base=nvme ', U.sample_line(s))   # the table still groups it as nvme
        s['adapter'] = None
        self.assertNotIn('adapter', U.sample_line(s))
        a = types.SimpleNamespace(bases=['nvme', 'malloc'], nvme_blk4k=True)
        self.assertIn('(--nvme-blk4k)', U.nvme_base_text(a))
        a.nvme_blk4k = False
        self.assertIn('namespace ucnvmen1 of 4096-byte blocks', U.nvme_base_text(a))
        self.assertEqual(U.nvme_base_text(types.SimpleNamespace(bases=['aio'])), '')


if __name__ == '__main__':
    unittest.main()
