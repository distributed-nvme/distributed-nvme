# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.faults' pure parts: the nftables rules and commands (the Firewall over a
recording runner), the bdev RPCs' parameters, the worker's timeline. No process, no nft."""

import os
import subprocess
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import faults  # noqa: E402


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


class Rules(unittest.TestCase):
    def test_port_and_pair_rules(self):
        self.assertEqual(faults.port_rules(4420), ['tcp dport 4420 drop', 'tcp sport 4420 drop'])
        self.assertEqual(faults.pair_rules('127.0.0.11', '4421'),
                         ['ip saddr 127.0.0.11 tcp dport 4421 drop',
                          'ip daddr 127.0.0.11 tcp sport 4421 drop'])
        for bad in ('127.0.0', 'localhost', '127.0.0.256', '1.2.3.4; flush ruleset'):
            with self.assertRaises(ValueError):
                faults.pair_rules(bad, 4421)
            with self.assertRaises(ValueError):
                faults.listener_rules(bad, 4430)
        # the listener at an address and port, not every user of the port on the VM
        self.assertEqual(faults.listener_rules('127.0.0.12', '4430'),
                         ['ip daddr 127.0.0.12 tcp dport 4430 drop',
                          'ip saddr 127.0.0.12 tcp sport 4430 drop'])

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


if __name__ == '__main__':
    unittest.main()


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
