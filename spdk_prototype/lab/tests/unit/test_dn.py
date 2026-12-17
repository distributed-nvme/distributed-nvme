# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.dn: its pure helpers, and the DN agent's converge, fence and sweep
against a small in-memory stand-in of a DN's target (FakeTarget below: no SPDK, no socket;
dnv_rpc.Client.call is replaced). The stand-in answers the methods the agent calls, with
SPDK's field names and error codes as far as the agent reads them; it is no proof that SPDK
behaves so (the lane cases are)."""

import copy
import errno
import os
import sys
import tempfile
import unittest
import uuid as _uuid
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import dn, model, names, node, rpc  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402

DISCOVERY = 'nqn.2014-08.org.nvmexpress.discovery'
MD_CLUSTERS = 4                 # the fake store's metadata clusters


def _err(code, message):
    return dnv_rpc.RpcError(code, message)


def _enoent(what):
    return _err(-errno.ENODEV, os.strerror(errno.ENODEV) + ' ' + what)


class FakeTarget:
    """A DN's dnv_tgt as far as the DN agent sees it. disks (by file) outlive restart(). A
    dnv_blk4k adapter (dnv_blk4k_create) is followed to its base's file: a store made or loaded
    through it lives in that file and is listed on the adapter. As SPDK's fork does, a store
    made through the adapter also loads from the bare disk under it (blk4k/design/DESIGN.md: the
    agent must make the adapter first and load by its name)."""

    def __init__(self, files):
        self.files = dict(files)            # path -> size
        self.disks = {}                     # path -> {'name', 'uuid', 'lvols': {name: {...}}}
        self.calls = []
        self.config = {'bdev': [], 'nvmf': []}
        self.transports = []
        self.restart()

    def restart(self):
        self.bdevs = {}
        self.loaded = {}                    # store name -> path
        self.loaded_on = {}                 # store name -> the bdev it was made or loaded on
        self.subs = {}
        self.ctrls = {}                     # nqn -> [{'cntlid', 'hostnqn', 'sticky'}]
        self.next_cntlid = 10000

    # -- helpers ----------------------------------------------------------------------------

    def _bdev(self, name):
        for b in self.bdevs.values():
            if b['name'] == name or name in b.get('aliases', []):
                return b
        return None

    def _store_of_path(self, path):
        for n, p in self.loaded.items():
            if p == path:
                return n
        return None

    def _sub(self, nqn):
        s = self.subs.get(nqn)
        if s is None:
            raise _err(-32602, "Subsystem with NQN '%s' not found" % nqn)
        return s

    def _path_of(self, b):
        """The file under bdev b: its own (AIO), or its base's (dnv_blk4k)."""
        ds = b.get('driver_specific') or {}
        if 'dnv_blk4k' in ds:
            return self._path_of(self.bdevs[ds['dnv_blk4k']['base']])
        return ds['aio']['filename']

    def _store_dict(self, name):
        path = self.loaded[name]
        d = self.disks[path]
        total = self.files[path] // sz.CLUSTER_SIZE - MD_CLUSTERS
        used = sum(lv['size'] // sz.CLUSTER_SIZE for lv in d['lvols'].values())
        disk_bdev = self.loaded_on.get(name) or next(
            b['name'] for b in self.bdevs.values()
            if (b.get('driver_specific') or {}).get('aio', {}).get('filename') == path)
        return {'uuid': d['uuid'], 'name': name, 'base_bdev': disk_bdev,
                'total_data_clusters': total, 'free_clusters': total - used,
                'block_size': 4096, 'cluster_size': d['cluster_size']}

    def _register_lvol(self, store, lname, lv):
        alias = '%s/%s' % (store, lname)
        self.bdevs[lv['uuid']] = {'name': lv['uuid'], 'aliases': [alias], 'block_size': 4096,
                                  'num_blocks': lv['size'] // 4096, 'uuid': lv['uuid'],
                                  'driver_specific': {'lvol': {}}}

    def connect(self, nqn, host, sticky=False):
        """A host's Connect: refused (None) unless the host is admitted."""
        s = self.subs.get(nqn)
        if s is None or not s['listen_addresses']:
            return None
        if not s['allow_any_host'] and host not in [h['nqn'] for h in s['hosts']]:
            return None
        c = {'cntlid': self.next_cntlid, 'hostnqn': host, 'sticky': sticky}
        self.next_cntlid += 1
        self.ctrls.setdefault(nqn, []).append(c)
        return c['cntlid']

    def drain(self):
        """Every sticky controller of a removed host finishes and leaves."""
        for nqn, cs in self.ctrls.items():
            hosts = [h['nqn'] for h in self.subs.get(nqn, {}).get('hosts', [])]
            self.ctrls[nqn] = [c for c in cs if not c['sticky'] or c['hostnqn'] in hosts]

    def writes(self):
        return [m for m, _ in self.calls if m not in rpc.READ_METHODS]

    # -- the RPC ----------------------------------------------------------------------------

    def call(self, method, params=None):
        self.calls.append((method, copy.deepcopy(params)))
        fn = getattr(self, 'm_' + method, None)
        if fn is None:
            raise _err(-32601, 'Method not found')
        return copy.deepcopy(fn(**(params or {})))

    def m_bdev_get_bdevs(self, name=None, timeout_ms=None):
        if name is None:
            return list(self.bdevs.values())
        b = self._bdev(name)
        if b is None:
            raise _enoent(name)
        return [b]

    def m_bdev_aio_create(self, name, filename, block_size=None, fallocate=False, **_):
        if name in self.bdevs:
            raise _err(-errno.EEXIST, os.strerror(errno.EEXIST))
        if filename not in self.files:
            raise _err(-errno.ENOENT, os.strerror(errno.ENOENT))
        bs = block_size or 4096
        self.bdevs[name] = {'name': name, 'aliases': [], 'block_size': bs,
                            'num_blocks': self.files[filename] // bs, 'uuid': str(_uuid.uuid4()),
                            'driver_specific': {'aio': {'filename': filename,
                                                        'block_size_override': True,
                                                        'readonly': False,
                                                        'fallocate': bool(fallocate),
                                                        'nowait': False}}}
        return name

    def m_dnv_blk4k_create(self, name, base, uuid=None):
        if name in self.bdevs:
            raise _err(-errno.EEXIST, os.strerror(errno.EEXIST))
        b = self.bdevs.get(base)
        if b is None:
            raise _enoent(base)
        if b['block_size'] != 512:
            raise _err(-errno.EINVAL, 'base %s has %d-byte blocks' % (base, b['block_size']))
        if any(on == base for on in self.loaded_on.values()) or any(
                (x.get('driver_specific') or {}).get('dnv_blk4k', {}).get('base') == base
                for x in self.bdevs.values()):
            raise _err(-errno.EPERM, 'base %s is claimed' % base)
        n = b['num_blocks'] // 8
        st = {'name': name, 'uuid': uuid or str(_uuid.uuid4()), 'state': 'online',
              'base': base, 'base_removed': False, 'base_block_size': 512,
              'base_num_blocks': b['num_blocks'], 'factor': 8, 'block_size': 4096,
              'num_blocks': n, 'unused_bytes': (b['num_blocks'] % 8) * 512, 'errors': 0,
              'refused': 0}
        self.bdevs[name] = {'name': name, 'aliases': [], 'block_size': 4096, 'num_blocks': n,
                            'uuid': st['uuid'], 'driver_specific': {'dnv_blk4k': st}}
        return st

    def m_bdev_lvol_get_lvstores(self, lvs_name=None, uuid=None):
        if lvs_name is not None:
            if lvs_name not in self.loaded:
                raise _enoent(lvs_name)
            return [self._store_dict(lvs_name)]
        return [self._store_dict(n) for n in self.loaded]

    def m_bdev_lvol_load_lvstore(self, bdev_name, force_recover=None):
        b = self.bdevs.get(bdev_name)
        if b is None:
            raise _enoent(bdev_name)
        path = self._path_of(b)
        if self._store_of_path(path):
            raise _err(-errno.EEXIST, os.strerror(errno.EEXIST))
        d = self.disks.get(path)
        if d is None:
            raise _err(-errno.EILSEQ, os.strerror(errno.EILSEQ))
        self.loaded[d['name']] = path
        self.loaded_on[d['name']] = bdev_name
        for lname, lv in d['lvols'].items():
            self._register_lvol(d['name'], lname, lv)
        return {'uuid': d['uuid'], 'name': d['name'], 'base_bdev': bdev_name,
                'lvols_found': len(d['lvols']), 'lvols_opened': len(d['lvols'])}

    def m_bdev_lvol_create_lvstore(self, bdev_name, lvs_name, cluster_sz=None, clear_method=None,
                                   **_):
        b = self.bdevs[bdev_name]
        path = self._path_of(b)
        u = str(_uuid.uuid4())
        self.disks[path] = {'name': lvs_name, 'uuid': u, 'lvols': {},
                            'cluster_size': cluster_sz or 4 * sz.MiB,
                            'block_size': b['block_size']}
        self.loaded[lvs_name] = path
        self.loaded_on[lvs_name] = bdev_name
        return u

    def m_bdev_lvol_get_lvols(self, lvs_name=None, lvs_uuid=None):
        if lvs_name not in self.loaded:
            raise _enoent(lvs_name)
        d = self.disks[self.loaded[lvs_name]]
        return [{'alias': '%s/%s' % (lvs_name, n), 'uuid': lv['uuid'], 'name': n,
                 'is_thin_provisioned': lv['thin'], 'is_snapshot': False, 'is_clone': False,
                 'is_esnap_clone': False, 'is_degraded': False,
                 'num_allocated_clusters': 0 if lv['thin'] else lv['size'] // sz.CLUSTER_SIZE,
                 'lvs': {'name': lvs_name, 'uuid': d['uuid']}}
                for n, lv in d['lvols'].items()]

    def m_bdev_lvol_create(self, lvol_name, size_in_mib, lvs_name=None, thin_provision=False,
                           clear_method=None, uuid=None):
        if lvs_name not in self.loaded:
            raise _enoent(lvs_name)
        d = self.disks[self.loaded[lvs_name]]
        if lvol_name in d['lvols']:
            raise _err(-32602, os.strerror(errno.EEXIST))
        u = str(_uuid.uuid4())
        lv = {'uuid': u, 'size': size_in_mib * sz.MiB, 'thin': bool(thin_provision)}
        d['lvols'][lvol_name] = lv
        self._register_lvol(lvs_name, lvol_name, lv)
        return u

    def m_bdev_lvol_delete(self, name):
        b = self._bdev(name)
        if b is None:
            raise _enoent(name)
        for s in self.subs.values():
            if any(ns['bdev_name'] == b['name'] for ns in s['namespaces']):
                raise _err(-errno.EBUSY, os.strerror(errno.EBUSY))
        store, lname = b['aliases'][0].split('/')
        del self.disks[self.loaded[store]]['lvols'][lname]
        del self.bdevs[b['name']]
        return True

    def m_nvmf_get_subsystems(self, nqn=None, tgt_name=None):
        if nqn is not None:
            return [self._sub(nqn)]
        disc = {'nqn': DISCOVERY, 'subtype': 'Discovery', 'listen_addresses': [],
                'allow_any_host': True, 'hosts': []}
        return [disc] + list(self.subs.values())

    def m_nvmf_create_subsystem(self, nqn, serial_number=None, model_number=None,
                                allow_any_host=False, min_cntlid=1, max_cntlid=0xffef,
                                max_namespaces=0, ana_reporting=False):
        if nqn in self.subs:
            raise _err(-32602, 'Unable to create subsystem %s' % nqn)
        self.subs[nqn] = {'nqn': nqn, 'subtype': 'NVMe', 'listen_addresses': [],
                          'allow_any_host': bool(allow_any_host), 'hosts': [],
                          'serial_number': serial_number, 'model_number': model_number,
                          'max_namespaces': max_namespaces, 'min_cntlid': min_cntlid,
                          'max_cntlid': max_cntlid, 'namespaces': []}
        return True

    def m_nvmf_delete_subsystem(self, nqn):
        self._sub(nqn)
        del self.subs[nqn]
        self.ctrls.pop(nqn, None)
        return True

    def m_nvmf_subsystem_add_ns(self, nqn, namespace):
        s = self._sub(nqn)
        b = self._bdev(namespace['bdev_name'])
        if b is None:
            raise _err(-32602, 'Invalid parameters')
        s['namespaces'].append({'nsid': namespace.get('nsid', 1), 'bdev_name': b['name'],
                                'name': b['name'], 'uuid': namespace.get('uuid'),
                                'nguid': (namespace.get('nguid') or '').upper()})
        return namespace.get('nsid', 1)

    def m_nvmf_subsystem_add_listener(self, nqn, listen_address, **_):
        s = self._sub(nqn)
        s['listen_addresses'].append({'trtype': 'TCP', 'adrfam': 'IPv4',
                                      'traddr': listen_address['traddr'],
                                      'trsvcid': listen_address['trsvcid']})
        return True

    def m_nvmf_subsystem_add_host(self, nqn, host):
        s = self._sub(nqn)
        if host not in [h['nqn'] for h in s['hosts']]:
            s['hosts'].append({'nqn': host})
        return True

    def m_nvmf_subsystem_remove_host(self, nqn, host, timeout_ms=None):
        s = self._sub(nqn)
        if host not in [h['nqn'] for h in s['hosts']]:
            raise _err(-32603, 'Internal error')
        s['hosts'] = [h for h in s['hosts'] if h['nqn'] != host]
        cs = self.ctrls.get(nqn, [])
        self.ctrls[nqn] = [c for c in cs if c['hostnqn'] != host or c['sticky']]
        if any(c['hostnqn'] == host for c in self.ctrls[nqn]):
            raise _err(-32603, 'Timeout reached during host removal')
        return True

    def m_nvmf_subsystem_get_controllers(self, nqn):
        self._sub(nqn)
        return [{'cntlid': c['cntlid'], 'hostnqn': c['hostnqn']} for c in self.ctrls.get(nqn, [])]

    def m_framework_get_config(self, name):
        return self.config.get(name, [])

    def m_nvmf_get_transports(self, **_):
        return self.transports

    def m_bdev_set_options(self, **kw):
        self.config['bdev'].append({'method': 'bdev_set_options', 'params': kw})
        return True

    def m_nvmf_set_config(self, **kw):
        self.config['nvmf'].append({'method': 'nvmf_set_config', 'params': kw})
        return True

    def m_framework_start_init(self):
        return True

    def m_framework_wait_init(self):
        return True

    def m_bdev_lvol_set_options(self, **kw):
        self.config['bdev'].append({'method': 'bdev_lvol_set_options', 'params': kw})
        return True

    def m_nvmf_create_transport(self, trtype, **_):
        self.transports.append({'trtype': trtype})
        return True


class FakeWorld:
    """What dn's worker-side helpers use of a world.World."""

    def __init__(self, t):
        self.record = t.r
        self.args = mock.Mock(grace_s=1000.0)
        self.agents = {}
        self._t = t

    def rpc(self, name):
        return self._t.client

    def store(self, name):
        return self._t.store

    def alive(self, name):
        return True

    def dn_names(self):
        return ('dn1',)


# -- pure helpers -------------------------------------------------------------------------------

class Pure(unittest.TestCase):
    def test_fence_decision(self):
        self.assertEqual(dn.fence_decision(None, 1, 'A'), dn.NEW)
        rec = {'term': 3, 'host': 'A', 'confirmed': True}
        self.assertEqual(dn.fence_decision(rec, 3, 'A'), dn.IDEMPOTENT)
        self.assertEqual(dn.fence_decision(dict(rec, confirmed=False), 3, 'A'), dn.RESUME)
        self.assertEqual(dn.fence_decision({'term': 3, 'host': 'A'}, 3, 'A'), dn.IDEMPOTENT)
        self.assertEqual(dn.fence_decision(dict(rec, confirmed=False), 3, 'B'),
                         dn.REFUSE_OTHER)
        self.assertEqual(dn.fence_decision(rec, 2, 'A'), dn.REFUSE_LOWER)
        self.assertEqual(dn.fence_decision(rec, 4, 'A'), dn.SELF)
        self.assertEqual(dn.fence_decision(rec, 4, 'B'), dn.NEW)

    def test_exported(self):
        s = {'provisioned': True, 'level': 'readwrite'}
        self.assertTrue(dn.exported(s))
        self.assertTrue(dn.exported(dict(s, level='no_migration')))
        self.assertFalse(dn.exported(dict(s, level='no_side')))
        self.assertFalse(dn.exported(s, 'disable'))
        self.assertFalse(dn.exported(dict(s, provisioned=False)))
        self.assertFalse(dn.exported(dict(s, removed=True)))
        self.assertFalse(dn.exported(dict(s, level='bogus')))

    def test_keys(self):
        c = 0x1234
        self.assertEqual(dn.leg_key(names.leg_nqn(c, 5, 9), c), (5, 9))
        self.assertIsNone(dn.leg_key(names.leg_nqn(c + 1, 5, 9), c))
        self.assertIsNone(dn.leg_key(names.cntlr_host_nqn(c, 5, 9), c))
        self.assertIsNone(dn.leg_key('nqn.2024-01.io.dnv:5:zz', c))
        self.assertIsNone(dn.leg_key('nqn.2016-06.io.spdk:cnode1', c))
        self.assertEqual(dn.side_key(names.side_lvol(5, 6)), (5, 6))
        self.assertIsNone(dn.side_key(names.volume_lvol(5)))
        self.assertIsNone(dn.side_key('d4-x'))

    def test_leg_fence_plan(self):
        ctrls = [{'cntlid': 1, 'hostnqn': 'H'}, {'cntlid': 2, 'hostnqn': 'O'}]
        # idempotent: other hosts go; H's controllers are the primary's
        self.assertEqual(dn.leg_fence_plan(['H', 'O'], ctrls, 'H', True), (['O'], set(), False))
        self.assertEqual(dn.leg_fence_plan(['O'], ctrls, 'H', True), (['O'], set(), True))
        # a new term: every host goes, H's controllers are old, H comes back
        self.assertEqual(dn.leg_fence_plan(['H', 'O'], ctrls, 'H', False),
                         (['H', 'O'], {1}, True))
        self.assertEqual(dn.leg_fence_plan([], ctrls, 'H', False), ([], {1}, True))
        # no host to admit
        self.assertEqual(dn.leg_fence_plan(['O'], ctrls, None, True), (['O'], set(), False))
        self.assertEqual(dn.controllers_left(ctrls, 'H', set()), [ctrls[1]])
        self.assertEqual(dn.controllers_left(ctrls, 'H', {1}), ctrls)
        self.assertEqual(dn.controllers_left(ctrls[:1], 'H', set()), [])

    def test_disk_side_export_problems(self):
        disk = {'path': '/x/dn1.img', 'size': 4 * sz.GiB, 'block_size': 4096, 'fallocate': True}
        b = {'name': 'd', 'block_size': 4096, 'num_blocks': sz.GiB // 4096,
             'driver_specific': {'aio': {'filename': '/x/dn1.img', 'fallocate': False}}}
        errs, notes = dn.disk_problems(b, disk)
        self.assertEqual(errs, [])
        self.assertEqual(len(notes), 2)             # fallocate and size
        errs, _ = dn.disk_problems(dict(b, block_size=512, num_blocks=8), disk)
        self.assertIn('512-byte blocks', errs[0])
        self.assertIn('/x/dn1.img', errs[0])
        errs, _ = dn.disk_problems(dict(b, driver_specific={'aio': {'filename': '/y'}}), disk)
        self.assertIn('on file /y', errs[0])
        lv = {'uuid': 'u', 'is_thin_provisioned': False}
        bd = {'num_blocks': 9 * 256, 'block_size': 4096}
        self.assertEqual(dn.side_problems(lv, bd, 9 * sz.MiB), [])
        self.assertEqual(len(dn.side_problems(dict(lv, is_thin_provisioned=True), bd,
                                              8 * sz.MiB)), 2)
        ns_uuid, ns_nguid = names.dn_ns_identity(1, 2, 3)
        sub = {'serial_number': names.serial(3), 'model_number': 'dnv',
               'allow_any_host': False, 'min_cntlid': 10000, 'max_cntlid': 14999,
               'namespaces': [{'nsid': 1, 'bdev_name': 'u', 'uuid': ns_uuid.upper(),
                               'nguid': ns_nguid.upper()}]}
        self.assertEqual(dn.export_problems(sub, 3, ('u', 'a'), ns_uuid, ns_nguid), [])
        self.assertEqual(len(dn.export_problems(dict(sub, serial_number='x',
                                                     allow_any_host=True), 3)), 2)
        self.assertEqual(len(dn.export_problems(sub, 3, ('v',), ns_uuid, ns_nguid)), 1)


# -- the agent against the fake target ---------------------------------------------------------

class Agent(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        r = model.Record(os.path.join(self.tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i in range(3):
            r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d.img' % (i + 1),
                     4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.r = r
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'])
        self.c = r.cluster
        self.d = r.dn('dn1')
        self.fake = FakeTarget({'/img/dn1.img': 4 * sz.GiB})
        self.patch = mock.patch.object(
            dnv_rpc.Client, 'call',
            side_effect=lambda _self, method, params=None: self.fake.call(method, params))
        self.patch.start()
        self.quiet = mock.patch.object(dn, 'log')
        self.quiet.start()
        self.log = rpc.RpcLog(None, 'dn1')
        self.client = rpc.RecordingClient('/nonexistent/dn1.sock', 'dn1', self.log)
        self.store = node.DnStore(os.path.join(self.tmp.name, 'nodes', 'dn1'), self.c,
                                  self.d.id, 'dn1')
        self.a = self.agent()
        self.ha = names.cntlr_host_nqn(self.c, self.p.id, self.p.cntlrs[0].id)
        self.hb = names.cntlr_host_nqn(self.c, self.p.id, self.p.cntlrs[1].id)

    def tearDown(self):
        self.quiet.stop()
        self.patch.stop()
        self.tmp.cleanup()

    def agent(self):
        return dn.DnAgent('dn1', self.client, self.store, grace_s=1000.0,
                          converge_remove_timeout_ms=10)

    def push(self):
        return self.a.syncup(dn=self.r.syncup_dn('dn1'), sides=self.r.syncup_sides('dn1'))

    def legs(self):
        """[(leg, side)] of dn1's sides."""
        return [(lg, lg.side) for _, _, _, lg in self.r.sides_on('dn1')]

    def nqns(self):
        return sorted(names.leg_nqn(self.c, self.p.id, lg.id) for lg, _ in self.legs())

    def up(self):
        """Pool p1 exported on dn1 to cn_a's host: format, sides, provision, export."""
        self.push()
        rows = self.a.converge()
        self.assertEqual(dn.apply_reports(self.r, rows.reports, provision=True), 3)
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        return rows

    def test_bring_up(self):
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        aio = next(p for m, p in self.fake.calls if m == 'bdev_aio_create')
        self.assertEqual((aio['block_size'], aio['fallocate']), (4096, True))
        cr = next(p for m, p in self.fake.calls if m == 'bdev_lvol_create_lvstore')
        self.assertEqual((cr['lvs_name'], cr['cluster_sz'], cr['clear_method']),
                         (names.dn_store(self.c, self.d.id), sz.MiB, 'none'))
        # the DN's own store keeps SPDK's default metadata ratio, not the slices' MD_RATIO
        self.assertEqual(sorted(cr), ['bdev_name', 'clear_method', 'cluster_sz', 'lvs_name'])
        lv = [p for m, p in self.fake.calls if m == 'bdev_lvol_create']
        self.assertEqual(sorted((x['size_in_mib'], x['thin_provision'], x['clear_method'])
                                for x in lv), [(9, False, 'none'), (257, False, 'none')])
        self.assertEqual(sorted(x['kind'] for x in rows.reports), ['formatted', 'side', 'side'])
        self.assertEqual(self.fake.subs, {})         # nothing provisioned yet
        # a new pool: the syncups' term and host are taken at once
        self.assertEqual(self.store.fence(self.p.id),
                         {'term': 1, 'host': self.ha, 'confirmed': True})
        dn.apply_reports(self.r, rows.reports, provision=True)
        self.assertTrue(self.r.dn('dn1').formatted)
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(sorted(self.fake.subs), self.nqns())
        for lg, side in self.legs():
            s = self.fake.subs[names.leg_nqn(self.c, self.p.id, lg.id)]
            u, g = names.dn_ns_identity(self.c, self.p.id, lg.id)
            self.assertEqual((s['serial_number'], s['model_number'], s['allow_any_host'],
                              s['min_cntlid'], s['max_cntlid'], s['max_namespaces']),
                             (names.hex16(lg.id), 'dnv', False, 10000, 14999, 1))
            self.assertEqual([(n['nsid'], n['uuid'], n['nguid']) for n in s['namespaces']],
                             [(1, u, g.upper())])
            self.assertEqual([h['nqn'] for h in s['hosts']], [self.ha])
            self.assertEqual([(x['traddr'], x['trsvcid']) for x in s['listen_addresses']],
                             [('127.0.0.1', '4421')])
            self.assertIsNotNone(self.fake.connect(s['nqn'], self.ha))
            self.assertIsNone(self.fake.connect(s['nqn'], self.hb))
        # nothing to do: only reads, also from a new agent over the same files
        for a in (self.a, self.agent()):
            mark = self.log.mark()
            n = len(self.fake.calls)
            rows = a.converge()
            self.assertTrue(rows.all_ok(), rows.problems())
            self.assertEqual(self.log.writes_since(mark), [])
            self.assertEqual([m for m, _ in self.fake.calls[n:]],
                             ['bdev_get_bdevs', 'bdev_lvol_get_lvstores', 'bdev_lvol_get_lvols',
                              'nvmf_get_subsystems'])
            self.assertEqual(rows.reports, [])

    def test_half_done_exports_finished(self):
        """P-81's DN part: exports left half made (cut after nvmf_create_subsystem, and after
        nvmf_subsystem_add_ns) are finished with exactly the calls they lack."""
        self.push()
        rows = self.a.converge()
        dn.apply_reports(self.r, rows.reports, provision=True)
        (l1, s1), (l2, s2) = sorted(self.legs(), key=lambda x: x[0].id)
        n1 = names.leg_nqn(self.c, self.p.id, l1.id)
        n2 = names.leg_nqn(self.c, self.p.id, l2.id)
        for lg, nqn in ((l1, n1), (l2, n2)):
            self.fake.call('nvmf_create_subsystem', {
                'nqn': nqn, 'serial_number': names.serial(lg.id), 'model_number': 'dnv',
                'allow_any_host': False, 'min_cntlid': 10000, 'max_cntlid': 14999,
                'max_namespaces': 1})
        u, g = names.dn_ns_identity(self.c, self.p.id, l2.id)
        self.fake.call('nvmf_subsystem_add_ns', {'nqn': n2, 'namespace': {
            'bdev_name': names.side_alias(self.c, self.d.id, self.p.id, s2.id), 'nsid': 1,
            'uuid': u, 'nguid': g}})
        self.push()
        mark = self.log.mark()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        sent = [(x['method'], x['params']['nqn']) for x in self.log.writes_since(mark)]
        self.assertEqual([m for m, q in sent if q == n1],
                         ['nvmf_subsystem_add_ns', 'nvmf_subsystem_add_listener',
                          'nvmf_subsystem_add_host'])
        self.assertEqual([m for m, q in sent if q == n2],
                         ['nvmf_subsystem_add_listener', 'nvmf_subsystem_add_host'])
        for nqn in (n1, n2):
            sub = self.fake.subs[nqn]
            self.assertEqual(len(sub['namespaces']), 1)
            self.assertEqual([h['nqn'] for h in sub['hosts']], [self.ha])
            self.assertEqual(len(sub['listen_addresses']), 1)

    def test_fence_new_host_and_refusals(self):
        self.up()
        for nqn in self.nqns():
            self.fake.connect(nqn, self.ha)
        t = self.r.promote(self.p, 'cn_b')
        confirm = self.a.fence(self.p.id, t, self.hb)
        self.assertIsInstance(confirm, float)
        self.assertEqual(self.store.fence(self.p.id), {'term': 2, 'host': self.hb,
                                                       'confirmed': True})
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.hb])
            self.assertEqual(self.fake.ctrls[nqn], [])
        # the same fence again changes nothing
        n = len(self.fake.writes())
        self.a.fence(self.p.id, t, self.hb)
        self.assertEqual(len(self.fake.writes()), n)
        # refusals write nothing and call nothing
        calls = len(self.fake.calls)
        with self.assertRaises(dn.FenceError) as cm:
            self.a.fence(self.p.id, 1, self.ha)
        self.assertEqual(cm.exception.reason, dn.REFUSE_LOWER)
        with self.assertRaises(dn.FenceError) as cm:
            self.a.fence(self.p.id, 2, self.ha)
        self.assertEqual(cm.exception.reason, dn.REFUSE_OTHER)
        self.assertEqual(len(self.fake.calls), calls)
        self.assertEqual(self.store.fence(self.p.id)['host'], self.hb)
        # a converge with the new syncups: nothing more to do
        self.push()
        mark = self.log.mark()
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.log.writes_since(mark), [])

    def test_self_fence_waits_for_old_controllers(self):
        self.up()
        nqns = self.nqns()
        self.fake.connect(nqns[0], self.ha, sticky=True)
        self.fake.connect(nqns[1], self.ha)
        t = self.r.promote(self.p, 'cn_a')            # the same cntlr, a higher term
        self.assertEqual(t, 2)
        with self.assertRaises(dn.FenceError) as cm:
            self.a.fence(self.p.id, t, self.ha, timeout_s=0.2)
        self.assertEqual(cm.exception.reason, 'timeout')
        self.assertEqual(self.store.fence(self.p.id), {'term': 2, 'host': self.ha,
                                                       'confirmed': False})
        self.assertEqual(self.fake.subs[nqns[0]]['hosts'], [])     # not admitted again yet
        self.assertIsNone(self.fake.connect(nqns[0], self.ha))
        # a converge leaves the unconfirmed fence's hosts alone
        self.push()
        n = len(self.fake.writes())
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(len(self.fake.writes()), n)
        self.fake.drain()
        self.a.fence(self.p.id, t, self.ha)           # resumes
        self.assertTrue(self.store.fence(self.p.id)['confirmed'])
        for nqn in nqns:
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])

    def test_converge_deposes_on_a_higher_term(self):
        self.up()
        for nqn in self.nqns():
            self.fake.connect(nqn, self.ha)
        t = self.r.promote(self.p, 'cn_b')
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.store.fence(self.p.id), {'term': t, 'host': self.hb,
                                                       'confirmed': False})
        for nqn in self.nqns():
            self.assertEqual(self.fake.subs[nqn]['hosts'], [])
            self.assertEqual(self.fake.ctrls[nqn], [])
            self.assertIsNone(self.fake.connect(nqn, self.hb))   # admitted only by its fence
        self.a.fence(self.p.id, t, self.hb)
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.hb])
        # a stale syncup (lower term) changes nothing
        mark = self.log.mark()
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.log.writes_since(mark), [])

    def test_restart_keeps_the_stored_host(self):
        self.up()
        uuids = sorted(b['uuid'] for b in self.fake.bdevs.values() if b['aliases'])
        self.fake.restart()
        rows = self.a.converge()                       # from the files alone
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.fake.writes().count('bdev_lvol_create_lvstore'), 1)
        self.assertEqual(sorted(b['uuid'] for b in self.fake.bdevs.values() if b['aliases']),
                         uuids)
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])
        # with the files lost too: rebuilt from the store once the syncups come again
        self.fake.restart()
        self.store.wipe()
        rows = self.a.converge()
        self.assertEqual(rows.summary(), {'missing': 1})
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(rows.reports, [])
        self.assertEqual(sorted(b['uuid'] for b in self.fake.bdevs.values() if b['aliases']),
                         uuids)
        self.assertEqual(self.store.fence(self.p.id)['host'], self.ha)
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])

    def test_files_lost_with_another_host_admitted(self):
        self.up()
        self.store.drop_fence(self.p.id)
        nqn = self.nqns()[0]
        self.fake.m_nvmf_subsystem_add_host(nqn, 'nqn.2026-12.io.dnvlab:intruder')
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.store.fence(self.p.id)['confirmed'], False)
        self.assertEqual(self.fake.subs[nqn]['hosts'], [])
        self.a.fence(self.p.id, 1, self.ha)
        self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])

    def test_files_lost_with_a_controller_of_the_same_host(self):
        """No record, only H listed, but an earlier controller of H still connected (the same
        cntlr promoted again: one host NQN in every term): the syncups' term is not taken as
        confirmed; the pool is deposed and H's own fence waits for that controller."""
        self.up()
        nqn = self.nqns()[0]
        self.fake.connect(nqn, self.ha, sticky=True)        # an earlier term's, draining
        self.store.drop_fence(self.p.id)
        t = self.r.promote(self.p, 'cn_a')
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.store.fence(self.p.id), {'term': t, 'host': self.ha,
                                                       'confirmed': False})
        for x in self.nqns():
            self.assertEqual(self.fake.subs[x]['hosts'], [])
        with self.assertRaises(dn.FenceError) as cm:
            self.a.fence(self.p.id, t, self.ha, timeout_s=0.2)
        self.assertEqual(cm.exception.reason, 'timeout')
        self.fake.drain()
        self.a.fence(self.p.id, t, self.ha)                 # resumes, and confirms
        self.assertTrue(self.store.fence(self.p.id)['confirmed'])
        for x in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[x]['hosts']], [self.ha])
            self.assertEqual(self.fake.ctrls.get(x, []), [])

    def test_extra_host_removed_by_the_fence_procedure(self):
        self.up()
        nqn = self.nqns()[0]
        self.fake.m_nvmf_subsystem_add_host(nqn, 'nqn.2026-12.io.dnvlab:intruder')
        self.fake.connect(nqn, 'nqn.2026-12.io.dnvlab:intruder')
        self.fake.connect(nqn, self.ha)
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])
        self.assertEqual([c['hostnqn'] for c in self.fake.ctrls[nqn]], [self.ha])
        rm = [p for m, p in self.fake.calls if m == 'nvmf_subsystem_remove_host']
        self.assertEqual([p['host'] for p in rm], ['nqn.2026-12.io.dnvlab:intruder'])

    def test_revision_gate(self):
        self.up()
        before = self.store.sides()
        old = self.r.syncup_sides('dn1')
        stale = [dict(s, revision=s['revision'] - 1) for s in old]
        with self.assertRaises(node.Refused):
            self.a.syncup(sides=stale)
        with self.assertRaises(node.Refused):
            self.a.syncup(dn=dict(self.r.syncup_dn('dn1'), revision=0))
        self.assertEqual(self.store.sides(), before)
        with self.assertRaises(node.Refused):
            self.a.syncup(sides=[dict(old[0], dn=names.hex16(99))])

    def test_removed_side_goes_at_once(self):
        self.up()
        st = self.fake.m_bdev_lvol_get_lvstores()[0]
        free0 = st['total_data_clusters']
        self.assertEqual(st['free_clusters'], free0 - 9 - 257)
        md = self.p.slices[0].md_group.legs[0]
        sides = [s for s in self.r.syncup_sides('dn1') if s['leg'] != names.hex16(md.id)]
        self.assertEqual(self.a.syncup(sides=sides)['sides'][
            '%s-%s' % (names.hex16(self.p.id), names.hex16(md.side.id))], 'removed')
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertNotIn(names.leg_nqn(self.c, self.p.id, md.id), self.fake.subs)
        self.assertEqual(self.fake.m_bdev_lvol_get_lvstores()[0]['free_clusters'],
                         free0 - 257)
        self.assertEqual(len(self.store.sides()), 1)
        # every side gone: the store is all free, the fence record goes too
        self.a.syncup(sides=[])
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.fake.subs, {})
        st = self.fake.m_bdev_lvol_get_lvstores()[0]
        self.assertEqual(st['free_clusters'], st['total_data_clusters'])
        self.assertEqual(self.store.fences(), {})

    def test_sweep_after_the_grace_only(self):
        self.up()
        c = self.c
        own = names.dn_store(c, self.d.id)
        orphan_nqn = names.leg_nqn(c, self.p.id, 0x77)
        other_nqn = names.leg_nqn(c + 1, self.p.id, 0x77)
        foreign = 'nqn.2016-06.io.spdk:cnode1'
        undecodable = 'nqn.2024-01.io.dnv:5:zz'
        orphan_lvol = names.side_lvol(self.p.id, 0x78)
        self.fake.m_bdev_lvol_create(orphan_lvol, 4, own)
        self.fake.m_bdev_lvol_create('not-a-dnv-lvol', 4, own)
        for n in (orphan_nqn, other_nqn, foreign, undecodable):
            self.fake.m_nvmf_create_subsystem(n)
        self.fake.m_nvmf_subsystem_add_ns(orphan_nqn, {'bdev_name': own + '/' + orphan_lvol})
        rows = self.a.converge()
        self.assertEqual(rows.summary(), {'ok': len(rows) - 2, 'pending': 2})
        self.assertIn(orphan_nqn, self.fake.subs)
        self.a.grace_s = 0.0
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertNotIn(orphan_nqn, self.fake.subs)
        for n in (other_nqn, foreign, undecodable):
            self.assertIn(n, self.fake.subs)
        lvols = self.fake.disks['/img/dn1.img']['lvols']
        self.assertNotIn(orphan_lvol, lvols)
        self.assertIn('not-a-dnv-lvol', lvols)
        self.assertEqual(self.store.seen(), {})

    def test_levels(self):
        self.up()
        self.r.set_level(self.p, 'no_side')
        self.push()
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertEqual(self.fake.subs, {})
        self.assertEqual(len(self.fake.disks['/img/dn1.img']['lvols']), 2)
        self.r.set_level(self.p, 'readonly')
        self.push()
        self.assertTrue(self.a.converge().all_ok())
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])
        self.r.set_dn_level('dn1', 'disable')
        self.push()
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.fake.subs, {})

    def test_disk_refusals(self):
        self.r.dn('dn1').disk.block_size = 512
        self.r.touch_dn('dn1')
        self.push()
        rows = self.a.converge()
        name = names.disk_bdev(self.c, self.d.id)
        self.assertEqual([r['status'] for r in rows.of(name)], ['error'])
        self.assertIn('512-byte blocks', rows.of(name)[0]['text'])
        self.assertEqual(self.fake.writes(), [])
        # a disk that holds another store is never formatted over
        self.r.dn('dn1').disk.block_size = 4096
        self.r.touch_dn('dn1')
        self.fake.disks['/img/dn1.img'] = {'name': 'someone-else', 'uuid': 'u', 'lvols': {},
                                           'cluster_size': sz.MiB}
        self.push()
        rows = self.a.converge()
        own = names.dn_store(self.c, self.d.id)
        self.assertEqual([r['status'] for r in rows.of(own)], ['error'])
        self.assertNotIn('bdev_lvol_create_lvstore', self.fake.writes())
        # formatted, but the load fails: an error row, nothing made
        self.fake.restart()
        del self.fake.disks['/img/dn1.img']
        self.r.set_formatted('dn1')
        self.push()
        rows = self.a.converge()
        self.assertEqual([r['status'] for r in rows.of(own)], ['error'])
        self.assertNotIn('bdev_lvol_create_lvstore', self.fake.writes())
        self.assertEqual(self.fake.subs, {})

    def blk4k_disk(self):
        """dn1's disk: the image of 512-byte blocks under the option blk4k."""
        d = self.r.dn('dn1').disk
        d.block_size = 512
        d.blk4k = True
        self.r.touch_dn('dn1')

    def test_blk4k_bring_up_and_restart(self):
        """The disk option blk4k end to end: the disk at 512, dnv_blk4k over it, the store made
        on the adapter and, after a restart, the adapter made again before the store is loaded
        by its name; the same sides; the store never loaded from the bare disk."""
        self.blk4k_disk()
        dk = names.disk_bdev(self.c, self.d.id)
        ad = names.disk_adapter(self.c, self.d.id)
        own = names.dn_store(self.c, self.d.id)
        self.up()
        aio = next(p for m, p in self.fake.calls if m == 'bdev_aio_create')
        self.assertEqual((aio['name'], aio['block_size']), (dk, 512))
        self.assertIn(('dnv_blk4k_create', {'name': ad, 'base': dk}), self.fake.calls)
        cr = next(p for m, p in self.fake.calls if m == 'bdev_lvol_create_lvstore')
        self.assertEqual((cr['bdev_name'], cr['lvs_name']), (ad, own))
        self.assertEqual(self.fake.disks['/img/dn1.img']['block_size'], 4096)
        st = self.fake.m_bdev_lvol_get_lvstores(lvs_name=own)[0]
        self.assertEqual(st['base_bdev'], ad)
        sides = sorted((b['uuid'], b['num_blocks'], b['block_size'])
                       for b in self.fake.bdevs.values() if b['aliases'])
        self.assertTrue(sides and all(x[2] == 4096 for x in sides), sides)
        # a restart: disk, then adapter, then the load by the adapter's name; nothing formatted
        self.fake.restart()
        n = len(self.fake.calls)
        rows = self.a.converge()
        self.assertTrue(rows.all_ok(), rows.problems())
        made = [(m, p) for m, p in self.fake.calls[n:] if m in (
            'bdev_aio_create', 'dnv_blk4k_create', 'bdev_lvol_load_lvstore',
            'bdev_lvol_create_lvstore')]
        self.assertEqual([m for m, _ in made], ['bdev_aio_create', 'dnv_blk4k_create',
                                                'bdev_lvol_load_lvstore'])
        self.assertEqual(made[2][1]['bdev_name'], ad)
        self.assertEqual(sorted((b['uuid'], b['num_blocks'], b['block_size'])
                                for b in self.fake.bdevs.values() if b['aliases']), sides)
        loads = [p['bdev_name'] for m, p in self.fake.calls if m == 'bdev_lvol_load_lvstore']
        self.assertEqual(set(loads), {ad})
        self.assertEqual([r['status'] for r in rows.of(ad)], ['ok'])
        # a pass with nothing to do writes nothing
        mark = self.log.mark()
        self.assertTrue(self.a.converge().all_ok())
        self.assertEqual(self.log.writes_since(mark), [])

    def test_blk4k_refusals(self):
        """Under the option: a disk of 4096-byte blocks refused (decision row 50: stop and ask),
        and a disk of 512 without it refused with the option named; nothing made either way."""
        dk = names.disk_bdev(self.c, self.d.id)
        self.r.dn('dn1').disk.blk4k = True
        self.r.touch_dn('dn1')
        self.push()
        rows = self.a.converge()
        self.assertEqual([r['status'] for r in rows.of(dk)], ['error'])
        self.assertIn(dn.DISK_ASK_4096, rows.of(dk)[0]['text'])
        self.assertEqual(self.fake.writes(), [])
        self.r.dn('dn1').disk.blk4k = False
        self.r.dn('dn1').disk.block_size = 512
        self.r.touch_dn('dn1')
        self.push()
        rows = self.a.converge()
        self.assertIn('disk option blk4k', rows.of(dk)[0]['text'])
        self.assertEqual(self.fake.writes(), [])

    def test_startup(self):
        self.assertEqual(len(dn.startup_problems(self.client)), 4)
        n = len(self.fake.calls)
        dn.startup(self.client)
        self.assertEqual(self.fake.calls[n:], [
            ('bdev_set_options', {'bdev_auto_examine': False}),
            ('nvmf_set_config', {'dup_host_policy': 'restrict_per_listener'}),
            ('framework_start_init', None), ('framework_wait_init', None),
            ('bdev_lvol_set_options', {'zero_on_allocate': False}),
            ('nvmf_create_transport', {'trtype': 'TCP'})])
        self.assertEqual(dn.startup_problems(self.client), [])

    def test_fence_per_leg_as_the_cn_calls_it(self):
        self.up()
        nqns = self.nqns()
        for nqn in nqns:
            self.fake.connect(nqn, self.ha)
        t = self.r.promote(self.p, 'cn_b')
        legs = [lg for lg, _ in self.legs()]
        dn.register(self.a)
        t1 = dn.fence(names.hex16(self.d.id), names.hex16(legs[0].id), t, self.hb, None)
        n = len(self.fake.writes())
        t2 = dn.fence(self.a, names.hex16(legs[1].id), t, self.hb, None)
        self.assertEqual(t1, t2)                     # done by the first call
        self.assertEqual(len(self.fake.writes()), n)
        for nqn in nqns:
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.hb])
        with self.assertRaises(ValueError):
            dn.fence(self.a, legs[0].id, t, 'nqn.2026-12.io.dnvlab:host.kernel')
        with self.assertRaises(dn.FenceError) as cm:
            dn.fence(names.hex16(99), legs[0].id, t, self.hb)
        self.assertEqual(cm.exception.reason, 'unknown')

    def test_worker_helpers(self):
        w = FakeWorld(self)
        rows = dn.sync(w, 'dn1')
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertIs(dn.agent(w, 'dn1'), w.agents['dn1'])
        self.assertTrue(self.r.dn('dn1').formatted)
        self.assertTrue(all(side.provisioned for _, side in self.legs()))
        for nqn in self.nqns():
            self.assertEqual([h['nqn'] for h in self.fake.subs[nqn]['hosts']], [self.ha])
        self.assertEqual(dn.sync_all(w)['dn1'].summary(), {'ok': len(rows)})
        t = self.r.promote(self.p, 'cn_b')
        res = dn.fence_pool(w, self.p, dns=['dn1'])
        self.assertEqual((res.fenced, res.failed), (['dn1'], {}))
        self.assertEqual(self.store.fence(self.p.id)['term'], t)
        fn = dn.fencer(w)
        self.assertEqual(fn(names.hex16(self.d.id), None, t, self.hb), res.last_confirm)
        dn.check_rows(rows)

    def test_fence_dns(self):
        self.up()
        res = dn.fence_dns([self.a], self.p.id, 1, self.ha)
        self.assertTrue(res.ok)
        self.assertEqual(res.fenced, ['dn1'])
        res = dn.fence_dns([self.a], self.p.id, 1, self.hb)
        self.assertEqual(list(res.failed), ['dn1'])
        with self.assertRaises(dn.FenceError):
            dn.fence_dns([self.a], self.p.id, 1, self.hb, require_all=True)


if __name__ == '__main__':
    unittest.main()
