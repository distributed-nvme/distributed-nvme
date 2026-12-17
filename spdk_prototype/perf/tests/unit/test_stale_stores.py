# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of what the kit does about the stores a case leaves on a drive
(perf/dnvperf/stacks/common.py, its docstring): each case's World has a cluster id of its own,
the lab's DN never formats over a store of another name, and a drive (a pcie disk, unlike an
image file) keeps what an earlier case made on it. So a stack that brings DNs up through the
lab's DN role deletes such a store before its DNs' first converge (clear_stale_store,
Stack.clear_stale_stores, called by the stock and dnv stacks after their DNs start and before
the first pool), and deletes each drive's own store at a teardown whose checks found every store
all free (Stack.drop_dn_stores). Neither touches an image or aio-dev disk, a drive the layout
does not give the DN, or the root drive; the clear loads nothing from a namespace whose block
size the DN's disk does not take (the DN's converge refuses it). On fake clients and the lab's
World made from a layout: no SPDK process, no device."""

import copy
import os
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)

from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix as M  # noqa: E402
from dnvperf.stacks import common as SC  # noqa: E402

BDF = '0000:00:1f.0'
CTRLR = 'dnv-c-dn1-dk'
ADAPTER = 'dnv-c-dn1-da'
OWN = 'dnv-c-dn1'


def rpc_error(code, message):
    import dnv_rpc
    return dnv_rpc.RpcError(code, message)


class FakeDn:
    """A DN process's client as clear_stale_store and drop_dn_stores use it. on_drive: the store
    the drive holds ({name, uuid, free, total}; None: none), found by a load through the bdev it
    was made on (made_on: 'ns' or 'adapter'); ns_bs: the block size of the drive's namespace
    (512, the instance-store drive's; 4096 for a disk without the option blk4k)."""

    def __init__(self, on_drive=None, made_on='adapter', listed=None, ns_bs=512):
        self.on_drive = on_drive
        self.made_on = made_on
        self.ns_bs = ns_bs
        self.bdevs = {}
        self.loaded = dict(listed or {})        # name -> {'name', 'uuid', 'base_bdev', ...}
        self.calls = []
        self.closed = 0

    def get_bdev(self, name):
        return self.bdevs.get(name)

    def call(self, method, params):
        self.calls.append((method, dict(params)))
        if method == 'bdev_nvme_attach_controller':
            self.bdevs[params['name'] + 'n1'] = {'name': params['name'] + 'n1',
                                                 'block_size': self.ns_bs}
        elif method == 'dnv_blk4k_create':
            if self.bdevs[params['base']]['block_size'] != 512:
                raise rpc_error(-22, '%s has %d-byte blocks; dnv_blk4k takes a base of 512-byte '
                                     'blocks' % (params['base'],
                                                 self.bdevs[params['base']]['block_size']))
            self.bdevs[params['name']] = {'name': params['name'], 'base': params['base'],
                                          'block_size': 4096}
        return True

    def bdev_lvol_get_lvstores(self):
        self.calls.append(('bdev_lvol_get_lvstores', None))
        return list(self.loaded.values())

    def bdev_lvol_load_lvstore(self, bdev_name):
        self.calls.append(('bdev_lvol_load_lvstore', bdev_name))
        st = self.on_drive
        if st is None:
            raise rpc_error(-84, 'Invalid or incomplete multibyte or wide character')
        self.loaded[st['name']] = dict(st, base_bdev=bdev_name)
        return {'name': st['name'], 'uuid': st['uuid'], 'lvols_found': 0, 'lvols_opened': 0}

    def bdev_lvol_delete_lvstore(self, lvs_name=None, uuid=None):
        self.calls.append(('bdev_lvol_delete_lvstore', {'lvs_name': lvs_name, 'uuid': uuid}))
        for n, st in list(self.loaded.items()):
            if n == lvs_name or st.get('uuid') == uuid:
                del self.loaded[n]
        self.on_drive = None
        return True

    def get_lvstore(self, name):
        st = self.loaded.get(name)
        if st is None:
            return None
        return {'name': name, 'uuid': st.get('uuid'), 'base_bdev': st.get('base_bdev'),
                'free_clusters': st.get('free', 10), 'total_data_clusters': st.get('total', 10)}

    def close(self):
        self.closed += 1

    def methods(self):
        return [m for m, _ in self.calls]


class ClearStaleStore(unittest.TestCase):
    """common.clear_stale_store over one DN's client."""

    def test_an_old_store_under_the_adapter_is_deleted(self):
        cl = FakeDn({'name': 'dnv-old-dn1', 'uuid': 'u-old'})
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertEqual(cl.calls[:3], [
            ('bdev_nvme_attach_controller', {'name': CTRLR, 'trtype': 'PCIe', 'traddr': BDF}),
            ('dnv_blk4k_create', {'name': ADAPTER, 'base': CTRLR + 'n1'}),
            ('bdev_lvol_get_lvstores', None)])
        self.assertEqual(cl.calls[3:], [('bdev_lvol_load_lvstore', ADAPTER),
                                        ('bdev_lvol_delete_lvstore',
                                         {'lvs_name': None, 'uuid': 'u-old'})])
        self.assertEqual(info, {'traddr': BDF, 'on': ADAPTER, 'block_size': 512,
                                'skipped': None, 'found': 'dnv-old-dn1', 'uuid': 'u-old',
                                'deleted': True, 'load': None})
        self.assertEqual(cl.loaded, {})
        # the controller and the adapter stay for the DN's converge, which finds them present
        self.assertEqual(sorted(cl.bdevs), [ADAPTER, CTRLR + 'n1'])

    def test_without_the_option_the_namespace_itself(self):
        cl = FakeDn({'name': 'ucs', 'uuid': 'u2'}, ns_bs=4096)
        info = SC.clear_stale_store(cl, BDF, False, CTRLR, ADAPTER, OWN)
        self.assertNotIn('dnv_blk4k_create', cl.methods())
        self.assertIn(('bdev_lvol_load_lvstore', CTRLR + 'n1'), cl.calls)
        self.assertEqual((info['on'], info['found'], info['deleted']), (CTRLR + 'n1', 'ucs', True))

    def test_nothing_on_the_drive(self):
        """No store loads (a fresh drive, the raw case's bytes): nothing deleted; the DN formats."""
        cl = FakeDn(None)
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertNotIn('bdev_lvol_delete_lvstore', cl.methods())
        self.assertFalse(info['deleted'])
        self.assertIsNone(info['found'])
        self.assertIn('Invalid or incomplete', info['load'])

    def test_the_dns_own_store_is_left(self):
        cl = FakeDn({'name': OWN, 'uuid': 'u3'})
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertNotIn('bdev_lvol_delete_lvstore', cl.methods())
        self.assertEqual((info['found'], info['deleted']), (OWN, False))

    def test_present_objects_are_not_made_again(self):
        """The controller and the adapter present, an old store already listed on the adapter:
        no attach, no create, no load; the listed store is deleted."""
        cl = FakeDn(listed={'old': {'name': 'old', 'uuid': 'u4', 'base_bdev': ADAPTER}})
        cl.bdevs = {CTRLR + 'n1': {'block_size': 512}, ADAPTER: {'block_size': 4096}}
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertEqual(cl.methods(), ['bdev_lvol_get_lvstores', 'bdev_lvol_delete_lvstore'])
        self.assertTrue(info['deleted'])
        # a store listed on another bdev is not this drive's: loaded through it instead
        cl = FakeDn(None, listed={'x': {'name': 'x', 'uuid': 'u5', 'base_bdev': 'Malloc0'}})
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertNotIn('bdev_lvol_delete_lvstore', cl.methods())
        self.assertIn('x', cl.loaded)

    def test_a_namespace_the_dns_disk_does_not_take(self):
        """The namespace's block size is read right after the attach; one the DN's disk does
        not take touches nothing more (no adapter, no list, no load, no delete), and the reason
        is the DN's own refusal, which its converge then gives: under the option, a drive of
        4096-byte blocks is a stop and a question (decision row 50), not an adapter's create
        error; without it, a drive of 512 is not loaded from bare (a store made through an
        adapter loads there) and the option is named. The layout leaves this check to the DN
        when it could not read the drive's format (check_lba: not on the kernel driver)."""
        from dnvlab import dn as ldn
        for blk4k, bs, words in ((True, 4096, ldn.DISK_ASK_4096),
                                 (False, 512, ldn.DISK_CHOICE_512),
                                 (True, 520, 'takes a disk of 512-byte blocks')):
            cl = FakeDn({'name': 'dnv-old-dn1', 'uuid': 'u-old'}, ns_bs=bs)
            info = SC.clear_stale_store(cl, BDF, blk4k, CTRLR, ADAPTER, OWN)
            self.assertEqual(cl.methods(), ['bdev_nvme_attach_controller'], (blk4k, bs))
            self.assertEqual(info, {'traddr': BDF, 'on': None, 'block_size': bs,
                                    'skipped': info['skipped'], 'found': None, 'uuid': None,
                                    'deleted': False, 'load': None})
            self.assertEqual(info['skipped'], '%s has %d-byte blocks; %s'
                             % (CTRLR + 'n1', bs, ldn.block_size_refusal(
                                 {'kind': 'pcie', 'blk4k': blk4k}, bs)))
            self.assertIn(words, info['skipped'])
            self.assertEqual(sorted(cl.bdevs), [CTRLR + 'n1'])     # the DN's converge finds it
            self.assertEqual(cl.on_drive['name'], 'dnv-old-dn1')    # the drive as it was
        # a namespace already attached is read the same way, and not attached again
        cl = FakeDn({'name': 'dnv-old-dn1', 'uuid': 'u-old'})
        cl.bdevs = {CTRLR + 'n1': {'name': CTRLR + 'n1', 'block_size': 4096}}
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertEqual(cl.methods(), [])
        self.assertIn(ldn.DISK_ASK_4096, info['skipped'])

    def test_a_namespace_that_is_not_listed(self):
        """An attach that lists no namespace: nothing more; the DN's converge says why."""
        cl = FakeDn({'name': 'dnv-old-dn1', 'uuid': 'u-old'})
        cl.call = lambda method, params: cl.calls.append((method, dict(params))) or ['x']
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        self.assertEqual(cl.methods(), ['bdev_nvme_attach_controller'])
        self.assertEqual(info['skipped'], 'the disk bdev %s is not listed' % (CTRLR + 'n1'))
        self.assertFalse(info['deleted'])

    def test_the_dns_converge_then_refuses_with_its_words(self):
        """What the DN's converge does next with the namespace the clear left attached: the
        lab's disk check (dn.disk_problems) refuses it with the same reason, so the case stops
        on the DN's error row, not on the kit's."""
        from dnvlab import dn as ldn
        cl = FakeDn(None, ns_bs=4096)
        info = SC.clear_stale_store(cl, BDF, True, CTRLR, ADAPTER, OWN)
        ns = dict(cl.bdevs[CTRLR + 'n1'], num_blocks=1 << 20, driver_specific={'nvme': [
            {'trid': {'trtype': 'PCIe', 'traddr': BDF}}]})
        errs, _ = ldn.disk_problems(ns, {'kind': 'pcie', 'traddr': BDF, 'blk4k': True,
                                         'block_size': 512})
        self.assertEqual(len(errs), 1, errs)
        self.assertIn(ldn.DISK_ASK_4096, errs[0])
        self.assertTrue(info['skipped'].endswith(ldn.DISK_ASK_4096), info)


class Alive:
    def alive(self):
        return True


def drive_layout(blk4k=True):
    """lane.json with its DNs dn1 and dn2 on drives (pcie, resolved traddrs), dn3 and dn4 on
    images."""
    lay = L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))
    lay = copy.deepcopy(lay)
    for i, n in enumerate(('dn1', 'dn2')):
        d = {'kind': 'pcie', 'traddr': '0000:00:1%d.0' % i}
        if blk4k:
            d.update(blk4k=True, lba_ds=9)
        lay['processes'][n]['disk'] = d
    return lay


class StackClear(unittest.TestCase):
    """Stack.clear_stale_stores and drop_dn_stores on the lab's World made from a layout (no
    process starts): only the running DNs of a pcie disk, each over its own client."""

    def setUp(self):
        from dnvlab import world
        import common as harness
        self.d = tempfile.TemporaryDirectory()
        self.patches = [mock.patch.object(world, 'log'), mock.patch.object(harness, 'log'),
                        mock.patch.object(L, 'root_controllers', return_value=['0000:00:01.0'])]
        for p in self.patches:
            p.start()

    def tearDown(self):
        for p in self.patches:
            p.stop()
        self.d.cleanup()

    def stack(self, lay, clients=None, running=('dn1', 'dn2', 'dn3', 'dn4'), ns_bs=512):
        rc = types.SimpleNamespace(layout=lay, tdir=self.d.name,
                                   ctx=types.SimpleNamespace(procs={}, args=None))
        st = SC.Stack(rc, M.BY_NAME['stock'])
        w = st.make_world()
        for n in running:
            st.procs[n] = Alive()
        clients = clients if clients is not None else {}
        asked = []

        def client(n, **kw):
            asked.append(n)
            return clients.setdefault(n, FakeDn({'name': 'dnv-old-%s' % n, 'uuid': 'u-' + n},
                                                 ns_bs=ns_bs))
        w.client = client
        return st, clients, asked

    def test_only_the_drives(self):
        from dnvlab import names
        st, clients, asked = self.stack(drive_layout(), running=('dn1', 'dn2', 'dn3'))
        out = st.clear_stale_stores()
        self.assertEqual(sorted(out), ['dn1', 'dn2'])         # dn3: an image; dn4: not running
        self.assertEqual(sorted(asked), ['dn1', 'dn2'])
        for n in ('dn1', 'dn2'):
            d = st.w.record.dn(n)
            cl = clients[n]
            self.assertEqual(cl.calls[0], ('bdev_nvme_attach_controller', {
                'name': names.disk_bdev(st.w.c, d.id), 'trtype': 'PCIe', 'traddr': d.disk.traddr}))
            self.assertEqual(out[n]['on'], names.disk_adapter(st.w.c, d.id))
            self.assertTrue(out[n]['deleted'])
            self.assertEqual(cl.closed, 1)
        self.assertEqual(st.cleared, out)

    def test_the_logged_lines(self):
        """The lines the AWS printer's S5c check greps in a run's test.log (perf/aws/aws_plan.py:
        "deleted lvol store <name> (" for a store deleted, "no store of an earlier run" for
        none)."""
        import common as harness
        st, clients, asked = self.stack(drive_layout(), running=('dn1', 'dn2'))
        clients['dn2'] = FakeDn(None)
        st.clear_stale_stores()
        said = [c.args[0] % c.args[1:] for c in harness.log.call_args_list]
        self.assertTrue([x for x in said if x.startswith('dn1: drive 0000:00:10.0: deleted lvol '
                                                         'store dnv-old-dn1 (u-dn1), left on ')
                         and 'by an earlier run' in x], said)
        self.assertTrue([x for x in said if x.startswith('dn2: drive 0000:00:11.0: no store of '
                                                         'an earlier run on ')], said)

    def test_images_are_never_touched(self):
        st, clients, asked = self.stack(L.load(os.path.join(PERF_DIR, 'layouts',
                                                            'lane-blk4k.json')))
        self.assertEqual(st.clear_stale_stores(), {})
        self.assertEqual(st.drop_dn_stores(), [])
        self.assertEqual(asked, [])

    def test_a_drive_the_layout_does_not_give_the_dn(self):
        st, clients, asked = self.stack(drive_layout())
        st.w.record.dn('dn2').disk.traddr = '0000:00:1e.0'
        with self.assertRaises(RuntimeError) as cm:
            st.clear_stale_stores()
        self.assertIn('DN dn2: the record\'s drive 0000:00:1e.0 is not the layout\'s disk',
                      str(cm.exception))
        self.assertEqual(asked, [])                 # checked before any DN is touched

    def test_the_root_drive(self):
        st, clients, asked = self.stack(drive_layout())
        with mock.patch.object(L, 'root_controllers', return_value=['0000:00:11.0']):
            with self.assertRaises(RuntimeError) as cm:
                st.clear_stale_stores()
        self.assertIn('DN dn2: drive 0000:00:11.0 holds the root file system', str(cm.exception))
        self.assertEqual(asked, [])
        # a root that cannot be resolved: the DNs' own drives are still checked against the layout
        with mock.patch.object(L, 'root_controllers', return_value=None):
            self.assertEqual(sorted(st.clear_stale_stores()), ['dn1', 'dn2'])

    def test_without_the_option(self):
        st, clients, asked = self.stack(drive_layout(blk4k=False), ns_bs=4096)
        out = st.clear_stale_stores()
        self.assertTrue(all(i['on'].endswith('-dkn1') for i in out.values()), out)
        self.assertTrue(all('dnv_blk4k_create' not in c.methods() for c in clients.values()))

    def test_a_drive_of_another_block_size_is_left_to_the_dn(self):
        """A blk4k layout whose drives turn out to have 4096-byte blocks (lba_ds unread:
        re-resolved after the hand-over): each drive attached, nothing else; logged, and
        reported with the DN's disks; the stack goes on to the DNs' converge, which refuses the
        disk (the question of decision row 50)."""
        import common as harness
        from dnvlab import dn as ldn
        lay = drive_layout()
        for n in ('dn1', 'dn2'):
            del lay['processes'][n]['disk']['lba_ds']
        st, clients, asked = self.stack(lay, running=('dn1', 'dn2'), ns_bs=4096)
        out = st.clear_stale_stores()
        self.assertEqual(sorted(out), ['dn1', 'dn2'])
        for n in ('dn1', 'dn2'):
            self.assertEqual(clients[n].methods(), ['bdev_nvme_attach_controller'])
            self.assertIn(ldn.DISK_ASK_4096, out[n]['skipped'])
            self.assertFalse(out[n]['deleted'])
        said = [c.args[0] % c.args[1:] for c in harness.log.call_args_list]
        self.assertEqual(len([x for x in said if 'no store loaded or deleted; the DN\'s converge '
                              'refuses the disk' in x and ldn.DISK_ASK_4096 in x]), 2, said)

    def test_reported_with_the_dns_disks(self):
        st, clients, asked = self.stack(drive_layout(), running=('dn1',))
        st.clear_stale_stores()
        with mock.patch.object(SC, 'dn_disk_check', return_value=({'on': 'x'}, [])):
            info, probs = st.dn_disks()
        self.assertEqual(info['dn1']['stale_store']['found'], 'dnv-old-dn1')

    def test_drop_the_own_stores_all_free_only(self):
        from dnvlab import names
        st, clients, asked = self.stack(drive_layout(), running=('dn1', 'dn2', 'dn3'))
        c = st.w.c
        own1, own2 = (names.dn_store(c, st.w.record.dn(n).id) for n in ('dn1', 'dn2'))
        clients['dn1'] = FakeDn(listed={own1: {'name': own1, 'uuid': 'a', 'free': 9,
                                               'total': 9}})
        clients['dn2'] = FakeDn(listed={own2: {'name': own2, 'uuid': 'b', 'free': 3,
                                               'total': 9}})
        probs = st.drop_dn_stores()
        self.assertEqual(clients['dn1'].calls, [('bdev_lvol_delete_lvstore',
                                                 {'lvs_name': own1, 'uuid': None})])
        self.assertEqual(clients['dn1'].loaded, {})
        self.assertNotIn('bdev_lvol_delete_lvstore', clients['dn2'].methods())
        self.assertEqual(probs, ['dn2: store %s holds 6 of 9 clusters: not deleted' % own2])
        self.assertNotIn('dn3', asked)
        # a store not listed (never made, or gone): nothing to do
        clients['dn1'].calls[:] = []
        self.assertEqual(st.drop_dn_stores(), probs)
        self.assertEqual(clients['dn1'].methods(), [])


class Stop(Exception):
    pass


class WhereTheStacksCallIt(unittest.TestCase):
    """The stock and dnv stacks clear the drives once their DNs run and before the first pool,
    and drop their own stores only after their teardown's checks held."""

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.d.cleanup()

    def rc(self, lay=None):
        return types.SimpleNamespace(layout=lay or drive_layout(), tdir=self.d.name,
                                     ctx=types.SimpleNamespace(procs={}, args=None))

    def test_stock_up(self):
        from dnvlab import dn as ldn
        from dnvperf.stacks import stock as ST
        got = []
        st = ST.StockStack(self.rc(), M.BY_NAME['stock'])
        w = types.SimpleNamespace(record=mock.Mock())
        w.record.create_pool.side_effect = lambda *a, **k: got.append('create_pool')
        st.make_world = lambda names=None, **over: got.append('make_world') or w
        st.clear_stale_stores = lambda: got.append('clear') or (_ for _ in ()).throw(Stop())
        with mock.patch.object(ldn, 'start', lambda w_, n, **kw: got.append('start ' + n)):
            with self.assertRaises(Stop):
                st.up()
        self.assertEqual(got, ['make_world', 'start dn1', 'start dn2', 'start dn3', 'start dn4',
                               'clear'])

    def test_dnv_up_and_start_only(self):
        from dnvlab import flows
        from dnvperf.stacks import dnv as D
        got = []
        st = D.DnvStack(self.rc(), M.BY_NAME['dnv_base'])
        st.make_world = lambda names=None, **over: got.append('make_world') or 'W'
        st.kernel_host = lambda: 'KH'
        st.start_processes = lambda w, kh=None: got.append('start') or {}
        st.clear_stale_stores = lambda: got.append('clear') or {}
        with mock.patch.object(flows, 'create_pool',
                               lambda *a, **k: got.append('create_pool') or (_ for _ in ()).throw(
                                   Stop())):
            with self.assertRaises(Stop):
                st.up()
        self.assertEqual(got, ['make_world', 'start', 'clear', 'create_pool'])
        got[:] = []
        st.start_only()
        self.assertEqual(got, ['make_world', 'start', 'clear'])

    def test_dnv_down(self):
        from dnvlab import flows
        from dnvperf.stacks import dnv as D
        st = D.DnvStack(self.rc(), M.BY_NAME['dnv_base'])
        st.w = types.SimpleNamespace(alive=lambda n: False)
        st.primary = 'cn_a'
        dropped = []
        st.drop_dn_stores = lambda: dropped.append(1) or ['dn1: x']
        with mock.patch.object(flows, 'finish', lambda w: None):
            self.assertEqual(st.down(), ['dn1: x'])
        self.assertEqual(dropped, [1])
        with mock.patch.object(flows, 'finish', mock.Mock(side_effect=RuntimeError('left'))):
            self.assertEqual(st.down(), ['finish: left'])
        self.assertEqual(dropped, [1])              # not after a teardown that failed its checks

    def test_stock_down(self):
        from dnvlab import flows
        from dnvlab import status as lstatus
        from dnvperf.stacks import stock as ST
        st = ST.StockStack(self.rc(), M.BY_NAME['stock'])
        st.c = mock.Mock()
        st.c.get_lvstore.return_value = None
        st.nqn, st.cn, st.snaps, st.legs, st.pool = 'nqn', 'cn_a', [], ['sleg0n1'], 'P'
        st.w = types.SimpleNamespace(record=mock.Mock())
        st.w.record.dns_of.return_value = []
        dropped = []
        st.drop_dn_stores = lambda: dropped.append(1) or []
        with mock.patch.object(ST, 'kit_left', lambda *a, **k: []), \
                mock.patch.object(ST, 'unexport', lambda *a, **k: None), \
                mock.patch.object(flows, 'sync_dns', lambda *a, **k: None):
            with mock.patch.object(lstatus, 'nothing_left', lambda *a, **k: []):
                self.assertEqual(st.down(), [])
            self.assertEqual(dropped, [1])
            # the raid's superblock cleared off the legs: a real drive keeps it for the next case
            st.c.call.assert_any_call('bdev_raid_delete', {'name': 'pr0', 'clear_sb': True})
            with mock.patch.object(lstatus, 'nothing_left', lambda *a, **k: ['dn1: lvol x']):
                self.assertEqual(st.down(), ['dn1: lvol x'])
            self.assertEqual(dropped, [1])


class FakeCn:
    """The stock stack's CN client as down uses it: every call
    recorded; replies[method]: the replies or exceptions in order (the last one kept); bdevs and
    lvstores: the names listed. A raid's delete hot-removes the store on it, as in SPDK."""

    def __init__(self, replies=None, bdevs=(), lvstores=()):
        self.replies = {k: list(v) for k, v in (replies or {}).items()}
        self.calls = []
        self.bdevs = set(bdevs)
        self.lvstores = set(lvstores)

    def call(self, method, params=None):
        self.calls.append((method, params))
        r = self.replies.get(method)
        x = (r.pop(0) if len(r) > 1 else r[0]) if r else True
        if isinstance(x, Exception):
            raise x
        if method == 'bdev_raid_delete':
            self.lvstores.clear()
        return x

    def get_bdev(self, name):
        return {'name': name} if name in self.bdevs else None

    def get_lvstore(self, name):
        return {'name': name} if name in self.lvstores else None

    def bdev_lvol_delete(self, name):
        self.calls.append(('bdev_lvol_delete', name))
        self.bdevs.discard(name)

    def bdev_lvol_delete_lvstore(self, lvs_name):
        self.calls.append(('bdev_lvol_delete_lvstore', lvs_name))
        self.lvstores.discard(lvs_name)

    def bdev_nvme_detach_controller(self, name):
        self.calls.append(('detach', name))


class StockRaid(unittest.TestCase):
    """The stock stack's raid on real drives (perf/dnvperf/stacks/stock.py, its docstring): the
    raid's superblock sits on each leg and outlives the case (stock, then stock_forklvol on the
    same drives), so the teardown deletes the raid with
    clear_sb even after a step before it failed, and does without a CN, a World or a pool that
    the bring-up never reached."""

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.d.cleanup()

    def stack(self, c):
        from dnvperf.stacks import stock as ST
        st = ST.StockStack(types.SimpleNamespace(
            layout=drive_layout(), tdir=self.d.name,
            ctx=types.SimpleNamespace(procs={}, args=None)), M.BY_NAME['stock'])
        st.c, st.cn, st.legs = c, 'cn_a', ['sleg0n1', 'sleg1n1']
        st.nqn, st.snaps, st.removed, st.pool = 'nqn', [], None, 'P'
        st.w = types.SimpleNamespace(record=mock.Mock())
        st.w.record.dns_of.return_value = []
        st.drop_dn_stores = lambda: []
        return st

    def down(self, st, unexported=None):
        from dnvlab import flows
        from dnvlab import status as lstatus
        from dnvperf.stacks import stock as ST
        un = (lambda cl, nqn: unexported.append(nqn)) if unexported is not None else \
            (lambda *a, **k: None)
        with mock.patch.object(ST, 'kit_left', lambda *a, **k: []), \
                mock.patch.object(ST, 'unexport', un), \
                mock.patch.object(flows, 'sync_dns', lambda *a, **k: None), \
                mock.patch.object(lstatus, 'nothing_left', lambda *a, **k: []):
            return st.down()

    def test_down_clears_the_superblock_after_a_failed_step(self):
        c = FakeCn(bdevs=['pl0/v0'], lvstores=['pl0'])
        st = self.stack(c)
        c.bdev_lvol_delete = mock.Mock(side_effect=RuntimeError('busy'))
        self.assertEqual(self.down(st), ['cn_a: teardown: busy'])
        self.assertIn(('bdev_raid_delete', {'name': 'pr0', 'clear_sb': True}), c.calls)
        self.assertEqual([x for x in c.calls if x[0] == 'detach'],
                         [('detach', 'sleg0'), ('detach', 'sleg1')])

    def test_down_in_order(self):
        c = FakeCn(bdevs=['pl0/v0'], lvstores=['pl0'])
        unexported = []
        self.assertEqual(self.down(self.stack(c), unexported), [])
        self.assertEqual(unexported, ['nqn'])
        self.assertEqual([m for m, _ in c.calls],
                         ['bdev_lvol_delete', 'bdev_lvol_delete_lvstore', 'bdev_raid_delete',
                          'detach', 'detach'])

    def test_down_after_a_bring_up_that_stopped_early(self):
        """No subsystem, volume, store or raid yet: nothing deleted that is not there; SPDK's
        "not found" for the raid is no problem."""
        c = FakeCn(replies={'bdev_raid_delete': [rpc_error(-19, 'raid bdev pr0 not found')]})
        st = self.stack(c)
        st.nqn = None
        unexported = []
        self.assertEqual(self.down(st, unexported), [])
        self.assertEqual(unexported, [])
        self.assertEqual([m for m, _ in c.calls], ['bdev_raid_delete', 'detach', 'detach'])

    def test_down_reports_another_raid_delete_error(self):
        c = FakeCn(replies={'bdev_raid_delete': [rpc_error(-5, 'Input/output error')]})
        probs = self.down(self.stack(c))
        self.assertEqual(len(probs), 1)
        self.assertIn('Input/output error', probs[0])

    def test_down_without_a_cn(self):
        st = self.stack(None)
        self.assertEqual(self.down(st), [])

    def test_up_that_stopped_early_then_down(self):
        """up() sets what down() reads first, so a bring-up that stopped before the CN answered
        is taken down without an error of its own: the DNs' checks and the stores' drop, nothing
        asked of a CN."""
        from dnvlab import dn as ldn
        from dnvlab import status as lstatus
        from dnvperf.stacks import stock as ST
        st = ST.StockStack(types.SimpleNamespace(
            layout=drive_layout(), tdir=self.d.name,
            ctx=types.SimpleNamespace(procs={}, args=None)), M.BY_NAME['stock'])
        w = types.SimpleNamespace(record=mock.Mock())

        def make_world(names=None, **over):          # as Stack.make_world: it keeps the World
            st.w = w
            return w
        st.make_world = make_world
        dropped, checked = [], []
        st.drop_dn_stores = lambda: dropped.append(1) or []
        with mock.patch.object(ldn, 'start', mock.Mock(side_effect=Stop())):
            with self.assertRaises(Stop):
                st.up()
        self.assertIsNone(st.c)
        self.assertIsNone(st.pool)
        with mock.patch.object(lstatus, 'nothing_left',
                               lambda w_, cn_names=(): checked.append(cn_names) or []):
            self.assertEqual(st.down(), [])
        self.assertEqual(checked, [['cn_a']])
        self.assertEqual(dropped, [1])
        w.record.delete_pool.assert_not_called()

    def test_down_dns_without_a_world_or_a_pool(self):
        from dnvlab import flows
        from dnvlab import status as lstatus
        st = self.stack(None)
        st.w = None
        self.assertEqual(st.down_dns(), [])
        st = self.stack(None)
        st.pool = None
        synced = []
        with mock.patch.object(flows, 'sync_dns', lambda *a, **k: synced.append(1)), \
                mock.patch.object(lstatus, 'nothing_left', lambda *a, **k: ['dn1: lvol x']):
            self.assertEqual(st.down_dns(), ['dn1: lvol x'])
        self.assertEqual(synced, [])
        st.w.record.delete_pool.assert_not_called()


if __name__ == '__main__':
    unittest.main()
