# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows_m5's pure helpers: the parameter subset check of a standby's RPCs,
call order checks, the stale-stack order, an unload's retries, the teardown ladder's
expected sets (against the Go CN agent's ladder, agent/cnagent/levels.go and gates.go) and
their comparison, and takeover (d)'s checks of the cut CN (its legs' source address, the reads
through its gate). The agreement of the suite's cases with the flows is in test_flows.py. No
socket, no SPDK."""

import errno
import os
import re
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import flows, flows_m5 as f5, hazard, model, pbconv  # noqa: E402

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


def ctrlr_entry(name, *hosts):
    """A bdev_nvme_get_controllers entry of controller name, one path per item of hosts (its
    "host" object, or None for a path that lists none), as SPDK writes it."""
    paths = []
    for i, h in enumerate(hosts):
        x = {'state': 'enabled', 'cntlid': i + 1,
             'trid': {'trtype': 'TCP', 'adrfam': 'IPv4', 'traddr': '127.0.0.21',
                      'trsvcid': '4421', 'subnqn': 'nqn.leg'}}
        if h is not None:
            x['host'] = h
        paths.append(x)
    return {'name': name, 'ctrlrs': paths}


def host_obj(addr):
    return {'nqn': 'nqn.host', 'addr': addr, 'svcid': '', 'no_shn_notification': False}


class TakeoverCutSources(unittest.TestCase):
    """takeover (d): each leg controller of a pool on the cut CN leaves from its address."""

    ADDR = '127.0.0.11'

    def test_all_good(self):
        entries = {'l1': ctrlr_entry('l1', host_obj(self.ADDR)),
                   'l2': ctrlr_entry('l2', host_obj(self.ADDR), host_obj(self.ADDR)),
                   'other': ctrlr_entry('other', host_obj(''))}
        self.assertEqual(f5.source_problems(entries, ['l1', 'l2'], self.ADDR), [])
        self.assertEqual(f5.source_problems(entries, [], self.ADDR), [])

    def test_a_missing_controller(self):
        entries = {'l1': ctrlr_entry('l1', host_obj(self.ADDR))}
        p = f5.source_problems(entries, ['l1', 'l2'], self.ADDR)
        self.assertEqual(len(p), 1)
        self.assertIn('l2', p[0])
        self.assertIn('not listed', p[0])
        self.assertEqual(len(f5.source_problems(None, ['l1'], self.ADDR)), 1)

    def test_a_path_from_another_address(self):
        # the agent started without the setting: SPDK lists an empty source address
        entries = {'l1': ctrlr_entry('l1', host_obj(self.ADDR), host_obj('127.0.0.1')),
                   'l2': ctrlr_entry('l2', host_obj(''))}
        p = f5.source_problems(entries, ['l1', 'l2'], self.ADDR)
        self.assertEqual(len(p), 2)
        self.assertIn('l1 path 1', p[0])
        self.assertIn("'127.0.0.1'", p[0])
        self.assertIn('l2 path 0', p[1])
        self.assertIn("''", p[1])

    def test_a_path_with_no_host(self):
        entries = {'l1': ctrlr_entry('l1', None)}
        p = f5.source_problems(entries, ['l1'], self.ADDR)
        self.assertEqual(len(p), 1)
        self.assertIn('None', p[0])

    def test_a_controller_with_no_path(self):
        p = f5.source_problems({'l1': ctrlr_entry('l1')}, ['l1'], self.ADDR)
        self.assertEqual(len(p), 1)
        self.assertIn('no path', p[0])


def ok_read(start, end=None):
    return hazard.read_record(start, start + 0.01 if end is None else end,
                              {'status': 'success', 'runs': [[0, 1, 0]]})


def failed_read(start, sct=3, sc=2, end=None):
    return hazard.read_record(start, start + 0.01 if end is None else end,
                              {'status': 'failed', 'nvme_sct': sct, 'nvme_sc': sc})


class TakeoverCutReads(unittest.TestCase):
    """takeover (d): the reads through the cut CN's gate, judged around the cut (t 100), the
    bound (9 s after it) and the new primary's opening (t 115)."""

    T_CUT, T_OPEN, BOUND = 100.0, 115.0, 9.0

    def judge(self, reads, t_open=T_OPEN):
        return f5.cut_read_problems(reads, self.T_CUT, t_open, self.BOUND)

    def clean(self):
        """Successes before the cut; reads held across it that end in a path status; path
        statuses from the bound on, before and after the opening."""
        return [ok_read(98.0), ok_read(98.5), ok_read(99.0), ok_read(99.5, 100.5),
                failed_read(100.6, sc=0x02, end=106.0), failed_read(106.1, end=106.2),
                failed_read(109.5), failed_read(112.0), failed_read(116.0), failed_read(117.0)]

    def test_a_clean_run(self):
        self.assertEqual(self.judge(self.clean()), [])

    def test_too_few_reads_before_the_cut(self):
        # the read that ends after the cut does not count, nor does one that failed
        reads = [ok_read(98.0), failed_read(98.5), ok_read(99.9, 100.2)] + self.clean()[4:]
        p = self.judge(reads)
        self.assertEqual(len(p), 1)
        self.assertIn('1 read', p[0])
        self.assertIn('before the cut', p[0])

    def test_a_late_read_that_succeeded(self):
        reads = self.clean() + [ok_read(110.0)]
        p = self.judge(reads)
        self.assertEqual(len(p), 1)
        self.assertIn('10.000 s after the cut', p[0])
        self.assertIn('zeros', p[0])

    def test_a_late_read_with_another_status_type(self):
        reads = self.clean() + [failed_read(111.0, sct=0, sc=6)]
        p = self.judge(reads)
        self.assertEqual(len(p), 1)
        self.assertIn('0/0x06', p[0])

    def test_a_late_read_that_timed_out(self):
        reads = self.clean() + [hazard.read_record(111.0, 141.0, {'status': 'timeout'}),
                                hazard.read_record(141.1, 141.2, None, error='EOFError: x')]
        p = self.judge(reads)
        self.assertEqual(len(p), 2)
        self.assertIn('timeout', p[0])
        self.assertIn('error', p[1])

    def test_a_success_after_the_opening(self):
        reads = self.clean() + [ok_read(118.0)]
        p = self.judge(reads)
        # late after the cut and after the opening: both rules name it
        self.assertEqual(len(p), 2)
        self.assertTrue(any('after the new primary opened' in x for x in p), p)
        # a read held across the bound that ends in a success is judged by its start alone
        self.assertEqual(self.judge(self.clean() + [ok_read(108.0, 108.5)]), [])

    def test_no_read_after_the_opening(self):
        reads = [x for x in self.clean() if x['start'] <= self.T_OPEN]
        p = self.judge(reads)
        self.assertEqual(len(p), 1)
        self.assertIn('no read started after the new primary opened', p[0])

    def test_the_new_primary_never_opened(self):
        p = self.judge(self.clean(), t_open=None)
        self.assertEqual(len(p), 1)
        self.assertIn('never turned optimized', p[0])

    def test_the_record(self):
        # a timeout and an RPC with no answer, even before the cut, are no failure: the first
        # failure is the first read of kind failed
        reads = ([ok_read(98.0), hazard.read_record(98.5, 99.0, {'status': 'timeout'}),
                  hazard.read_record(99.1, 99.2, None, error='EOFError: x')]
                 + self.clean()[1:])
        self.assertEqual(f5._cut_reads_record(reads, self.T_CUT),
                         {'reads': {'zeros': 4, 'timeout': 1, 'error': 1, 'failed': 6},
                          'last_ok_end_s': 0.5, 'first_failed_start_s': 0.6})
        self.assertEqual(f5._cut_reads_record([ok_read(98.0)], self.T_CUT),
                         {'reads': {'zeros': 1}, 'last_ok_end_s': -1.99,
                          'first_failed_start_s': None})
        self.assertEqual(f5._cut_reads_record([], self.T_CUT),
                         {'reads': {}, 'last_ok_end_s': None, 'first_failed_start_s': None})


if __name__ == '__main__':
    unittest.main()
