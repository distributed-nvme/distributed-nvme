# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of what the performance kit (perf/README.md) needs of the lab and of the mirror
harness, each a small addition that leaves the lab's own cases as they are: the harness's
SpdkProc with pci_allowed and extra binaries; the DN disk kinds pcie and aio-dev and the option
blk4k in the record; a World from a machine layout (the DN agents' disk arguments); the CNs'
zero-on-allocate switch; the slice store's cluster size; the pool option md_inline (metadata in
data group 0; the Go agents run no such pool: pbconv refuses it). No process is started, no
socket opened."""

import argparse
import dataclasses
import os
import sys
import tempfile
import unittest
import uuid
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvlab  # noqa: E402,F401  (puts the harness on sys.path)
from dnvlab import bitmap, flows, model, pbconv, world  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402
import spdk_proc  # noqa: E402

BDF = '0000:00:1f.0'


def tgt_client():
    """A node client for World.start (MagicMock) that answers as a newly started dnv_tgt: its
    framework ready (framework_wait_init: true), a new instance at each dnv_tgt_get_info."""
    c = mock.MagicMock()
    c.call.return_value = True
    c.dnv_tgt_get_info.side_effect = lambda: {
        'version': 'unknown', 'api_version': 2, 'spdk_version': 'SPDK v26.09',
        'instance': str(uuid.uuid4()), 'pid': 4242, 'start_time': 1765000000}
    return c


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


class DiskKinds(unittest.TestCase):
    """The record's disk kinds and the option blk4k, kept across a reload."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.r = model.Record(os.path.join(self.tmp.name, 'etcd.json'), creation_epoch=1765000000)

    def tearDown(self):
        self.tmp.cleanup()

    def disk(self, name, r=None):
        return dataclasses.asdict((r or self.r).dn(name).disk)

    def test_default(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', '/img/dn1.img', 4 * sz.GiB)
        self.assertEqual(self.disk('dn1'), {'path': '/img/dn1.img', 'size': 4 * sz.GiB,
                                            'block_size': 4096, 'kind': 'aio-file',
                                            'traddr': None, 'fallocate': None, 'blk4k': False})

    def test_kinds(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', None, 0, kind='pcie', traddr=BDF)
        self.r.add_dn('dn2', 4422, '127.0.0.1', '/dev/nvme3n1', 0, kind='aio-dev',
                      fallocate=False)
        self.assertEqual(self.disk('dn1'), {'path': None, 'size': 0, 'block_size': 4096,
                                            'kind': 'pcie', 'traddr': BDF, 'fallocate': None,
                                            'blk4k': False})
        self.assertEqual(self.disk('dn2'), {'path': '/dev/nvme3n1', 'size': 0, 'block_size': 4096,
                                            'kind': 'aio-dev', 'traddr': None, 'fallocate': False,
                                            'blk4k': False})
        r2 = model.Record.load(self.r.path)
        self.assertEqual([self.disk(n, r2) for n in ('dn1', 'dn2')],
                         [self.disk(n) for n in ('dn1', 'dn2')])
        self.assertEqual(world.agent_disk_kind('aio-dev'), 'aio')
        self.assertEqual(world.agent_disk_kind('pcie'), 'pcie')

    def test_blk4k(self):
        self.r.add_dn('dn1', 4421, '127.0.0.1', '/img/dn1.img', 4 * sz.GiB, 512, blk4k=True)
        self.r.add_dn('dn2', 4422, '127.0.0.1', None, 0, 512, kind='pcie', traddr=BDF,
                      blk4k=True)
        self.assertEqual((self.r.dn('dn1').disk.block_size, self.r.dn('dn1').disk.blk4k),
                         (512, True))
        r2 = model.Record.load(self.r.path)
        self.assertEqual(self.disk('dn1', r2), self.disk('dn1'))
        self.assertIs(r2.dn('dn2').disk.blk4k, True)
        self.assertEqual(r2.dn('dn2').disk.traddr, BDF)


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
        """World.start with SpdkProc, the node's client, the agent's process and its wait
        replaced; the SpdkProc call (its agent's command line in self.agent_cmd)."""
        with mock.patch.object(world.spdk_proc, 'SpdkProc') as proc, \
                mock.patch.object(world.World, 'rpc', return_value=tgt_client()), \
                mock.patch.object(world, 'AgentProc') as agent, \
                mock.patch.object(world.World, 'wait_agent', return_value=0.0):
            agent.return_value.alive.return_value = False
            w.start(name)
        self.agent_cmd = agent.call_args.args[1]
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
        d = w.record.dn('dn1').disk
        self.assertEqual((d.path, d.size, d.block_size, d.kind),
                         (w.image_path('dn1'), 4 * sz.GiB, 4096, 'aio-file'))
        call = self.start(w, 'dn1')
        self.assertNotIn('pci_allowed', call.kwargs)
        self.assertEqual(call.kwargs['cores'], '0x10')
        self.assertEqual(call.kwargs['extra_args'], ['--json', w.config_path('dn1')])
        self.assertEqual(os.path.getsize(w.image_path('dn1')), 4 * sz.GiB)
        self.assertEqual(self.agent_cmd[1:6], ['dn', '--disk', w.image_path('dn1'),
                                               '--disk-kind', 'aio'])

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
        d1, d2, d3 = (w.record.dn(n).disk for n in ('dn1', 'dn2', 'dn3'))
        self.assertEqual((d1.path, d1.size, d1.block_size, d1.kind),
                         (w.image_path('dn1'), sz.GiB, 4096, 'aio-file'))
        self.assertEqual((d2.path, d2.size, d2.kind, d2.fallocate),
                         ('/dev/nvme3n1', 0, 'aio-dev', False))
        self.assertEqual((d3.kind, d3.traddr), ('pcie', BDF))
        with self.assertRaises(ValueError):
            w.spec('dn4')
        # a pcie DN takes its drive and gets no image; an aio-file DN its image of size_gib
        call = self.start(w, 'dn3')
        self.assertEqual(call.kwargs['pci_allowed'], [BDF])
        self.assertEqual(call.kwargs['cores'], '0xc0')
        self.assertEqual(call.kwargs['mem_mb'], 2048)
        self.assertFalse(os.path.exists(w.image_path('dn3')))
        self.assertEqual(self.agent_cmd[1:6], ['dn', '--disk', BDF, '--disk-kind', 'pcie'])
        self.assertNotIn('pci_allowed', self.start(w, 'dn2').kwargs)
        self.assertFalse(os.path.exists(w.image_path('dn2')))
        self.assertEqual(self.agent_cmd[1:6], ['dn', '--disk', '/dev/nvme3n1', '--disk-kind',
                                               'aio'])
        self.start(w, 'dn1')
        self.assertEqual(os.path.getsize(w.image_path('dn1')), sz.GiB)

    def test_layout_blk4k(self):
        lay = layout()
        ps = lay['processes']
        ps['dn1']['disk'].update(block_size=512, blk4k=True)
        ps['dn3']['disk']['blk4k'] = True
        w = self.world('d', lay)
        d1 = w.record.dn('dn1').disk
        self.assertEqual((d1.path, d1.size, d1.block_size, d1.blk4k),
                         (w.image_path('dn1'), sz.GiB, 512, True))
        d3 = w.record.dn('dn3').disk
        self.assertEqual((d3.block_size, d3.blk4k, d3.traddr), (512, True, BDF))
        self.assertFalse(w.record.dn('dn2').disk.blk4k)
        # the image is a sparse file of the size; the drive still allowed to the DN's process;
        # the agent puts the adapter between the disk and the store
        self.start(w, 'dn1')
        self.assertEqual(os.path.getsize(w.image_path('dn1')), sz.GiB)
        self.assertIn('--blk4k', self.agent_cmd)
        self.assertEqual(self.start(w, 'dn3').kwargs['pci_allowed'], [BDF])
        self.assertIn('--blk4k', self.agent_cmd)
        self.start(w, 'dn2')
        self.assertNotIn('--blk4k', self.agent_cmd)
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
        # each CN agent's legs leave from its own address
        for cn, addr in (('cn_a', '127.0.0.11'), ('cn_b', '127.0.0.1')):
            cmd = w.agent_command(cn)
            self.assertEqual(cmd[cmd.index('--leg-src-addr') + 1], addr)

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
    """The World option cn_zero_on_allocate (--cn-no-zero-on-allocate): what a CN's start-up
    config says, and the World's refusal to start such a CN with its agent (the CN agent
    refuses a dnv_tgt without zero-on-allocate)."""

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

    def world(self, zoa=None):
        args = None if zoa is None else argparse.Namespace(cn_zero_on_allocate=zoa)
        ctx = mock.Mock(tdir=os.path.join(self.tmp.name, 'w%s' % zoa), args=args, procs={})
        with mock.patch.object(world, 'IMG_ROOT', os.path.join(self.tmp.name, 'img')):
            return world.World(ctx, epoch=1765000000)

    def zoa(self, w):
        return world.config_params(w.node_config('cn_a'), 'bdev',
                                   'bdev_lvol_set_options')['zero_on_allocate']

    def test_world_start(self):
        self.assertIs(self.zoa(self.world()), True)
        self.assertIs(self.zoa(self.world(True)), True)
        w = self.world(False)
        self.assertIs(self.zoa(w), False)
        # the CN agent refuses such a process: nothing starts
        with mock.patch.object(world.spdk_proc, 'SpdkProc') as proc, \
                mock.patch.object(world.World, 'rpc', return_value=tgt_client()):
            with self.assertRaises(world.common.TestFail) as cm:
                w.start('cn_a')
            self.assertIn('zero_on_allocate is False, not True', str(cm.exception))
            proc.assert_not_called()
            # a CN process without its agent starts
            w.start('cn_a', agents=False)
            proc.assert_called_once()


class ClusterSize(unittest.TestCase):
    """create_pool(cluster_size=...): the record, its sizes and the CN's request follow it."""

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
        q = pbconv.syncup_cntlr(self.r, p, 'cn_a')
        self.assertEqual(q.bdev_conf.store_conf.cluster_size, 4 * sz.MiB)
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
    """The pool option md_inline: sizes and the record (no request has its form: pbconv refuses
    it); the data members' regions as with a metadata mirror."""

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

        def regions(sizes, n):
            return [bitmap.member_regions(ranges, off, size, cs, rs)
                    for off, size in sizes.member_offsets(n)]
        # the metadata clusters, one cluster in d0's data, two in d1
        d0 = md // cs
        ranges = [[0, md // cs], [d0 + 17, 1], [(md + self.D) // cs + 3, 2]]
        inline, mirror = regions(s, 2), regions(base, 2)
        self.assertEqual(inline[1], mirror[2])                                  # d1: the same
        self.assertEqual(inline[1], {0})
        self.assertEqual(mirror[1], {(17 * cs) // rs})                          # d0's own data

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
        with self.assertRaises(pbconv.ConvError):
            pbconv.syncup_cntlr(self.r, p, 'cn_a')
        r2 = model.Record.load(self.r.path)
        self.assertIsNone(r2.pool('p1').slices[0].md_group)
        self.assertTrue(r2.pool('p1').md_inline)
        # the default: a metadata group
        q = self.r.create_pool('p2', ['cn_a'], legs=2)
        self.assertFalse(q.md_inline)
        self.assertEqual([g.kind for g in q.slices[0].groups()], [model.META, model.DATA])


if __name__ == '__main__':
    unittest.main()
