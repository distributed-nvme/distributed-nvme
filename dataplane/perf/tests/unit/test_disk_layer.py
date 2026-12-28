# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the DN disks as the stacks build them, against the layout's disk entry: the
block size of a disk's own bdev (layout.disk_block_size), the raw case's bdev of that block size
(a 512-byte disk under the option blk4k keeps its rows on the bare drive; a bdev of another block
size than the layout's stops the case: an option that never reached the bdev is not measured as
if it held); what each DN's store sits on (common.dn_disk_check, Stack.dn_disks on the lab's
World: the store on a dnv_blk4k over a 512-byte disk under blk4k, on the 4096-byte disk itself
without), and the runner, which stops a case whose DNs do not match before any point
(runner.check_dn_disks); the preflight's pieces for a layout under blk4k (the stage's dnv_tgt
must carry the adapter; its layout reader). On fake worlds, RPC clients and stages: no SPDK
process, no device, no machine read."""

import os
import sys
import tempfile
import time
import types
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)

from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix as M  # noqa: E402
from dnvperf.stacks import raw as RAW  # noqa: E402

MiB = 1 << 20
GiB = 1 << 30
LAYOUTS = os.path.join(PERF_DIR, 'layouts')


def layout(name):
    return L.load(os.path.join(LAYOUTS, '%s.json' % name))


class FakeClient:
    """The RPCs the raw case sends to its DN process, over a drive or image of `size` bytes.
    aio_block_size: what bdev_aio_create makes whatever it is asked (None: as asked);
    drive_block_size: the block size of an attached PCIe drive's namespace."""

    def __init__(self, size=8 * GiB, aio_block_size=None, drive_block_size=512):
        self.size = size
        self.aio_block_size = aio_block_size
        self.drive_block_size = drive_block_size
        self.bdevs = {}
        self.calls = []

    def _add(self, name, bs, nbytes):
        self.bdevs[name] = {'name': name, 'block_size': bs, 'num_blocks': nbytes // bs}

    def bdev_aio_create(self, name, filename, block_size=None, **kw):
        self.calls.append(('bdev_aio_create', name, filename, block_size))
        self._add(name, self.aio_block_size or block_size, self.size)

    def bdev_aio_delete(self, name):
        self.calls.append(('bdev_aio_delete', name))
        self.bdevs.pop(name, None)

    def bdev_nvme_detach_controller(self, name):
        self.calls.append(('bdev_nvme_detach_controller', name))
        self.bdevs.pop(name + 'n1', None)

    def call(self, method, params=None):
        self.calls.append((method, params))
        if method == 'bdev_nvme_attach_controller':
            self._add(params['name'] + 'n1', self.drive_block_size, self.size)
        elif method == 'bdev_split_create':
            base = self.bdevs[params['base_bdev']]
            self._add(params['base_bdev'] + 'p0', base['block_size'],
                      params['split_size_mb'] * MiB)
        elif method == 'bdev_split_delete':
            self.bdevs.pop(params['base_bdev'] + 'p0', None)
        elif method == 'dnv_blk4k_create':
            base = self.bdevs[params['base']]
            if base['block_size'] != 512 or params['base'] + 'p0' in self.bdevs:
                raise RuntimeError('dnv_blk4k_create refused: %s' % base)
            self._add(params['name'], 4096, base['num_blocks'] * 512)
        elif method == 'dnv_blk4k_delete':
            if params['name'] + 'p0' in self.bdevs:
                raise RuntimeError('-EBUSY: %s claimed' % params['name'])
            self.bdevs.pop(params['name'])

    def get_bdev(self, name):
        return self.bdevs.get(name)

    def bdev_get_bdevs(self):
        return list(self.bdevs.values())

    def nvmf_get_subsystems(self):
        return []

    def get_subsystem(self, nqn):
        return None

    def __getattr__(self, name):            # the subsystem calls of export_bdev
        if not name.startswith('nvmf_'):
            raise AttributeError(name)
        return lambda *a, **k: self.calls.append((name, a, k))


class FakeWorld:
    def __init__(self, client, kind='aio-file', traddr=None, path=None, size=GiB):
        self.cl = client
        disk = types.SimpleNamespace(kind=kind, traddr=traddr, path=path, size=size)
        self.record = types.SimpleNamespace(dn=lambda name: types.SimpleNamespace(disk=disk))
        self.started = []
        self.images = []

    def start(self, name, agents=True, wait=True):
        """The machine's dnv_tgt (and its agents when agents): recorded."""
        self.started.append((name, agents))

    def client(self, name, **kw):
        return self.cl

    def image_path(self, name):
        return '/var/tmp/dnvtest/lab/x/%s.img' % name

    def ensure_image(self, name, size=None):
        """The image made (sparse) if missing: recorded before any RPC of the case."""
        self.images.append((name, size, len(self.cl.calls)))
        return self.image_path(name)

    def listen(self, name):
        return '127.0.0.1', 4421


class RawCase(unittest.TestCase):

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.d.cleanup()

    def stack(self, lay, client, **world):
        rc = types.SimpleNamespace(layout=lay, tdir=self.d.name,
                                   ctx=types.SimpleNamespace(procs={}, args=None))
        st = RAW.RawStack(rc, M.BY_NAME['raw'])
        fw = FakeWorld(client, **world)

        def make_world(names=None, **over):
            st.w = fw
            return fw
        st.make_world = make_world
        return st

    def test_disk_block_size(self):
        """The block size of a disk's own bdev, from the layout's disk entry."""
        self.assertEqual(L.disk_block_size({'kind': 'aio-file'}), 4096)
        self.assertEqual(L.disk_block_size({'kind': 'aio-file', 'block_size': 512,
                                            'blk4k': True}), 512)
        self.assertEqual(L.disk_block_size({'kind': 'aio-dev', 'path': '/dev/sdb'}), 4096)
        self.assertEqual(L.disk_block_size({'kind': 'pcie', 'traddr': '0000:3b:00.0'}), 4096)
        self.assertEqual(L.disk_block_size({'kind': 'pcie', 'traddr': '0000:3b:00.0',
                                            'blk4k': True}), 512)
        self.assertEqual(L.disk_block_size({'kind': 'pcie', 'blk4k': True, 'lba_ds': 9}), 512)
        self.assertEqual(L.disk_block_size({'kind': 'pcie', 'lba_ds': 12}), 4096)
        for name in ('lane', 'lane-blk4k'):
            lay = layout(name)
            for n in L.names_of(lay, 'dn'):
                self.assertEqual(L.disk_block_size(L.dn_disk(lay, n)),
                                 512 if name == 'lane-blk4k' else 4096)

    def test_lane_bdev_of_4096(self):
        cl = FakeClient()
        st = self.stack(layout('lane'), cl)
        exp = st.up()
        # no DN agent runs beside the raw case's process: the kit makes the image itself, of
        # the layout's size, before the AIO bdev over it
        self.assertEqual(st.w.started, [('dn1', False)])
        self.assertEqual(st.w.images, [('dn1', GiB, 0)])
        self.assertEqual(cl.calls[0], ('bdev_aio_create', RAW.RAW_BDEV,
                                       '/var/tmp/dnvtest/lab/x/dn1.img', 4096))
        self.assertEqual(exp.size, GiB)                 # the lane's volume_gib 1
        self.assertEqual(st.disk_info['block_size'], 4096)

    def test_image_of_512_under_blk4k(self):
        """lane-blk4k: the raw rows stay on the bare image disk, of 512-byte blocks (the AIO
        bdev made so); the export's size is counted in its own blocks."""
        cl = FakeClient()
        st = self.stack(layout('lane-blk4k'), cl)
        exp = st.up()
        self.assertEqual(cl.calls[0][3], 512)
        self.assertEqual(cl.get_bdev(RAW.RAW_BDEV + 'p0')['block_size'], 512)
        self.assertEqual(exp.size, GiB)
        self.assertEqual(st.disk_info, {'on': RAW.RAW_BDEV, 'block_size': 512, 'blk4k': False,
                                        'layout_block_size': 512, 'layout_blk4k': True})

    def test_a_bdev_of_another_block_size_stops_the_case(self):
        """A bdev of 4096-byte blocks over a disk the layout gives 512 (the
        option dropped on its way) is no run of that disk: the case stops, and the teardown
        takes what up() made."""
        cl = FakeClient(aio_block_size=4096)
        st = self.stack(layout('lane-blk4k'), cl)
        with self.assertRaises(RuntimeError) as cm:
            st.up()
        self.assertIn('the raw bdev perfraw has 4096-byte blocks; the layout\'s aio-file disk '
                      'has 512 (the disk option blk4k: 512)', str(cm.exception))
        self.assertNotIn(L.ASK_4096, str(cm.exception))     # the kit's image, no drive format
        self.assertNotIn('bdev_split_create', [c[0] for c in cl.calls])
        self.assertEqual(st.down(), [])
        self.assertIn(('bdev_aio_delete', RAW.RAW_BDEV), cl.calls)

    def test_drive_of_512(self):
        """A pcie disk: under blk4k the drive's namespace of 512-byte blocks is the raw case's
        bdev; without the option the same drive stops the case, naming the option."""
        lay = layout('aws-small-drive')
        d = lay['processes']['dn1']['disk']
        d.update(traddr='0000:00:1f.0', lba_ds=9)
        cl = FakeClient(drive_block_size=512)
        st = self.stack(lay, cl, kind='pcie', traddr='0000:00:1f.0')
        exp = st.up()
        self.assertEqual(cl.calls[0], ('bdev_nvme_attach_controller',
                                       {'name': RAW.RAW_CTRLR, 'trtype': 'PCIe',
                                        'traddr': '0000:00:1f.0'}))
        self.assertEqual(exp.size, 4 * GiB)             # aws-small-drive's volume_gib 4
        del d['blk4k'], d['lba_ds']
        cl = FakeClient(drive_block_size=512)
        st = self.stack(lay, cl, kind='pcie', traddr='0000:00:1f.0')
        with self.assertRaises(RuntimeError) as cm:
            st.up()
        self.assertIn('has 512-byte blocks; the layout\'s pcie disk has 4096 (a disk of '
                      '512-byte blocks takes the disk option blk4k)', str(cm.exception))
        self.assertEqual(st.down(), [])
        self.assertIn(('bdev_nvme_detach_controller', RAW.RAW_CTRLR), cl.calls)

    def test_drive_of_4096_under_blk4k_asks_the_owner(self):
        """A drive of 4096-byte blocks under the option blk4k (its format not read: lba_ds
        absent, the drive not on the kernel driver) stops the case with the question to ask
        (layout.ASK_4096, decision row 50), as the layout's check and the DN say it; a drive of
        another size under the option does not ask (the option is only for 512)."""
        lay = layout('aws-small-drive')
        d = lay['processes']['dn1']['disk']
        d.update(traddr='0000:00:1f.0')
        d.pop('lba_ds', None)
        self.assertTrue(d.get('blk4k'))
        cl = FakeClient(drive_block_size=4096)
        st = self.stack(lay, cl, kind='pcie', traddr='0000:00:1f.0')
        with self.assertRaises(RuntimeError) as cm:
            st.up()
        self.assertIn('has 4096-byte blocks; the layout\'s pcie disk has 512 (the disk option '
                      'blk4k: 512; %s)' % L.ASK_4096, str(cm.exception))
        self.assertIn('ask the owner', str(cm.exception))
        self.assertNotIn('bdev_split_create', [c[0] for c in cl.calls])
        self.assertEqual(st.down(), [])
        cl = FakeClient(drive_block_size=520)
        st = self.stack(lay, cl, kind='pcie', traddr='0000:00:1f.0')
        with self.assertRaises(RuntimeError) as cm:
            st.up()
        self.assertIn('has 520-byte blocks; the layout\'s pcie disk has 512 (the disk option '
                      'blk4k: 512)', str(cm.exception))
        self.assertNotIn(L.ASK_4096, str(cm.exception))

    def test_down_after_a_failed_start(self):
        st = self.stack(layout('lane'), FakeClient())
        self.assertEqual(st.down(), [])

    def test_the_adapter_rows_export(self):
        """The adapter rows (decision row 51) on lane-blk4k: the kernel host off the bare
        subsystem, the bare export and split gone, dnv_blk4k over the bare bdev of 512, a split
        of the same MiB over it (the same bytes), its own subsystem (the case's second NQN,
        serial 2); the teardown in reverse, then the bare bdev; nothing left."""
        kh = []
        cl = FakeClient()
        st = self.stack(layout('lane-blk4k'), cl)
        self.assertIsNone(st.blk4k_reason())
        exp = st.up()
        st.kh = types.SimpleNamespace(disconnect=lambda nqn: kh.append(('disconnect', nqn)),
                                      wait_no_head=lambda nqn, nsid: kh.append(('gone', nqn)),
                                      close=lambda: kh.append('close') or [])
        n = len(cl.calls)
        e4 = st.blk4k_up()
        self.assertEqual(kh, [('disconnect', exp.nqn), ('gone', exp.nqn)])
        rpcs = [c for c in cl.calls[n:] if c[0] in ('bdev_split_delete', 'dnv_blk4k_create',
                                                     'bdev_split_create')]
        self.assertEqual(rpcs, [
            ('bdev_split_delete', {'base_bdev': RAW.RAW_BDEV}),
            ('dnv_blk4k_create', {'name': RAW.RAW_BLK4K, 'base': RAW.RAW_BDEV}),
            ('bdev_split_create', {'base_bdev': RAW.RAW_BLK4K, 'split_count': 1,
                                   'split_size_mb': 1024})])
        self.assertEqual(cl.get_bdev(RAW.RAW_BLK4K + 'p0')['block_size'], 4096)
        self.assertEqual((e4.size, e4.cluster), (exp.size, exp.cluster))
        self.assertEqual(e4.nqn, exp.nqn[:-1] + '2')
        sub = [c for c in cl.calls[n:] if c[0] == 'nvmf_create_subsystem']
        self.assertEqual(sub[0][1][0], e4.nqn)
        self.assertEqual(sub[0][2]['serial_number'], 'DNVPERF2')
        self.assertEqual(st.blk4k_info['num_blocks'], cl.get_bdev(RAW.RAW_BDEV)['num_blocks'] // 8)
        n = len(cl.calls)
        self.assertEqual(st.down(), [])
        self.assertEqual(kh[-1], 'close')               # the kernel host off first
        order = [c[:2] for c in cl.calls[n:]
                 if c[0] in ('bdev_split_delete', 'dnv_blk4k_delete', 'bdev_aio_delete')]
        self.assertEqual(order, [('bdev_split_delete', {'base_bdev': RAW.RAW_BLK4K}),
                                 ('dnv_blk4k_delete', {'name': RAW.RAW_BLK4K}),
                                 ('bdev_aio_delete', RAW.RAW_BDEV)])
        self.assertEqual(cl.bdevs, {})

    def test_no_adapter_rows_without_the_option(self):
        st = self.stack(layout('lane'), FakeClient())
        self.assertIn('no option blk4k', st.blk4k_reason())

    def test_a_still_claimed_base_stops_the_adapter(self):
        """blk4k_up itself, with the bare bdev still claimed after its split went (the parts
        not yet unregistered, past the wait): RuntimeError, and no dnv_blk4k_create was sent
        (the adapter would be refused on a claimed base)."""
        cl = FakeClient()
        st = self.stack(layout('lane-blk4k'), cl)
        st.up()
        st.kh = None
        cl.bdevs[RAW.RAW_BDEV]['claimed'] = True
        saved = RAW.CLAIM_WAIT_S, RAW.CLAIM_POLL_S
        RAW.CLAIM_WAIT_S, RAW.CLAIM_POLL_S = 0.1, 0.01
        n = len(cl.calls)
        t0 = time.monotonic()
        try:
            with self.assertRaises(RuntimeError) as cm:
                st.blk4k_up()
        finally:
            RAW.CLAIM_WAIT_S, RAW.CLAIM_POLL_S = saved
        # the wait read CLAIM_WAIT_S at the call (0.1 s), not the 10 s bound at its definition
        self.assertLess(time.monotonic() - t0, 5.0)
        self.assertIn('bdev %s still claimed' % RAW.RAW_BDEV, str(cm.exception))
        self.assertIn(('bdev_split_delete', {'base_bdev': RAW.RAW_BDEV}), cl.calls[n:])
        self.assertNotIn('dnv_blk4k_create', [c[0] for c in cl.calls])
        self.assertNotIn(RAW.RAW_BLK4K, cl.bdevs)
        # once unclaimed, the same call goes on to the adapter
        cl.bdevs[RAW.RAW_BDEV]['claimed'] = False
        st.blk4k_up()
        self.assertIn('dnv_blk4k_create', [c[0] for c in cl.calls])

    def test_its_disk_for_the_runner(self):
        """The raw case's dn_disks: its bdev as up() made it, no problem (up() checked it)."""
        st = self.stack(layout('lane-blk4k'), FakeClient())
        self.assertEqual(st.dn_disks(), ({}, []))
        st.up()
        info, probs = st.dn_disks()
        self.assertEqual(probs, [])
        self.assertEqual(info['dn1']['block_size'], 512)


# a DN's bdevs as bdev_get_bdevs lists them: its disk (an image of 512 or 4096-byte blocks), the
# dnv_blk4k over it (driver_specific.dnv_blk4k, the adapter's status object)
DK, DA, STORE = 'dnv-c-dn1-dk', 'dnv-c-dn1-da', 'dnv-c-dn1'


def bdevs(disk_bs=512, adapter=True, adapter_bs=4096, base=DK):
    out = {DK: {'name': DK, 'block_size': disk_bs, 'num_blocks': 4 * GiB // disk_bs,
                'driver_specific': {'aio': {'filename': '/x/dn1.img'}}}}
    if adapter:
        out[DA] = {'name': DA, 'block_size': adapter_bs, 'num_blocks': 4 * GiB // adapter_bs,
                   'driver_specific': {'dnv_blk4k': {
                       'name': DA, 'base': base, 'base_block_size': disk_bs, 'factor': 8,
                       'block_size': 4096, 'num_blocks': 4 * GiB // 4096}}}
    return out


def store_on(bdev):
    return {'name': STORE, 'base_bdev': bdev, 'cluster_size': MiB, 'block_size': 4096}


PLAIN = {'kind': 'aio-file', 'size_gib': 4}
BLK4K = {'kind': 'aio-file', 'size_gib': 4, 'block_size': 512, 'blk4k': True}


class DnDiskCheck(unittest.TestCase):
    """common.dn_disk_check holds what each DN built against its layout disk, so that a disk
    option blk4k that never reached a DN (lane-blk4k.json run as lane.json) is a problem."""

    def check(self, disk, store, bd, disk_bdev=DK):
        from dnvperf.stacks import common as SC
        return SC.dn_disk_check('dn1', disk, STORE, store, bd.get, disk_bdev)

    def test_a_plain_disk(self):
        info, probs = self.check(PLAIN, store_on(DK), bdevs(4096, adapter=False))
        self.assertEqual(probs, [])
        self.assertEqual(info, {'store': STORE, 'on': DK, 'block_size': 4096, 'blk4k': False,
                                'base': None, 'base_block_size': None, 'layout_blk4k': False})

    def test_the_option_that_never_reached_the_dn(self):
        """The layout's blk4k, the store on the bare disk of 4096 (a lab that drops the
        option): a problem that names it."""
        info, probs = self.check(BLK4K, store_on(DK), bdevs(4096, adapter=False))
        self.assertEqual(len(probs), 1)
        self.assertIn('DN dn1: the layout\'s disk has the option blk4k, but its store dnv-c-dn1 '
                      'sits on dnv-c-dn1-dk (4096-byte blocks), not on a dnv_blk4k bdev: the '
                      'option did not reach the DN', probs[0])
        self.assertFalse(info['blk4k'])
        # a bare disk of 512 under the store (a lab that made the image 512 and no adapter)
        _info, probs = self.check(BLK4K, store_on(DK), bdevs(512, adapter=False))
        self.assertIn('not on a dnv_blk4k bdev', probs[0])

    def test_the_store_on_the_adapter(self):
        info, probs = self.check(BLK4K, store_on(DA), bdevs())
        self.assertEqual(probs, [])
        self.assertEqual(info, {'store': STORE, 'on': DA, 'block_size': 4096, 'blk4k': True,
                                'base': DK, 'base_block_size': 512, 'layout_blk4k': True})
        pcie = {'kind': 'pcie', 'traddr': '0000:00:1f.0', 'blk4k': True, 'lba_ds': 9}
        bd = bdevs(base=DK + 'n1')
        bd[DK + 'n1'] = bd.pop(DK)
        self.assertEqual(self.check(pcie, store_on(DA), bd, DK + 'n1')[1], [])

    def test_an_adapter_that_is_not_what_the_option_means(self):
        _i, probs = self.check(BLK4K, store_on(DA), bdevs(disk_bs=4096))
        self.assertEqual(probs, ['DN dn1: the dnv_blk4k bdev dnv-c-dn1-da sits on dnv-c-dn1-dk '
                                 'of 4096-byte blocks: the option blk4k is for a disk of '
                                 '512-byte blocks'])
        _i, probs = self.check(BLK4K, store_on(DA), bdevs(adapter_bs=512))
        self.assertIn('sits on dnv-c-dn1-da of 512-byte blocks: a DN\'s store needs 4096',
                      probs[0])
        bd = bdevs(base='other')
        bd['other'] = dict(bd[DK], name='other')
        _i, probs = self.check(BLK4K, store_on(DA), bd)
        self.assertEqual(probs, ['DN dn1: the dnv_blk4k bdev dnv-c-dn1-da sits on other, not '
                                 'on the DN\'s disk bdev dnv-c-dn1-dk'])
        _i, probs = self.check(BLK4K, store_on(DA), bdevs(base='gone'))
        self.assertIn('sits on gone, which is not listed', probs[0])

    def test_a_plain_disk_built_otherwise(self):
        _i, probs = self.check(PLAIN, store_on(DA), bdevs())
        self.assertEqual(probs, ['DN dn1: its store dnv-c-dn1 sits on the dnv_blk4k bdev '
                                 'dnv-c-dn1-da, but the layout\'s disk has no option blk4k'])
        _i, probs = self.check(PLAIN, store_on(DK), bdevs(512, adapter=False))
        self.assertEqual(probs, ['DN dn1: its store dnv-c-dn1 sits on dnv-c-dn1-dk of 512-byte '
                                 'blocks: a DN\'s store needs 4096 (a disk of 512-byte blocks '
                                 'takes the option blk4k)'])
        bd = bdevs(4096, adapter=False)
        bd['elsewhere'] = dict(bd[DK], name='elsewhere')
        _i, probs = self.check(PLAIN, store_on('elsewhere'), bd)
        self.assertEqual(probs, ['DN dn1: its store dnv-c-dn1 sits on elsewhere, not on the '
                                 'DN\'s disk bdev dnv-c-dn1-dk'])
        self.assertEqual(self.check(PLAIN, None, bd)[1],
                         ['DN dn1: its lvol store dnv-c-dn1 is not listed'])
        self.assertEqual(self.check(PLAIN, store_on('gone'), bd)[1],
                         ['DN dn1: its store dnv-c-dn1 sits on bdev gone, which is not listed'])


class Alive:
    def alive(self):
        return True


class StackDnDisks(unittest.TestCase):
    """Stack.dn_disks on the lab's World made from a layout (no process starts): each running
    DN's store by the lab's name, its bdevs by the DN's client, against the layout's disk."""

    def setUp(self):
        from dnvlab import world
        self.d = tempfile.TemporaryDirectory()
        self.world, self.saved_log = world, world.log
        world.log = lambda *a, **k: None            # the World's line of its cluster

    def tearDown(self):
        self.world.log = self.saved_log
        self.d.cleanup()

    def stack(self, lay, built):
        """A Stack over lay whose DNs dn1 and dn2 run; built(dk, store_name): (the store, the
        bdevs) each DN's client lists."""
        from dnvlab import names
        from dnvperf.stacks import common as SC
        rc = types.SimpleNamespace(layout=lay, tdir=self.d.name,
                                   ctx=types.SimpleNamespace(procs={}, args=None))
        st = SC.Stack(rc, M.BY_NAME['stock'])
        w = st.make_world()
        clients = {}
        for n in ('dn1', 'dn2'):
            st.procs[n] = Alive()
            dk = names.disk_bdev(w.c, w.dn(n).id)
            sname = names.dn_store(w.c, w.dn(n).id)
            store, bd = built(dk, sname)
            clients[n] = types.SimpleNamespace(
                get_lvstore=lambda name, s=store, sn=sname: s if name == sn else None,
                get_bdev=lambda name, b=bd: b.get(name))
        w.client = lambda n, **kw: clients[n]
        return st

    def test_the_option_dropped_on_lane_blk4k(self):
        """DNs whose stores sit on the bare images (as a lab's DN that drops the option makes
        them): both DNs' problems, each named."""
        def built(dk, sname):
            return ({'name': sname, 'base_bdev': dk},
                    {dk: {'name': dk, 'block_size': 4096, 'num_blocks': 1 << 20}})
        info, probs = self.stack(layout('lane-blk4k'), built).dn_disks()
        self.assertEqual(sorted(info), ['dn1', 'dn2'])
        self.assertEqual([p.split(':')[0] for p in probs], ['DN dn1', 'DN dn2'])
        self.assertTrue(all('the option did not reach the DN' in p for p in probs))
        # the same DNs on lane.json are as the layout says
        self.assertEqual(self.stack(layout('lane'), built).dn_disks()[1], [])

    def test_the_adapter_under_each_store(self):
        def built(dk, sname):
            da = dk[:-2] + 'da'
            return ({'name': sname, 'base_bdev': da},
                    {dk: {'name': dk, 'block_size': 512, 'num_blocks': 8 << 20},
                     da: {'name': da, 'block_size': 4096, 'num_blocks': 1 << 20,
                          'driver_specific': {'dnv_blk4k': {'base': dk}}}})
        info, probs = self.stack(layout('lane-blk4k'), built).dn_disks()
        self.assertEqual(probs, [])
        self.assertEqual({n: (i['blk4k'], i['base_block_size']) for n, i in info.items()},
                         {'dn1': (True, 512), 'dn2': (True, 512)})

    def test_no_dn_runs(self):
        from dnvperf.stacks import common as SC
        rc = types.SimpleNamespace(layout=layout('lane'), tdir=self.d.name,
                                   ctx=types.SimpleNamespace(procs={}, args=None))
        st = SC.Stack(rc, M.BY_NAME['kernel'])
        self.assertEqual(st.dn_disks(), ({}, []))
        st.make_world()
        self.assertEqual(st.dn_disks(), ({}, []))


class RunnerStops(unittest.TestCase):
    """The runner stops a case whose DNs' disks are not as the layout says, before any point,
    and tears its stack down."""

    def test_check_dn_disks(self):
        from dnvperf import runner as R
        rc = types.SimpleNamespace(layout={'name': 'lane-blk4k'})
        st = types.SimpleNamespace(dn_disks=lambda: ({'dn1': {'on': 'dk'}}, []))
        doc = {}
        R.check_dn_disks(rc, doc, st)
        R.check_dn_disks(rc, doc, st, 'cores2')
        self.assertEqual(doc['dn_disks'], {'dn1': {'on': 'dk'}, 'cores2/dn1': {'on': 'dk'}})
        st.dn_disks = lambda: ({'dn1': {'on': 'dk'}}, ['DN dn1: x', 'DN dn2: y'])
        with self.assertRaises(RuntimeError) as cm:
            R.check_dn_disks(rc, {}, st)
        self.assertEqual(str(cm.exception), 'the DNs\' disks are not as layout lane-blk4k says: '
                                            'DN dn1: x; DN dn2: y')

    def test_a_standard_case_stops_before_its_points(self):
        from dnvperf import runner as R
        from dnvperf import stacks
        calls = []

        class Fake:
            def up(self):
                calls.append('up')
                return 'export'

            def store_ok(self):
                return []

            def dn_disks(self):
                return {}, ['DN dn1: the layout\'s disk has the option blk4k, but ...']

            def down(self):
                calls.append('down')
                return []

            def close_world(self, passed):
                calls.append(('close', passed))
                return []
        saved = (stacks.make, R.connect_bench)
        stacks.make = lambda rc_, case, layout=None, sub=None: Fake()
        R.connect_bench = lambda *a, **k: calls.append('connect')
        try:
            rc = types.SimpleNamespace(case=M.BY_NAME['stock'], layout={'name': 'lane-blk4k'},
                                       run=types.SimpleNamespace(matrix='lane'),
                                       timing={'reps': 1, 'reps_variants': 1})
            doc = {'points': [], 'na': [], 'timings': {}, 'problems': [], 'leftovers': []}
            with self.assertRaises(RuntimeError) as cm:
                R.run_standard(rc, doc)
        finally:
            stacks.make, R.connect_bench = saved
        self.assertIn('not as layout lane-blk4k says: DN dn1: the layout\'s disk has the option '
                      'blk4k', str(cm.exception))
        self.assertEqual(calls, ['up', 'down', ('close', False)])


if __name__ == '__main__':
    unittest.main()


PREFLIGHT = os.path.join(PERF_DIR, '..', 'scripts', 'vm', 'preflight.sh')


def preflight_part(pattern):
    import re
    with open(PREFLIGHT) as f:
        m = re.search(pattern, f.read(), re.M | re.S)
    return m.group(1)


class PreflightAdapter(unittest.TestCase):
    """scripts/vm/preflight.sh, its perf class: a layout with a disk (or the unclean drive)
    under dnv_blk4k needs a stage whose dnv_tgt carries the adapter; its layout reader counts
    the unclean drive's option. The script's own pieces, run in bash and python3 here (no
    machine is read)."""

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.d.cleanup()

    def module(self, stage, n=4):
        import subprocess
        fn = preflight_part(r'^(check_blk4k_module\(\) \{.*?^\})$')
        script = ('ok() { echo "ok $*"; }; warn() { echo "warn $*"; }; fail() { echo "FAIL $*"; }\n'
                  'stage=%s\n%s\ncheck_blk4k_module %d\n' % (stage, fn, n))
        return subprocess.run(['bash', '-c', script], stdout=subprocess.PIPE, text=True,
                              check=True).stdout.strip()

    def test_the_stages_dnv_tgt(self):
        stage = os.path.join(self.d.name, 'stage')
        os.makedirs(os.path.join(stage, 'build', 'bin'))
        out = self.module(stage)
        self.assertTrue(out.startswith('FAIL layout: 4 disk(s) under dnv_blk4k, and the stage has '
                                       'no build/bin/dnv_tgt'), out)
        tgt = os.path.join(stage, 'build', 'bin', 'dnv_tgt')
        with open(tgt, 'wb') as f:
            f.write(b'\x7fELF\0\0bdev_nvme_attach_controller\0dnv_concat_create\0')
        out = self.module(stage)
        self.assertTrue(out.startswith('FAIL layout: 4 disk(s) under dnv_blk4k, but the stage\'s '
                                       'dnv_tgt carries no adapter'), out)
        with open(tgt, 'ab') as f:
            f.write(b'\0dnv_blk4k_create\0')
        out = self.module(stage, 5)
        self.assertTrue(out.startswith('ok layout: 5 disk(s) under dnv_blk4k: the stage\'s dnv_tgt '
                                       'carries the adapter'), out)
        self.assertTrue(self.module('').startswith('warn layout: 4 disk(s) under dnv_blk4k; no '
                                                   'stage given'))

    def test_the_layout_reader(self):
        import subprocess
        code = preflight_part(r"^LAYOUT_PY='(.*?)^'$")
        want = {'lane': (0, 0), 'lane-blk4k': (4, 0), 'aws-small-drive': (1, 0),
                'aws-rehearsal': (4, 1), 'aws-stage-a': (4, 1)}
        for name, (disks, unclean) in sorted(want.items()):
            out = subprocess.run(['python3', '-B', '-c', code,
                                  os.path.join(LAYOUTS, '%s.json' % name)],
                                 stdout=subprocess.PIPE, text=True, check=True).stdout
            rows = [ln.split('\t') for ln in out.splitlines()]
            self.assertEqual(sum(1 for r in rows if r[0] == 'disk' and r[6] == 'blk4k'), disks,
                             name)
            self.assertIn(['unclean_blk4k', str(unclean)], rows, name)
