# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.cn: its pure helpers, and the CN agent's converge against a pretend CN
target (FakeTarget: the RPCs of bdev, bdev_nvme, dnv_mirror, dnv_concat, the fork's lvol store,
dnv_gate and nvmf, each kept to what the agent relies on; dnv_stripe's three stripe calls
with the parameters and refusals of stripe/module/dnv_stripe_rpc.c and dnv_stripe.c). No
socket, no SPDK: dnv_rpc.Client.call is replaced, the fence and the sleeps are stand-ins, files go
to a temporary folder."""

import errno
import os
import sys
import tempfile
import time
import unittest
import uuid as uuidlib
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import cn, model, names, node, rpc  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402

E = dnv_rpc.RpcError
LEG_BLOCKS = (1 << 30) // 4096


class Disks:
    """What survives a CN process: the mirrors' superblocks on the legs (by leg NQN) and the
    store images (by the metadata mirror's array UUID). A leg's superblock keeps what the
    mirror module's start rule reads of it (mirror/module/dnv_mirror_format.c,
    dnv_start_decide): its key (term, instance, generation) and whether it carries
    ORDERLY_STOP ("orderly")."""

    def __init__(self):
        self.sb = {}
        self.stores = {}


class BdevTable(dict):
    """The target's bdevs by name; gone(name, bdev) is called for every bdev unregistered (a pop
    or a del of a listed name), so that a stripe sees its member go (stripe DESIGN 7)."""

    def __init__(self, gone):
        dict.__init__(self)
        self._gone = gone

    def pop(self, name, *default):
        if name in self:
            b = dict.pop(self, name)
            self._gone(name, b)
            return b
        return dict.pop(self, name, *default)

    def __delitem__(self, name):
        b = self[name]
        dict.__delitem__(self, name)
        self._gone(name, b)


class FakeTarget:
    """A pretend CN dnv_tgt."""

    def __init__(self, disks=None):
        self.disks = disks or Disks()
        self.bdevs = BdevTable(self._bdev_gone)
        self.stripes = {}
        self.ctrlrs = {}
        self.mirrors = {}
        self.concats = {}
        self.stores = {}
        self.gates = {}
        self.subs = {}
        self.listeners = {}
        self.host_ctrls = {}        # nqn -> [{cntlid, hostnqn, sticky}]: hosts' controllers
        self.given = []
        self.calls = []
        self.fail = {}
        self._n = 0
        self._inst = {}             # mirror -> {term, instance, gen}: its instance's writer

    # -- helpers --------------------------------------------------------------------------------

    def uuid(self):
        self._n += 1
        return '00000000-0000-4000-8000-%012x' % self._n

    def handle(self, method, params):
        params = dict(params or {})
        self.calls.append((method, params))
        if method in self.fail:
            raise self.fail.pop(method)
        fn = getattr(self, 'm_' + method, None)
        if fn is None:
            raise E(-32601, 'Method not found')
        return fn(**params)

    def writes(self):
        return [m for m, _ in self.calls if m not in rpc.READ_METHODS]

    def _reg(self, name, blocks, uuid=None, aliases=()):
        self.bdevs[name] = {'name': name, 'aliases': list(aliases), 'num_blocks': blocks,
                            'block_size': 4096, 'uuid': uuid or self.uuid()}

    def _find_bdev(self, name):
        if name in self.bdevs:
            return self.bdevs[name]
        for b in self.bdevs.values():
            if name in b['aliases']:
                return b
        return None

    @staticmethod
    def _one(d, name, what):
        if name is None:
            return list(d.values())
        if name not in d:
            raise E(-errno.ENODEV, '%s %s not found' % (what, name))
        return [d[name]]

    def _leg_nqn(self, bdev):
        cname = bdev[:-2]
        return self.ctrlrs[cname]['ctrlrs'][0]['trid']['subnqn']

    # -- bdev, bdev_nvme ------------------------------------------------------------------------

    def m_bdev_get_bdevs(self, name=None, timeout_ms=None):
        if name is None:
            return list(self.bdevs.values())
        b = self._find_bdev(name)
        if b is None:
            raise E(-errno.ENODEV, 'No such device')
        return [b]

    def m_bdev_get_iostat(self, name=None, names=None):
        return {'bdevs': [{'name': name or (names or [None])[0], 'num_unmap_ops': 0}]}

    def m_bdev_nvme_get_controllers(self, name=None):
        if name is not None and name not in self.ctrlrs:
            # as spdk-26.09/module/bdev/nvme/bdev_nvme_rpc.c answers an unknown name
            raise E(-errno.EINVAL, 'Controller %s does not exist' % name)
        return self._one(self.ctrlrs, name, 'controller')

    def m_bdev_nvme_attach_controller(self, name, traddr, trsvcid, subnqn, hostnqn=None,
                                      trtype=None, adrfam=None, hostaddr=None, **opts):
        if name in self.ctrlrs:
            raise E(-errno.EEXIST, 'exists')
        self.ctrlrs[name] = {'name': name, 'ctrlrs': [{'state': 'enabled', 'trid': {
            'subnqn': subnqn, 'traddr': traddr, 'trsvcid': trsvcid}, 'host': {'nqn': hostnqn},
            'opts': opts}]}
        self._reg(name + 'n1', LEG_BLOCKS)
        return [name + 'n1']

    def m_bdev_nvme_detach_controller(self, name):
        if name not in self.ctrlrs:
            raise E(-errno.ENODEV, 'not found')
        del self.ctrlrs[name]
        self.bdevs.pop(name + 'n1', None)
        return True

    # -- dnv_mirror ------------------------------------------------------------------------------

    def _mstatus(self, name, uuid, size, rs, term, group, legs, resync=False,
                 clean_start=False):
        return {'name': name, 'uuid': uuid, 'state': 'running', 'term': term,
                'region_size': rs, 'region_count': size // rs, 'size': size,
                'block_size': 4096, 'clean_start': clean_start,
                'legs': [{'slot': i, 'bdev': b, 'state': 'healthy'} for i, b in enumerate(legs)]
                + [{'slot': len(legs), 'bdev': '', 'state': 'empty'}],
                'resync': {'active': resync}, 'data_bitmap': {'wanted': False, 'token': 0},
                'lease': {'group': group, 'term': term, 'held': True, 'serving': True},
                'counters': {}}

    def _instance(self, name, term):
        """A new instance of mirror name (a create or a start): the writer of its legs'
        superblocks, with the key's term and instance."""
        self._inst[name] = {'term': term, 'instance': self.uuid(), 'gen': 0}

    def _sb_write(self, name, orderly, legs):
        """The instance's next superblock to the legs given (bdevs; one whose controller is
        gone is skipped): a start's and a create's to every leg given, ORDERLY_STOP cleared
        (dnv_mirror_format.c: "nsb->flags &= ~ORDERLY_STOP"); an orderly stop's to every
        healthy leg, ORDERLY_STOP set (dnv_mirror_core.c, dnv_stop_round, then
        dnv_sbw_write_orderly). A leg that is not healthy keeps its older superblock, so that a
        start given it is unclean here (the module's rule reads only the healthy legs': the
        pretend target is the stricter one)."""
        inst = self._inst[name]
        inst['gen'] += 1
        for b in legs:
            if b[:-2] not in self.ctrlrs:
                continue
            sb = self.disks.sb[self._leg_nqn(b)]
            sb['key'] = (inst['term'], inst['instance'], inst['gen'])
            sb['orderly'] = orderly

    def m_dnv_mirror_create(self, name, legs, region_size, term, lease_group, uuid=None,
                            size=None, wipe=None, lease_ms=None, deadline_ms=None,
                            rate_mib_s=None):
        if name in self.mirrors:
            raise E(-errno.EEXIST, 'exists')
        for b in legs:
            if b not in self.bdevs:
                raise E(-errno.ENODEV, 'no leg %s' % b)
        for b in legs:
            self.disks.sb[self._leg_nqn(b)] = {'uuid': uuid, 'size': size, 'rs': region_size,
                                               'term': term, 'nlegs': len(legs)}
        self._instance(name, term)
        self._sb_write(name, False, legs)
        st = self._mstatus(name, uuid, size, region_size, term, lease_group, legs)
        self.mirrors[name] = st
        self._reg(name, size // 4096, uuid)
        return st

    def m_dnv_mirror_start(self, name, legs, term, lease_group, force=None, lease_ms=None,
                           deadline_ms=None, rate_mib_s=None):
        """The start rule's outcome as dnv_start_decide gives it (mirror DESIGN 7.2 step 5):
        clean when every given leg's superblock carries ORDERLY_STOP under one key (the newest
        superblock's: every healthy leg has it); a forced start is never clean. The instance
        reports it in clean_start for its life; an unclean start resyncs."""
        if name in self.mirrors:
            raise E(-errno.EEXIST, 'exists')
        sbs = [self.disks.sb.get(self._leg_nqn(b)) for b in legs]
        if not sbs or any(x is None for x in sbs):
            raise E(-errno.EINVAL, 'no array on the legs')
        sb = sbs[0]
        if len(legs) < sb['nlegs']:
            raise E(-errno.EAGAIN, 'start refused: healthy legs missing: '
                    '11111111-2222-4333-8444-555555555555')
        clean = (not force and all(x.get('orderly') for x in sbs)
                 and len({x.get('key') for x in sbs}) == 1)
        st = self._mstatus(name, sb['uuid'], sb['size'], sb['rs'], term, lease_group, legs,
                           resync=not clean, clean_start=clean)
        self._instance(name, term)
        self._sb_write(name, False, legs)
        self.mirrors[name] = st
        self._reg(name, sb['size'] // 4096, sb['uuid'])
        return st

    def _end_mirror(self, name):
        if name not in self.mirrors:
            raise E(-errno.ENODEV, 'not found')
        del self.mirrors[name]
        self._inst.pop(name, None)
        self.bdevs.pop(name, None)
        for st in self.concats.values():
            for m in st['members']:
                if m['bdev'] == name:
                    m['state'] = 'removed'
        return True

    def m_dnv_mirror_stop(self, name):
        """The orderly stop (dnv_mirror_core.c, dnv_stop_owner): only a running mirror; it
        writes the orderly superblock, so that the next start of the mirror is clean. A frozen
        mirror is refused, as the module refuses it (-EPERM: a frozen one is deleted)."""
        st = self.mirrors.get(name)
        if st is not None and st['state'] != 'running':
            raise E(-errno.EPERM if st['state'] == 'frozen' else -errno.EBUSY,
                    'mirror %s is %s; only a running mirror can be stopped' % (name,
                                                                                st['state']))
        if st is not None and name in self._inst:
            self._sb_write(name, True, [x['bdev'] for x in st['legs']
                                        if x['state'] == 'healthy' and x.get('bdev')])
        return self._end_mirror(name)

    def m_dnv_mirror_delete(self, name):
        """The delete writes nothing (mirror DESIGN 11.3): a running mirror deleted leaves its
        start's superblock, ORDERLY_STOP cleared, and its next start is unclean."""
        return self._end_mirror(name)

    def m_dnv_mirror_freeze(self, name=None, lease_group=None, term=None):
        """The freeze writes nothing either (dnv_mirror_freeze_owner): the mirror's next start
        is unclean."""
        for st in self.mirrors.values():
            if st['name'] == name or (st['lease']['group'] == lease_group
                                      and st['lease']['term'] == term):
                st['state'] = 'frozen'
                st['lease']['held'] = False
                st['lease']['serving'] = False
        return True

    def m_dnv_mirror_get(self, name=None):
        return self._one(self.mirrors, name, 'mirror')

    def m_dnv_mirror_set_data_regions(self, name, token, region_count, bitmap, offset=None,
                                      more=None):
        self.given.append((name, token, region_count))
        return True

    # -- dnv_concat ------------------------------------------------------------------------------

    def m_dnv_concat_create(self, name, members, alignment, uuid=None):
        if name in self.concats:
            raise E(-errno.EEXIST, 'exists')
        ms, off = [], 0
        for i, b in enumerate(members):
            size = self.bdevs[b]['num_blocks'] * 4096
            ms.append({'index': i, 'bdev': b, 'state': 'present', 'offset': off, 'size': size,
                       'errors': 0})
            off += size
        st = {'name': name, 'state': 'online', 'size': off, 'alignment': alignment,
              'members': ms}
        self.concats[name] = st
        self._reg(name, off // 4096)
        return st

    def m_dnv_concat_append(self, name, member):
        st = self.concats[name]
        size = self.bdevs[member]['num_blocks'] * 4096
        st['members'].append({'index': len(st['members']), 'bdev': member, 'state': 'present',
                              'offset': st['size'], 'size': size, 'errors': 0})
        st['size'] += size
        self.bdevs[name]['num_blocks'] = st['size'] // 4096
        return st

    def m_dnv_concat_delete(self, name):
        if name not in self.concats:
            raise E(-errno.ENODEV, 'not found')
        if name in self.stores.values():        # stores: {lvs name: its base bdev}
            raise E(-errno.EBUSY, 'claimed')
        del self.concats[name]
        self.bdevs.pop(name, None)
        return True

    def m_dnv_concat_get(self, name=None):
        return self._one(self.concats, name, 'concat')

    # -- the fork's lvol store -------------------------------------------------------------------

    def _image_key(self, concat):
        return self.mirrors[self.concats[concat]['members'][0]['bdev']]['uuid']

    def _listing(self, img, concat):
        return {'name': img['name'], 'uuid': img['uuid'], 'base_bdev': concat,
                'total_data_clusters': img['total'], 'free_clusters': img['total'] - sum(
                    lv['num_allocated_clusters'] for lv in img['lvols'].values()),
                'cluster_size': img['cs'], 'md_size': img['md_size'],
                'max_growable_size': 34317795328, 'total_md_pages': 2044, 'used_md_pages': 3}

    def m_bdev_lvol_create_lvstore(self, bdev_name, lvs_name, cluster_sz=None, clear_method=None,
                                   md_size=None, max_growable_size=None):
        if lvs_name in self.stores:
            raise E(-errno.EEXIST, 'exists')
        size = self.concats[bdev_name]['size']
        img = {'name': lvs_name, 'uuid': self.uuid(), 'md_size': md_size, 'cs': cluster_sz,
               'total': (size - md_size) // cluster_sz, 'lvols': {}}
        self.disks.stores[self._image_key(bdev_name)] = img
        self.stores[lvs_name] = bdev_name
        return img['uuid']

    def m_bdev_lvol_load_lvstore(self, bdev_name, force_recover=None):
        img = self.disks.stores.get(self._image_key(bdev_name)) if bdev_name in self.concats \
            else None
        if img is None:
            raise E(-errno.EILSEQ, 'Invalid or incomplete multibyte or wide character')
        self.stores[img['name']] = bdev_name
        for alias, lv in img['lvols'].items():
            self._reg(lv['uuid'], lv['size'] // 4096, lv['uuid'], [alias])
        return {'name': img['name'], 'uuid': img['uuid'], 'base_bdev': bdev_name,
                'lvols_found': len(img['lvols']), 'lvols_opened': len(img['lvols'])}

    def _img(self, lvs):
        return self.disks.stores[self._image_key(self.stores[lvs])]

    def m_bdev_lvol_unload_lvstore(self, lvs_name=None, uuid=None, abandon=None):
        if lvs_name not in self.stores:
            raise E(-errno.ENODEV, 'No such device')
        img = self._img(lvs_name)
        for lv in img['lvols'].values():
            self.bdevs.pop(lv['uuid'], None)
            for g in self.gates.values():
                if (g.get('base') or {}).get('name') == lv['uuid']:
                    g['state'], g['closed_base'], g['base'] = 'suspended', g['base'], None
        del self.stores[lvs_name]
        return True

    def m_bdev_lvol_grow_lvstore(self, lvs_name=None, uuid=None):
        img = self._img(lvs_name)
        img['total'] = (self.concats[self.stores[lvs_name]]['size'] - img['md_size']) // img['cs']
        return True

    def m_bdev_lvol_get_lvstores(self, lvs_name=None, uuid=None):
        if lvs_name is not None and lvs_name not in self.stores:
            raise E(-errno.ENODEV, 'No such device')
        return [self._listing(self._img(n), self.stores[n]) for n in self.stores
                if lvs_name in (None, n)]

    def m_bdev_lvol_get_lvols(self, lvs_name=None, lvs_uuid=None):
        if lvs_name not in self.stores:
            raise E(-errno.ENODEV, 'No such device')
        return [dict(lv) for lv in self._img(lvs_name)['lvols'].values()]

    def m_bdev_lvol_create(self, lvol_name, size_in_mib, lvs_name=None, uuid=None,
                           thin_provision=None, clear_method=None):
        img = self._img(lvs_name)
        alias = '%s/%s' % (lvs_name, lvol_name)
        if alias in img['lvols']:
            raise E(-errno.EEXIST, 'exists')
        u = self.uuid()
        img['lvols'][alias] = {'alias': alias, 'uuid': u, 'name': lvol_name,
                               'num_allocated_clusters': 0, 'size': size_in_mib * sz.MiB,
                               'is_thin_provisioned': bool(thin_provision),
                               'lvs': {'name': lvs_name}}
        self._reg(u, size_in_mib * sz.MiB // 4096, u, [alias])
        return u

    def m_bdev_lvol_delete(self, name):
        for lvs in self.stores:
            img = self._img(lvs)
            for alias, lv in list(img['lvols'].items()):
                if name in (alias, lv['uuid']):
                    if any((g.get('base') or {}).get('name') == lv['uuid']
                           for g in self.gates.values()):
                        raise E(-errno.EBUSY, 'open')
                    del img['lvols'][alias]
                    self.bdevs.pop(lv['uuid'], None)
                    return True
        raise E(-errno.ENODEV, 'No such device')

    def m_bdev_lvol_get_lvstore_used_clusters(self, lvs_name=None, uuid=None, start_cluster=0,
                                              max_ranges=None):
        img = self._img(lvs_name)
        md = img['md_size'] // img['cs']
        used = md + sum(lv['num_allocated_clusters'] for lv in img['lvols'].values())
        return {'name': lvs_name, 'cluster_size': img['cs'], 'num_clusters': md + img['total'],
                'used_clusters': used, 'ranges': [[0, used]], 'next_cluster': used,
                'more': False}

    # -- dnv_gate --------------------------------------------------------------------------------

    def m_dnv_gate_create(self, name, num_blocks, uuid=None, block_size=None, base=None,
                          hold_on_error=None, hold_deadline_ms=None, hold_sc=None,
                          queue_limit=None, lease_group=None, lease_term=None):
        if name in self.gates:
            raise E(-errno.EEXIST, 'exists')
        self.gates[name] = {'name': name, 'uuid': uuid, 'num_blocks': num_blocks,
                            'block_size': block_size or 4096, 'state': 'no_base',
                            'mode': {'mode': 'pass', 'by': 'rpc'}, 'base': None, 'queued': 0,
                            'lease': ({'group': lease_group, 'term': lease_term, 'lost': False}
                                      if lease_group else None)}
        self._reg(name, num_blocks, uuid)
        return name

    def m_dnv_gate_delete(self, name):
        if any(n['bdev_name'] == name for s in self.subs.values() for n in s['namespaces']):
            raise E(-errno.EBUSY, 'claimed')
        del self.gates[name]
        self.bdevs.pop(name, None)
        return True

    def m_dnv_gate_attach(self, name, base, read_only=None):
        g = self.gates[name]
        if g['state'] != 'no_base':
            raise E(-errno.EINVAL, 'state %s' % g['state'])
        b = self._find_bdev(base)
        if b is None:
            raise E(-errno.ENODEV, 'no base')
        if self._stripe_of_member(b['name']) is not None:
            # a stripe's member: claimed READ_MANY_WRITE_ONE, so the gate's write open fails
            raise E(-errno.EPERM, 'cannot open %s: Operation not permitted' % base)
        g['base'] = {'name': b['name'], 'uuid': b['uuid'], 'read_only': False}
        g['state'] = 'active'
        return True

    def m_dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct=None, nvme_sc=None):
        g = self.gates[name]
        if g['state'] not in ('active', 'held'):
            raise E(-errno.EINVAL, 'state %s' % g['state'])
        g['state'], g['closed_base'], g['base'] = 'suspended', g['base'], None
        g['action'] = action
        return {'queued': 0, 'drain_ms': 1}

    def m_dnv_gate_resume(self, name, base=None, read_only=None):
        g = self.gates[name]
        if g['state'] not in ('suspended', 'held'):
            raise E(-errno.EINVAL, 'state %s' % g['state'])
        if g['state'] == 'suspended':
            b = self._find_bdev(base or g['closed_base']['name'])
            if b is None:
                raise E(-errno.ENODEV, 'no base')
            g['base'] = {'name': b['name'], 'uuid': b['uuid'], 'read_only': False}
        g['state'] = 'active'
        return {'replayed': 0}

    def m_dnv_gate_set_mode(self, name, mode, nvme_sct=None, nvme_sc=None):
        self.gates[name]['mode'] = {'mode': mode, 'by': 'rpc'}
        return True

    def m_dnv_gate_set_lease(self, name, lease_group=None, lease_term=None, clear=None):
        self.gates[name]['lease'] = {'group': lease_group, 'term': lease_term, 'lost': False}
        return {'lost': False}

    def m_dnv_gate_get(self, name=None):
        return self._one(self.gates, name, 'gate')

    # -- dnv_stripe: stripe/module/dnv_stripe_rpc.c's decoders and dnv_stripe.c's checks,
    # in their order (stripe/design/DESIGN.md 2.1, 8, 9, 10) -----------------------------------

    STRIPE_MIN_UNIT = 4096
    STRIPE_MAX_UNIT = 1 << 20
    STRIPE_MAX_ROW = 4 << 20

    def _bdev_gone(self, name, b):
        """A bdev unregistered: a stripe that holds it closes it (DESIGN 7: removed, then
        closed once its pieces end; here at once) and keeps it as a hole."""
        for st in self.stripes.values():
            for m in st['members']:
                if m['_bdev'] == name and m['state'] == 'present':
                    m['state'] = 'closed'

    def _stripe_of_member(self, bdev_name):
        for st in self.stripes.values():
            if any(m['_bdev'] == bdev_name and m['state'] == 'present' for m in st['members']):
                return st['name']
        return None

    def _claimed_by_gate(self, bdev_name):
        return any(g['state'] in ('active', 'held') and (g.get('base') or {}).get('name')
                   == bdev_name for g in self.gates.values())

    @staticmethod
    def _stripe_view(st):
        out = {k: v for k, v in st.items() if k != 'members'}
        out['members'] = [{k: v for k, v in m.items() if not k.startswith('_')}
                          for m in st['members']]
        return out

    def m_dnv_stripe_create(self, name=None, members=None, unit=None, uuid=None, **extra):
        if extra or not isinstance(name, str) or not isinstance(members, list) or \
                not all(isinstance(x, str) for x in members) or \
                (unit is not None and not isinstance(unit, int)) or \
                (uuid is not None and not isinstance(uuid, str)):
            raise E(-32602, 'expected name (string), members (array of bdev names), an optional '
                    'unit (bytes) and an optional uuid')
        if uuid is not None:
            try:
                uuid = str(uuidlib.UUID(uuid))
            except ValueError:
                raise E(-32602, 'uuid is not a UUID')
        unit = (1 << 20) if unit is None else unit
        n = len(members)
        if name == '':
            raise E(-errno.EINVAL, 'a stripe needs a name')
        if name in self.stripes or self._find_bdev(name) is not None:
            raise E(-errno.EEXIST, 'a bdev named %s exists' % name)
        if n < 2:
            raise E(-errno.EINVAL, "a stripe needs 2 to 32 members (got %d); with one slice the "
                    "gate's base is the lvol" % n)
        if n > 32:
            raise E(-errno.E2BIG, 'a stripe takes at most 32 members (got %d)' % n)
        if unit < self.STRIPE_MIN_UNIT or unit > self.STRIPE_MAX_UNIT or unit & (unit - 1):
            raise E(-errno.EINVAL, 'the unit %d is not a power of two from 4096 to 1048576 bytes'
                    % unit)
        if unit * n > self.STRIPE_MAX_ROW:
            raise E(-errno.EINVAL, 'unit %d x %d members is above 4194304 bytes; narrow the unit'
                    % (unit, n))
        bdevs = []
        for i, m in enumerate(members):
            if not m:
                raise E(-errno.EINVAL, 'member %d has no bdev name' % i)
            b = self._find_bdev(m)
            if b is None:
                raise E(-errno.ENODEV, 'no bdev named %s' % m)
            for j, o in enumerate(bdevs):
                if o is b:
                    raise E(-errno.EINVAL, 'members %d (%s) and %d (%s) are the same bdev'
                            % (j, members[j], i, m))
            bdevs.append(b)
        u = unit // 4096
        for i, (m, b) in enumerate(zip(members, bdevs)):
            if self._stripe_of_member(b['name']) is not None or self._claimed_by_gate(b['name']):
                raise E(-errno.EPERM, 'cannot open %s for writing: Operation not permitted' % m)
            if b.get('block_size', 4096) != 4096:
                raise E(-errno.EINVAL, '%s has %d-byte blocks, member 0 4096' % (m,
                                                                               b['block_size']))
            num = b['num_blocks']
            if i == 0 and (num < u or num % u):
                raise E(-errno.EINVAL, 'the size of %s (%d blocks) is not a non-zero multiple of '
                        'the unit (%d blocks)' % (m, num, u))
            if i > 0 and num != bdevs[0]['num_blocks']:
                raise E(-errno.EINVAL, "the size of %s (%d blocks) differs from member 0's (%d "
                        "blocks)" % (m, num, bdevs[0]['num_blocks']))
        if uuid is not None and any((x.get('uuid') or '').lower() == uuid.lower()
                                    for x in self.bdevs.values()):
            raise E(-errno.EEXIST, 'cannot register bdev %s: File exists' % name)
        blocks = n * bdevs[0]['num_blocks']
        st = {'name': name, 'uuid': uuid or self.uuid(), 'state': 'online', 'block_size': 4096,
              'size': blocks * 4096, 'unit': unit, 'operation': None,
              'members': [{'index': i, 'bdev': m, 'state': 'present',
                           'size': b['num_blocks'] * 4096, 'errors': 0, 'refused': 0,
                           'unmaps': 0, 'write_zeroes': 0, 'last_error': None,
                           '_bdev': b['name']} for i, (m, b) in enumerate(zip(members, bdevs))]}
        self.stripes[name] = st
        self._reg(name, blocks, st['uuid'])
        self.bdevs[name]['product_name'] = 'dnv_stripe'
        return self._stripe_view(st)

    def m_dnv_stripe_delete(self, name=None, **extra):
        if extra or not isinstance(name, str):
            raise E(-32602, 'expected name (string)')
        if name not in self.stripes:
            raise E(-errno.ENODEV, 'no stripe named %s' % name)
        if self._claimed_by_gate(name):
            raise E(-errno.EBUSY, 'stripe %s is claimed (a gate is on it); release the gate first'
                    % name)
        del self.stripes[name]
        self.bdevs.pop(name, None)
        return True

    def m_dnv_stripe_get(self, name=None, **extra):
        if extra or (name is not None and not isinstance(name, str)):
            raise E(-32602, 'expected an optional name (string)')
        if name is not None:
            if name not in self.stripes:
                raise E(-errno.ENODEV, 'no stripe named %s' % name)
            return [self._stripe_view(self.stripes[name])]
        return [self._stripe_view(st) for st in self.stripes.values()]

    # -- nvmf ------------------------------------------------------------------------------------

    def m_nvmf_create_subsystem(self, nqn, serial_number=None, model_number=None,
                                allow_any_host=None, ana_reporting=None, min_cntlid=None,
                                max_cntlid=None, max_namespaces=None):
        if nqn in self.subs:
            raise E(-32602, 'Unable to create subsystem %s' % nqn)
        self.subs[nqn] = {'nqn': nqn, 'subtype': 'NVMe', 'serial_number': serial_number,
                          'model_number': model_number, 'allow_any_host': bool(allow_any_host),
                          'min_cntlid': min_cntlid, 'max_cntlid': max_cntlid,
                          'max_namespaces': max_namespaces, 'hosts': [], 'namespaces': [],
                          'ana_reporting': ana_reporting}
        self.listeners[nqn] = []
        return True

    def m_nvmf_delete_subsystem(self, nqn):
        del self.subs[nqn]
        del self.listeners[nqn]
        return True

    def m_nvmf_get_subsystems(self, nqn=None):
        if nqn is not None and nqn not in self.subs:
            raise E(-32602, "Subsystem with NQN '%s' not found" % nqn)
        out = [s for s in self.subs.values() if nqn in (None, s['nqn'])]
        if nqn is None:
            out.insert(0, {'nqn': 'nqn.2014-08.org.nvmexpress.discovery',
                           'subtype': 'Discovery'})
        return out

    def m_nvmf_subsystem_add_ns(self, nqn, namespace):
        ns = dict(namespace)
        if any(n['bdev_name'] == ns['bdev_name'] for s in self.subs.values()
               for n in s['namespaces']):
            raise E(-32602, 'Invalid parameters')
        self.subs[nqn]['namespaces'].append({
            'nsid': ns['nsid'], 'bdev_name': ns['bdev_name'], 'name': ns['bdev_name'],
            'uuid': ns.get('uuid'), 'nguid': (ns.get('nguid') or '').upper(),
            'anagrpid': ns.get('anagrpid')})
        return ns['nsid']

    def m_nvmf_subsystem_remove_ns(self, nqn, nsid):
        s = self.subs[nqn]
        s['namespaces'] = [n for n in s['namespaces'] if n['nsid'] != nsid]
        return True

    def m_nvmf_subsystem_add_listener(self, nqn, listen_address, ana_state=None):
        self.listeners[nqn].append({'address': dict(listen_address), 'ana_states': [
            {'ana_group': i, 'ana_state': ana_state or 'optimized'} for i in range(1, 5)]})
        return True

    def m_nvmf_subsystem_listener_set_ana_state(self, nqn, listen_address, ana_state,
                                                anagrpid=None):
        for ls in self.listeners[nqn]:
            if ls['address']['traddr'] == listen_address['traddr'] and \
                    ls['address']['trsvcid'] == listen_address['trsvcid']:
                for x in ls['ana_states']:
                    if anagrpid in (None, x['ana_group']):
                        x['ana_state'] = ana_state
        return True

    def m_nvmf_subsystem_get_listeners(self, nqn):
        if nqn not in self.listeners:
            raise E(-32602, "Subsystem with NQN '%s' not found" % nqn)
        return self.listeners[nqn]

    def m_nvmf_subsystem_add_host(self, nqn, host):
        self.subs[nqn]['hosts'].append({'nqn': host})
        return True

    def m_nvmf_subsystem_remove_host(self, nqn, host, timeout_ms=None):
        # as spdk-26.09/lib/nvmf/nvmf_rpc.c answers: -32603 for a host not on the list, and
        # -32603 "Timeout reached ..." while one of its controllers outlives timeout_ms
        if host not in [h['nqn'] for h in self.subs[nqn]['hosts']]:
            raise E(-32603, 'Internal error')
        self.subs[nqn]['hosts'] = [h for h in self.subs[nqn]['hosts'] if h['nqn'] != host]
        cs = self.host_ctrls.get(nqn, [])
        self.host_ctrls[nqn] = [c for c in cs if c['hostnqn'] != host or c.get('sticky')]
        if any(c['hostnqn'] == host for c in self.host_ctrls[nqn]):
            raise E(-32603, 'Timeout reached during host removal')
        return True

    def m_nvmf_subsystem_get_controllers(self, nqn):
        return [{'cntlid': c['cntlid'], 'hostnqn': c['hostnqn']}
                for c in self.host_ctrls.get(nqn, [])]

    # -- views for the checks --------------------------------------------------------------------

    def ana(self, nqn, port, group):
        for ls in self.listeners[nqn]:
            if str(ls['address']['trsvcid']) == str(port):
                return {x['ana_group']: x['ana_state'] for x in ls['ana_states']}[group]
        return None


class Responder:
    def __init__(self, mirror):
        self.mirror = mirror
        self.stopped = False

    def is_alive(self):
        return not self.stopped

    def stop(self):
        self.stopped = True


def _handle(client, method, params=None):
    return client.fake.handle(method, params)


class Helpers(unittest.TestCase):
    def test_store_load_timeout(self):
        self.assertEqual(cn.store_load_timeout(0), 60.0)
        self.assertEqual(cn.store_load_timeout(None), 60.0)
        self.assertAlmostEqual(cn.store_load_timeout(2064 << 20), 60.0 + 528384 * 0.001)
        self.assertAlmostEqual(cn.store_load_timeout(4120 << 20), 60.0 + 1054720 * 0.001)

    def test_layers(self):
        self.assertEqual(cn.LEVELS, model.LEVELS)
        self.assertIn(cn.OPTIMIZED, cn.layers_of(cn.PRIMARY, 'readonly'))
        self.assertEqual(cn.layers_of(cn.STANDBY, 'readwrite'), {cn.SUBSYSTEM, cn.NAMESPACES})
        self.assertEqual(cn.layers_of(cn.PRIMARY, 'no_thinpool'),
                         {cn.SUBSYSTEM, cn.NAMESPACES, cn.LEGS, cn.MIRRORS})
        self.assertEqual(cn.layers_of(cn.PRIMARY, 'no_side'), {cn.SUBSYSTEM, cn.NAMESPACES})
        self.assertEqual(cn.layers_of(cn.STANDBY, 'disable'), set())
        with self.assertRaises(ValueError):
            cn.layers_of(cn.PRIMARY, 'bogus')
        self.assertEqual([cn.gate_mode_of(lv) for lv in cn.LEVELS[:4]],
                         ['pass', 'fail_writes', 'fail_writes', None])

    def test_parse_missing_and_confirm(self):
        msg = ('start refused: healthy legs missing: 11111111-2222-4333-8444-555555555555, '
               'AAAAAAAA-2222-4333-8444-555555555555')
        self.assertEqual(cn.parse_missing(msg), ['11111111-2222-4333-8444-555555555555',
                                                 'aaaaaaaa-2222-4333-8444-555555555555'])
        self.assertEqual(cn.parse_missing('other'), [])
        self.assertEqual(cn.confirm_time(12.5), 12.5)
        self.assertEqual(cn.confirm_time({'last_confirm': 3}), 3.0)
        self.assertEqual(cn.confirm_time(None, now=7.0), 7.0)
        self.assertEqual(cn.confirm_time(True, now=7.0), 7.0)

        class R:
            confirm = 4.0
        self.assertEqual(cn.confirm_time(R()), 4.0)

    def test_start_evidence(self):
        """Step 13's evidence: every mirror of the pool running under the term with a clean
        start; the others named."""
        def st(**kw):
            d = {'state': 'running', 'term': 2, 'clean_start': True}
            d.update(kw)
            return d
        self.assertEqual(cn.start_evidence({'a': st(), 'b': st()}, 2), (True, []))
        ok, why = cn.start_evidence({'a': st(), 'b': st(clean_start=False), 'c': None,
                                     'd': st(term=1), 'e': st(state='frozen'),
                                     'f': st(clean_start=False, forced=True),
                                     'g': {'state': 'running', 'term': 2}}, 2)
        self.assertFalse(ok)
        self.assertEqual(why, ['mirror b: clean_start False (created, or an unclean start)',
                               'mirror c not running', 'mirror d at term 1', 'mirror e frozen',
                               'mirror f: a forced start',
                               'mirror g: clean_start None (created, or an unclean start)'])
        self.assertEqual(cn.start_evidence({}, 2), (False, ['no mirror']))

    def test_small(self):
        self.assertTrue(cn.same_hex('ABCD-ef', 'abcdef'))
        self.assertFalse(cn.same_hex(None, 'x'))
        self.assertTrue(cn.gate_idle(None))
        self.assertTrue(cn.gate_idle({'state': 'active', 'queued': 0}))
        self.assertFalse(cn.gate_idle({'state': 'active', 'queued': 3}))
        self.assertFalse(cn.gate_idle({'state': 'held', 'queued': 0, 'mode': {'mode': 'pass'}}))
        self.assertTrue(cn.gate_idle({'state': 'suspended', 'queued': 0,
                                      'mode': {'mode': 'fail_all'}}))
        self.assertFalse(cn.gate_idle({'state': 'suspending', 'queued': 0,
                                       'mode': {'mode': 'fail_all'}}))
        self.assertEqual(cn.lvol_size_mib(64 * sz.MiB, 1), 64)
        self.assertEqual(cn.lvol_size_mib(64 * sz.MiB, 4), 16)
        with self.assertRaises(ValueError):
            cn.lvol_size_mib(6 * sz.MiB, 4)
        lv = {'uuid': 'u-1', 'name': 'c3-x'}
        self.assertTrue(cn.base_matches({'name': 'u-1'}, 's/c3-x', lv))
        self.assertTrue(cn.base_matches({'name': 'zz', 'uuid': 'U-1'}, 's/c3-x', lv))
        self.assertTrue(cn.base_matches('s/c3-x', 's/c3-x', None))
        self.assertFalse(cn.base_matches({'name': 'other'}, 's/c3-x', lv))
        self.assertFalse(cn.base_matches(None, 's/c3-x', lv))

    def test_growth_plan(self):
        def u(sp, used, total, umd=1, tmd=2044):
            return {'sp': sp, 'slice': 's' + sp, 'store': 'lvs' + sp, 'free_clusters': total - used,
                    'total_data_clusters': total, 'used_clusters': used,
                    'used_pct': 100.0 * used / total if total else 0.0, 'used_md_pages': umd,
                    'total_md_pages': tmd, 'md_used_pct': 100.0 * umd / tmd if tmd else 0.0,
                    'data_groups': 1}
        self.assertEqual(cn.GROW_MARK_PCT, 50.0)
        self.assertEqual(cn.MD_GROW_MARK_PCT, 80.0)
        grow, rows = cn.growth_plan([u('1', 31, 64), u('2', 32, 64), u('3', 0, 0)])
        self.assertEqual(grow, [('2', 's2')])           # 50 % is past the mark; 0 of 0 is not
        self.assertEqual(list(rows), [])
        grow, rows = cn.growth_plan([u('1', 10, 64, umd=1636), u('2', 10, 64, umd=1635)])
        self.assertEqual(grow, [])
        self.assertEqual([r['object'] for r in rows], ['lvs1'])    # 1636 of 2044 is 80.04 %
        self.assertEqual(rows[0]['status'], 'pending')
        self.assertIn('cannot grow its metadata', rows[0]['text'])
        grow, rows = cn.growth_plan([u('1', 10, 64, umd=5, tmd=0)], md_mark_pct=0.0)
        self.assertEqual(list(rows), [])                # no metadata pages reported: no warning
        grow, rows = cn.growth_plan([u('1', 40, 64)], mark_pct=101.0, md_mark_pct=0.04)
        self.assertEqual((grow, [r['object'] for r in rows]), ([], ['lvs1']))

    def test_concat_plan(self):
        w = ['md', 'd0', 'd1']
        self.assertEqual(cn.concat_plan(None, ['md', 'd0'], w[:2], False, 2),
                         ('create', ['md', 'd0']))
        self.assertEqual(cn.concat_plan(None, ['md'], w[:2], False, 1)[0], 'wait')
        # a store that spans md, d0: d1 (not created) may come later
        self.assertEqual(cn.concat_plan(None, ['md', 'd0'], w, True, 2), ('create', ['md', 'd0']))
        self.assertEqual(cn.concat_plan(None, ['md', 'd0'], w, True, 3)[0], 'wait')
        self.assertEqual(cn.concat_plan(['md', 'd0'], ['md', 'd0', 'd1'], w, True, 3),
                         ('append', ['d1']))
        self.assertEqual(cn.concat_plan(['md', 'd0'], ['md', 'd0'], w, True, 2), ('ok', []))
        self.assertEqual(cn.concat_plan(['md', 'x'], ['md', 'd0'], w, True, 2)[0], 'error')
        self.assertEqual(cn.concat_plan(['md', 'd0'], ['md'], w, True, 2)[0], 'wait')


class Base(unittest.TestCase):
    """A record with three DNs, two CNs and pool p1 (CN A primary at term 1, CN B standby)."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.d = self.tmp.name
        r = self.r = model.Record(os.path.join(self.d, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.p = r.create_pool('p1', ['cn_a', 'cn_b'])
        r.provision_all(self.p)
        self.disks = Disks()
        self.fakes = {}
        self.logs = {}
        self.fences = []
        self.sleeps = []
        self.patch = mock.patch.object(dnv_rpc.Client, 'call', autospec=True,
                                       side_effect=_handle)
        self.patch.start()

    def tearDown(self):
        self.patch.stop()
        for lg in self.logs.values():
            lg.close()
        self.tmp.cleanup()

    def fence(self, dn_node, leg, term, new_host, old_host):
        self.fences.append((dn_node, leg, term, new_host, old_host))
        return time.monotonic()

    def agent(self, name, **kw):
        fake = self.fakes.setdefault(name, FakeTarget(self.disks))
        lg = self.logs.get(name)
        if lg is None:
            lg = self.logs[name] = rpc.RpcLog(os.path.join(self.d, 'rpc-%s.jsonl' % name), name)
        client = rpc.RecordingClient('/nonexistent/%s.sock' % name, name, lg)
        client.fake = fake
        c = self.r.cn(name)
        store = node.CnStore(os.path.join(self.d, 'nodes', name), self.r.cluster, c.id, name)
        opts = dict(report=self.r.report, fence=self.fence,
                    responder_factory=lambda m, p: Responder(m),
                    sleep=self.sleeps.append, poll_s=0.01, log=lambda *a: None)
        opts.update(kw)
        a = cn.CnAgent(name, client, store, **opts)
        a.apply_cn(self.r.syncup_cn(name))
        return a

    def sync(self, a, name):
        a.apply(self.r.syncup_cn(name), self.r.syncup_cntlrs_on(name))

    def objnames(self, cn_name):
        c, p = self.r.cluster, self.p
        cid = self.r.cn(cn_name).id
        s = p.slices[0]
        return {
            'mirrors': [names.group_mirror(c, cid, p.id, g.id) for g in s.groups()],
            'concat': names.slice_concat(c, cid, p.id, s.id),
            'store': names.slice_store(c, p.id, s.id),
            'ctrlrs': [names.leg_ctrlr(c, cid, p.id, lg.id) for _, _, lg in self.r.legs(p)]}

    def volume(self, size_mib=64, hosts=(names.KERNEL_HOST_NQN,)):
        v = self.r.add_volume(self.p, 'v1', size_mib * sz.MiB)
        ss = self.r.add_subsystem(self.p, hosts=hosts)
        ns = self.r.add_namespace(self.p, ss, v)
        return v, ss, ns

    def assert_ok(self, rows):
        self.assertTrue(rows.all_ok(), rows.problems())

    def up(self, with_volume=True):
        """CN A brought up (with a volume and its namespace if asked)."""
        if with_volume:
            self.vol, self.ss, self.ns = self.volume()
        a = self.agent('cn_a')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        return a


class Primary(Base):
    def test_bring_up(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        p = self.p
        host = self.r.host_nqn(p, 'cn_a')
        # 5: every leg fenced at its DN with the cntlr's host NQN, term 1
        self.assertEqual(len(self.fences), 6)
        self.assertEqual({x[2] for x in self.fences}, {1})
        self.assertEqual({x[3] for x in self.fences}, {host})
        self.assertTrue(names.parse_nqn(host).kind == names.NQN_CNTLR_HOST)
        # 6: one controller per leg, CONTRACTS 4 settings, the cntlr's host NQN
        self.assertEqual(sorted(f.ctrlrs), sorted(n['ctrlrs']))
        e = f.ctrlrs[n['ctrlrs'][0]]['ctrlrs'][0]
        self.assertEqual(e['host']['nqn'], host)
        self.assertEqual(e['opts'], cn.NVME_CTRLR_OPTS)
        # 7: two mirrors at term 1 in the pool's lease group
        self.assertEqual(sorted(f.mirrors), sorted(n['mirrors']))
        for m in f.mirrors.values():
            self.assertEqual((m['term'], m['region_size']), (1, sz.REGION_SIZE))
            self.assertEqual(m['lease']['group'], names.lease_group(self.r.cluster, p.id))
        # 8, 9: the concat [md, d0], the store with md_size = member 0's size
        st = f.concats[n['concat']]
        self.assertEqual([m['bdev'] for m in st['members']], n['mirrors'])
        self.assertEqual(st['members'][0]['size'], p.md_size)
        lst = f.m_bdev_lvol_get_lvstores(n['store'])[0]
        self.assertEqual((lst['md_size'], lst['total_data_clusters']), (p.md_size, 256))
        # 11, 12: the thin lvol and its gate
        alias = names.volume_alias(self.r.cluster, p.id, p.slices[0].id, self.vol.id)
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, p.id, self.ns.id)
        g = f.gates[gname]
        self.assertEqual(g['state'], 'active')
        self.assertEqual(g['base']['name'], f._find_bdev(alias)['name'])
        self.assertEqual(g['num_blocks'], self.vol.size // 4096)
        self.assertEqual(g['uuid'], self.ns.uuid)
        self.assertEqual(g['lease']['term'], 1)
        # 4: the subsystem, the namespace (fixed ANA group = nsid), the hosts
        sub = f.subs[self.ss.nqn]
        self.assertEqual((sub['serial_number'], sub['min_cntlid'], sub['max_cntlid']),
                         (self.ss.serial, 10000, 14999))
        self.assertFalse(sub['allow_any_host'])
        self.assertEqual([(x['nsid'], x['anagrpid'], x['bdev_name']) for x in sub['namespaces']],
                         [(1, 1, gname)])
        self.assertEqual([h['nqn'] for h in sub['hosts']], [names.KERNEL_HOST_NQN])
        # 13, 14: one lease wait (created mirrors are no evidence), then the group optimized
        self.assertEqual(len(self.sleeps), 1)
        self.assertGreater(self.sleeps[0], p.lease_ms / 1000.0)
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'optimized')
        waited = [e for e in a.timeline if e['event'] == 'lease_waited']
        self.assertEqual(len(waited), 1)
        self.assertEqual(len(waited[0]['evidence']), 2)
        self.assertTrue(all('clean_start False' in x for x in waited[0]['evidence']))
        self.assertNotIn('lease_skipped', [e['event'] for e in a.timeline])
        self.assertEqual(f.ana(self.ss.nqn, 4420, 2), 'inaccessible')
        # the reports reached the record
        self.assertTrue(all(g.created for _, g in self.r.groups(p)))
        self.assertTrue(p.slices[0].store_created)
        self.assertTrue(all(self.vol.created.values()))
        # order: host side, then legs, mirrors, concat, store, lvol, attach, ANA
        w = f.writes()
        first = {m: w.index(m) for m in reversed(w)}
        self.assertLess(first['nvmf_subsystem_add_ns'], first['nvmf_subsystem_add_host'])
        self.assertLess(first['dnv_gate_create'], first['bdev_nvme_attach_controller'])
        order = ['bdev_nvme_attach_controller', 'dnv_mirror_create', 'dnv_concat_create',
                 'bdev_lvol_create_lvstore', 'bdev_lvol_create', 'dnv_gate_attach',
                 'nvmf_subsystem_listener_set_ana_state']
        self.assertEqual(sorted(order, key=lambda m: first[m]), order)
        self.assertEqual(w[-1], 'nvmf_subsystem_listener_set_ana_state')
        self.assertIn('dnv_mirror_create', [m for m, _ in f.calls])
        self.assertNotIn('dnv_mirror_start', [m for m, _ in f.calls])
        # responders for both mirrors
        self.assertEqual(sorted(a.responders), sorted(n['mirrors']))

    def test_second_converge_reads_only(self):
        a = self.up()
        self.sync(a, 'cn_a')                  # the created flags now set in the syncup
        mark = self.logs['cn_a'].mark()
        self.assert_ok(a.converge())
        self.assertEqual(self.logs['cn_a'].writes_since(mark), [])
        # a new agent over the same files
        b = self.agent('cn_a')
        with b.c.reads_only():
            self.assert_ok(b.converge())
        self.assertEqual(self.logs['cn_a'].writes_since(mark), [])
        self.assertEqual(len(self.sleeps), 1)

    def test_standby(self):
        self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        self.assertEqual(f.ctrlrs, {})
        self.assertEqual(f.mirrors, {})
        self.assertEqual(f.stores, {})
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_b').id, self.p.id, self.ns.id)
        g = f.gates[gname]
        self.assertEqual((g['state'], g['lease'], g['uuid']), ('no_base', None, self.ns.uuid))
        sub = f.subs[self.ss.nqn]
        self.assertEqual((sub['min_cntlid'], sub['max_cntlid'], sub['serial_number']),
                         (15000, 19999, self.ss.serial))
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'inaccessible')
        self.assertEqual(len(self.fences), 6)    # only CN A's

    def test_volume_added_then_deleted(self):
        a = self.up(with_volume=False)
        self.assertEqual(len(self.sleeps), 1)    # a pool with no volume waits too
        v, ss, ns = self.volume()
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual(len(self.sleeps), 1)    # the term's wait is over
        f = self.fakes['cn_a']
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, ns.id)
        self.assertEqual(f.gates[gname]['state'], 'active')
        self.assertEqual(f.ana(ss.nqn, 4420, 1), 'optimized')
        # delete: the namespace and the volume leave the record
        self.r.remove_namespace(self.p, ns)
        self.r.remove_volume(self.p, v)
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w, ['dnv_gate_set_mode', 'dnv_gate_suspend', 'nvmf_subsystem_remove_ns',
                             'dnv_gate_delete', 'bdev_lvol_delete'])
        self.assertNotIn(gname, f.gates)
        self.assertEqual(f.m_bdev_lvol_get_lvols(self.objnames('cn_a')['store']), [])

    def test_growth(self):
        a = self.up()
        g = self.r.add_data_group(self.p, self.p.slices[0])
        self.r.provision_all(self.p)
        f = self.fakes['cn_a']
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w, ['bdev_nvme_attach_controller'] * 3
                         + ['dnv_mirror_create', 'dnv_concat_append', 'bdev_lvol_grow_lvstore'])
        self.assertTrue(g.created)
        lst = f.m_bdev_lvol_get_lvstores(self.objnames('cn_a')['store'])[0]
        self.assertEqual(lst['total_data_clusters'], 512)
        self.assertEqual(len(self.sleeps), 1)
        self.assertEqual(len(a.responders), 3)

    def test_pool_delete(self):
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.r.remove_namespace(self.p, self.ns)
        self.r.remove_volume(self.p, self.vol)
        self.r.remove_subsystem(self.p, self.ss)
        self.r.delete_pool(self.p)
        for name, ag in (('cn_a', a), ('cn_b', b)):
            self.sync(ag, name)
            self.assert_ok(ag.converge())
            f = self.fakes[name]
            for d in (f.ctrlrs, f.mirrors, f.concats, f.stores, f.gates, f.subs):
                self.assertEqual(d, {}, name)
            self.assertEqual(ag.store.files('term-'), [])
            self.assertEqual(ag.store.files('made-'), [])
        f = self.fakes['cn_a']
        self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': self.objnames('cn_a')['store'],
                                                    'abandon': True}), f.calls)
        self.assertEqual(f.bdevs, {})

    def test_detach_then_refresh(self):
        """bdev_nvme_get_controllers answers a detached name with -EINVAL "Controller ...
        does not exist": the refresh after a detach takes that as gone, not as an error."""
        a = self.up()
        f = self.fakes['cn_a']
        cname = sorted(f.ctrlrs)[0]
        P = cn.Probe(a.c)
        self.assertIsNotNone(P.ctrlr(cname))
        rows = node.Rows()
        self.assertTrue(a._detach(cname, P, rows))
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertIsNone(P.ctrlr(cname))
        self.assertNotIn(cname, f.ctrlrs)
        self.assertIsNone(a.c.get_nvme_controller(cname))
        # a detach of a controller gone already is not an error either
        self.assertTrue(a._detach(cname, P, rows))
        self.assertTrue(rows.all_ok(), rows.problems())

    def test_remove_host_answers(self):
        """nvmf_subsystem_remove_host's -32603 answers: a timeout is polled through; a host
        no longer listed is done; another error still raises."""
        a = self.up()
        f = self.fakes['cn_a']
        nqn = self.ss.nqn
        gone = 'nqn.2026-12.io.dnvlab:host.gone'
        f.m_nvmf_subsystem_add_host(nqn, gone)
        f.host_ctrls[nqn] = [{'cntlid': 7, 'hostnqn': gone, 'sticky': True}]
        rows = node.Rows()

        def drop(*_):
            f.host_ctrls[nqn] = []
        a._sleep = drop
        a._remove_host(nqn, gone, rows)
        self.assertTrue(rows.all_ok(), rows.problems())
        self.assertNotIn(gone, [h['nqn'] for h in f.subs[nqn]['hosts']])
        # not on the list any more: SPDK answers -32603 "Internal error"; done all the same
        rows = node.Rows()
        a._remove_host(nqn, gone, rows)
        self.assertTrue(rows.all_ok(), rows.problems())
        # another error, the host still listed: raised
        f.m_nvmf_subsystem_add_host(nqn, gone)
        f.fail['nvmf_subsystem_remove_host'] = E(-32603, 'Internal error')
        with self.assertRaises(E):
            a._remove_host(nqn, gone, node.Rows())

    def test_sweep_grace(self):
        a = self.up()
        f = self.fakes['cn_a']
        c, cid, sp = self.r.cluster, self.r.cn('cn_a').id, self.p.id
        orphan = names.ns_gate(c, cid, sp, 0xfff)
        f.m_dnv_gate_create(orphan, 256)
        f.m_dnv_gate_create('foreign-gate', 256)
        f.m_dnv_gate_create('dnv-%s-zz' % names.hex16(c), 256)
        rows = a.converge()
        self.assertEqual([r['object'] for r in rows.problems()], [orphan])
        self.assertIn(orphan, f.gates)
        a.grace_s = -1.0
        self.assert_ok(a.converge())
        self.assertNotIn(orphan, f.gates)
        self.assertIn('foreign-gate', f.gates)
        self.assertIn('dnv-%s-zz' % names.hex16(c), f.gates)

    def test_not_adopted(self):
        a = self.up(with_volume=False)
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        v = self.r.add_volume(self.p, 'v1', 64 * sz.MiB)
        f.m_bdev_lvol_create(names.volume_lvol(v.id), 64, lvs_name=n['store'],
                             thin_provision=True)
        alias = '%s/%s' % (n['store'], names.volume_lvol(v.id))
        f._img(n['store'])['lvols'][alias]['num_allocated_clusters'] = 5
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        rows = a.converge()
        self.assertEqual([(r['object'], r['status']) for r in rows.problems()],
                         [(alias, 'error')])
        self.assertIn('not adopted', rows.of(alias)[0]['text'])
        self.assertEqual([m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS], [])
        self.assertFalse(any(v.created.values()))
        f.m_bdev_lvol_delete(alias)
        self.assert_ok(a.converge())
        self.assertTrue(all(v.created.values()))

    def test_level_readonly(self):
        a = self.up()
        self.r.set_level(self.p, 'readonly')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        self.assertEqual(self.fakes['cn_a'].gates[gname]['mode']['mode'], 'fail_writes')

    def test_level_no_redund_and_back(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        self.r.set_level(self.p, 'no_redund')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual((f.mirrors, f.concats, f.stores), ({}, {}, {}))
        self.assertEqual(sorted(f.ctrlrs), sorted(n['ctrlrs']))
        self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': n['store']}), f.calls)
        self.assertIn('dnv_mirror_stop', [m for m, _ in f.calls])
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[gname]['state'], 'suspended')
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'inaccessible')
        self.r.set_level(self.p, 'readwrite')
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        self.assertEqual(f.gates[gname]['state'], 'active')
        self.assertEqual(f.gates[gname]['mode']['mode'], 'pass')
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'optimized')


class Takeover(Base):
    def test_takeover_by_the_standby(self):
        self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        # CN A is gone; the worker promotes CN B under term 2
        self.r.promote(self.p, 'cn_b')
        self.fences.clear()
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        calls = [m for m, _ in f.calls]
        self.assertNotIn('dnv_mirror_create', calls)
        self.assertNotIn('bdev_lvol_create_lvstore', calls)
        self.assertEqual(calls.count('dnv_mirror_start'), 2)
        self.assertIn('bdev_lvol_load_lvstore', calls)
        self.assertEqual({x[2] for x in self.fences}, {2})
        self.assertEqual({x[3] for x in self.fences}, {self.r.host_nqn(self.p, 'cn_b')})
        # token 0 to both started mirrors after the load
        self.assertEqual(sorted(m for m, t, _ in f.given if t == 0),
                         sorted(self.objnames('cn_b')['mirrors']))
        self.assertGreater(calls.index('dnv_mirror_set_data_regions'),
                           calls.index('bdev_lvol_load_lvstore'))
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_b').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[gname]['state'], 'active')
        self.assertEqual(f.gates[gname]['lease']['term'], 2)
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'optimized')
        self.assertEqual(len(self.sleeps), 2)

    def test_store_load_waits_with_the_metadata(self):
        """The takeover's load of a store waits store_load_timeout(md_size), not the client's
        60 s: a dirty load reads the whole metadata region, in chunks (fork changes 61 and 62;
        the rule: decision row 64); the client's own timeout is back after it."""
        self.up()
        md = [p for m, p in self.fakes['cn_a'].calls if m == 'bdev_lvol_create_lvstore'][0]
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.r.promote(self.p, 'cn_b')
        self.fences.clear()
        self.sync(b, 'cn_b')
        seen = []
        orig = FakeTarget.m_bdev_lvol_load_lvstore

        def load(fake, bdev_name, force_recover=None):
            seen.append(b.c.timeout)
            return orig(fake, bdev_name, force_recover)
        with mock.patch.object(FakeTarget, 'm_bdev_lvol_load_lvstore', load):
            self.assert_ok(b.converge())
        self.assertEqual(seen, [cn.store_load_timeout(md['md_size'])])
        self.assertGreater(seen[0], 60.0)
        self.assertEqual(b.c.timeout, 60.0)

    def test_a_refused_load_gives_the_timeout_back(self):
        """A load SPDK refuses (no valid store) is an error row, and the agent's client has
        its 60 s again after it."""
        self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        self.r.promote(self.p, 'cn_b')
        self.fences.clear()
        self.sync(b, 'cn_b')
        seen = []

        def load(fake, bdev_name, force_recover=None):
            seen.append(b.c.timeout)
            raise E(-errno.EILSEQ, 'Invalid or incomplete multibyte or wide character')
        with mock.patch.object(FakeTarget, 'm_bdev_lvol_load_lvstore', load):
            rows = b.converge()
        self.assertEqual(len(seen), 1)
        self.assertGreater(seen[0], 60.0)
        self.assertTrue(any('no valid store' in r['text'] for r in rows.problems()), rows)
        self.assertEqual(b.c.timeout, 60.0)

    def test_refused_start_is_pending(self):
        self.up()
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.fakes['cn_b'].fail['dnv_mirror_start'] = E(
            -errno.EAGAIN, 'start refused: healthy legs missing: '
            '11111111-2222-4333-8444-555555555555')
        rows = b.converge()
        md = self.objnames('cn_b')['mirrors'][0]
        self.assertEqual(rows.of(md)[-1]['status'], 'pending')
        self.assertIn('11111111-2222-4333-8444-555555555555', rows.of(md)[-1]['text'])
        self.assertEqual(self.fakes['cn_b'].concats, {})
        self.assertEqual(len(self.sleeps), 1)    # CN A's only: B serves nothing yet

    def test_term_file_lost(self):
        a = self.up()
        f = self.fakes['cn_a']
        ct = self.r.cntlr(self.p, 'cn_a')
        a.store.drop_term(names.hex16(self.p.id), names.hex16(ct.id))
        mark = len(f.calls)
        rows = a.converge()
        self.assertTrue(all(r['status'] == 'ok' for r in rows
                            if not r['object'].endswith('old stack')), rows.problems())
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w[0], 'dnv_mirror_freeze')
        for m in ('bdev_lvol_unload_lvstore', 'dnv_concat_delete', 'dnv_mirror_delete',
                  'bdev_nvme_detach_controller', 'dnv_mirror_start', 'bdev_lvol_load_lvstore'):
            self.assertIn(m, w)
        self.assertLess(w.index('bdev_nvme_detach_controller'),
                        w.index('bdev_nvme_attach_controller'))
        self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': self.objnames('cn_a')['store'],
                                                    'abandon': True}), f.calls[mark:])
        self.assertEqual(len(self.sleeps), 2)    # not served: one more lease

    def test_same_cntlr_promoted_again(self):
        """The same cntlr under a higher term while its stack lives: the stack built under the
        lower term goes first (deposed teardown), the legs are fenced for the new term with the
        same host NQN, and the mirrors start again."""
        a = self.up()
        f = self.fakes['cn_a']
        t = self.r.promote(self.p, 'cn_a')
        self.assertEqual(t, 2)
        self.fences.clear()
        self.sync(a, 'cn_a')
        mark = len(f.calls)
        rows = a.converge()
        old = [r for r in rows if r['object'].endswith('old stack')]
        self.assertEqual([r['status'] for r in old], ['pending'])
        self.assertTrue(all(r['status'] == 'ok' for r in rows if r not in old),
                        rows.problems())
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w[0], 'dnv_mirror_freeze')
        self.assertLess(w.index('bdev_nvme_detach_controller'),
                        w.index('bdev_nvme_attach_controller'))
        self.assertEqual(w.count('dnv_mirror_start'), 2)
        self.assertNotIn('dnv_mirror_create', w)
        self.assertEqual({x[2] for x in self.fences}, {t})
        self.assertEqual({x[3] for x in self.fences}, {self.r.host_nqn(self.p, 'cn_a')})
        self.assertEqual({m['term'] for m in f.mirrors.values()}, {t})
        self.assertEqual(len(self.sleeps), 2)    # the new term waits one lease

    def test_lower_term_refused(self):
        a = self.up()
        s = self.r.syncup_cntlr(self.p, 'cn_a')
        s['term'] = 0
        with self.assertRaises(node.Refused):
            a.apply_cntlr(s)


class PretendCleanStart(Base):
    """The pretend target's clean start, as the mirror module decides it (dnv_mirror_format.c,
    dnv_start_decide; dnv_mirror_core.c's orderly stop, delete and freeze): a create is never
    clean; an orderly stop makes the next start of that mirror clean; a delete of a running
    mirror, a freeze or a lost process makes it unclean; a forced start is never clean. The
    status keeps the outcome (clean_start) for the instance's life."""

    def mirror_args(self, f, m):
        st = f.mirrors[m]
        return ([x['bdev'] for x in st['legs'] if x.get('bdev')], st['term'],
                st['lease']['group'])

    def test_a_create_is_never_clean(self):
        self.up()
        f = self.fakes['cn_a']
        self.assertEqual([(st['clean_start'], st['resync']['active'])
                          for st in f.mirrors.values()], [(False, False)] * 2)

    def test_stop_delete_freeze_force(self):
        self.up()
        f = self.fakes['cn_a']
        m = self.objnames('cn_a')['mirrors'][1]
        legs, term, group = self.mirror_args(f, m)
        # an orderly stop: the next start is clean (no resync), and the status keeps it
        f.m_dnv_mirror_stop(m)
        st = f.m_dnv_mirror_start(m, legs, term, group)
        self.assertEqual((st['clean_start'], st['resync']['active']), (True, False))
        self.assertTrue(f.m_dnv_mirror_get(m)[0]['clean_start'])
        # the start cleared ORDERLY_STOP: deleted while running, the next start is unclean
        f.m_dnv_mirror_delete(m)
        st = f.m_dnv_mirror_start(m, legs, term, group)
        self.assertEqual((st['clean_start'], st['resync']['active']), (False, True))
        # unclean, then an orderly stop: clean again
        f.m_dnv_mirror_stop(m)
        self.assertTrue(f.m_dnv_mirror_start(m, legs, term, group)['clean_start'])
        # a frozen mirror is not stopped (-EPERM: it is deleted), and its next start is unclean
        f.m_dnv_mirror_freeze(name=m)
        with self.assertRaises(E) as cm:
            f.m_dnv_mirror_stop(m)
        self.assertEqual(cm.exception.code, -errno.EPERM)
        f.m_dnv_mirror_delete(m)
        self.assertFalse(f.m_dnv_mirror_start(m, legs, term, group)['clean_start'])
        # a forced start after an orderly stop: never clean
        f.m_dnv_mirror_stop(m)
        self.assertFalse(f.m_dnv_mirror_start(m, legs, term + 1, group, force=True)
                         ['clean_start'])

    def test_a_handover_starts_clean(self):
        """The release stops every mirror in order: the new primary's starts are clean."""
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        self.r.promote(self.p, 'cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        self.assertEqual(sorted(f.mirrors), sorted(self.objnames('cn_b')['mirrors']))
        self.assertEqual([(st['clean_start'], st['term']) for st in f.mirrors.values()],
                         [(True, 2)] * 2)

    def test_a_lost_primary_leaves_unclean_starts(self):
        """CN A's process lost (it writes nothing more): CN B's starts are unclean; so are
        B's own after the deposed teardown of its stack (freeze, deletes) when the same cntlr
        is promoted again."""
        self.up()
        self.r.promote(self.p, 'cn_b')
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        self.assertEqual([st['clean_start'] for st in f.mirrors.values()], [False] * 2)
        self.r.promote(self.p, 'cn_b')          # the same cntlr again: its deposed teardown
        self.sync(b, 'cn_b')
        b.converge()
        self.assertEqual([(st['clean_start'], st['term']) for st in f.mirrors.values()],
                         [(False, 3)] * 2)


class LeaseSkip(Base):
    """Step 13 on evidence (decision row 139): a term is served without the lease wait when
    every mirror of the pool runs under it with a clean start after a pass that confirmed every
    leg; otherwise the full lease wait. The evidence is read from the mirrors at the decision,
    so a later pass and a new agent decide alike. (A leg not fenced: test_lease_m6; a forced
    start: test_cn_m6.)"""

    def handover(self, unclean=None):
        """CN A up, CN B a standby, A's release (every mirror stopped in order, but `unclean`'s
        index among the pool's mirrors, whose stop ends without the orderly-stop flag as
        dnv_stop_finish(sc, false) does: answered, nothing written), B promoted. (a, b)."""
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        fa = self.fakes['cn_a']
        if unclean is not None:
            m = self.objnames('cn_a')['mirrors'][unclean]
            stop = fa.m_dnv_mirror_stop
            fa.m_dnv_mirror_stop = lambda name: fa._end_mirror(name) if name == m else \
                stop(name)
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        self.r.promote(self.p, 'cn_b')
        self.sync(b, 'cn_b')
        return a, b

    def events(self, agent, *which):
        return [e for e in agent.timeline if e['event'] in which]

    def served(self, agent, cn_name, term):
        ct = self.r.cntlr(self.p, cn_name)
        return agent._served(names.hex16(self.p.id), names.hex16(ct.id), term)

    def test_skip_when_every_mirror_started_clean(self):
        from dnvlab import failover as fo
        _a, b = self.handover()
        n = len(self.sleeps)                    # CN A's wait at its bring-up
        rows = b.converge()
        self.assert_ok(rows)
        self.assertEqual(len(self.sleeps), n)
        self.assertEqual([(e['term'], e['mirrors'], e['legs'])
                          for e in self.events(b, 'lease_skipped')], [(2, 2, 6)])
        self.assertEqual(self.events(b, 'lease_waited'), [])
        ev = [e['event'] for e in b.timeline]
        self.assertLess(ev.index('gates_attached'), ev.index('lease_skipped'))
        self.assertLess(ev.index('lease_skipped'), ev.index('ana_optimized'))
        self.assertIn('not waited: every mirror (2) started clean under term 2',
                      rows.of('pool p1 lease')[-1]['text'])
        f = self.fakes['cn_b']
        self.assertEqual(f.ana(self.ss.nqn, 4430, 1), 'optimized')
        self.assertTrue(self.served(b, 'cn_b', 2))
        # read from the mirrors themselves at the decision
        ms = self.objnames('cn_b')['mirrors']
        gets = [p['name'] for m, p in f.calls if m == 'dnv_mirror_get' and p.get('name')]
        self.assertEqual(sorted(set(gets) & set(ms)), sorted(ms))
        # the checks the lab holds a promotion to agree (failover.lease_problems' skip)
        self.assertEqual(fo.skip_expected(b.timeline, {m: f.mirrors[m] for m in ms}, 2),
                         (True, []))
        self.assertEqual(fo.lease_skip_problems(b.timeline, 2), [])
        # served: the next pass decides nothing again and writes nothing
        self.sync(b, 'cn_b')
        mark = self.logs['cn_b'].mark()
        self.assert_ok(b.converge())
        self.assertEqual(self.logs['cn_b'].writes_since(mark), [])
        self.assertEqual(len(self.events(b, 'lease_skipped', 'lease_waited')), 1)

    def test_wait_when_one_mirror_is_unclean(self):
        _a, b = self.handover(unclean=0)
        n = len(self.sleeps)
        self.assert_ok(b.converge())
        self.assertEqual(len(self.sleeps), n + 1)
        self.assertGreater(self.sleeps[-1], self.p.lease_ms / 1000.0)
        self.assertEqual(self.events(b, 'lease_skipped'), [])
        waited = self.events(b, 'lease_waited')
        md, d0 = self.objnames('cn_b')['mirrors']
        self.assertEqual(waited[0]['evidence'],
                         ['mirror %s: clean_start False (created, or an unclean start)' % md])
        f = self.fakes['cn_b']
        self.assertEqual((f.mirrors[md]['clean_start'], f.mirrors[d0]['clean_start']),
                         (False, True))

    def test_wait_when_a_mirror_is_created(self):
        """A data group added before the handover: the new primary creates its mirror (never a
        clean start) next to the two it starts clean."""
        a = self.up()
        b = self.agent('cn_b')
        self.sync(b, 'cn_b')
        self.assert_ok(b.converge())
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        self.r.add_data_group(self.p, self.p.slices[0])
        self.r.provision_all(self.p)
        self.r.promote(self.p, 'cn_b')
        self.sync(b, 'cn_b')
        n = len(self.sleeps)
        self.assert_ok(b.converge())
        f = self.fakes['cn_b']
        self.assertEqual([m for m, _ in f.calls].count('dnv_mirror_create'), 1)
        self.assertEqual(sorted(st['clean_start'] for st in f.mirrors.values()),
                         [False, True, True])
        self.assertEqual(len(self.sleeps), n + 1)
        self.assertEqual(self.events(b, 'lease_skipped'), [])
        self.assertEqual(len(self.events(b, 'lease_waited')[0]['evidence']), 1)

    def test_the_same_decision_in_a_later_pass(self):
        """The store not up in B's first pass (no decision: pending); the next pass reads the
        mirrors, still clean, and skips."""
        _a, b = self.handover()
        f = self.fakes['cn_b']
        f.fail['bdev_lvol_load_lvstore'] = E(-errno.EBUSY, 'busy')
        n = len(self.sleeps)
        rows = b.converge()
        self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'pending')
        self.assertEqual(self.events(b, 'lease_skipped', 'lease_waited'), [])
        self.assertTrue(all(st['clean_start'] for st in f.mirrors.values()))
        self.assert_ok(b.converge())
        self.assertEqual(len(self.sleeps), n)
        self.assertEqual(len(self.events(b, 'lease_skipped')), 1)
        self.assertEqual(self.events(b, 'lease_waited'), [])

    def test_the_evidence_is_read_at_the_decision(self):
        """Between B's passes (no concat in the first: its create failed) one of its mirrors
        is deleted and started again by hand, unclean: the next pass reads that and waits."""
        _a, b = self.handover()
        f = self.fakes['cn_b']
        f.fail['dnv_concat_create'] = E(-errno.ENOMEM, 'Cannot allocate memory')
        rows = b.converge()
        self.assertTrue(rows.problems())
        self.assertEqual(f.concats, {})
        md = self.objnames('cn_b')['mirrors'][0]
        st = f.mirrors[md]
        legs = [x['bdev'] for x in st['legs'] if x.get('bdev')]
        f.m_dnv_mirror_delete(md)
        f.m_dnv_mirror_start(md, legs, st['term'], st['lease']['group'])
        n = len(self.sleeps)
        self.assert_ok(b.converge())
        self.assertEqual(len(self.sleeps), n + 1)
        self.assertEqual(self.events(b, 'lease_skipped'), [])
        self.assertEqual(len(self.events(b, 'lease_waited')), 1)

    def test_the_same_decision_with_a_new_agent(self):
        """B's agent restarted after its first pass (the store not up): the new agent over the
        same files and process reads the same mirrors and skips; with one of them unclean it
        waits."""
        for unclean in (None, 1):
            with self.subTest(unclean=unclean):
                self.tearDown()
                self.setUp()
                _a, b = self.handover(unclean=unclean)
                f = self.fakes['cn_b']
                f.fail['bdev_lvol_load_lvstore'] = E(-errno.EBUSY, 'busy')
                rows = b.converge()
                self.assertEqual(rows.of('pool p1 lease')[-1]['status'], 'pending')
                b2 = self.agent('cn_b')
                self.sync(b2, 'cn_b')
                n = len(self.sleeps)
                self.assert_ok(b2.converge())
                self.assertEqual(len(self.sleeps), n + (0 if unclean is None else 1))
                self.assertEqual(len(self.events(b2, 'lease_skipped')),
                                 1 if unclean is None else 0)
                self.assertEqual(len(self.events(b2, 'lease_waited')),
                                 0 if unclean is None else 1)
                self.assertTrue(self.served(b2, 'cn_b', 2))


class Restack(Base):
    def test_mirror_stopped_by_hand(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        f.m_dnv_mirror_stop(n['mirrors'][1])
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual([r['object'] for r in rows.problems()], [n['concat']])
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w, ['dnv_gate_suspend', 'bdev_lvol_unload_lvstore', 'dnv_concat_delete',
                             'dnv_mirror_start', 'dnv_concat_create', 'bdev_lvol_load_lvstore',
                             'dnv_mirror_set_data_regions', 'dnv_gate_resume'])
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[gname]['state'], 'active')
        self.assertEqual(len(self.sleeps), 1)
        self.assert_ok(a.converge())


    def test_closed_member_of_a_running_mirror(self):
        """A concat member that went away ends "closed" (concat DESIGN); with its mirror
        running again (started by hand) the slice is still re-stacked, not left with a hole."""
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        m1 = n['mirrors'][1]
        legs = [lg['bdev'] for lg in f.mirrors[m1]['legs'] if lg.get('bdev')]
        st = f.mirrors[m1]
        f.m_dnv_mirror_stop(m1)
        f.m_dnv_mirror_start(m1, legs, st['term'], st['lease']['group'])
        for m in f.concats[n['concat']]['members']:
            if m['bdev'] == m1:
                m['state'] = 'closed'
        mark = len(f.calls)
        rows = a.converge()
        self.assertEqual([r['object'] for r in rows.problems()], [n['concat']])
        w = [x for x, _ in f.calls[mark:] if x not in rpc.READ_METHODS]
        self.assertEqual(w[:3], ['dnv_gate_suspend', 'bdev_lvol_unload_lvstore',
                                 'dnv_concat_delete'])
        self.assertIn('dnv_concat_create', w)
        self.assertEqual([m['state'] for m in f.concats[n['concat']]['members']],
                         ['present', 'present'])
        self.assert_ok(a.converge())

    def test_restack_abort(self):
        a = self.up()
        f = self.fakes['cn_a']
        n = self.objnames('cn_a')
        f.m_dnv_mirror_stop(n['mirrors'][1])
        f.fail['dnv_mirror_start'] = E(-errno.EAGAIN, 'start refused: healthy legs missing: '
                                       '11111111-2222-4333-8444-555555555555')
        rows = a.converge()
        self.assertEqual(rows.of(n['concat'])[-1]['status'], 'error')
        self.assertIn('takeover', rows.of(n['concat'])[-1]['text'])
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        self.assertEqual(f.gates[gname]['mode']['mode'], 'fail_all')
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'inaccessible')
        self.assertEqual(f.concats, {})


class Subsystems(Base):
    def test_shared_nqn(self):
        """P-49: a second pool on the CN naming the first's NQN builds nothing under it."""
        a = self.up()
        p2 = self.r.create_pool('p2', ['cn_a'])
        self.r.provision_all(p2)
        ss2 = self.r.add_subsystem(p2, hosts=[names.SPDK_HOST_NQN])
        s2 = self.r.syncup_cntlr(p2, 'cn_a')
        s2['subsystems'][0]['nqn'] = self.ss.nqn
        self.sync(a, 'cn_a')
        a.apply_cntlr(s2)
        rows = a.converge()
        bad = [r for r in rows.problems() if r['object'] == self.ss.nqn]
        self.assertEqual(len(bad), 1)
        self.assertIn("pool p1's", bad[0]['text'])
        f = self.fakes['cn_a']
        self.assertEqual(f.subs[self.ss.nqn]['serial_number'], self.ss.serial)
        self.assertNotEqual(ss2.serial, self.ss.serial)
        self.assertEqual([h['nqn'] for h in f.subs[self.ss.nqn]['hosts']],
                         [names.KERNEL_HOST_NQN])

    def test_subsystem_made_again(self):
        """P-50: a new ss id and serial under the same NQN: the subsystem is made again, the
        gate untouched."""
        a = self.up()
        f = self.fakes['cn_a']
        gname = names.ns_gate(self.r.cluster, self.r.cn('cn_a').id, self.p.id, self.ns.id)
        gate_before = dict(f.gates[gname])
        self.r.renew_subsystem(self.p, self.ss)
        mark = len(f.calls)
        self.sync(a, 'cn_a')
        self.assert_ok(a.converge())
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w, ['nvmf_delete_subsystem', 'nvmf_create_subsystem',
                             'nvmf_subsystem_add_ns', 'nvmf_subsystem_add_listener',
                             'nvmf_subsystem_add_host', 'nvmf_subsystem_listener_set_ana_state'])
        self.assertEqual(f.subs[self.ss.nqn]['serial_number'], self.ss.serial)
        self.assertEqual(f.gates[gname], gate_before)
        self.assertEqual(f.ana(self.ss.nqn, 4420, 1), 'optimized')


class Watch(Base):
    def test_check_deposes_a_frozen_primary(self):
        a = self.up()
        f = self.fakes['cn_a']
        f.m_dnv_mirror_freeze(lease_group=names.lease_group(self.r.cluster, self.p.id), term=1)
        rows = a.check()
        self.assertTrue(rows.problems())
        self.assertEqual((f.mirrors, f.concats, f.stores, f.ctrlrs), ({}, {}, {}, {}))
        self.assertIn(names.hex16(self.p.id), a.deposed)

    def test_release(self):
        a = self.up()
        f = self.fakes['cn_a']
        mark = len(f.calls)
        ct = self.r.cntlr(self.p, 'cn_a')
        self.assert_ok(a.release(names.hex16(self.p.id), names.hex16(ct.id)))
        w = [m for m, _ in f.calls[mark:] if m not in rpc.READ_METHODS]
        self.assertEqual(w[:3], ['nvmf_subsystem_listener_set_ana_state', 'dnv_gate_set_mode',
                                 'dnv_gate_suspend'])
        self.assertEqual(w[3:5], ['bdev_lvol_unload_lvstore', 'dnv_concat_delete'])
        self.assertEqual(w.count('dnv_mirror_stop'), 2)
        self.assertEqual(w.count('bdev_nvme_detach_controller'), 6)
        self.assertIn(('bdev_lvol_unload_lvstore', {'lvs_name': self.objnames('cn_a')['store']}),
                      f.calls[mark:])


class Sweep(Base):
    def test_wanted_and_removed(self):
        v, ss, ns = self.volume()
        s = self.r.syncup_cntlr(self.p, 'cn_a')
        c, cid = self.r.cluster, self.r.cn('cn_a').id
        w = cn.wanted_objects(c, cid, s)
        self.assertEqual(len(w['ctrlrs']), 6)
        self.assertEqual(len(w['mirrors']), 2)
        self.assertEqual(w['subsystems'], {ss.nqn})
        self.assertEqual(len(w['lvols']), 1)
        sb = self.r.syncup_cntlr(self.p, 'cn_b')
        wb = cn.wanted_objects(c, self.r.cn('cn_b').id, sb)
        self.assertEqual({k for k, x in wb.items() if x}, {'gates', 'subsystems'})
        self.r.remove_namespace(self.p, ns)
        s2 = self.r.syncup_cntlr(self.p, 'cn_a')
        rm = cn.removed_objects(c, cid, s, s2)
        self.assertEqual(rm['gates'], w['gates'])
        self.assertEqual(rm['mirrors'], set())
        everything = cn.removed_objects(c, cid, s, None)
        self.assertEqual(everything['ctrlrs'], w['ctrlrs'])

    def test_owner_of(self):
        c, cid, sp = self.r.cluster, self.r.cn('cn_a').id, self.p.id
        self.assertEqual(cn.owner_of(c, cid, 'gates', names.ns_gate(c, cid, sp, 9)), sp)
        self.assertIs(cn.owner_of(c, cid + 1, 'gates', names.ns_gate(c, cid, sp, 9)), False)
        self.assertIs(cn.owner_of(c, cid, 'mirrors', names.ns_gate(c, cid, sp, 9)), False)
        self.assertEqual(cn.owner_of(c, cid, 'stores', names.slice_store(c, sp, 4)), sp)
        self.assertIs(cn.owner_of(c, cid, 'stores', names.dn_store(c, 1)), False)
        self.assertEqual(cn.owner_of(c, cid, 'lvols', names.volume_alias(c, sp, 4, 7)), sp)
        self.assertIs(cn.owner_of(c, cid, 'lvols', names.side_alias(c, 1, sp, 4)), False)
        self.assertIsNone(cn.owner_of(c, cid, 'subsystems', 'x', {
            'model_number': 'dnv', 'serial_number': names.hex16(5)}))
        self.assertIs(cn.owner_of(c, cid, 'subsystems', 'x', {
            'model_number': 'dnv', 'serial_number': 'SPDK0001'}), False)

    def test_nqn_owners(self):
        a = {'sp': '01', 'cntlr': '02', 'pool': 'a',
             'subsystems': [{'nqn': 'n', 'serial': 'sa'}]}
        b = {'sp': '00', 'cntlr': '03', 'pool': 'b',
             'subsystems': [{'nqn': 'n', 'serial': 'sb'}]}
        self.assertIs(cn.nqn_owners([a, b], {})['n'], b)
        self.assertIs(cn.nqn_owners([a, b], {'n': {'serial_number': 'sa'}})['n'], a)


if __name__ == '__main__':
    unittest.main()
