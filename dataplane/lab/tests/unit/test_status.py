# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.status over stand-ins of the nodes' dnv_tgt: the pool-sound check wants
the DNs to admit the primary's host NQN of the pool's term (the fence they confirmed), and over
several slices each created volume's stripe as the record has it with its gates on it; the
end-of-case check of DN nodes whose agents share one dnv_tgt counts each node's own store as its
own; the gate predicates of a parked namespace, a level and a handover's released gate. No
socket, no SPDK."""

import os
import sys
import types
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names, pbconv  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
from dnvlab import status as lstatus  # noqa: E402


def record():
    r = model.Record(None, creation_epoch=1765000000)
    for i in range(3):
        r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
    r.add_cn('cn_a', 4430, '127.0.0.1')
    r.add_cn('cn_b', 4431, '127.0.0.1')
    return r


class _Client:
    def __init__(self, answers):
        self.answers = answers

    def call(self, method, params=None):
        return self.answers.get(method, [])

    def close(self):
        pass


class _World:
    def __init__(self, r, answers, shared=None):
        self.record, self.answers, self.c = r, answers, r.cluster
        if shared is not None:
            self.tgt_of = lambda n: shared.get(n, n)
            self.nodes_of = lambda proc: [d.name for d in r.dns
                                          if shared.get(d.name, d.name) == proc]

    def alive(self, name):
        return True

    def client(self, name, actor=None):
        return _Client(self.answers.get(name, {}))

    def dn_names(self):
        return [d.name for d in self.record.dns]

    def cn_names(self):
        return [c.name for c in self.record.cns]


class PoolSoundFence(unittest.TestCase):
    def test_the_dns_admit_the_terms_host(self):
        r = record()
        p = r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * sz.MiB)
        r.promote(p, 'cn_b')
        host = pbconv.primary_host_nqn(r, p)
        self.assertTrue(host.endswith(':' + names.hex16(p.term)))

        def answers(admit):
            out = {}
            for _s, _g, lg in r.legs(p):
                d = r.dn(lg.side.dn).name
                subs = out.setdefault(d, {}).setdefault('nvmf_get_subsystems', [])
                subs.append({'nqn': names.leg_nqn(r.cluster, p.id, lg.id),
                             'hosts': [{'nqn': admit}], 'allow_any_host': False})
            return out

        def dn_probs(admit):
            return [x for x in lstatus.pool_sound(_World(r, answers(admit)), p)
                    if x.startswith('dn')]
        self.assertEqual(dn_probs(host), [])
        # a host of the cntlr at another term, or the cntlr's NQN without a term: refused
        older = pbconv.cntlr_host_nqn(r.cluster, p.id, r.primary(p).id, p.term - 1)
        for bad in (older, names.cntlr_host_nqn(r.cluster, p.id, r.primary(p).id)):
            probs = dn_probs(bad)
            self.assertEqual(len(probs), len(r.legs(p)), probs)
            self.assertIn('want [%r]' % host, probs[0])


class NothingLeftShared(unittest.TestCase):
    def test_shared_dn_process(self):
        """Under --dn-shared every DN node lists the process's stores: another node's own store
        is that node's to check, not a leftover; a store of no node is."""
        r = record()
        stores = [{'name': names.dn_store(r.cluster, d.id), 'free_clusters': 10,
                   'total_data_clusters': 10} for d in r.dns]
        ans = {'bdev_lvol_get_lvstores': stores}
        everyone = {d.name: ans for d in r.dns}
        shared = {d.name: 'dn1' for d in r.dns}
        self.assertEqual(lstatus.nothing_left(_World(r, everyone, shared)), [])
        # without the shared process, each node's listing holds the others' stores
        probs = lstatus.nothing_left(_World(r, everyone))
        self.assertEqual(len(probs), 6, probs)
        self.assertIn('dn1: lvol store %s' % names.dn_store(r.cluster, r.dn('dn2').id), probs)
        # a store of no DN node of the World is a leftover on the shared process too
        extra = dict(ans, bdev_lvol_get_lvstores=stores + [{'name': 'dnv-0000000000000001-'
                                                                    '00000000000000ff'}])
        probs = lstatus.nothing_left(_World(r, {d.name: extra for d in r.dns}, shared))
        self.assertEqual(len(probs), 3, probs)
        # a DN store not all free is named on its own node only
        busy = [dict(stores[1], free_clusters=9)] + stores[:1] + stores[2:]
        probs = lstatus.nothing_left(_World(r, {d.name: {'bdev_lvol_get_lvstores': busy}
                                                for d in r.dns}, shared))
        self.assertEqual(probs, ['dn2: store %s has 9 of 10 clusters free' % stores[1]['name']])


class PoolSoundStripes(unittest.TestCase):
    """Over four slices: the stripe of every created volume on the primary, as the record has it,
    and the gates on it (only the stripe's rows are this test's)."""

    def setUp(self):
        r = self.r = record()
        p = self.p = r.create_pool('p1', ['cn_a', 'cn_b'], slices=4)
        v = self.v = r.add_volume(p, 'v1', 64 * sz.MiB)
        for s in p.slices:
            r.report(p, 'volume', v.id, s.id)
        ss = r.add_subsystem(p, hosts=[names.KERNEL_HOST_NQN])
        self.ns = r.add_namespace(p, ss, v)
        c, a = r.cluster, r.cn('cn_a').id
        self.stripe = names.stripe(c, a, p.id, v.id)
        self.members = [names.volume_alias(c, p.id, s.id, v.id) for s in p.slices]
        self.gate = names.gate_of(c, a, p.id, ss, self.ns)

    def answers(self, members=None, stripe=True, base=None):
        st = {'name': self.stripe, 'state': 'online', 'unit': self.p.stripe_unit,
              'size': self.v.size,
              'members': members or [{'index': i, 'bdev': b, 'state': 'present'}
                                     for i, b in enumerate(self.members)]}
        g = {'name': self.gate, 'state': 'active', 'mode': {'mode': 'pass'},
             'base': {'name': base or self.stripe}, 'num_blocks': self.v.size // 4096,
             'uuid': self.ns.uuid}
        return {'cn_a': {'dnv_stripe_get': [st] if stripe else [], 'dnv_gate_get': [g]}}

    def problems(self, answers):
        return [x for x in lstatus.pool_sound(_World(self.r, answers), self.p) if 'stripe' in x]

    def test_sound(self):
        self.assertEqual(self.problems(self.answers()), [])

    def test_a_closed_member(self):
        ms = [{'index': i, 'bdev': b, 'state': 'closed' if i == 2 else 'present'}
              for i, b in enumerate(self.members)]
        self.assertEqual(self.problems(self.answers(ms)),
                         ['cn_a: stripe of volume v1: member 2 (%s) closed' % self.members[2]])

    def test_missing_and_a_gate_elsewhere(self):
        self.assertEqual(sorted(self.problems(self.answers(stripe=False, base='elsewhere'))),
                         sorted(['cn_a: stripe of volume v1: missing',
                                 'cn_a: gate of namespace 1: base elsewhere, want the stripe %s'
                                 % self.stripe]))

    def test_a_stripe_not_online(self):
        ans = self.answers()
        ans['cn_a']['dnv_stripe_get'][0]['state'] = 'deleting'
        self.assertEqual(self.problems(ans), ['cn_a: stripe of volume v1: state deleting'])


class Gates(unittest.TestCase):
    def test_gate_problems_parked_and_no_clone(self):
        g = {'state': 'active', 'mode': {'mode': 'fail_all'}, 'queued': 0, 'lease': {}}
        self.assertEqual(lstatus.gate_problems(g, 'primary', parked=True), [])
        self.assertEqual(lstatus.gate_problems(g, 'primary'), ['mode fail_all, want pass'])
        g2 = dict(g, mode={'mode': 'fail_writes'})
        self.assertEqual(lstatus.gate_problems(g2, 'primary', 'no_clone'), [])
        self.assertEqual(lstatus.gate_problems(g2, 'primary', 'readonly', parked=True),
                         ['mode fail_writes, want fail_all'])

    def test_gate_released_on_a_standby(self):
        # a handover's released gate: suspended with its base closed in fail_all until the
        # HOLD's deadline, then no_base; the HOLD's suspend before the FLIP (mode pass), a
        # gate with its base open or IO queued, are not released
        nb = {'state': 'no_base', 'mode': {'mode': 'pass'}, 'base': None}
        rel = {'state': 'suspended', 'mode': {'mode': 'fail_all'}, 'base': None, 'queued': 0,
               'closed_base': {'name': 'x'}}
        self.assertTrue(lstatus.gate_released(nb))
        self.assertTrue(lstatus.gate_released(rel))
        self.assertEqual(lstatus.gate_problems(rel, 'standby'), [])
        self.assertFalse(lstatus.gate_released(dict(rel, mode={'mode': 'pass'})))
        self.assertFalse(lstatus.gate_released(dict(rel, queued=2)))
        self.assertFalse(lstatus.gate_released(dict(rel, state='held', base={'name': 'x'})))
        self.assertFalse(lstatus.gate_released(None))
        self.assertEqual(lstatus.gate_problems(dict(rel, mode={'mode': 'pass'}), 'standby'),
                         ['state suspended (mode pass), want no_base'])


if __name__ == '__main__':
    unittest.main()
