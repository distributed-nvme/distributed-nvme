# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.faults' pure parts: the nftables rules and commands (the Firewall over a
recording runner) and the counts a listing shows, the bdev RPCs' parameters, the worker's
timeline and the agents' (their log records read as events and calls), the machines' faults
and the wrap file over a stand-in World, the hold of a CN agent at an event, and faults_m6's
wrap file and DN restart. No process, no nft."""

import os
import subprocess
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import json  # noqa: E402
import tempfile  # noqa: E402
import types  # noqa: E402
from unittest import mock  # noqa: E402

from dnvlab import faults, faults_m6, model, names, world  # noqa: E402


class Rec:
    """A recording runner: every command answers rc 0, but those whose text starts with a key
    of rcs, which answer that rc."""

    def __init__(self, rcs=None):
        self.argv = []
        self.rcs = dict(rcs or {})

    def __call__(self, argv, check_rc=True):
        self.argv.append((list(argv), check_rc))
        rc = next((v for k, v in self.rcs.items() if argv[1].startswith(k)), 0)
        return subprocess.CompletedProcess(argv, rc, 'Error: rc %d' % rc if rc else '')


# What `nft list table inet dnvtest` prints for a Firewall that dropped the listener at
# 127.0.0.11:4420 and the pairs of 127.0.0.11 with ports 4421 and 4422: a counting rule is
# listed with its counter's packets and bytes in the counter's place.
LISTING = ('table inet dnvtest {\n'
           '\tchain input {\n'
           '\t\ttype filter hook input priority filter - 10; policy accept;\n'
           '\t\tip daddr 127.0.0.11 tcp dport 4420 drop\n'
           '\t\tip saddr 127.0.0.11 tcp sport 4420 drop\n'
           '\t\tip saddr 127.0.0.11 tcp dport 4421 counter packets 37 bytes 2220 drop\n'
           '\t\tip daddr 127.0.0.11 tcp sport 4421 counter packets 0 bytes 0 drop\n'
           '\t\tip saddr 127.0.0.11 tcp dport 4422 counter packets 5 bytes 300 drop\n'
           '\t\tip daddr 127.0.0.11 tcp sport 4422 counter packets 12 bytes 7448 drop\n'
           '\t}\n'
           '}\n')


class Rules(unittest.TestCase):
    def test_port_and_pair_rules(self):
        self.assertEqual(faults.port_rules(4420), ['tcp dport 4420 drop', 'tcp sport 4420 drop'])
        # the pair rules count, so that a case tells a rule that matched from one that did not
        self.assertEqual(faults.pair_rules('127.0.0.11', '4421'),
                         ['ip saddr 127.0.0.11 tcp dport 4421 counter drop',
                          'ip daddr 127.0.0.11 tcp sport 4421 counter drop'])
        for bad in ('127.0.0', 'localhost', '127.0.0.256', '1.2.3.4; flush ruleset'):
            with self.assertRaises(ValueError):
                faults.pair_rules(bad, 4421)
            with self.assertRaises(ValueError):
                faults.listener_rules(bad, 4430)
        # the listener at an address and port, not every user of the port on the VM
        self.assertEqual(faults.listener_rules('127.0.0.12', '4430'),
                         ['ip daddr 127.0.0.12 tcp dport 4430 drop',
                          'ip saddr 127.0.0.12 tcp sport 4430 drop'])

    def test_rule_hits(self):
        out, back = faults.pair_rules('127.0.0.11', 4421)
        # a counting rule with packets, and one with none
        self.assertEqual(faults.rule_hits(LISTING, out), 37)
        self.assertEqual(faults.rule_hits(LISTING, back), 0)
        self.assertEqual([faults.rule_hits(LISTING, r)
                          for r in faults.pair_rules('127.0.0.11', 4422)], [5, 12])
        # a counting rule the listing does not hold (another address, another port)
        self.assertIsNone(faults.rule_hits(LISTING, faults.pair_rules('127.0.0.12', 4421)[0]))
        self.assertIsNone(faults.rule_hits(LISTING, faults.pair_rules('127.0.0.11', 4423)[1]))
        # a rule with no counter, listed or not
        for r in faults.listener_rules('127.0.0.11', 4420) + faults.port_rules(4420):
            self.assertIsNone(faults.rule_hits(LISTING, r))
        # no listing (no table)
        self.assertIsNone(faults.rule_hits('', out))
        self.assertIsNone(faults.rule_hits(None, out))
        # a listing with handles (nft -a) and a rule listed twice: the packets of both lines
        twice = LISTING.replace('counter packets 37 bytes 2220 drop',
                                'counter packets 37 bytes 2220 drop # handle 4')
        twice = twice.replace('\t}\n}', '\t\t%s # handle 9\n\t}\n}'
                              % out.replace('counter', 'counter packets 3 bytes 180'))
        self.assertEqual(faults.rule_hits(twice, out), 40)
        # the listed form of the rule only: a rule that is a prefix of a listed one is not it
        self.assertIsNone(faults.rule_hits(LISTING, 'ip saddr 127.0.0.11 tcp dport 4421 counter'))

    def test_commands(self):
        self.assertEqual(faults.setup_cmds()[0], ['nft', 'add table inet dnvtest'])
        self.assertIn('type filter hook input priority -10', faults.setup_cmds()[1][1])
        self.assertEqual(faults.rule_cmd('tcp dport 1 drop'),
                         ['nft', 'add rule inet dnvtest input tcp dport 1 drop'])
        self.assertEqual(faults.delete_cmd(), ['nft', 'delete table inet dnvtest'])

    def test_firewall(self):
        rec = Rec()
        fw = faults.Firewall(run=rec)
        fw.drop_port(4420)
        fw.drop_pair('127.0.0.11', 4421)
        cmds = [a[1] for a, _ in rec.argv]
        # the table and chain once, then the four rules
        self.assertEqual(cmds[0], 'add table inet dnvtest')
        self.assertTrue(cmds[1].startswith('add chain inet dnvtest input'))
        self.assertEqual(len([c for c in cmds if c.startswith('add rule')]), 4)
        self.assertEqual(len(fw.rules), 4)
        n = len(rec.argv)
        self.assertEqual(fw.restore(), [])
        self.assertEqual(rec.argv[n], (['nft', 'delete table inet dnvtest'], False))
        self.assertEqual(fw.rules, [])
        fw.drop_listener('127.0.0.12', 4430)    # the table is made again after a restore
        self.assertEqual(rec.argv[n + 1][0][1], 'add table inet dnvtest')
        self.assertEqual(fw.rules[-1], 'ip saddr 127.0.0.12 tcp sport 4430 drop')

    def test_firewall_hits(self):
        rec = Rec()
        listings = []

        def run(argv, check_rc=True):
            r = rec(argv, check_rc)
            if argv[1].startswith('list table'):
                return subprocess.CompletedProcess(argv, 0, listings.pop(0))
            return r
        fw = faults.Firewall(run=run)
        # no counting rule: nothing, and no listing
        self.assertEqual(fw.hits(), {})
        fw.drop_listener('127.0.0.11', 4420)
        self.assertEqual(fw.hits(), {})
        self.assertFalse([a for a, _ in rec.argv if a[1].startswith('list table')])
        fw.drop_pair('127.0.0.11', 4421)
        fw.drop_pair('127.0.0.11', 4422)
        fw.drop_pair('127.0.0.11', 4423)
        n = len(rec.argv)
        listings.append(LISTING)
        hits = fw.hits()
        # one listing for every rule, the table's own
        self.assertEqual(rec.argv[n:], [(['nft', 'list table inet dnvtest'], False)])
        p21, p22, p23 = (faults.pair_rules('127.0.0.11', p) for p in (4421, 4422, 4423))
        # every counting rule, and no other: the listener's rules do not count
        self.assertEqual(hits, {p21[0]: 37, p21[1]: 0, p22[0]: 5, p22[1]: 12,
                                p23[0]: None, p23[1]: None})
        # a table that is not there: every counting rule unlisted
        rec2 = Rec({'list table': 1})
        fw2 = faults.Firewall(run=rec2)
        fw2.drop_pair('127.0.0.11', 4421)
        self.assertEqual(fw2.hits(), {p21[0]: None, p21[1]: None})

    def test_restore_failure_reported(self):
        # no table yet (the first restore of for_world): the failed delete is no problem
        rec = Rec({'delete table': 1, 'list table': 1})
        fw = faults.Firewall(run=rec)
        self.assertEqual(fw.restore(), [])
        # a table this Firewall made, still listed after a failed delete: a problem, and the
        # rules are kept for the next restore (World.close)
        rec = Rec({'delete table': 1})
        fw = faults.Firewall(run=rec)
        fw.drop_port(4430)
        probs = fw.restore()
        self.assertEqual(len(probs), 1)
        self.assertIn('still there with 2 rules', probs[0])
        self.assertIn('tcp dport 4430 drop', probs[0])
        self.assertEqual(rec.argv[-1][0], ['nft', 'list table inet dnvtest'])
        self.assertEqual(len(fw.rules), 2)
        # the delete failed but the table is gone: restored
        rec.rcs['list table'] = 1
        self.assertEqual(fw.restore(), [])
        self.assertEqual(fw.rules, [])


class BdevParams(unittest.TestCase):
    def test_error(self):
        self.assertEqual(faults.error_create_params('dnv-x/d4-1-2'), {'base_name': 'dnv-x/d4-1-2'})
        self.assertEqual(faults.error_bdev_name('b'), 'EE_b')
        self.assertEqual(faults.error_inject_params('EE_b', 'write', 'failure', 2),
                         {'name': 'EE_b', 'io_type': 'write', 'error_type': 'failure', 'num': 2})
        p = faults.error_inject_params('EE_b', 'all', 'failure', 1, nvme_sct=0, nvme_sc=6)
        self.assertEqual((p['nvme_sct'], p['nvme_sc']), (0, 6))
        with self.assertRaises(ValueError):
            faults.error_inject_params('EE_b', 'writes')
        with self.assertRaises(ValueError):
            faults.error_inject_params('EE_b', 'write', 'stuck')

    def test_delay_and_passthru(self):
        p = faults.delay_create_params('base', 'labdelay-1', read_us=10, write_us=2000)
        self.assertEqual((p['avg_write_latency'], p['p99_write_latency'], p['avg_read_latency']),
                         (2000, 2000, 10))
        self.assertEqual(faults.delay_update_params('d', 'p99_write', 5),
                         {'delay_bdev_name': 'd', 'latency_type': 'p99_write', 'latency_us': 5})
        with self.assertRaises(ValueError):
            faults.delay_update_params('d', 'write', 5)
        self.assertEqual(faults.passthru_params('leg'), {'base_bdev_name': 'leg',
                                                         'name': faults.HOLD_BDEV})


class Timeline(unittest.TestCase):
    def test_event(self):
        class W:
            pass
        w = W()
        t = faults.event(w, 'fault', mono=12.5, kind='kill', node='cn_a')
        self.assertEqual(t, 12.5)
        faults.event(w, 'promote', term=2)
        self.assertEqual([e['event'] for e in w.worker_timeline], ['fault', 'promote'])
        self.assertEqual(w.worker_timeline[0]['node'], 'cn_a')
        self.assertIs(faults.timeline(w), w.worker_timeline)

    def test_stop_registers_a_cont(self):
        """A SIGSTOP registers a SIGCONT for w.close() (run before the earlier cleanups); a
        process gone by then is no close problem."""
        class W:
            def __init__(self):
                self.calls, self.closers = [], []

            def pause(self, name):
                self.calls.append(('pause', name))

            def resume(self, name):
                self.calls.append(('resume', name))
                raise ProcessLookupError(name)

            def on_close(self, fn, desc=None):
                self.closers.append((fn, desc))
        w = W()
        faults.stop(w, 'cn_a')
        self.assertEqual(w.calls, [('pause', 'cn_a')])
        self.assertEqual([d for _, d in w.closers], ['SIGCONT cn_a'])
        self.assertEqual(w.closers[0][0](), [])
        self.assertEqual(w.calls[-1], ('resume', 'cn_a'))


class HoldBdev(unittest.TestCase):
    def test_hold_bdev_call_and_event(self):
        """The hand-made passthru: one bdev_passthru_create on the node (actor test) and a
        timeline event naming its bdev (under a keyword other than the event's own name, which
        a keyword name= would collide with: a TypeError)."""
        class C:
            def __init__(self, log):
                self.log = log

            def call(self, method, params):
                self.log.append((method, params))
                return True

            def close(self):
                pass

        class W:
            def __init__(self):
                self.log, self.actors = [], []

            def client(self, node, actor=None):
                self.actors.append((node, actor))
                return C(self.log)
        w = W()
        self.assertEqual(faults.hold_bdev(w, 'cn_a', 'leg0n1'), faults.HOLD_BDEV)
        self.assertEqual(w.log, [('bdev_passthru_create',
                                  {'base_bdev_name': 'leg0n1', 'name': 'labhold'})])
        e = w.worker_timeline[-1]
        self.assertEqual((e['event'], e['node'], e['base'], e['bdev']),
                         ('hold_bdev', 'cn_a', 'leg0n1', 'labhold'))


class KernelConns(unittest.TestCase):
    SS = ('0      0      127.0.0.1:43210     127.0.0.1:4420\n'
          '0      0      127.0.0.1:43211     127.0.0.1:4420 \n'
          '0      0      127.0.0.1:50000     127.0.0.1:4420 users:(("reactor_7",pid=9,fd=40))\n'
          '0      0      127.0.0.1:4420      127.0.0.1:43210 users:(("reactor_0",pid=7,fd=31))\n'
          '0      0      127.0.0.1:43212     127.0.0.1:4430\n'
          '0      0      127.0.0.12:43213    127.0.0.11:4420\n')

    def test_kernel_socket_ports(self):
        """Only sockets no process owns (the kernel's NVMe/TCP queues), to exactly addr:port."""
        self.assertEqual(faults.kernel_socket_ports(self.SS, '127.0.0.1', 4420), [43210, 43211])
        self.assertEqual(faults.kernel_socket_ports(self.SS, '127.0.0.11', '4420'), [43213])
        self.assertEqual(faults.kernel_socket_ports('', '127.0.0.1', 4420), [])
        self.assertEqual(faults.kernel_sockets(self.SS, '127.0.0.11', 4420),
                         [('127.0.0.12', 43213)])

    def test_process_sockets(self):
        """Only the sockets of that process, to exactly addr:port."""
        ss = self.SS + ('0      0      127.0.0.1:50001     127.0.0.11:4420 '
                        'users:(("reactor_7",pid=9,fd=41))\n'
                        '0      0      127.0.0.1:50002     127.0.0.11:4420 '
                        'users:(("reactor_1",pid=99,fd=41))\n')
        self.assertEqual(faults.process_sockets(ss, '127.0.0.11', 4420, 9),
                         [('127.0.0.1', 50001)])
        self.assertEqual(faults.process_sockets(ss, '127.0.0.1', '4420', '9'),
                         [('127.0.0.1', 50000)])
        self.assertEqual(faults.process_sockets(ss, '127.0.0.11', 4420, 7), [])
        self.assertEqual(faults.process_sockets(ss, '127.0.0.1', 4430, 9), [])
        self.assertEqual(faults.process_sockets('', '127.0.0.1', 4420, 9), [])

    def test_kill_cmd(self):
        self.assertEqual(faults.kill_cmd('127.0.0.1', 4420, 43210),
                         ['ss', '-K', '-t', '-n', 'state', 'established',
                          'src', '127.0.0.1:43210', 'dst', '127.0.0.1:4420'])
        self.assertEqual(faults.kill_cmd('127.0.0.11', 4420, 5, '127.0.0.12')[7], '127.0.0.12:5')
        self.assertEqual(faults.kill_cmd('127.0.0.11', 4420, 5, '127.0.0.1', 'syn-sent')[4:6],
                         ['state', 'syn-sent'])

    def test_reset_kernel_conns(self):
        class Res:
            def __init__(self, out=''):
                self.out = out

        class KH:
            def __init__(self, outs):
                self.outs, self.cmds = list(outs), []

            def run(self, cmd, **kw):
                self.cmds.append(cmd)
                return Res(self.outs.pop(0) if cmd[1] != '-K' else '')
        kh = KH([KernelConns.SS, ''])
        r = faults.reset_kernel_conns(kh, '127.0.0.1', 4420)
        self.assertEqual(r['ports'], [43210, 43211])
        self.assertEqual([c[1] for c in kh.cmds], ['-t', '-K', '-K', '-t'])
        self.assertEqual(kh.cmds[1][-4:], ['src', '127.0.0.1:43210', 'dst', '127.0.0.1:4420'])
        with self.assertRaises(faults.TestFail):
            faults.reset_kernel_conns(KH(['']), '127.0.0.1', 4420)
        with self.assertRaises(faults.TestFail):            # one is still there afterwards
            faults.reset_kernel_conns(KH([KernelConns.SS, KernelConns.SS]), '127.0.0.1', 4420)


class AgentLog(unittest.TestCase):
    """The agents' log records (World.agent_records) as timeline events and calls."""

    RECS = [
        {'time': '2026-12-19T19:00:01.250000000Z', 'level': 'INFO', 'msg': 'cn timeline',
         'event': 'frozen', 'sp_id': '0000000000000001', 'cntlr_id': 3, 'term': 2,
         'pairs': 'a'},
        {'time': '2026-12-19T11:00:02-08:00', 'level': 'INFO', 'msg': 'cn timeline',
         'event': 'detaching', 'sp_id': '0000000000000002', 'cntlr_id': 4, 'term': 1},
        {'time': '2026-12-19T19:00:03Z', 'level': 'INFO', 'msg': 'tgt rpc',
         'method': 'dnv_mirror_freeze', 'params': {'name': 'm'}, 'duration_ms': 4},
        {'time': '2026-12-19T19:00:04Z', 'level': 'INFO', 'msg': 'tgt rpc',
         'method': 'bdev_lvol_delete', 'params': {'name': 'l'}, 'duration_ms': 9,
         'error': 'bdev_lvol_delete: Device or resource busy (code -16)'},
        {'time': 'not a time', 'msg': 'cn timeline', 'event': 'x'},
        {'msg': 'cn other'},
    ]

    def test_record_wall(self):
        self.assertAlmostEqual(faults.record_wall(self.RECS[0]), 1797706801.25)
        self.assertAlmostEqual(faults.record_wall(self.RECS[1]), 1797706802.0)
        self.assertIsNone(faults.record_wall(self.RECS[4]))
        self.assertIsNone(faults.record_wall({}))

    def test_timeline_events(self):
        evs = faults.timeline_events(self.RECS, offset=1797706800.0)
        self.assertEqual([e['event'] for e in evs], ['frozen', 'detaching'])
        e = evs[0]
        self.assertEqual((e['sp'], e['cntlr'], e['term'], e['pairs'], e['actor']),
                         ('0000000000000001', 3, 2, 'a', 'agent'))
        self.assertAlmostEqual(e['mono'], 1.25)
        self.assertNotIn('msg', e)

    def test_error_of(self):
        self.assertEqual(faults.error_of('m: busy (code -16)'), {'message': 'm: busy (code -16)',
                                                                 'code': -16})
        self.assertIsNone(faults.error_of('m: did not answer (it may have applied): EOF')['code'])

    def test_agent_events_and_rpcs(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'agent-cn_a.log')
            with open(path, 'w') as f:
                f.write('==== start\n')
                for rec in self.RECS:
                    f.write(json.dumps(rec) + '\n')
            w = types.SimpleNamespace(
                agent_log_path=lambda n: path,
                agent_records=lambda n, since=0: world.log_records(open(path).read()[since:]))
            self.assertEqual([e['event'] for e in faults.agent_events(w, 'cn_a', sp=2)],
                             ['detaching'])
            self.assertEqual([e['event'] for e in faults.agent_events(w, 'cn_a',
                                                                       sp='0000000000000001')],
                             ['frozen'])
            calls = faults.agent_rpcs(w, 'cn_a')
            self.assertEqual([x['method'] for x in calls], ['dnv_mirror_freeze',
                                                            'bdev_lvol_delete'])
            self.assertEqual(calls[1]['error']['code'], -16)
            self.assertNotIn('error', calls[0])
            self.assertEqual(faults.agent_rpcs(w, 'cn_a', methods=['bdev_lvol_delete'])[0]['ms'],
                             9)
            # a mark range: the records written before the third
            until = open(path).read().index('"method": "dnv_mirror_freeze"')
            until = open(path).read().rindex('\n', 0, until) + 1
            self.assertEqual(faults.agent_rpcs(w, 'cn_a', 0, until=until), [])
            self.assertEqual(len(faults.agent_rpcs(w, 'cn_a', until, until=None)), 2)


class Machines(unittest.TestCase):
    """kill, stop, cont and restart act on a node's machine (its agents and its dnv_tgt)."""

    class W:
        def __init__(self):
            self.calls, self.closers = [], []
            self.alive = {'dn1': True, 'dn2': False}

        def tgt_of(self, name):
            return 'dn1'

        def nodes_of(self, proc):
            return ['dn1', 'dn2']

        def agent_alive(self, n):
            return self.alive[n]

        def __getattr__(self, name):
            if name in ('kill', 'start', 'pause', 'resume', 'pause_agent', 'resume_agent'):
                return lambda n, **kw: self.calls.append((name, n) + tuple(sorted(kw.items())))
            raise AttributeError(name)

        def on_close(self, fn, desc=None):
            self.closers.append((fn, desc))

    def test_kill_and_restart(self):
        w = self.W()
        faults.kill(w, 'dn1')
        faults.restart(w, 'dn1')
        self.assertEqual(w.calls, [('kill', 'dn1'), ('start', 'dn1')])
        self.assertEqual([e['event'] for e in w.worker_timeline], ['fault', 'restart'])
        w.calls.clear()
        faults.kill(w, 'dn1', tgt_first=True)
        self.assertEqual(w.calls, [('kill', 'dn1', ('tgt_first', True))])

    def test_stop_and_cont_the_machine(self):
        w = self.W()
        faults.stop(w, 'dn1')
        self.assertEqual(w.calls, [('pause_agent', 'dn1'), ('pause', 'dn1')])   # dn2 not alive
        w.calls.clear()
        faults.cont(w, 'dn1')
        self.assertEqual(w.calls, [('resume', 'dn1'), ('resume_agent', 'dn1'),
                                   ('resume_agent', 'dn2')])
        w.calls.clear()
        self.assertEqual(w.closers[0][0](), [])
        self.assertEqual(w.calls, [('resume', 'dn1'), ('resume_agent', 'dn1')])
        w.calls.clear()
        faults.stop(w, 'dn1', agents=False)
        self.assertEqual(w.calls, [('pause', 'dn1')])


def small_record(d):
    r = model.Record(os.path.join(d, 'etcd.json'), creation_epoch=1765000000)
    for i, n in enumerate(('dn1', 'dn2')):
        r.add_dn(n, 4421 + i, '127.0.0.1', os.path.join(d, n + '.img'), 4 << 30)
    r.add_cn('cn_a', 4420, '127.0.0.1')
    p = r.create_pool('p1', ['cn_a'], dns=['dn1', 'dn2'], legs=2, data_size=1 << 30)
    return r, p


class WrapFile(unittest.TestCase):
    """The DN agents' wrap file (World.wraps, set_wraps) and their wrappers' names."""

    def world(self, d):
        r, p = small_record(d)
        files = {}

        def set_wraps(n, entries):
            files[n] = dict(entries)
        return types.SimpleNamespace(record=r, files=files, wraps=lambda n: dict(files.get(n, {})),
                                     set_wraps=set_wraps), p

    def test_wrap_side_and_unwrap(self):
        with tempfile.TemporaryDirectory() as d:
            w, p = self.world(d)
            r = w.record
            lg = r.legs(p)[0][2]
            dn = r.dn(lg.side.dn)
            alias = names.side_alias(r.cluster, dn.id, p.id, lg.side.id)
            got = faults.wrap_side(w, p, lg, 'delay')
            self.assertEqual(got, (dn.name, alias, faults.delay_bdev_name(r.cluster, dn.id, p.id,
                                                                         lg.side.id)))
            self.assertTrue(got[2].startswith('dnv-%s-%s-dl-' % (names.hex16(r.cluster),
                                                                 names.hex16(dn.id))))
            self.assertEqual(w.files[dn.name], {alias: {'kind': 'delay'}})
            self.assertEqual(faults.wrap_bdev(w, p, lg, 'error'), 'EE_' + alias)
            faults.unwrap_side(w, dn.name, alias)
            self.assertEqual(w.files[dn.name], {})
            with self.assertRaises(ValueError):
                faults.wrap_bdev(w, p, lg, 'passthru')

    def test_wrap_sides_and_wrapper(self):
        with tempfile.TemporaryDirectory() as d:
            w, p = self.world(d)
            r = w.record
            legs = [lg for _s, _g, lg in r.legs(p)]
            out = faults_m6.wrap_sides(w, p, legs, 'error')
            self.assertEqual(len(out), len(legs))
            for lg in legs:
                dname, alias, _lg = faults_m6.side(w, p, lg)
                self.assertEqual(w.files[dname][alias], {'kind': 'error'})
                self.assertEqual(faults_m6.wrapper(w, p, lg), (dname, 'EE_' + alias))
            # a second call keeps the other entries of each DN's file
            faults_m6.wrap_sides(w, p, legs[:1], 'delay')
            dname, alias, _lg = faults_m6.side(w, p, legs[0])
            self.assertEqual(w.files[dname][alias], {'kind': 'delay'})
            self.assertEqual(len([v for f in w.files.values() for v in f.values()]), len(legs))

    def test_restart_dn_reads_the_rows(self):
        w = types.SimpleNamespace()
        with mock.patch.object(faults, 'restart', return_value=1.5) as rs, \
                mock.patch.object(faults_m6, 'dn_rows', return_value=['rows']) as dr:
            self.assertEqual(faults_m6.restart_dn(w, 'dn1'), ['rows'])
            self.assertIsNone(faults_m6.restart_dn(w, 'dn1', converge=False))
        self.assertEqual(rs.call_count, 2)
        dr.assert_called_once_with(w, 'dn1')


class Holds(unittest.TestCase):
    """EventHold: fn() runs once the agent reached the event, then the agent goes on."""

    class W:
        def __init__(self, reach=True):
            self.holds, self.reach = set(), reach

        def hold(self, n, ev):
            self.holds.add(ev)

        def unhold(self, n, ev):
            self.holds.discard(ev)

        def wait_reached(self, n, ev, sp=None, timeout=120.0):
            if not self.reach:
                raise faults.TestFail('not reached')
            return 0.0

    def test_the_hold_runs_fn_then_lets_go(self):
        w = self.W()
        seen = []
        h = faults.EventHold(w, 'cn_a', 'frozen', lambda: seen.append(set(w.holds)) or 7, sp=1)
        self.assertEqual(w.holds, {'frozen'})
        h.start()
        h.join(5.0)
        self.assertEqual((seen, h.result, h.error), ([{'frozen'}], 7, None))
        self.assertIsNotNone(h.reached)
        self.assertEqual(w.holds, set())

    def test_a_hold_not_reached(self):
        w = self.W(reach=False)
        h = faults.EventHold(w, 'cn_a', 'detaching', lambda: 1)
        h.start()
        h.join(5.0)
        self.assertIsInstance(h.error, faults.TestFail)
        self.assertIsNone(h.result)
        self.assertEqual(w.holds, set())


if __name__ == '__main__':
    unittest.main()
