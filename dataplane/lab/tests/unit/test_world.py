# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the World's machines: the start-up configs (the roles' configs of deploy/dnv
with a case's additions), the Go agents' command lines and environments, the shared DN process,
the agents' test hooks (the hold folder, the wrap file) and logs, the wait for an agent's start,
and the order in which a machine starts, is killed, reset and closed. No SPDK process and no
agent is started: dnv_tgt and the agents are stand-ins; AgentProc's own lifecycle runs on
stand-in programs (sleep, sh)."""

import argparse
import json
import os
import signal
import sys
import tempfile
import unittest
import uuid
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvlab  # noqa: E402,F401  (puts the harness on sys.path)
from dnvlab import names, world  # noqa: E402
import common  # noqa: E402
import spdk_proc  # noqa: E402

BDF = '0000:00:1f.0'


def tgt_info():
    return {'version': 'unknown', 'api_version': 2, 'spdk_version': 'SPDK v26.09',
            'instance': str(uuid.uuid4()), 'pid': 4242, 'start_time': 1765000000}


class Base(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.patches = [mock.patch.object(world, 'log'),
                        mock.patch.object(world, 'IMG_ROOT', os.path.join(self.tmp.name, 'img'))]
        for x in self.patches:
            x.start()

    def tearDown(self):
        for x in reversed(self.patches):
            x.stop()
        self.tmp.cleanup()

    def world(self, name='w', layout=None, env=None, **opts):
        args = argparse.Namespace(**opts) if opts else None
        ctx = mock.Mock(tdir=os.path.join(self.tmp.name, name), args=args, procs={})
        with mock.patch.dict(os.environ, env or {}, clear=False):
            return world.World(ctx, epoch=1765000000, layout=layout)


class RoleConfigs(Base):
    """The start-up configs: the roles' own (deploy/dnv), a case's additions in a copy, the host
    process's, and what the agents refuse."""

    def test_repository_configs(self):
        self.assertEqual(world.role_config_path('dn'),
                         os.path.join(world.ROLE_CONFIG_DIR, 'dnv-tgt-dn.json'))
        with self.assertRaises(ValueError):
            world.role_config_path('host')
        dn, cn = world.load_role_config('dn'), world.load_role_config('cn')
        self.assertEqual(world.agent_refusal(dn, 'dn'), '')
        self.assertEqual(world.agent_refusal(cn, 'cn'), '')
        # the other role's process is refused (zero-on-allocate)
        self.assertIn('zero_on_allocate', world.agent_refusal(dn, 'cn'))
        self.assertIn('zero_on_allocate', world.agent_refusal(cn, 'dn'))
        for cfg in (dn, cn):
            self.assertEqual(world.config_params(cfg, 'sock', 'sock_impl_set_options'),
                             world.SOCK_NO_ZCOPY)
            self.assertEqual(world.config_params(cfg, 'bdev', 'bdev_set_options'),
                             {'bdev_auto_examine': False})
            self.assertIsNone(world.config_params(cfg, 'iobuf', 'iobuf_set_options'))
            for e in (x for s in cfg['subsystems'] for x in s['config']):
                self.assertNotIn(e['method'], ('framework_start_init', 'framework_wait_init'))

    def test_stock_start_up(self):
        # a process the World does not start from a role's config (the kit's stock spdk_tgt)
        c = mock.Mock()
        world.init_framework(c, [('iobuf_set_options', {'small_pool_count': 8})], restrict=True)
        self.assertEqual(c.call.call_args_list, [
            mock.call('bdev_set_options', {'bdev_auto_examine': False}),
            mock.call('iobuf_set_options', {'small_pool_count': 8}),
            mock.call('nvmf_set_config', {'dup_host_policy': 'restrict_per_listener'}),
            mock.call('framework_start_init'), mock.call('framework_wait_init')])
        # its CN options are the CN role's
        self.assertEqual(world.config_params(world.load_role_config('cn'), 'bdev',
                                             'bdev_nvme_set_options'), world.CN_NVME_OPTS)

    def test_missing_config(self):
        with mock.patch.object(world, 'ROLE_CONFIG_DIR', os.path.join(self.tmp.name, 'none')):
            with self.assertRaises(common.TestFail) as cm:
                world.load_role_config('cn')
        self.assertIn('dnv-tgt-cn.json', str(cm.exception))
        bad = os.path.join(self.tmp.name, 'bad')
        os.makedirs(bad)
        with open(os.path.join(bad, 'dnv-tgt-dn.json'), 'w') as f:
            json.dump({'subsystem': []}, f)
        with mock.patch.object(world, 'ROLE_CONFIG_DIR', bad):
            with self.assertRaises(common.TestFail):
                world.load_role_config('dn')

    def test_config_edits(self):
        cfg = {'subsystems': [{'subsystem': 'nvmf', 'config': [
            {'method': 'nvmf_create_transport', 'params': {'trtype': 'TCP'}}]}]}
        world.config_set(cfg, 'nvmf', 'nvmf_set_crdt', {'crdt1': 5}, first=True)
        world.config_set(cfg, 'iobuf', 'iobuf_set_options', {'small_pool_count': 1})
        world.config_set(cfg, 'iobuf', 'iobuf_set_options', {'large_pool_count': 2})
        self.assertEqual([e['method'] for e in cfg['subsystems'][0]['config']],
                         ['nvmf_set_crdt', 'nvmf_create_transport'])
        self.assertEqual(world.config_params(cfg, 'iobuf', 'iobuf_set_options'),
                         {'large_pool_count': 2})
        world.config_drop(cfg, 'nvmf', 'nvmf_set_crdt')
        world.config_drop(cfg, 'sock', 'sock_impl_set_options')     # no such subsystem
        self.assertIsNone(world.config_params(cfg, 'nvmf', 'nvmf_set_crdt'))
        self.assertIsNone(world.config_params(cfg, 'sock', 'sock_impl_set_options'))

    def test_node_configs(self):
        w = self.world()
        self.assertEqual(w.node_config('dn1'), world.load_role_config('dn'))
        self.assertEqual(w.node_config('cn_a'), world.load_role_config('cn'))
        self.assertEqual(w.node_config('host'), world.host_config())
        host = w.node_config('host')
        self.assertEqual(world.config_params(host, 'bdev', 'bdev_nvme_set_options'),
                         world.HOST_NVME_OPTS)
        self.assertIsNone(world.config_params(host, 'nvmf', 'nvmf_create_transport'))
        # a case's additions go into the copy, never into the role's file
        w = self.world('x', cn_iobuf_large=2048, cn_iobuf_small=16384, cn_crdt=3)
        cfg = w.node_config('cn_b')
        self.assertEqual(world.config_params(cfg, 'iobuf', 'iobuf_set_options'),
                         {'large_pool_count': 2048, 'small_pool_count': 16384})
        nvmf = [e['method'] for s in cfg['subsystems'] if s['subsystem'] == 'nvmf'
                for e in s['config']]
        self.assertEqual(nvmf[0], 'nvmf_set_crdt')
        self.assertEqual(world.config_params(cfg, 'nvmf', 'nvmf_set_crdt'), {'crdt1': 3})
        self.assertEqual(world.agent_refusal(cfg, 'cn'), '')
        self.assertIsNone(world.config_params(world.load_role_config('cn'), 'iobuf',
                                              'iobuf_set_options'))
        self.assertIsNone(world.config_params(w.node_config('dn1'), 'iobuf',
                                              'iobuf_set_options'))
        path, written = w.write_node_config('cn_b')
        self.assertEqual(path, os.path.join(w.dir, 'dnv-tgt-cn_b.json'))
        with open(path) as f:
            self.assertEqual(json.load(f), written)
        self.assertEqual(written, cfg)

    def test_refused_options(self):
        for i, (opts, want) in enumerate((
                ({'cn_dup_host': 'allow'}, 'dup_host_policy is allow'),
                ({'cn_restrict': False}, 'dup_host_policy is allow'),
                ({'cn_zero_on_allocate': False}, 'zero_on_allocate is False'))):
            w = self.world('r%d' % i, **opts)
            cfg = w.node_config('cn_a')
            self.assertIn(want, world.agent_refusal(cfg, 'cn'))
            self.assertEqual(world.agent_refusal(w.node_config('dn1'), 'dn'), '')
        w = self.world('ok', cn_dup_host='restrict', cn_restrict=False)
        self.assertEqual(world.agent_refusal(w.node_config('cn_a'), 'cn'), '')


class AgentCommands(Base):
    """The Go agents' command lines and environments (module docstring)."""

    def test_dn(self):
        w = self.world()
        d = w.record.dn('dn2')
        self.assertEqual(w.agent_command('dn2'), [
            world.AGENT_BIN, 'dn', '--disk', w.image_path('dn2'), '--disk-kind', 'aio',
            '--tgt-socket', spdk_proc.sock_path('dn2'),
            '--grpc-network', 'tcp', '--grpc-address', '127.0.0.1:24422',
            '--tr-type', 'tcp', '--adr-fam', 'ipv4', '--tr-addr', '127.0.0.1',
            '--tr-svc-id', '4422',
            '--local-store', os.path.join(w.dir, 'agents', 'dn2', 'store'),
            '--log-level', 'info',
            '--test-wrap-file', os.path.join(w.dir, 'agents', 'dn2', 'wrap.json')])
        self.assertEqual(w.node_id('dn2'), d.id)
        self.assertEqual(w.agent_log_path('dn2'), os.path.join(w.dir, 'agent-dn2.log'))

    def test_cn(self):
        w = self.world(addrs=True, agent_log_level='debug')
        self.assertEqual(w.agent_command('cn_b'), [
            world.AGENT_BIN, 'cn', '--tgt-socket', spdk_proc.sock_path('cn_b'),
            '--grpc-network', 'tcp', '--grpc-address', '127.0.0.12:24430',
            '--tr-type', 'tcp', '--adr-fam', 'ipv4', '--tr-addr', '127.0.0.12',
            '--tr-svc-id', '4430',
            '--local-store', os.path.join(w.dir, 'agents', 'cn_b', 'store'),
            '--log-level', 'debug', '--leg-src-addr', '127.0.0.12',
            '--test-hold-dir', os.path.join(w.dir, 'agents', 'cn_b', 'hold')])
        self.assertEqual(w.node_id('cn_b'), w.record.cn('cn_b').id)
        with self.assertRaises(ValueError):
            w.agent_command('host')
        with self.assertRaises(ValueError):
            w.node_id('host')
        # with every process on 127.0.0.1 a CN's legs carry no source address of their own
        w = self.world('one')
        self.assertFalse(w.per_node_addrs())
        for n in w.cn_names():
            self.assertNotIn('--leg-src-addr', w.agent_command(n))
        # and a DN's agent never takes the flag
        self.assertNotIn('--leg-src-addr', self.world('dn', addrs=True).agent_command('dn1'))

    def test_ports_distinct(self):
        w = self.world(dn4=True)
        addrs = [w.agent_addr(n) for n in w.dn_names() + w.cn_names()]
        self.assertEqual(len(set(addrs)), len(addrs))
        listeners = [w.listen(n)[1] for n in w.dn_names() + w.cn_names()]
        self.assertFalse(set(w.grpc_port(n) for n in w.dn_names() + w.cn_names())
                         & set(listeners))

    def test_layout_grpc_port(self):
        lay = {'processes': {
            'cn_a': {'role': 'cn', 'cores': [0], 'mem_mb': 1024, 'port': 4420,
                     'grpc_port': 9100},
            'dn1': {'role': 'dn', 'cores': [1], 'mem_mb': 768, 'port': 4421,
                    'disk': {'kind': 'pcie', 'traddr': BDF, 'blk4k': True}}}}
        w = self.world('lay', layout=lay)
        self.assertEqual(w.agent_addr('cn_a'), '127.0.0.1:9100')
        self.assertEqual(w.agent_addr('dn1'), '127.0.0.1:24421')
        self.assertEqual(w.agent_command('dn1')[1:7], ['dn', '--disk', BDF, '--disk-kind',
                                                       'pcie', '--blk4k'])
        self.assertFalse(w.has_host())
        self.assertEqual(w.machines(), ('dn1', 'cn_a'))
        for bad in (0, -1, 'x', True):
            lay['processes']['cn_a']['grpc_port'] = bad
            with self.assertRaises(ValueError):
                self.world('bad', layout=lay)

    def test_env(self):
        env = {'DNV_AGENT_GRPC_ADDRESS': '1.2.3.4:5', 'DNV_AGENT_DISK': '/x',
               world.MUTANT_ENV: 'clone_no_final_check', 'KEEP_ME': '1'}
        with mock.patch.dict(os.environ, env):
            w = self.world()
            self.assertEqual(w.mutant, 'clone_no_final_check')
            cn_env, dn_env = w.agent_env('cn_a'), w.agent_env('dn1')
        for e in (cn_env, dn_env):
            self.assertFalse([k for k in e if k.startswith('DNV_AGENT_')])
            self.assertEqual(e['KEEP_ME'], '1')
        self.assertEqual(cn_env[world.MUTANT_ENV], 'clone_no_final_check')
        self.assertNotIn(world.MUTANT_ENV, dn_env)
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop(world.MUTANT_ENV, None)
            w = self.world('b')
            self.assertEqual(w.mutant, '')
            self.assertNotIn(world.MUTANT_ENV, w.agent_env('cn_a'))
            w.mutant = 'clone_no_final_check'
            self.assertEqual(w.agent_env('cn_a')[world.MUTANT_ENV], 'clone_no_final_check')

    def test_disk_kinds(self):
        self.assertEqual(world.agent_disk_kind('aio-file'), 'aio')
        self.assertEqual(world.agent_disk_kind('aio-dev'), 'aio')
        self.assertEqual(world.agent_disk_kind('pcie'), 'pcie')
        with self.assertRaises(ValueError):
            world.agent_disk_kind('nbd')


class SharedDn(Base):
    """--dn-shared: every DN node's agent beside dn1's dnv_tgt."""

    def test_mapping(self):
        w = self.world(dn_shared=True, dn4=True)
        self.assertTrue(w.shared_dn())
        self.assertEqual([w.tgt_of(n) for n in w.dn_names()], ['dn1'] * 4)
        self.assertEqual(w.tgt_of('cn_a'), 'cn_a')
        self.assertEqual(w.nodes_of('dn1'), ('dn1', 'dn2', 'dn3', 'dn4'))
        self.assertEqual(w.nodes_of('cn_b'), ('cn_b',))
        self.assertEqual(w.nodes_of('host'), ())
        self.assertEqual(w.machines(), ('dn1', 'cn_a', 'cn_b', 'host'))
        self.assertEqual(w.machines('dn'), ('dn1',))
        self.assertEqual(w.sock('dn3'), spdk_proc.sock_path('dn1'))
        cmd = w.agent_command('dn3')
        self.assertEqual(cmd[cmd.index('--tgt-socket') + 1], spdk_proc.sock_path('dn1'))
        self.assertEqual(cmd[cmd.index('--tr-svc-id') + 1], '4423')
        self.assertEqual(cmd[cmd.index('--grpc-address') + 1], '127.0.0.1:24423')
        self.assertEqual(cmd[cmd.index('--disk') + 1], w.image_path('dn3'))
        # each DN keeps its listener in the record
        self.assertEqual(w.record.dn('dn3').port, 4423)

    def test_not_shared(self):
        w = self.world()
        self.assertFalse(w.shared_dn())
        self.assertEqual(w.machines(), ('dn1', 'dn2', 'dn3', 'cn_a', 'cn_b', 'host'))
        self.assertEqual(w.nodes_of('dn2'), ('dn2',))


class Hooks(Base):
    """The hold folder of a CN agent and the wrap file of a DN agent."""

    def test_hold(self):
        w = self.world()
        d = w.hold_dir('cn_a')
        path = w.hold('cn_a', 'frozen')
        self.assertEqual(path, os.path.join(d, 'frozen.hold'))
        self.assertTrue(os.path.exists(path))
        self.assertEqual(w.reached('cn_a', 'frozen'), [])
        # the agent's marks: <event>.<sp>.reached
        sp = 0x1a2b
        for f in ('frozen.%s.reached' % names.hex16(sp), 'frozen.zz.reached',
                  'detaching.%s.reached' % names.hex16(7), 'frozen.hold.tmp'):
            open(os.path.join(d, f), 'w').close()
        self.assertEqual(w.reached('cn_a', 'frozen'), [sp])
        self.assertEqual(w.reached('cn_a', 'detaching'), [7])
        w.agents['cn_a'] = mock.Mock(alive=mock.Mock(return_value=True))
        self.assertGreaterEqual(w.wait_reached('cn_a', 'frozen', sp, timeout=1.0), 0.0)
        self.assertGreaterEqual(w.wait_reached('cn_a', 'frozen', timeout=1.0), 0.0)
        with self.assertRaises(common.TestFail):
            w.wait_reached('cn_a', 'frozen', sp + 1, timeout=0.1, poll=0.01)
        self.assertTrue(w.unhold('cn_a', 'frozen'))
        self.assertFalse(os.path.exists(path))
        self.assertFalse(w.unhold('cn_a', 'frozen'))
        # a new hold of the event deletes the marks of the last one
        w.hold('cn_a', 'frozen')
        self.assertEqual(w.reached('cn_a', 'frozen'), [])
        self.assertEqual(w.reached('cn_a', 'detaching'), [7])
        w.agents['cn_a'].alive.return_value = False
        with self.assertRaises(common.TestFail) as cm:
            w.wait_reached('cn_a', 'frozen', timeout=5.0)
        self.assertIn('ended', str(cm.exception))
        self.assertEqual(w.reached('cn_b', 'frozen'), [])

    def test_wraps(self):
        w = self.world()
        self.assertEqual(w.wraps('dn1'), {})
        entries = {'d4-%s-%s' % (names.hex16(0x20), names.hex16(0x26)): {'kind': 'error'},
                   'd4-%s-%s' % (names.hex16(0x20), names.hex16(0x28)): {'kind': 'delay'},
                   'disk': {'kind': 'error'}}
        path = w.set_wraps('dn1', entries)
        self.assertEqual(path, os.path.join(w.dir, 'agents', 'dn1', 'wrap.json'))
        with open(path) as f:
            self.assertEqual(json.load(f), entries)
        self.assertEqual(w.wraps('dn1'), entries)
        for bad in ({'x': {'kind': 'flaky'}}, {'x': 'error'}, {'disk': {'kind': 'delay'}}):
            with self.assertRaises(ValueError):
                w.set_wraps('dn1', bad)
        self.assertEqual(w.wraps('dn1'), entries)
        w.set_wraps('dn1', {})
        self.assertEqual(w.wraps('dn1'), {})


class AgentLogs(Base):
    """An agent's log: its JSON records from a mark, its mutating calls to dnv_tgt."""

    def test_is_read(self):
        for m in ('bdev_get_bdevs', 'framework_get_config', 'dnv_tgt_get_info',
                  'dnv_mirror_get', 'nvmf_subsystem_get_controllers',
                  'bdev_lvol_get_lvstores', 'dnv_tgt_probe_bdev', 'dnv_mirror_read_superblock',
                  'dnvtest_read_raw'):
            self.assertTrue(world.is_read_method(m), m)
        for m in ('bdev_lvol_create', 'nvmf_subsystem_add_host', 'dnv_mirror_start',
                  'dnv_gate_suspend', 'bdev_getx', 'target_get', ''):
            self.assertEqual(world.is_read_method(m), m == 'target_get', m)

    def test_records(self):
        w = self.world()
        path = w.agent_log_path('cn_a')
        self.assertEqual(w.agent_mark('cn_a'), 0)
        self.assertEqual(w.agent_records('cn_a'), [])
        recs = [{'msg': 'tgt rpc', 'method': 'bdev_get_bdevs'},
                {'msg': 'tgt rpc', 'method': 'dnv_mirror_create'},
                {'msg': 'cn timeline', 'event': 'mirrors_started'}]
        with open(path, 'w') as f:
            f.write('\n==== agent-cn_a start #1 at x: dnv-agent-test cn\n')
            for r in recs:
                f.write(json.dumps(r) + '\n')
            f.write('panic: not json\n{"broken": \n[1, 2]\n')
        mark = w.agent_mark('cn_a')
        with open(path, 'a') as f:
            f.write(json.dumps({'msg': 'tgt rpc', 'method': 'bdev_lvol_create'}) + '\n')
            f.write(json.dumps({'msg': 'tgt rpc', 'method': 'dnv_mirror_get'}) + '\n')
        self.assertEqual(w.agent_records('cn_a')[:3], recs)
        self.assertEqual(len(w.agent_records('cn_a')), 5)
        self.assertEqual(w.agent_writes_since('cn_a'), ['dnv_mirror_create', 'bdev_lvol_create'])
        self.assertEqual(w.agent_writes_since('cn_a', mark), ['bdev_lvol_create'])
        self.assertEqual(world.tgt_writes(world.log_records('{"msg": "x", "method": "a_b"}')),
                         [])


class FakeClock:
    """time.monotonic and time.sleep of the World, advanced by each sleep."""

    def __init__(self):
        self.t = 100.0

    def monotonic(self):
        return self.t

    def sleep(self, s):
        self.t += s

    def strftime(self, *a):
        return 'now'


def reply(code, details=''):
    return mock.Mock(agent_reply=mock.Mock(code=code, details=details))


class WaitAgent(Base):
    """wait_agent: the size call until it answers, then the info call until its code is not 6."""

    def setUp(self):
        Base.setUp(self)
        self.clock = FakeClock()
        self.patches.append(mock.patch.object(world, 'time', self.clock))
        self.patches[-1].start()

    def test_waits(self):
        w = self.world()
        w.agents['dn1'] = mock.Mock(alive=mock.Mock(return_value=True))
        seq = [OSError('connection refused'), OSError('connection refused'), reply(0),
               reply(6, 'startup pass'), reply(6, 'startup pass'), reply(2)]
        stages = []

        def probe(name, stage):
            stages.append(stage)
            x = seq.pop(0)
            if isinstance(x, Exception):
                raise x
            return x
        with mock.patch.object(w, 'agent_probe', side_effect=probe):
            dt = w.wait_agent('dn1')
        self.assertEqual(stages, ['size', 'size', 'size', 'info', 'info', 'info'])
        self.assertAlmostEqual(dt, 4 * world.AGENT_POLL_S)

    def test_refused_tgt(self):
        w = self.world()
        w.agents['cn_a'] = mock.Mock(alive=mock.Mock(return_value=True))
        answers = iter([reply(0)] + [reply(6, 'dnv_tgt does not carry the cn role\'s '
                                              'settings')] * 1000)
        with mock.patch.object(w, 'agent_probe', side_effect=lambda n, s: next(answers)):
            with self.assertRaises(common.TestFail) as cm:
                w.wait_agent('cn_a', timeout=10.0)
        self.assertIn("does not carry the cn role's settings", str(cm.exception))
        self.assertIn('within 10 s', str(cm.exception))

    def test_agent_ended(self):
        w = self.world()
        a = mock.Mock()
        a.alive.return_value = False
        a.dead_problem.return_value = 'agent-dn2 exited unexpectedly with rc 1'
        a.log_tail.return_value = 'missing required flag(s): --disk'
        w.agents['dn2'] = a
        with mock.patch.object(w, 'agent_probe') as probe:
            with self.assertRaises(common.TestFail) as cm:
                w.wait_agent('dn2')
        probe.assert_not_called()
        self.assertIn('rc 1', str(cm.exception))
        self.assertIn('--disk', str(cm.exception))
        with self.assertRaises(common.TestFail):
            w.wait_agent('dn3')     # never started

    def test_no_classes(self):
        # no generated classes: the first probe says so at once, no retry for the bound
        w = self.world()
        w.agents['cn_a'] = mock.Mock(alive=mock.Mock(return_value=True))
        with mock.patch.object(w, 'agent_probe',
                               side_effect=ImportError('no schema_pb2.py')) as probe:
            with self.assertRaises(ImportError):
                w.wait_agent('cn_a')
        self.assertEqual(probe.call_count, 1)

    def test_probe_requests(self):
        w = self.world()
        pb = mock.Mock()
        client = mock.Mock()
        ga = mock.Mock(schema=mock.Mock(return_value=pb),
                       Client=mock.Mock(return_value=client))
        with mock.patch.object(world, '_goagents', return_value=ga):
            w.agent_probe('dn2', 'size')
            w.agent_probe('cn_b', 'info')
            w.agent_probe('cn_b', 'info')
        pb.GetDnSizeRequest.assert_called_once_with(cluster_id=w.c, dn_id=w.record.dn('dn2').id)
        pb.GetCnInfoRequest.assert_called_with(cluster_id=w.c, cn_id=w.record.cn('cn_b').id)
        self.assertEqual([c.args[0] for c in client.call.call_args_list],
                         ['GetDnSize', 'GetCnInfo', 'GetCnInfo'])
        # one client per agent address, kept until the agent stops or starts again
        self.assertEqual([c.args for c in ga.Client.call_args_list],
                         [('127.0.0.1:24422',), ('127.0.0.1:24430',)])


class WaitAgentGrpc(Base):
    """wait_agent over gRPC with goagents' client, against an in-process server that stands in
    for a DN agent: GetDnSize fails once (not serving yet), then GetDnInfo answers the starting
    code twice, then 0."""

    def setUp(self):
        Base.setUp(self)
        try:
            import grpc
            from dnvlab import pbconv
            self.S = pbconv.schema()
        except ImportError as e:
            self.skipTest('no generated classes or grpc (make -C dataplane pb): %s' % e)
        from concurrent import futures
        self.grpc = grpc
        self.calls = []
        S = self.S

        def size(req, ctx):
            self.calls.append(('GetDnSize', req.cluster_id, req.dn_id))
            if len([c for c in self.calls if c[0] == 'GetDnSize']) == 1:
                ctx.abort(grpc.StatusCode.UNAVAILABLE, 'not serving yet')
            return S.GetDnSizeReply(size=4 << 30)

        def info(req, ctx):
            self.calls.append(('GetDnInfo', req.cluster_id, req.dn_id))
            n = len([c for c in self.calls if c[0] == 'GetDnInfo'])
            code = world.AGENT_STARTING if n <= 2 else 0
            return S.GetDnInfoReply(agent_reply=S.AgentReply(code=code, details='pass %d' % n))

        h = {'GetDnSize': grpc.unary_unary_rpc_method_handler(
                 size, request_deserializer=S.GetDnSizeRequest.FromString,
                 response_serializer=S.GetDnSizeReply.SerializeToString),
             'GetDnInfo': grpc.unary_unary_rpc_method_handler(
                 info, request_deserializer=S.GetDnInfoRequest.FromString,
                 response_serializer=S.GetDnInfoReply.SerializeToString)}
        self.server = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
        self.server.add_generic_rpc_handlers(
            (grpc.method_handlers_generic_handler('DiskNodeAgent', h),))
        self.port = self.server.add_insecure_port('127.0.0.1:0')
        self.server.start()

    def tearDown(self):
        if getattr(self, 'server', None) is not None:
            self.server.stop(None)
        Base.tearDown(self)

    def test_wait(self):
        w = self.world()
        w.agents['dn2'] = mock.Mock(alive=mock.Mock(return_value=True))
        with mock.patch.object(w, 'agent_addr', return_value='127.0.0.1:%d' % self.port):
            dt = w.wait_agent('dn2', timeout=30.0)
            self.assertGreaterEqual(dt, 0.0)
            dn = w.record.dn('dn2').id
            self.assertEqual(self.calls, [('GetDnSize', w.c, dn), ('GetDnSize', w.c, dn),
                                          ('GetDnInfo', w.c, dn), ('GetDnInfo', w.c, dn),
                                          ('GetDnInfo', w.c, dn)])
            # the client is kept for the flows until the agent stops or starts again
            c = w.agent_client('dn2')
            self.assertIs(w.agent_client('dn2'), c)
            self.assertEqual(c.address, '127.0.0.1:%d' % self.port)
            # held at an event by the case, its calls' bound adds the hook's own (the converge
            # waits at the hold while the case acts); let go, the worker's bound again
            from dnvlab import goagents
            self.assertEqual(c.timeout, goagents.CALL_TIMEOUT_S)
            w.hold('dn2', 'frozen')
            w.hold('dn2', 'detaching')
            self.assertEqual(w.agent_client('dn2').timeout, goagents.HELD_CALL_TIMEOUT_S)
            w.unhold('dn2', 'frozen')
            self.assertEqual(w.agent_client('dn2').timeout, goagents.HELD_CALL_TIMEOUT_S)
            w.unhold('dn2', 'detaching')
            self.assertEqual(w.agent_client('dn2').timeout, goagents.CALL_TIMEOUT_S)
            w.stop_agent('dn2')
            self.assertIsNot(w.agent_client('dn2'), c)
        w.close(passed=True)


class Events(list):
    pass


class FakeTgt:
    """A stand-in of spdk_proc.SpdkProc that records its events."""

    def __init__(self, events, name, **kw):
        self.events, self.name, self.kw = events, name, kw
        self.running = False
        self.pid = 1000

    dies = False        # a start-up config the process refuses: it ends during its start

    def start(self):
        self.events.append(('tgt start', self.name))
        self.running = not self.dies

    def alive(self):
        return self.running

    def assert_running(self, what):
        if not self.running:
            raise common.TestFail('%s: %s exited with rc 1' % (what, self.name))

    def kill(self):
        if not self.running:
            raise common.TestFail('planned kill -9 of %s, but it was not running' % self.name)
        self.events.append(('tgt kill', self.name))
        self.running = False
        return -9

    def stop(self, timeout=30.0):
        if self.running:
            self.events.append(('tgt stop', self.name))
        self.running = False
        return 0, False

    def pause(self):
        self.events.append(('tgt pause', self.name))

    def resume(self):
        self.events.append(('tgt resume', self.name))


class FakeAgent:
    """A stand-in of world.AgentProc that records its events."""

    def __init__(self, events, name, cmd, env, log_path):
        self.events, self.name, self.cmd, self.env = events, name, cmd, env
        self.running = False
        self.expected_exit = False
        self.exit_note = ''
        self.pid = 2000

    def start(self):
        self.events.append(('agent start', self.name))
        self.running = True
        self.expected_exit = False

    def alive(self):
        return self.running

    def kill(self):
        if not self.running:
            raise common.TestFail('not running')
        self.events.append(('agent kill', self.name))
        self.running, self.expected_exit, self.exit_note = False, True, 'killed (SIGKILL)'
        return -9

    def stop(self, timeout=30.0):
        if self.running:
            self.events.append(('agent stop', self.name))
        self.running, self.expected_exit = False, True
        return 0, False

    def crash(self):
        self.running, self.expected_exit = False, False

    def dead_problem(self):
        return '' if self.running or self.expected_exit else '%s crashed' % self.name


class Machines(Base):
    """The order of a machine's start, kill, reset, stop and close, on stand-ins."""

    def setUp(self):
        Base.setUp(self)
        self.events = Events()
        ev = self.events
        client = mock.MagicMock()
        client.call.return_value = True
        client.dnv_tgt_get_info.side_effect = lambda: tgt_info()
        self.client = client

        def waited(w, name, timeout=None):
            ev.append(('agent wait', 'agent-' + name))
            return 0.0
        for p in (mock.patch.object(world.spdk_proc, 'SpdkProc',
                                    side_effect=lambda name, **kw: FakeTgt(ev, name, **kw)),
                  mock.patch.object(world, 'AgentProc',
                                    side_effect=lambda *a: FakeAgent(ev, *a)),
                  mock.patch.object(world.World, 'rpc', return_value=client),
                  mock.patch.object(world.World, 'wait_agent', autospec=True,
                                    side_effect=waited)):
            self.patches.append(p)
            p.start()

    def test_start_all(self):
        w = self.world()
        w.start_all()
        self.assertEqual(self.events, [
            ('tgt start', 'dn1'), ('agent start', 'agent-dn1'),
            ('tgt start', 'dn2'), ('agent start', 'agent-dn2'),
            ('tgt start', 'dn3'), ('agent start', 'agent-dn3'),
            ('tgt start', 'cn_a'), ('agent start', 'agent-cn_a'),
            ('tgt start', 'cn_b'), ('agent start', 'agent-cn_b'),
            ('tgt start', 'host'),
            ('agent wait', 'agent-dn1'), ('agent wait', 'agent-dn2'), ('agent wait', 'agent-dn3'),
            ('agent wait', 'agent-cn_a'), ('agent wait', 'agent-cn_b')])
        self.assertEqual(sorted(w.tgt_info), ['cn_a', 'cn_b', 'dn1', 'dn2', 'dn3', 'host'])
        # every process registered for the runner's checks
        self.assertEqual(sorted(w.ctx.procs), sorted(
            ['agent-dn1', 'agent-dn2', 'agent-dn3', 'agent-cn_a', 'agent-cn_b', 'cn_a', 'cn_b',
             'dn1', 'dn2', 'dn3', 'host']))
        self.assertEqual(w.ctx.procs['dn1'].kw['extra_args'], ['--json', w.config_path('dn1')])
        self.assertFalse(w.ctx.procs['dn1'].kw['wait_for_rpc'])
        self.assertTrue(os.path.isdir(w.agent_store_dir('dn1')))
        self.assertTrue(os.path.isdir(w.hold_dir('cn_a')))
        self.assertTrue(os.path.exists(w.image_path('dn3')))
        for n in ('dn1', 'cn_b', 'host'):
            self.assertTrue(os.path.exists(w.config_path(n)))

    def test_shared_start(self):
        w = self.world(dn_shared=True)
        w.start_all(host=False)
        self.assertEqual([e for e in self.events if e[0] == 'tgt start'],
                         [('tgt start', 'dn1'), ('tgt start', 'cn_a'), ('tgt start', 'cn_b')])
        self.assertEqual([e[1] for e in self.events if e[0] == 'agent start'],
                         ['agent-dn1', 'agent-dn2', 'agent-dn3', 'agent-cn_a', 'agent-cn_b'])
        self.assertIs(w.proc('dn3'), w.ctx.procs['dn1'])
        self.assertTrue(w.alive('dn2'))
        # a kill of a DN node kills the machine: every DN agent, then the process
        del self.events[:]
        w.kill('dn2')
        self.assertEqual(self.events, [('agent kill', 'agent-dn1'), ('agent kill', 'agent-dn2'),
                                       ('agent kill', 'agent-dn3'), ('tgt kill', 'dn1')])
        self.assertFalse(w.alive('dn3'))
        # tgt_first (a kill timed inside an RPC): the process, then every agent
        w.start('dn1')
        del self.events[:]
        w.kill('dn3', tgt_first=True)
        self.assertEqual(self.events, [('tgt kill', 'dn1'), ('agent kill', 'agent-dn1'),
                                       ('agent kill', 'agent-dn2'), ('agent kill', 'agent-dn3')])
        self.assertFalse(w.alive('dn1'))

    def test_refused_cn(self):
        w = self.world(cn_dup_host='allow')
        with self.assertRaises(common.TestFail) as cm:
            w.start('cn_a')
        self.assertIn('dup_host_policy', str(cm.exception))
        self.assertEqual(self.events, [])
        w.start('dn1')
        self.assertEqual(self.events[0], ('tgt start', 'dn1'))

    def test_kill_reset_restart(self):
        w = self.world()
        w.start('cn_a')
        first = w.tgt_info['cn_a']
        del self.events[:]
        w.machine_reset('cn_a')
        self.assertEqual(self.events, [('agent kill', 'agent-cn_a'), ('tgt kill', 'cn_a'),
                                       ('tgt start', 'cn_a'), ('agent start', 'agent-cn_a'),
                                       ('agent wait', 'agent-cn_a')])
        self.assertNotEqual(w.tgt_info['cn_a']['instance'], first['instance'])
        # dnv_tgt alone: the agent runs on
        del self.events[:]
        w.restart_tgt('cn_a')
        self.assertEqual(self.events, [('tgt kill', 'cn_a'), ('tgt start', 'cn_a')])
        self.assertTrue(w.agent_alive('cn_a'))
        # the agent alone
        del self.events[:]
        w.restart_agent('cn_a')
        self.assertEqual(self.events, [('agent kill', 'agent-cn_a'),
                                       ('agent start', 'agent-cn_a'),
                                       ('agent wait', 'agent-cn_a')])
        del self.events[:]
        w.restart_agent('cn_a', kill=False, wait=False)
        self.assertEqual(self.events, [('agent stop', 'agent-cn_a'),
                                       ('agent start', 'agent-cn_a')])
        # a machine whose agent the case killed: the kill takes the process only
        w.kill_agent('cn_a')
        del self.events[:]
        w.kill('cn_a')
        self.assertEqual(self.events, [('tgt kill', 'cn_a')])
        # start again: process and agent
        w.restart('cn_a')
        # an agent that ended by itself: a planned kill of the machine fails
        w.agents['cn_a'].crash()
        with self.assertRaises(common.TestFail) as cm:
            w.kill('cn_a')
        self.assertIn('agent-cn_a crashed', str(cm.exception))
        with self.assertRaises(common.TestFail):
            w.kill('dn1')       # never started

    def test_stop_and_close(self):
        w = self.world()
        w.start_all()
        del self.events[:]
        rc = w.stop('dn2')
        self.assertEqual(rc, (0, False))
        self.assertEqual(self.events, [('agent stop', 'agent-dn2'), ('tgt stop', 'dn2')])
        del self.events[:]
        w.pause('dn1')
        w.resume('dn1')
        self.assertEqual(self.events, [('tgt pause', 'dn1'), ('tgt resume', 'dn1')])
        del self.events[:]
        self.assertEqual(w.close(passed=True), [])
        # the agents first (CNs, then DNs), then host, the CNs, the DNs
        self.assertEqual(self.events, [
            ('agent stop', 'agent-cn_a'), ('agent stop', 'agent-cn_b'),
            ('agent stop', 'agent-dn1'), ('agent stop', 'agent-dn3'),
            ('tgt stop', 'host'), ('tgt stop', 'cn_b'), ('tgt stop', 'cn_a'),
            ('tgt stop', 'dn1'), ('tgt stop', 'dn3')])
        self.assertEqual(w.close(), [])

    def test_residue(self):
        w = self.world()
        w.start('dn1')
        w.ctx.procs['dn1'].stop = lambda timeout=30.0: (None, True)     # it stays
        a = w.agents['dn1']
        a.stop = lambda timeout=30.0: (None, True)
        self.assertEqual(w.residue(), ['residue: agent-dn1 still runs (pid 2000)',
                                       'residue: dn1 still runs (pid 1000)'])
        w.passed = True
        with self.assertRaises(common.TestFail) as cm:
            w.__exit__(None, None, None)
        self.assertIn('residue: dn1 still runs', str(cm.exception))
        self.assertFalse(w.passed)
        # the images of a case with a residue are kept
        self.assertTrue(os.path.exists(w.image_path('dn1')))

    def test_lose_node_files(self):
        w = self.world()
        w.start('dn1')
        w.set_wraps('dn1', {'disk': {'kind': 'error'}})
        for f in ('dn-1', 'side-2', 'fence-3'):
            open(os.path.join(w.agent_store_dir('dn1'), f), 'w').close()
        self.assertEqual(w.agent_store_files('dn1'), ['dn-1', 'fence-3', 'side-2'])
        self.assertEqual(w.lose_node_files('dn1'), ['dn-1', 'fence-3', 'side-2'])
        self.assertEqual(w.agent_store_files('dn1'), [])
        self.assertTrue(os.path.isdir(w.agent_store_dir('dn1')))
        self.assertEqual(w.wraps('dn1'), {'disk': {'kind': 'error'}})
        self.assertEqual(w.lose_node_files('dn2'), [])     # never started

    def test_refused_config(self):
        w = self.world()
        self.client.call.side_effect = ConnectionResetError('the socket closed')
        with mock.patch.object(FakeTgt, 'dies', True):
            with self.assertRaises(common.TestFail) as cm:
                w.start('dn2')
        self.assertIn('the start-up of dn2 with %s' % w.config_path('dn2'), str(cm.exception))
        self.assertEqual(self.events, [('tgt start', 'dn2')])
        self.assertNotIn('dn2', w.tgt_info)
        # a process that runs but does not answer: the call's own error
        with self.assertRaises(ConnectionResetError):
            w.start('dn3')

    def test_host_only(self):
        w = self.world()
        w.start('host')
        self.assertEqual(self.events, [('tgt start', 'host')])
        with open(w.config_path('host')) as f:
            self.assertEqual(json.load(f), world.host_config())
        self.assertEqual(w.ctx.procs['host'].asan_extra, 'handle_abort=1')


class AgentProcess(Base):
    """AgentProc's own lifecycle on stand-in programs: its log, a kill, a stop, an unexpected
    exit and a crash line (Go's "panic:"), and its refusals."""

    def setUp(self):
        Base.setUp(self)
        for p in (mock.patch.object(world.common, 'marker_refusal', return_value=None),
                  mock.patch.object(world.os, 'geteuid', return_value=0),
                  mock.patch.object(world, 'kill_stale_agents', return_value=[])):
            self.patches.append(p)
            p.start()

    def proc(self, *cmd):
        return world.AgentProc('agent-x', list(cmd), dict(os.environ),
                               os.path.join(self.tmp.name, 'agent-x.log'))

    def test_kill(self):
        a = self.proc('/bin/sleep', '30')
        a.start()
        self.assertTrue(a.alive())
        self.assertEqual(a.kill(), -signal.SIGKILL)
        self.assertFalse(a.alive())
        self.assertEqual(a.exit_problem(), '')
        self.assertEqual(a.dead_problem(), '')
        with self.assertRaises(common.TestFail) as cm:
            a.kill()
        self.assertIn('already killed', str(cm.exception))
        with open(a.log_path) as f:
            self.assertIn('==== agent-x start #1', f.read())
        # a second start appends to the log
        a.start()
        a.stop(5.0)
        with open(a.log_path) as f:
            self.assertIn('==== agent-x start #2', f.read())
        self.assertEqual(a.starts, 2)

    def test_stop(self):
        ready = os.path.join(self.tmp.name, 'ready')
        a = self.proc('/bin/sh', '-c', 'trap "exit 0" TERM; : > %s; while :; do sleep 0.05; '
                                       'done' % ready)
        a.start()
        for _ in range(200):        # its trap set
            if os.path.exists(ready):
                break
            world.time.sleep(0.01)
        rc, hung = a.stop(10.0)
        self.assertEqual((rc, hung), (0, False))
        self.assertEqual(a.exit_problem(), '')
        b = self.proc('/bin/sleep', '30')
        b.start()
        rc, hung = b.stop(10.0)
        self.assertEqual((rc, hung), (-signal.SIGTERM, False))
        self.assertIn('after SIGTERM', b.exit_problem())

    def test_crash(self):
        a = self.proc('/bin/sh', '-c', 'echo "panic: runtime error: index out of range"; '
                                       'echo goroutine 1; exit 2')
        a.start()
        a.popen.wait(10)
        self.assertFalse(a.alive())
        self.assertEqual(a.exit_problem(), 'agent-x exited unexpectedly with rc 2')
        self.assertIn('panic: runtime error', a.dead_problem())
        self.assertEqual(a.sanitizer_report(),
                         ['agent-x: panic: runtime error: index out of range'])
        with self.assertRaises(common.TestFail) as cm:
            a.kill()
        self.assertIn('exited unexpectedly with rc 2', str(cm.exception))
        # the runner's check of the processes reports it
        self.assertEqual(spdk_proc.stop_all([a]),
                         ['agent-x exited unexpectedly with rc 2',
                          'agent-x: panic: runtime error: index out of range'])
        # a start again keeps the earlier exit
        a.cmd = ['/bin/sleep', '30']
        a.start()
        self.assertEqual(a.past_exits, ['agent-x exited unexpectedly with rc 2'])
        a.kill()

    def test_refusals(self):
        a = self.proc('/bin/sleep', '30')
        with mock.patch.object(world.common, 'marker_refusal', return_value='not a test VM'):
            with self.assertRaises(spdk_proc.ProcError):
                a.start()
        with mock.patch.object(world.os, 'geteuid', return_value=1000):
            with self.assertRaises(spdk_proc.ProcError):
                a.start()
        b = self.proc(os.path.join(self.tmp.name, 'no-such-agent'))
        with self.assertRaises(spdk_proc.ProcError):
            b.start()
        self.assertIsNone(a.popen)
        with self.assertRaises(common.TestFail):
            a.kill()
        self.assertEqual(a.stop(), (None, False))

    def test_kill_stale(self):
        real = os.path.realpath(world.AGENT_BIN)
        links = {'11': real, '12': real + ' (deleted)', '13': '/usr/bin/other'}

        def readlink(p):
            pid = p.split(os.sep)[2]
            if pid not in links:
                raise OSError('gone')
            return links[pid]
        with mock.patch.object(world, '_STALE_KILLED', set()), \
                mock.patch.object(world.os, 'listdir', return_value=['11', '12', '13', '14',
                                                                     'self']), \
                mock.patch.object(world.os, 'readlink', side_effect=readlink), \
                mock.patch.object(world.os, 'kill') as kill:
            self.patches[-1].stop()         # the real kill_stale_agents
            try:
                self.assertEqual(world.kill_stale_agents(world.AGENT_BIN), [11, 12])
                self.assertEqual(world.kill_stale_agents(world.AGENT_BIN), [])     # once
            finally:
                self.patches[-1].start()
        self.assertEqual(kill.call_args_list, [mock.call(11, signal.SIGKILL),
                                               mock.call(12, signal.SIGKILL)])


if __name__ == '__main__':
    unittest.main()
