# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows_m5's pure helpers: the parameter subset check of a standby's RPCs,
call order checks, the stale-stack order, an unload's retries, the teardown ladder's
expected sets (against the Go CN agent's ladder, agent/cnagent/levels.go and gates.go) and
their comparison. The agreement of the suite's cases with the flows is in test_flows.py. No
socket, no SPDK."""

import errno
import os
import re
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import flows, flows_m5 as f5, model, pbconv  # noqa: E402

# The CN agent's layers of a primary per level (agent/cnagent/levels.go layersOf; a standby
# holds the subsystem and the namespaces of its level alone) and an attached gate's mode
# (gates.go gateModeOf)
_ALL = {'subsystem', 'namespaces', 'legs', 'mirrors', 'concats', 'stores', 'bases', 'optimized'}
LAYERS = {
    'SP_LEVEL_READWRITE': _ALL | {'hydrate'},
    'SP_LEVEL_READONLY': _ALL | {'hydrate'},
    'SP_LEVEL_NO_CLONE': _ALL,
    'SP_LEVEL_NO_STORE': {'subsystem', 'namespaces', 'legs', 'mirrors'},
    'SP_LEVEL_NO_MIRROR': {'subsystem', 'namespaces', 'legs'},
    'SP_LEVEL_NO_MIGRATION': {'subsystem', 'namespaces', 'legs'},
    'SP_LEVEL_NO_SIDE': {'subsystem', 'namespaces'},
    'SP_LEVEL_DISABLE': set(),
}
GATE_MODES = {'SP_LEVEL_READWRITE': 'pass', 'SP_LEVEL_READONLY': 'fail_writes',
              'SP_LEVEL_NO_CLONE': 'fail_writes'}
GO_SOURCES = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..', '..',
                          'agent', 'cnagent')


def layers_of(primary, level):
    lay = LAYERS[pbconv.enum_name('SpLevel', pbconv.level_value(level))]
    return lay if primary else lay & {'subsystem', 'namespaces'}


class Helpers(unittest.TestCase):
    def test_subset_problems(self):
        have = {'nqn': 'q', 'namespace': {'bdev_name': 'g', 'nsid': 1, 'uuid': 'u'}, 'x': 1}
        self.assertEqual(f5.subset_problems(have, {'nqn': 'q', 'namespace': {'nsid': 1}}), [])
        self.assertEqual(f5.subset_problems(have, {'namespace': {'nsid': 2}}, 'add_ns '),
                         ['add_ns namespace.nsid 1, want 2'])
        self.assertEqual(f5.subset_problems(None, {'a': 1}), ['a None, want 1'])
        # an omitted key takes the RPC's default; a key sent is compared as sent
        dflt = f5.RPC_DEFAULTS['nvmf_create_subsystem']
        self.assertEqual(f5.subset_problems({'nqn': 'q'}, {'allow_any_host': False}, '',
                                            dflt), [])
        self.assertEqual(f5.subset_problems({'allow_any_host': True},
                                            {'allow_any_host': False}, 'c ', dflt),
                         ['c allow_any_host True, want False'])
        self.assertEqual(f5.subset_problems({'allow_any_host': None},
                                            {'allow_any_host': False}, '', dflt),
                         ['allow_any_host None, want False'])
        self.assertEqual(f5.subset_problems({}, {'allow_any_host': False}),
                         ['allow_any_host None, want False'])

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
        """The expected sets agree with the CN agent's layers per level (LAYERS: levels.go's
        layersOf) and its gates' modes (GATE_MODES: gates.go's gateModeOf)."""
        for level in model.LEVELS:
            e = f5.ladder_expect(level)
            lay = layers_of(True, level)
            self.assertEqual(e['primary']['subsystem'], 'subsystem' in lay, level)
            self.assertEqual(e['primary']['ctrlrs'] > 0, 'legs' in lay, level)
            self.assertEqual(e['primary']['mirrors'] > 0, 'mirrors' in lay, level)
            self.assertEqual(e['primary']['concats'] > 0, 'concats' in lay, level)
            self.assertEqual(e['primary']['stores'] > 0, 'stores' in lay, level)
            self.assertEqual(e['primary']['gate'] == 'active', 'bases' in lay, level)
            self.assertEqual(e['primary']['listener'] == 'optimized', 'optimized' in lay, level)
            sp = pbconv.enum_name('SpLevel', pbconv.level_value(level))
            self.assertEqual(e['primary']['gate_mode'], GATE_MODES.get(sp), level)
            self.assertEqual(e['primary']['gate_mode'], flows.gate_mode_of(level), level)
            self.assertEqual(e['standby']['subsystem'], 'subsystem' in layers_of(False, level),
                             level)

    def test_the_ladder_is_the_go_agents(self):
        """LAYERS and GATE_MODES are levels.go's and gates.go's (a check of the repository's
        sources, skipped where they are not)."""
        levels = os.path.join(GO_SOURCES, 'levels.go')
        if not os.path.isfile(levels):
            self.skipTest('no Go sources beside the lab')
        with open(levels) as f:
            src = f.read()
        body = src[src.index('func layersOf('):]
        body = body[:body.index('\n}\n')]
        go_name = {'subsystem': 'layerSubsystem', 'namespaces': 'layerNamespaces',
                   'legs': 'layerLegs', 'mirrors': 'layerMirrors', 'concats': 'layerConcats',
                   'stores': 'layerStores', 'bases': 'layerBases', 'optimized': 'layerOptimized',
                   'hydrate': 'layerHydrate'}
        cases = re.findall(r'case ([^:]+):\n\t\tl = ([^\n]+)', body)
        self.assertEqual(len(cases), 5, cases)
        all_go = re.search(r'all := ([^\n]+(?:\n\t\t[^\n]+)*)', body).group(1)
        seen = set()
        for levels_text, expr in cases:
            want = set()
            for term in re.findall(r'\w+', expr):
                if term == 'all':
                    want |= {k for k, v in go_name.items() if v in all_go}
                elif term in go_name.values():
                    want.add(next(k for k, v in go_name.items() if v == term))
            for lv in re.findall(r'SP_LEVEL_\w+', levels_text):
                self.assertEqual(LAYERS[lv], want, lv)
                seen.add(lv)
        self.assertEqual(seen | {'SP_LEVEL_DISABLE'}, set(LAYERS))
        with open(os.path.join(GO_SOURCES, 'gates.go')) as f:
            gates = f.read()
        body = gates[gates.index('func gateModeOf('):]
        body = body[:body.index('\n}\n')]
        modes = {'tgt.GateModePass': 'pass', 'tgt.GateModeFailWrites': 'fail_writes'}
        got = {}
        for levels_text, ret in re.findall(r'case ([^:]+):\n\t\treturn ([\w.]+)', body):
            for lv in re.findall(r'SP_LEVEL_\w+', levels_text):
                got[lv] = modes[ret]
        self.assertEqual(got, GATE_MODES)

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
