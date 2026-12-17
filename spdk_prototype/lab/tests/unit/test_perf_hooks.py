# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of what the performance kit (perf/README.md) needs of the lab and of the mirror
harness, each a small addition that leaves the lab's own cases as they are: the harness's
SpdkProc with pci_allowed and extra binaries; the DN disk kinds pcie and aio-dev; a World from a
machine layout; the CNs' zero-on-allocate switch; the slice store's cluster size; the pool
option md_inline (metadata in data group 0). No process is started, no socket opened."""

import argparse
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvlab  # noqa: E402,F401  (puts the harness on sys.path)
from dnvlab import bitmap, cn, dn, flows, model, names, node, world  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402
import spdk_proc  # noqa: E402

BDF = '0000:00:1f.0'


def layout():
    """A machine layout of the kit's form (perf/README.md), resolved, one DN per disk kind."""
    return {'layout': 1, 'name': 'unit', 'numbers': 'discard', 'processes': {
        'cn_a': {'role': 'cn', 'cores': [0], 'mem_mb': 1024, 'port': 4420},
        'cn_b': {'role': 'cn', 'cores': [2], 'mem_mb': 1024, 'port': 4430},
        'dn1': {'role': 'dn', 'cores': [4], 'mem_mb': 768, 'port': 4421,
                'disk': {'kind': 'aio-file', 'size_gib': 1}},
        'dn2': {'role': 'dn', 'cores': [5], 'mem_mb': 768, 'port': 4422,
                'disk': {'kind': 'aio-dev', 'path': '/dev/nvme3n1'}},
        'dn3': {'role': 'dn', 'cores': [6, 7], 'mem_mb': 2048, 'port': 4423,
                'disk': {'kind': 'pcie', 'traddr': BDF}},
        'host': {'role': 'host', 'cores': '0x80', 'mem_mb': 768}}}


class SpdkProcPci(unittest.TestCase):
    """spdk_proc.SpdkProc(pci_allowed=...) and set_extra_binaries()."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.tmp.cleanup()

    def proc(self, **kw):
        return spdk_proc.SpdkProc('dn1', cores='0x10', mem_mb=768, log_dir=self.tmp.name, **kw)

    def test_no_pci_unless_asked(self):
        p = self.proc()
        self.assertEqual(p.pci_allowed, [])
        self.assertEqual(p.command(), [p.binary, '-m', '0x10', '-r', spdk_proc.sock_path('dn1'),
                                       '--disable-cpumask-locks', '--huge-unlink', '--no-pci',
                                       '-s', '768', '--wait-for-rpc'])

    def test_pci_allowed(self):
        p = self.proc(pci_allowed=['0000:00:1f.0', '0000:00:1e.0'], wait_for_rpc=False)
        cmd = p.command()
        self.assertNotIn('--no-pci', cmd)
        self.assertEqual(cmd[5:11], ['--disable-cpumask-locks', '--huge-unlink',
                                     '-A', '0000:00:1f.0', '-A', '0000:00:1e.0'])
        self.assertEqual(cmd[11:], ['-s', '768'])

    def test_extra_binaries(self):
        stock = os.path.join(self.tmp.name, 'perf', 'bin', 'spdk_tgt_stock')
        with mock.patch.object(spdk_proc, 'EXTRA_BINS', set()):
            self.assertFalse(spdk_proc._is_our_binary(stock))
            self.assertTrue(spdk_proc._is_our_binary(spdk_proc.DEFAULT_BIN))
            self.assertEqual(spdk_proc.set_extra_binaries([stock]), {stock})
            self.assertTrue(spdk_proc._is_our_binary(stock))
            self.assertTrue(spdk_proc._is_our_binary(spdk_proc.DEFAULT_BIN))
            self.assertFalse(spdk_proc._is_our_binary('/usr/bin/spdk_tgt'))
            spdk_proc.set_extra_binaries(())
            self.assertFalse(spdk_proc._is_our_binary(stock))


class DnDiskKinds(unittest.TestCase):
    """The record's disk kinds, their SyncupDn, and the DN agent's disk step for each."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'), creation_epoch=1765000000)

    def tearDown(self):
        self.tmp.cleanup()

    def test_syncup_default_unchanged(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', '/img/dn1.img', 4 * sz.GiB)
        d = self.r.syncup_dn('dn1')['disk']
        self.assertEqual(d, {'path': '/img/dn1.img', 'size': 4 * sz.GiB, 'block_size': 4096,
                             'fallocate': True})
        self.assertEqual(self.r.syncup_dn('dn1', fallocate=False)['disk']['fallocate'], False)

    def test_syncup_kinds(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', None, 0, kind='pcie', traddr=BDF)
        self.r.add_dn('dn2', 4422, '127.0.0.1', '/dev/nvme3n1', 0, kind='aio-dev',
                      fallocate=False)
        self.assertEqual(self.r.syncup_dn('dn1')['disk'],
                         {'path': None, 'size': 0, 'block_size': 4096, 'fallocate': True,
                          'kind': 'pcie', 'traddr': BDF})
        self.assertEqual(self.r.syncup_dn('dn2')['disk'],
                         {'path': '/dev/nvme3n1', 'size': 0, 'block_size': 4096,
                          'fallocate': False, 'kind': 'aio-dev'})
        r2 = model.Record.load(self.r.path)
        self.assertEqual(r2.syncup_dn('dn1'), self.r.syncup_dn('dn1'))
        self.assertEqual(r2.dn('dn2').disk.kind, 'aio-dev')

    def agent(self):
        st = node.DnStore(os.path.join(self.tmp.name, 'nodes', 'dn1'), self.r.cluster, 1, 'dn1')
        client = mock.Mock()
        return dn.DnAgent('dn1', client, st), client

    def nvme_bdev(self, name, traddr=BDF, bs=4096):
        return {'name': name, 'block_size': bs, 'num_blocks': 1 << 20,
                'driver_specific': {'nvme': [{'pci_address': traddr,
                                              'trid': {'trtype': 'PCIe', 'traddr': traddr}}]}}

    def test_disk_bdev_names(self):
        a, _ = self.agent()
        dk = names.disk_bdev(self.r.cluster, 1)
        self.assertEqual(a.disk_bdev_of({'disk': {'path': '/x'}}), dk)
        self.assertEqual(a.disk_bdev_of({'disk': {'kind': 'aio-dev', 'path': '/dev/x'}}), dk)
        self.assertEqual(a.disk_bdev_of({'disk': {'kind': 'pcie', 'traddr': BDF}}), dk + 'n1')

    def test_disk_problems_pcie(self):
        disk = {'kind': 'pcie', 'traddr': BDF, 'block_size': 4096, 'size': 0, 'fallocate': True}
        self.assertEqual(dn.disk_problems(self.nvme_bdev('x'), disk), ([], []))
        self.assertEqual(dn.disk_problems(self.nvme_bdev('x', traddr='00:1f.0'), disk), ([], []))
        errs, _ = dn.disk_problems(self.nvme_bdev('x', traddr='0000:00:1e.0'), disk)
        self.assertTrue(errs and 'want PCIe ' + BDF in errs[0], errs)
        errs, _ = dn.disk_problems(self.nvme_bdev('x', bs=512), disk)
        self.assertTrue(errs and '512-byte blocks' in errs[0] and BDF in errs[0], errs)
        self.assertIn(dn.DISK_CHOICE_512, errs[0])               # the way out, named
        self.assertIn('disk option blk4k', errs[0])
        aio = {'name': 'x', 'block_size': 4096, 'num_blocks': 8,
               'driver_specific': {'aio': {'filename': '/x', 'fallocate': True}}}
        self.assertEqual(dn.disk_problems(aio, disk)[0], ['not an NVMe bdev'])

    def test_disk_problems_aio_dev(self):
        disk = {'kind': 'aio-dev', 'path': '/dev/nvme3n1', 'block_size': 4096, 'size': 0,
                'fallocate': False}
        b = {'name': 'x', 'block_size': 4096, 'num_blocks': 8,
             'driver_specific': {'aio': {'filename': '/dev/nvme3n1', 'fallocate': False}}}
        self.assertEqual(dn.disk_problems(b, disk), ([], []))
        self.assertEqual(dn.disk_problems(b, dict(disk, fallocate=True))[0], [])
        self.assertTrue(dn.disk_problems(b, dict(disk, fallocate=True))[1])

    def test_converge_disk_pcie(self):
        a, client = self.agent()
        name = a.disk_name + 'n1'
        client.get_bdev.return_value = self.nvme_bdev(name)
        p = dn._Probe()
        rows = dn.DnRows()
        syncup = {'disk': {'kind': 'pcie', 'traddr': BDF, 'path': None, 'size': 0,
                           'block_size': 4096, 'fallocate': True}}
        self.assertTrue(a._converge_disk(syncup, p, rows))
        client.call.assert_called_once_with('bdev_nvme_attach_controller',
                                            {'name': a.disk_name, 'trtype': 'PCIe',
                                             'traddr': BDF})
        client.bdev_aio_create.assert_not_called()
        client.get_bdev.assert_called_once_with(name)
        self.assertEqual([(r['object'], r['status']) for r in rows], [(name, 'ok')])
        # present: nothing made again
        client.reset_mock()
        rows = dn.DnRows()
        self.assertTrue(a._converge_disk(syncup, p, rows))
        client.call.assert_not_called()
        # a namespace of 512-byte blocks: an error row, no store
        client.reset_mock()
        client.get_bdev.return_value = self.nvme_bdev(name, bs=512)
        rows = dn.DnRows()
        self.assertFalse(a._converge_disk(syncup, dn._Probe(), rows))
        self.assertEqual(rows[0]['status'], 'error')
        self.assertIn('512-byte blocks', rows[0]['text'])
        self.assertIn('disk option blk4k', rows[0]['text'])
        # a refused attach
        client.reset_mock()
        client.call.side_effect = dnv_rpc.RpcError(-19, 'No such device')
        rows = dn.DnRows()
        self.assertFalse(a._converge_disk(syncup, dn._Probe(), rows))
        self.assertIn('bdev_nvme_attach_controller of PCIe ' + BDF, rows[0]['text'])

    def test_converge_disk_aio_dev(self):
        a, client = self.agent()
        b = {'name': a.disk_name, 'block_size': 4096, 'num_blocks': 8,
             'driver_specific': {'aio': {'filename': '/dev/nvme3n1', 'fallocate': False}}}
        client.get_bdev.return_value = b
        rows = dn.DnRows()
        syncup = {'disk': {'kind': 'aio-dev', 'path': '/dev/nvme3n1', 'size': 0,
                           'block_size': 4096, 'fallocate': False}}
        self.assertTrue(a._converge_disk(syncup, dn._Probe(), rows))
        client.bdev_aio_create.assert_called_once_with(a.disk_name, '/dev/nvme3n1',
                                                       block_size=4096, fallocate=False)
        client.call.assert_not_called()
        rows = dn.DnRows()
        self.assertFalse(a._converge_disk({'disk': dict(syncup['disk'], kind='nbd')},
                                          dn._Probe(), rows))
        self.assertIn("disk kind 'nbd'", rows[0]['text'])

    def test_store_on_the_pcie_namespace(self):
        a, client = self.agent()
        own = a.store_name
        p = dn._Probe()
        p.lvstores = [{'name': own, 'base_bdev': a.disk_name + 'n1', 'cluster_size': sz.MiB,
                       'free_clusters': 10, 'total_data_clusters': 10}]
        rows = dn.DnRows()
        s = a._converge_store({'disk': {'kind': 'pcie', 'traddr': BDF}, 'formatted': True}, p,
                              rows)
        self.assertIs(s, p.lvstores[0])
        client.bdev_lvol_load_lvstore.assert_not_called()

    # -- the disk option blk4k: dnv_blk4k between the disk and the store ----------------------

    def adapter_bdev(self, name, base, base_blocks=1 << 20, base_bs=512):
        n = base_blocks * base_bs // 4096
        return {'name': name, 'block_size': 4096, 'num_blocks': n,
                'driver_specific': {'dnv_blk4k': {'name': name, 'base': base, 'factor': 8,
                                                  'base_block_size': base_bs,
                                                  'base_num_blocks': base_blocks,
                                                  'block_size': 4096, 'num_blocks': n}}}

    def aio_bdev(self, name, path='/img/dn1.img', bs=512, blocks=1 << 20):
        return {'name': name, 'block_size': bs, 'num_blocks': blocks,
                'driver_specific': {'aio': {'filename': path, 'fallocate': True}}}

    def test_syncup_blk4k(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', '/img/dn1.img', 4 * sz.GiB, 512, blk4k=True)
        self.r.add_dn('dn2', 4422, '127.0.0.1', None, 0, 512, kind='pcie', traddr=BDF,
                      blk4k=True)
        self.assertEqual(self.r.syncup_dn('dn1')['disk'],
                         {'path': '/img/dn1.img', 'size': 4 * sz.GiB, 'block_size': 512,
                          'fallocate': True, 'blk4k': True})
        self.assertEqual(self.r.syncup_dn('dn2')['disk'],
                         {'path': None, 'size': 0, 'block_size': 512, 'fallocate': True,
                          'kind': 'pcie', 'traddr': BDF, 'blk4k': True})
        r2 = model.Record.load(self.r.path)
        self.assertEqual(r2.syncup_dn('dn1'), self.r.syncup_dn('dn1'))
        self.assertIs(r2.dn('dn2').disk.blk4k, True)

    def test_disk_bdev_names_blk4k(self):
        a, _ = self.agent()
        dk = names.disk_bdev(self.r.cluster, 1)
        ad = names.disk_adapter(self.r.cluster, 1)
        self.assertEqual(a.adapter_name, ad)
        for disk, base in (({'path': '/x', 'blk4k': True}, dk),
                           ({'kind': 'pcie', 'traddr': BDF, 'blk4k': True}, dk + 'n1')):
            self.assertEqual(a.disk_bdev_of({'disk': disk}), ad)
            self.assertEqual(a.disk_base_of({'disk': disk}), base)
            d = dict(disk, blk4k=False)
            self.assertEqual(a.disk_bdev_of({'disk': d}), base)
            self.assertEqual(a.disk_base_of({'disk': d}), base)

    def test_block_size_rules(self):
        self.assertEqual(dn.disk_block_size({}), 4096)
        self.assertEqual(dn.disk_block_size({'blk4k': True}), 512)
        self.assertIsNone(dn.block_size_refusal({}, 4096))
        self.assertIsNone(dn.block_size_refusal({'blk4k': True}, 512))
        self.assertIn(dn.DISK_CHOICE_512, dn.block_size_refusal({}, 512))
        self.assertIn(dn.DISK_CHOICE_512, dn.block_size_refusal({'kind': 'pcie'}, 512))
        # aio-dev does not take the option: its refusal does not offer it
        self.assertNotIn('blk4k', dn.block_size_refusal({'kind': 'aio-dev'}, 512))
        self.assertEqual(dn.block_size_refusal({'blk4k': True}, 4096), dn.DISK_ASK_4096)
        self.assertIn('512-byte blocks', dn.block_size_refusal({'blk4k': True}, 1024))
        self.assertNotIn('blk4k', dn.block_size_refusal({}, 1024))

    def test_converge_disk_blk4k_aio_file(self):
        a, client = self.agent()
        dk, ad = a.disk_name, a.adapter_name
        base, adp = self.aio_bdev(dk), self.adapter_bdev(ad, dk)
        client.get_bdev.side_effect = lambda n: {dk: base, ad: adp}.get(n)
        syncup = {'disk': {'path': '/img/dn1.img', 'size': 512 << 20, 'block_size': 512,
                           'fallocate': True, 'blk4k': True}}
        p = dn._Probe()
        rows = dn.DnRows()
        self.assertTrue(a._converge_disk(syncup, p, rows))
        client.bdev_aio_create.assert_called_once_with(dk, '/img/dn1.img', block_size=512,
                                                       fallocate=True)
        client.call.assert_called_once_with('dnv_blk4k_create', {'name': ad, 'base': dk})
        self.assertEqual([(r['object'], r['status']) for r in rows], [(dk, 'ok'), (ad, 'ok')])
        self.assertIn('created', rows.of(ad)[0]['text'])
        self.assertEqual(p.bdevs, {dk: base, ad: adp})
        self.assertEqual(a.disk_bdev_of(syncup), ad)       # the store's bdev
        # present: nothing made again, both checked
        client.reset_mock()
        rows = dn.DnRows()
        self.assertTrue(a._converge_disk(syncup, p, rows))
        client.bdev_aio_create.assert_not_called()
        client.call.assert_not_called()
        self.assertEqual([(r['object'], r['status']) for r in rows], [(dk, 'ok'), (ad, 'ok')])

    def test_converge_disk_blk4k_pcie(self):
        a, client = self.agent()
        ns, ad = a.disk_name + 'n1', a.adapter_name
        base, adp = self.nvme_bdev(ns, bs=512), self.adapter_bdev(ad, ns)
        client.get_bdev.side_effect = lambda n: {ns: base, ad: adp}.get(n)
        syncup = {'disk': {'kind': 'pcie', 'traddr': BDF, 'path': None, 'size': 0,
                           'block_size': 512, 'fallocate': True, 'blk4k': True}}
        rows = dn.DnRows()
        self.assertTrue(a._converge_disk(syncup, dn._Probe(), rows))
        self.assertEqual(client.call.call_args_list,
                         [mock.call('bdev_nvme_attach_controller',
                                    {'name': a.disk_name, 'trtype': 'PCIe', 'traddr': BDF}),
                          mock.call('dnv_blk4k_create', {'name': ad, 'base': ns})])
        self.assertEqual([(r['object'], r['status']) for r in rows], [(ns, 'ok'), (ad, 'ok')])

    def test_blk4k_refusals(self):
        a, client = self.agent()
        dk, ad = a.disk_name, a.adapter_name
        disk = {'path': '/img/dn1.img', 'size': 512 << 20, 'block_size': 512, 'fallocate': True}

        def refused(d, present=None, want=()):
            client.reset_mock()
            p = dn._Probe()
            p.bdevs = dict(present or {})
            rows = dn.DnRows()
            self.assertFalse(a._converge_disk({'disk': d}, p, rows))
            bad = rows.problems()
            self.assertEqual(len(bad), 1, list(rows))
            self.assertEqual(bad[0]['status'], 'error')
            for x in want:
                self.assertIn(x, bad[0]['text'])
            return bad[0]
        # a 512-byte disk without the option: refused before anything is made, the option named
        r = refused(disk, want=('512-byte blocks', '/img/dn1.img', str(512 << 20),
                                'disk option blk4k'))
        self.assertEqual(r['object'], dk)
        client.bdev_aio_create.assert_not_called()
        client.call.assert_not_called()
        # the option over a disk of 4096-byte blocks: stop and ask (decision row 50), nothing made
        r = refused(dict(disk, block_size=4096, blk4k=True),
                    want=('4096-byte blocks', dn.DISK_ASK_4096))
        client.bdev_aio_create.assert_not_called()
        client.call.assert_not_called()
        # the option on an aio-dev disk: refused, nothing made
        r = refused(dict(disk, kind='aio-dev', path='/dev/nvme3n1', blk4k=True),
                    want=('aio-dev', 'blk4k'))
        client.bdev_aio_create.assert_not_called()
        client.call.assert_not_called()
        # a disk bdev present at 4096 while the SyncupDn says 512 under the option: no adapter
        refused(dict(disk, blk4k=True), {dk: self.aio_bdev(dk, bs=4096)},
                want=('4096-byte blocks', dn.DISK_ASK_4096))
        client.call.assert_not_called()
        # an adapter of the DN's name over another bdev, or of another size: no store
        r = refused(dict(disk, blk4k=True),
                    {dk: self.aio_bdev(dk), ad: self.adapter_bdev(ad, 'Malloc0')},
                    want=('over Malloc0', dk))
        self.assertEqual(r['object'], ad)
        refused(dict(disk, blk4k=True),
                {dk: self.aio_bdev(dk), ad: self.adapter_bdev(ad, dk, base_blocks=8)},
                want=('1 blocks, want 131072',))
        refused(dict(disk, blk4k=True), {dk: self.aio_bdev(dk), ad: self.aio_bdev(ad)},
                want=('not a dnv_blk4k bdev',))
        # the adapter's create refused: an error row, no store
        client.reset_mock()
        client.call.side_effect = dnv_rpc.RpcError(-1, 'Operation not permitted')
        p = dn._Probe()
        p.bdevs = {dk: self.aio_bdev(dk)}
        rows = dn.DnRows()
        self.assertFalse(a._converge_disk({'disk': dict(disk, blk4k=True)}, p, rows))
        self.assertEqual([(r['object'], r['status']) for r in rows], [(dk, 'ok'), (ad, 'error')])
        self.assertIn('dnv_blk4k_create over ' + dk, rows.of(ad)[0]['text'])

    def test_store_on_the_adapter(self):
        a, client = self.agent()
        own, ad = a.store_name, a.adapter_name
        syncup = {'disk': {'path': '/img/dn1.img', 'blk4k': True}, 'formatted': True}
        # listed on the adapter: adopted, nothing loaded
        p = dn._Probe()
        p.lvstores = [{'name': own, 'base_bdev': ad, 'cluster_size': sz.MiB,
                       'free_clusters': 10, 'total_data_clusters': 10}]
        rows = dn.DnRows()
        self.assertIs(a._converge_store(syncup, p, rows), p.lvstores[0])
        client.bdev_lvol_load_lvstore.assert_not_called()
        # listed on the bare disk under the adapter: an error row, never adopted there
        p.lvstores = [dict(p.lvstores[0], base_bdev=a.disk_name)]
        rows = dn.DnRows()
        self.assertIsNone(a._converge_store(syncup, p, rows))
        self.assertIn('not on the disk ' + ad, rows.of(own)[0]['text'])
        # not listed: loaded by the adapter's name
        client.bdev_lvol_load_lvstore.return_value = {'name': own, 'uuid': 'u',
                                                      'lvols_opened': 0, 'lvols_found': 0}
        client.bdev_lvol_get_lvstores.return_value = [dict(p.lvstores[0], base_bdev=ad)]
        client.bdev_get_bdevs.return_value = []
        client.bdev_lvol_get_lvols.return_value = []
        p = dn._Probe()
        rows = dn.DnRows()
        self.assertIsNotNone(a._converge_store(syncup, p, rows))
        client.bdev_lvol_load_lvstore.assert_called_once_with(ad)


class WorldLayout(unittest.TestCase):
    """world.World(ctx, layout=...): the processes, cores, memory, ports, addresses and DN disks
    of a machine layout; without one, the lane's table."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.patches = [mock.patch.object(world, 'log'),
                        mock.patch.object(world, 'IMG_ROOT', os.path.join(self.tmp.name, 'img'))]
        for x in self.patches:
            x.start()

    def tearDown(self):
        for x in self.patches:
            x.stop()
        self.tmp.cleanup()

    def world(self, name, lay=None):
        ctx = mock.Mock(tdir=os.path.join(self.tmp.name, name), args=None, procs={})
        return world.World(ctx, epoch=1765000000, layout=lay)

    def start(self, w, name):
        """World.start with SpdkProc and the node's client replaced; the SpdkProc call."""
        with mock.patch.object(world.spdk_proc, 'SpdkProc') as proc, \
                mock.patch.object(world.World, 'rpc', return_value=mock.MagicMock()):
            w.start(name)
        return proc.call_args

    def test_without_layout(self):
        w = self.world('a')
        self.assertIsNone(w.layout)
        self.assertEqual(w.dn_names(), world.DNS)
        self.assertEqual(w.cn_names(), world.CNS)
        self.assertEqual(w.spec('cn_a'), world.Spec('cn', '0x1', 1024, 4420, '127.0.0.1'))
        self.assertEqual(w.role('dn2'), 'dn')
        self.assertFalse(w.per_node_addrs())
        self.assertEqual(w.disk_kind('dn1'), 'aio-file')
        self.assertEqual(w.record.syncup_dn('dn1')['disk'],
                         {'path': w.image_path('dn1'), 'size': 4 * sz.GiB, 'block_size': 4096,
                          'fallocate': True})
        call = self.start(w, 'dn1')
        self.assertNotIn('pci_allowed', call.kwargs)
        self.assertEqual(call.kwargs['cores'], '0x10')
        self.assertEqual(os.path.getsize(w.image_path('dn1')), 4 * sz.GiB)

    def test_layout(self):
        w = self.world('b', layout())
        self.assertEqual(w.dn_names(), ('dn1', 'dn2', 'dn3'))
        self.assertEqual(w.cn_names(), ('cn_a', 'cn_b'))
        self.assertEqual(w.spec('dn3'), world.Spec('dn', '0xc0', 2048, 4423, '127.0.0.1'))
        self.assertEqual(w.spec('host').cores, '0x80')
        self.assertEqual(w.role('host'), 'host')
        self.assertFalse(w.per_node_addrs())
        self.assertEqual([d.name for d in w.record.dns], ['dn1', 'dn2', 'dn3'])
        self.assertEqual([c.name for c in w.record.cns], ['cn_a', 'cn_b'])
        self.assertEqual(w.record.syncup_dn('dn1')['disk'],
                         {'path': w.image_path('dn1'), 'size': sz.GiB, 'block_size': 4096,
                          'fallocate': True})
        self.assertEqual(w.record.syncup_dn('dn2')['disk'],
                         {'path': '/dev/nvme3n1', 'size': 0, 'block_size': 4096,
                          'fallocate': False, 'kind': 'aio-dev'})
        self.assertEqual(w.record.syncup_dn('dn3')['disk']['traddr'], BDF)
        with self.assertRaises(ValueError):
            w.spec('dn4')
        # a pcie DN takes its drive and gets no image; an aio-file DN its image of size_gib
        call = self.start(w, 'dn3')
        self.assertEqual(call.kwargs['pci_allowed'], [BDF])
        self.assertEqual(call.kwargs['cores'], '0xc0')
        self.assertEqual(call.kwargs['mem_mb'], 2048)
        self.assertFalse(os.path.exists(w.image_path('dn3')))
        self.assertNotIn('pci_allowed', self.start(w, 'dn2').kwargs)
        self.assertFalse(os.path.exists(w.image_path('dn2')))
        self.start(w, 'dn1')
        self.assertEqual(os.path.getsize(w.image_path('dn1')), sz.GiB)

    def test_layout_blk4k(self):
        lay = layout()
        ps = lay['processes']
        ps['dn1']['disk'].update(block_size=512, blk4k=True)
        ps['dn3']['disk']['blk4k'] = True
        w = self.world('d', lay)
        self.assertEqual(w.record.syncup_dn('dn1')['disk'],
                         {'path': w.image_path('dn1'), 'size': sz.GiB, 'block_size': 512,
                          'fallocate': True, 'blk4k': True})
        d3 = w.record.syncup_dn('dn3')['disk']
        self.assertEqual((d3['block_size'], d3['blk4k'], d3['traddr']), (512, True, BDF))
        self.assertNotIn('blk4k', w.record.syncup_dn('dn2')['disk'])
        # the image is a sparse file of the size; the drive still allowed to the DN's process
        self.start(w, 'dn1')
        self.assertEqual(os.path.getsize(w.image_path('dn1')), sz.GiB)
        self.assertEqual(self.start(w, 'dn3').kwargs['pci_allowed'], [BDF])
        # a pcie disk takes its block size from the LBA format the kit read (lba_ds)
        self.assertEqual(world.layout_disk('dn3', {'kind': 'pcie', 'traddr': BDF, 'lba_ds': 12},
                                           0)[5:], (4096, False))
        self.assertEqual(world.layout_disk('dn3', {'kind': 'pcie', 'traddr': BDF, 'lba_ds': 9,
                                                   'blk4k': True}, 0)[5:], (512, True))
        self.assertEqual(world.layout_disk('dn3', {'kind': 'pcie', 'traddr': BDF}, 0)[5:],
                         (4096, False))
        self.assertEqual(world.layout_disk('dn1', {}, 7), ('aio-file', None, 7, None, None,
                                                           4096, False))
        with self.assertRaises(ValueError):
            world.layout_disk('dn1', {'blk4k': 'yes'}, 7)

    def test_addresses(self):
        lay = layout()
        lay['processes']['cn_a']['addr'] = '127.0.0.11'
        w = self.world('c', lay)
        self.assertTrue(w.per_node_addrs())
        self.assertEqual(w.listen('cn_a'), ('127.0.0.11', 4420))
        self.assertEqual(w.listen('cn_b'), ('127.0.0.1', 4430))

    def test_refused(self):
        def bad(change):
            lay = layout()
            change(lay['processes'])
            with self.assertRaises(ValueError):
                world.World(mock.Mock(tdir=os.path.join(self.tmp.name, 'x'), args=None,
                                      procs={}), epoch=1765000000, layout=lay)
        bad(lambda ps: ps['dn1'].update(cores='auto:2'))
        bad(lambda ps: ps['dn1'].update(cores=[]))
        bad(lambda ps: ps['dn3']['disk'].pop('traddr'))
        bad(lambda ps: ps['dn2']['disk'].pop('path'))
        bad(lambda ps: ps['dn1']['disk'].update(kind='nbd'))
        bad(lambda ps: ps.update(other=dict(ps.pop('host'))))
        bad(lambda ps: ps['cn_a'].update(role='gw'))
        bad(lambda ps: ps['dn1'].pop('port'))
        bad(lambda ps: [ps.pop(n) for n in ('cn_a', 'cn_b')])
        self.assertEqual(world.core_mask([0, 2, 2]), '0x5')
        self.assertEqual(world.core_mask('0x30'), '0x30')


class CnZeroOnAllocate(unittest.TestCase):
    """The World option cn_zero_on_allocate (--cn-no-zero-on-allocate): what World.start sends
    to a CN and what cn.start_problems then wants."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.quiet = mock.patch.object(world, 'log')
        self.quiet.start()

    def tearDown(self):
        self.quiet.stop()
        self.tmp.cleanup()

    def test_option(self):
        self.assertIs(world.options().cn_zero_on_allocate, True)
        ap = argparse.ArgumentParser()
        world.add_args(ap)
        self.assertIs(ap.parse_args([]).cn_zero_on_allocate, True)
        self.assertIs(ap.parse_args(['--cn-no-zero-on-allocate']).cn_zero_on_allocate, False)

    def started(self, zoa=None):
        args = None if zoa is None else argparse.Namespace(cn_zero_on_allocate=zoa)
        ctx = mock.Mock(tdir=os.path.join(self.tmp.name, 'w%s' % zoa), args=args, procs={})
        with mock.patch.object(world, 'IMG_ROOT', os.path.join(self.tmp.name, 'img')):
            w = world.World(ctx, epoch=1765000000)
        client = mock.MagicMock()
        with mock.patch.object(world.spdk_proc, 'SpdkProc'), \
                mock.patch.object(world.World, 'rpc', return_value=client):
            w.start('cn_a')
        return client

    def test_world_start(self):
        self.started().bdev_lvol_set_options.assert_called_once_with(zero_on_allocate=True)
        self.started(True).bdev_lvol_set_options.assert_called_once_with(zero_on_allocate=True)
        self.started(False).bdev_lvol_set_options.assert_called_once_with(zero_on_allocate=False)

    def config(self, zoa):
        client = mock.Mock()
        client.call.return_value = [
            {'method': 'bdev_set_options', 'params': {'bdev_auto_examine': False}},
            {'method': 'bdev_lvol_set_options', 'params': {'zero_on_allocate': zoa}},
            {'method': 'bdev_nvme_set_options', 'params': dict(cn.CN_NVME_OPTS)}]
        return client

    def test_start_problems(self):
        self.assertEqual(cn.start_problems(self.config(True)), [])
        self.assertEqual(cn.start_problems(self.config(False)), ['zero_on_allocate False'])
        self.assertEqual(cn.start_problems(self.config(False), zero_on_allocate=False), [])
        self.assertEqual(cn.start_problems(self.config(True), zero_on_allocate=False),
                         ['zero_on_allocate True'])

    def test_start_up(self):
        c = mock.Mock()
        cn.start_up(c)
        c.bdev_lvol_set_options.assert_called_once_with(zero_on_allocate=True)
        c = mock.Mock()
        cn.start_up(c, zero_on_allocate=False)
        c.bdev_lvol_set_options.assert_called_once_with(zero_on_allocate=False)


class ClusterSize(unittest.TestCase):
    """create_pool(cluster_size=...): the record, its sizes and the CN's syncup follow it."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i in (1, 2, 3):
            self.r.add_dn('dn%d' % i, 4420 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
        self.r.add_cn('cn_a', 4420, '127.0.0.1')

    def tearDown(self):
        self.tmp.cleanup()

    def test_default_unchanged(self):
        p = self.r.create_pool('p1', ['cn_a'])
        self.assertEqual(p.cluster_size, sz.MiB)
        self.assertEqual(p.md_size, sz.SliceSizes(256 * sz.MiB, 4).md_size)
        self.assertEqual(p.md_size, 8 * sz.MiB)

    def test_4m(self):
        p = self.r.create_pool('p1', ['cn_a'], cluster_size=4 * sz.MiB)
        want = sz.SliceSizes(256 * sz.MiB, 4, cluster_size=4 * sz.MiB)
        self.assertEqual(p.cluster_size, 4 * sz.MiB)
        self.assertEqual((p.md_size, p.max_growable_size),
                         (want.md_size, want.max_growable_size))
        s = self.r.sizes(p)
        self.assertEqual((s.cluster_size, s.alignment, s.md_len), (4 * sz.MiB, 8 * sz.MiB,
                                                                   want.md_len))
        sy = self.r.syncup_cntlr(p, 'cn_a')
        self.assertEqual(sy['cluster_size'], 4 * sz.MiB)
        self.assertEqual(sy['slices'][0]['md_size'], want.md_size)
        self.assertEqual(model.Record.load(self.r.path).pool('p1').cluster_size, 4 * sz.MiB)

    def test_flows_create_pool(self):
        class Stop(Exception):
            pass
        w = mock.Mock(args=world.options(), record=mock.Mock())
        w.cn_names.return_value = ('cn_a', 'cn_b')
        w.record.create_pool.side_effect = Stop
        for given, want in ((None, sz.MiB), (4 * sz.MiB, 4 * sz.MiB)):
            with self.assertRaises(Stop):
                flows.create_pool(w, cluster_size=given)
            self.assertEqual(w.record.create_pool.call_args.kwargs['cluster_size'], want)


class MdInline(unittest.TestCase):
    """The pool option md_inline: sizes, the record, the CN's syncup and store check; the
    bitmap mapping as with a metadata mirror."""

    D = 256 * sz.MiB

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i in (1, 2, 3):
            self.r.add_dn('dn%d' % i, 4420 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
        self.r.add_cn('cn_a', 4420, '127.0.0.1')

    def tearDown(self):
        self.tmp.cleanup()

    def test_sizes(self):
        base = sz.SliceSizes(self.D, 4)
        s = sz.SliceSizes(self.D, 4, md_inline=True)
        md = base.md_size
        self.assertFalse(base.md_inline)
        self.assertEqual(base.d0_size, self.D)
        self.assertEqual((s.md_size, s.md_len, s.max_growable_size),
                         (md, base.md_len, base.max_growable_size))
        self.assertEqual(s.d0_size, self.D + md)
        self.assertEqual(s.d0_side_size, sz.side_size(self.D + md))
        self.assertEqual(s.member_offsets(1), [(0, self.D + md)])
        self.assertEqual(s.member_offsets(3), [(0, self.D + md), (md + self.D, self.D),
                                               (md + 2 * self.D, self.D)])
        self.assertEqual(s.member_offsets(3)[1:], base.member_offsets(3)[2:])
        self.assertEqual(s.store_size(3), base.store_size(3))
        self.assertEqual(s.total_data_clusters(3), base.total_data_clusters(3))
        self.assertEqual(s.side_sizes(2), s.d0_side_size + base.data_side_size)
        self.assertNotIn('md_inline', base.as_dict())
        self.assertEqual(s.as_dict()['d0_size'], self.D + md)

    def test_bitmap_mapping_unchanged(self):
        base = sz.SliceSizes(self.D, 4)
        s = sz.SliceSizes(self.D, 4, md_inline=True)
        md, cs, rs = base.md_size, base.cluster_size, base.region_size

        def layout(sizes, n):
            return [bitmap.Member(i, 'm%d' % i, off, size, 'online')
                    for i, (off, size) in enumerate(sizes.member_offsets(n))]
        # the metadata clusters, one cluster in d0's data, two in d1
        d0 = md // cs
        ranges = [[0, md // cs], [d0 + 17, 1], [(md + self.D) // cs + 3, 2]]
        inline = bitmap.slice_regions(ranges, layout(s, 2), cs, rs)
        mirror = bitmap.slice_regions(ranges, layout(base, 2), cs, rs)
        self.assertEqual(inline['m0'], set(range((self.D + md) // rs)))      # member 0: all
        self.assertEqual(inline['m1'], mirror['m2'])                            # d1: the same
        self.assertEqual(inline['m1'], {0})

    def test_record(self):
        p = self.r.create_pool('p1', ['cn_a'], legs=2, md_inline=True)
        s = p.slices[0]
        self.assertTrue(p.md_inline)
        self.assertIsNone(s.md_group)
        self.assertEqual([g.kind for g in s.groups()], [model.DATA])
        d0 = s.data_groups[0]
        self.assertEqual(d0.data_size, self.D + p.md_size)
        self.assertEqual({lg.side.size for lg in d0.legs}, {sz.side_size(self.D + p.md_size)})
        self.assertTrue(self.r.sizes(p).md_inline)
        g1 = self.r.add_data_group(p, s)
        self.assertEqual(g1.data_size, self.D)
        sy = self.r.syncup_cntlr(p, 'cn_a')['slices'][0]
        self.assertIs(sy['md_inline'], True)
        self.assertEqual(sy['md_size'], p.md_size)
        self.assertEqual([g['data_size'] for g in sy['groups']], [self.D + p.md_size, self.D])
        r2 = model.Record.load(self.r.path)
        self.assertIsNone(r2.pool('p1').slices[0].md_group)
        self.assertTrue(r2.pool('p1').md_inline)
        # the default: a metadata group, no md_inline in the syncup
        q = self.r.create_pool('p2', ['cn_a'], legs=2)
        self.assertFalse(q.md_inline)
        self.assertEqual([g.kind for g in q.slices[0].groups()], [model.META, model.DATA])
        self.assertNotIn('md_inline', self.r.syncup_cntlr(q, 'cn_a')['slices'][0])

    def store_check(self, md_inline, st_md, member0):
        """CnAgent._store over a store that is listed (created), its concat of one member."""
        lvs, cname = 'lvs', 'c1'
        st = {'name': lvs, 'base_bdev': cname, 'md_size': st_md,
              'total_data_clusters': self.D // sz.MiB}
        cst = {'name': cname, 'size': member0,
               'members': [{'index': 0, 'bdev': 'm0', 'offset': 0, 'size': member0,
                            'state': 'online'}]}
        P = mock.Mock()
        P.store.return_value = st
        P.concat.return_value = cst
        agent = mock.Mock()
        slc = {'id': names.hex16(3), 'md_size': 8 * sz.MiB,
               'max_growable_size': 8 * sz.MiB + 4 * self.D}
        if md_inline:
            slc['md_inline'] = True
        rows = node.Rows()
        ok = cn.CnAgent._store(agent, {'sp': names.hex16(1), 'cluster_size': sz.MiB}, slc,
                               cname, lvs, True, P, rows)
        agent.c.bdev_lvol_grow_lvstore.assert_not_called()
        return ok, rows

    def test_cn_store_check(self):
        md = 8 * sz.MiB
        self.assertEqual(self.store_check(False, md, md), (True, []))
        self.assertEqual(self.store_check(True, md, md + self.D), (True, []))
        ok, rows = self.store_check(False, md, md + self.D)
        self.assertFalse(ok)
        self.assertIn('but concat member 0 is', rows[0]['text'])
        ok, rows = self.store_check(True, 2 * md, md + self.D)
        self.assertFalse(ok)
        self.assertIn('inline', rows[0]['text'])


if __name__ == '__main__':
    unittest.main()
