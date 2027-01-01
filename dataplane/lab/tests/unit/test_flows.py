# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows' pure helpers (the mapping of a store cluster to its leg blocks,
F3 diffs, the token-0 rows, counter deltas, the fill plans) and of the agreement between the
flows (flows.py's, flows_m5's, flows_m6's and flows_m7's), the suite's cases (lab/tests/run_lab.py)
and the recorded cases of scripts/vm-run.sh; every load on the host process names its pool. No
socket, no SPDK, no device."""

import ast
import importlib.util
import inspect
import os
import re
import subprocess
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
LAB = os.path.dirname(os.path.dirname(HERE))
ROOT = os.path.dirname(LAB)
sys.path.insert(0, LAB)

from dnvlab import bitmap, flows, flows_m5, flows_m6, flows_m7, flows_m8, flows_m10  # noqa: E402
from dnvlab import flows_m11  # noqa: E402
from dnvlab import flows_go  # noqa: E402
from dnvlab import goagents, model, names  # noqa: E402
from dnvlab import world  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)

MiB = sz.MiB


class AgentLogs:
    """A stand-in World of the agents' logs: agent_records(name, since) (since: a record
    count), agent_mark, agent_writes_since, dn_names, cn_names."""

    def __init__(self, logs):
        self.logs = logs

    def dn_names(self):
        return [n for n in self.logs if n.startswith('dn')]

    def cn_names(self):
        return [n for n in self.logs if n.startswith('cn')]

    def agent_mark(self, name):
        return len(self.logs.get(name, ()))

    def agent_records(self, name, since=0):
        return [dict(x) for x in self.logs.get(name, [])[since or 0:]]

    def agent_writes_since(self, name, since=0):
        return world.tgt_writes(self.agent_records(name, since))


class PureHelpers(unittest.TestCase):

    def test_result_reads_keys_as_attributes(self):
        r = flows.Result(a=1)
        self.assertEqual(r.a, 1)
        self.assertEqual(r['a'], 1)
        with self.assertRaises(AttributeError):
            r.missing

    def test_token0_given(self):
        """token0_given: the region counts of the token-0 bitmaps in the agent's "tgt rpc"
        records (params logged as an object or as JSON text), a call that failed, another
        token, a later piece of one bitmap and a read left out."""
        w = AgentLogs({'cn_a': [
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_set_data_regions',
             'params': {'name': 'm1', 'token': 0, 'region_count': 4}},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_set_data_regions',
             'params': '{"name": "m2", "token": 0, "region_count": 32}'},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_set_data_regions',
             'params': {'name': 'm2', 'token': 0, 'region_count': 32, 'offset': 8,
                        'more': False}},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_set_data_regions',
             'params': {'name': 'm3', 'token': 9, 'region_count': 2}},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_set_data_regions',
             'params': {'name': 'm4', 'token': 0, 'region_count': 2}, 'error': 'refused'},
            {'msg': 'cn timeline', 'event': 'token0'},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_get', 'params': {'name': 'm1'}}]})
        self.assertEqual(flows.token0_given(w, 'cn_a'), {'m1': 4, 'm2': 32})
        self.assertEqual(flows.token0_given(w, 'cn_a', 1), {'m2': 32})

    def test_agent_rpcs_and_sequences(self):
        w = AgentLogs({'cn_a': [
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_get', 'params': {'name': 'm'}},
            {'msg': 'tgt rpc', 'method': 'dnv_mirror_start', 'params': {'name': 'm'}},
            {'msg': 'cn timeline', 'event': 'mirrors_started'},
            {'msg': 'tgt rpc', 'method': 'bdev_lvol_load_lvstore',
             'params': {'bdev_name': 'c', 'lvs_name': 's'}, 'error': 'no answer'}],
            'dn1': [{'msg': 'tgt rpc', 'method': 'bdev_get_bdevs', 'params': {}}]})
        self.assertEqual([x['method'] for x in flows.agent_rpcs(w, 'cn_a')],
                         ['dnv_mirror_get', 'dnv_mirror_start', 'bdev_lvol_load_lvstore'])
        self.assertEqual(flows.write_lines(w, 'cn_a', 1),
                         ['dnv_mirror_start m', 'bdev_lvol_load_lvstore s -> error no answer'])
        self.assertEqual(flows.rpc_sequences(w, {'cn_a': 2, 'dn1': 0}),
                         {'cn_a': ['bdev_lvol_load_lvstore s -> error no answer']})
        self.assertEqual(flows.marks(w), {'dn1': 1, 'cn_a': 4})

    def test_settle(self):
        """settle: the syncups again while a row is pending, until every row is ok and the wait's
        condition holds; a refusal a repeat cannot change fails at once; the bound fails with the
        last rows."""
        def rows(*sts, code=None):
            out = goagents.Rows()
            for i, st in enumerate(sts):
                out.append({'object': 'o%d' % i, 'status': st, 'text': 't', 'field': 'f'})
            if code is not None:
                out.append({'object': 'cn_a reply', 'status': 'error', 'text': 'code',
                            'field': 'agent_reply', 'code': code})
            return out
        passes = iter([{'cn_a': rows('pending')}, {'cn_a': rows('ok')},
                       {'cn_a': rows('ok')}])
        flag = []
        with mock.patch.object(flows.time, 'sleep'):
            out = flows.settle(lambda: next(passes), 'x', until=lambda: flag.append(1) or
                               len(flag) > 1)
        self.assertEqual(out['cn_a'][0]['status'], 'ok')
        with self.assertRaises(common.TestFail) as cm:
            flows.settle(lambda: {'cn_a': rows('ok', code=1)}, 'x')
        self.assertIn('code', str(cm.exception))
        with mock.patch.object(flows.time, 'sleep'):
            out = flows.settle(lambda: {'cn_a': rows('ok', code=4)}, 'x',
                               allow=lambda r: r.get('code') == 4)
        clock = iter([0.0, 0.0, 200.0])
        with mock.patch.object(flows.time, 'sleep'), \
                mock.patch.object(flows.time, 'monotonic', side_effect=lambda: next(clock)):
            with self.assertRaises(common.TestFail) as cm:
                flows.settle(lambda: {'cn_a': rows('pending')}, 'x', timeout=10.0)
        self.assertIn('o0 pending', str(cm.exception))

    def test_settle_held_leg(self):
        """settle: a held leg's pending row (the agent's text for Leg.hold) is settled; another
        pending row of the same leg is not."""
        def rows(text):
            out = goagents.Rows()
            out.append({'object': 'c9', 'status': 'pending', 'text': text,
                        'field': 'leg_id_to_leg', 'ids': (7,)})
            return out
        with mock.patch.object(flows.time, 'sleep'):
            out = flows.settle(lambda: {'cn_a': rows(flows.LEG_HOLD_TEXT)}, 'x')
        self.assertEqual(out['cn_a'][0]['text'], "the leg's hold is set")
        clock = iter([0.0, 0.0, 200.0])
        with mock.patch.object(flows.time, 'sleep'), \
                mock.patch.object(flows.time, 'monotonic', side_effect=lambda: next(clock)):
            with self.assertRaises(common.TestFail) as cm:
                flows.settle(lambda: {'cn_a': rows('not attached')}, 'x', timeout=10.0)
        self.assertIn('c9 pending', str(cm.exception))

    def test_leg_hold_text_is_the_agents(self):
        """LEG_HOLD_TEXT is the CN agent's detailsLegHold (skipped without the Go sources)."""
        src = os.path.join(os.path.dirname(ROOT), 'agent', 'cnagent', 'legs.go')
        if not os.path.exists(src):
            self.skipTest('no Go sources')
        with open(src) as f:
            self.assertIn('detailsLegHold           = "%s"' % flows.LEG_HOLD_TEXT, f.read())

    def test_side_bytes_are_whole_extents(self):
        w = types.SimpleNamespace(pb_relay=None, extent_size=64 * MiB)
        lg = types.SimpleNamespace(side=types.SimpleNamespace(size=64 * MiB + 4096))
        self.assertEqual(flows.side_bytes(w, lg), 128 * MiB)
        lg.side.size = 64 * MiB
        self.assertEqual(flows.side_bytes(w, lg), 64 * MiB)
        lg.side.size = 1
        self.assertEqual(flows.side_bytes(w, lg), 64 * MiB)

    def test_usage_of(self):
        r = types.SimpleNamespace(cluster=1)
        p = types.SimpleNamespace(id=2)
        sl = types.SimpleNamespace(id=3, idx=0)
        st = types.SimpleNamespace(total_data_clusters=64, free_clusters=16, used_md_pages=10,
                                   total_md_pages=40)
        u = flows.usage_of(r, p, sl, st)
        self.assertEqual((u['used_clusters'], u['used_pct'], u['md_used_pct']),
                         (48, 75.0, 25.0))
        self.assertEqual(u['store'], names.slice_store(1, 2, 3))

    def test_checks_names(self):
        """The checks' reading of the agents' objects: ownership by name, hex compares, a leg
        export's shape, a wrapped side's bdev."""
        c, cn_id, sp = 0x11, 0x22, 0x33
        self.assertEqual(flows.owner_of(c, cn_id, 'mirrors', names.group_mirror(c, cn_id, sp, 4)),
                         sp)
        self.assertFalse(flows.owner_of(c, cn_id + 1, 'mirrors',
                                        names.group_mirror(c, cn_id, sp, 4)))
        self.assertEqual(flows.owner_of(c, cn_id, 'stores', names.slice_store(c, sp, 5)), sp)
        self.assertTrue(flows.same_hex('AB-cd', 'abcd'))
        self.assertFalse(flows.same_hex(None, 'ab'))
        lo, hi = flows.LEG_CNTLID
        sub = {'serial_number': names.serial(7), 'model_number': names.MODEL,
               'allow_any_host': False, 'min_cntlid': lo, 'max_cntlid': hi,
               'namespaces': [{'nsid': 1, 'bdev_name': 'b', 'uuid': 'U', 'nguid': 'N'}]}
        self.assertEqual(flows.export_problems(sub, 7, ('b',), 'u', 'n'), [])
        self.assertEqual(flows.export_problems(dict(sub, model_number='x'), 7), ['model x'])
        self.assertEqual(flows.hosts_of({'hosts': [{'nqn': 'h'}]}), ['h'])
        self.assertTrue(flows.has_listener({'listen_addresses': [{'traddr': 'a',
                                                                  'trsvcid': '1'}]}, 'a', 1))
        w = types.SimpleNamespace(record=types.SimpleNamespace(
            cluster=c, pool=lambda x: types.SimpleNamespace(id=sp)),
            wraps=lambda d: {names.side_alias(c, 9, sp, 8): {'kind': 'error'}})
        lg = types.SimpleNamespace(side=types.SimpleNamespace(dn=9, id=8))
        self.assertEqual(flows.side_wrapper(w, 'dn1', 'p', lg),
                         'EE_' + names.side_alias(c, 9, sp, 8))
        w.wraps = lambda d: {names.side_alias(c, 9, sp, 8): {'kind': 'delay'}}
        self.assertEqual(flows.side_wrapper(w, 'dn1', 'p', lg),
                         'dnv-%s-%s-dl-%s-%s' % tuple(names.hex16(x) for x in (c, 9, sp, 8)))
        w.wraps = lambda d: {}
        self.assertIsNone(flows.side_wrapper(w, 'dn1', 'p', lg))

    def test_growth_actions(self):
        groups = {(1, 10): 1, (1, 11): 1, (2, 20): 3, (3, 30): 2}
        limits = {1: 4, 2: 3, 3: 4}
        # one growth per pool per pass; a slice at its pool's limit is refused, never grown
        self.assertEqual(flows.growth_actions([(1, 10), (1, 11), (2, 20), (3, 30)], groups,
                                              limits),
                         ([(1, 10), (3, 30)], [(2, 20)]))
        self.assertEqual(flows.growth_actions([], groups, limits), ([], []))
        self.assertEqual(flows.growth_actions([(2, 20), (2, 20)], groups, limits), ([], [(2, 20)]))
        # an unknown slice or pool counts as at its limit (nothing grows that the record lacks)
        self.assertEqual(flows.growth_actions([(9, 90)], groups, limits), ([], [(9, 90)]))

    def test_auto_grow_phases(self):
        """Each phase's range crosses the mark of the store as it is, never fills it, and
        stays below the mark once the phase's growth is done; the last phase meets the
        limit."""
        d = flows.AUTO_GROW_DATA_MIB
        ends = [d * e // 8 for e in flows.AUTO_GROW_ENDS]
        self.assertEqual(len(ends), flows.AUTO_GROW_GROUPS)
        self.assertEqual(ends, sorted(ends))
        for k, hi in enumerate(ends):
            total = d * (k + 1)
            self.assertGreaterEqual(100.0 * hi / total, 50.0, k)    # crosses the mark
            self.assertLess(hi, total, k)                            # never a full store
            if k + 1 < flows.AUTO_GROW_GROUPS:
                self.assertLess(100.0 * hi / (total + d), 50.0, k)  # below it after the growth
        self.assertLessEqual(ends[-1], flows.AUTO_GROW_GROUPS * d)  # inside the volume

    def test_new_clusters(self):
        self.assertEqual(flows.new_clusters([[0, 8]], [[0, 9]]), [8])
        self.assertEqual(flows.new_clusters([[0, 8], [20, 2]], [[0, 10], [20, 3]]),
                         [8, 9, 22])
        self.assertEqual(flows.new_clusters([[0, 8]], [[0, 8]]), [])

    def test_member_of_and_leg_lba(self):
        cs = sz.CLUSTER_SIZE
        layout = [bitmap.Member(0, 'md', 0, 8 * MiB, 'present'),
                  bitmap.Member(1, 'd0', 8 * MiB, 256 * MiB, 'present'),
                  bitmap.Member(2, 'd1', 264 * MiB, 256 * MiB, 'present')]
        self.assertEqual(flows.member_of(layout, 0).bdev, 'md')
        self.assertEqual(flows.member_of(layout, 7).bdev, 'md')
        self.assertEqual(flows.member_of(layout, 8).bdev, 'd0')
        self.assertEqual(flows.member_of(layout, 263).bdev, 'd0')
        self.assertEqual(flows.member_of(layout, 264).bdev, 'd1')
        self.assertIsNone(flows.member_of(layout, 520))
        d0 = layout[1]
        off = sz.mirror_data_offset(32)           # 1 MiB for a 256 MiB mirror
        self.assertEqual(off, MiB)
        # store cluster 8 is d0's first: leg byte = data offset
        self.assertEqual(flows.leg_lba(8, 0, d0, off), off // 4096)
        # block 5 of store cluster 10: 2 clusters into d0
        self.assertEqual(flows.leg_lba(10, 5, d0, off), (off + 2 * cs) // 4096 + 5)
        with self.assertRaises(ValueError):
            flows.leg_lba(7, 0, d0, off)

    def test_counter_delta(self):
        a = {'m1': {'writes': 5, 'write_zeroes': 1}, 'm2': {'writes': 1}}
        b = {'m1': {'writes': 7, 'write_zeroes': 4}, 'm2': {'writes': 10}, 'm3': {'writes': 2}}
        self.assertEqual(flows.counter_delta(a, b, 'writes', ['m1']), 2)
        self.assertEqual(flows.counter_delta(a, b, 'write_zeroes', ['m1', 'm2']), 3)
        self.assertEqual(flows.counter_delta(a, b, 'writes'), 2 + 9 + 2)

    def test_named(self):
        probs = ['cn_a: gate of namespace 1: mode fail_all, want pass',
                 'dn1: leg 0000000000000006: hosts [a, b], want [a]']
        self.assertTrue(flows.named(probs, 'cn_a', 'gate of namespace 1', 'fail_all'))
        self.assertTrue(flows.named(probs, 'dn1', '0000000000000006', 'b'))
        self.assertFalse(flows.named(probs, 'cn_a', 'hosts'))
        self.assertFalse(flows.named([], 'x'))

    def test_rpc_line(self):
        self.assertEqual(flows.rpc_line({'method': 'dnv_mirror_create',
                                         'params': {'name': 'm', 'legs': ['a']}}),
                         'dnv_mirror_create m')
        self.assertEqual(flows.rpc_line({'method': 'nvmf_subsystem_add_host',
                                         'params': {'nqn': 'q', 'host': 'h'}}),
                         'nvmf_subsystem_add_host q')
        self.assertEqual(flows.rpc_line({'method': 'bdev_lvol_create_lvstore',
                                         'params': {'bdev_name': 'c', 'lvs_name': 's'},
                                         'error': {'code': -17}}),
                         'bdev_lvol_create_lvstore s -> error -17')
        self.assertEqual(flows.rpc_line({'method': 'framework_start_init', 'params': None,
                                         'refused': True}),
                         'framework_start_init -> refused')
        self.assertEqual(flows.rpc_line({'method': 'nvmf_create_subsystem',
                                         'params': '{"nqn": "q", "serial_number": "s"}',
                                         'error': 'File exists'}),
                         'nvmf_create_subsystem q -> error File exists')
        self.assertEqual(flows.rpc_params({'params': 'not json'}), {})

    def test_problem_rows_and_check_rows(self):
        rows = goagents.Rows()
        rows.ok('a', 'fine')
        rows.pending('m', 'running without x (re-add is M6)')
        rows.error('b', 'broken')
        self.assertEqual([r['object'] for r in flows.problem_rows(rows)], ['m', 'b'])
        allow = lambda r: r['object'] == 'm'          # noqa: E731
        self.assertEqual([r['object'] for r in flows.problem_rows(rows, allow)], ['b'])
        with self.assertRaises(common.TestFail) as cm:
            flows.check_rows(rows, 'cn_a: test', allow)
        self.assertIn('b error: broken', str(cm.exception))
        self.assertNotIn('re-add', str(cm.exception))
        ok = goagents.Rows()
        ok.ok('a')
        self.assertIs(flows.check_rows(ok, 'x'), ok)

    def test_fill_plans(self):
        s = sz.SliceSizes(256 * MiB, 4)
        md = model.Group(1, model.META, 'u', s.md_size)
        d0 = model.Group(2, model.DATA, 'u', 256 * MiB)
        md_leg = model.Leg(3, model.Side(4, 1, s.md_side_size))
        d_leg = model.Leg(5, model.Side(6, 1, s.data_side_size))
        self.assertEqual(flows.head_and_tail_plan(md, md_leg), [(0, 16)])
        blocks = s.data_side_size // 4096
        self.assertEqual(flows.head_and_tail_plan(d0, d_leg),
                         [(0, 16), (blocks - flows.SIDE_CONTROL_BLOCKS,
                                    flows.SIDE_CONTROL_BLOCKS)])
        plan = flows.data_head_plan(32)
        self.assertEqual(plan(md, md_leg), [])
        self.assertEqual(plan(d0, d_leg), [(s.data_data_offset // 4096, 32 * 256)])
        # the filled area is the data area's first clusters, within the side
        lba, n = plan(d0, d_leg)[0]
        self.assertLessEqual((lba + n) * 4096, s.data_side_size)

    def test_cmp(self):
        out = []
        flows._cmp(out, 'p', 'x', 1, 1)
        flows._cmp(out, 'p', 'y', 1, 2)
        flows._cmp(out, 'p', 'z', 5, '>= 6', 5 >= 6)
        self.assertEqual(out, ['p: y 1, want 2', "p: z 5, want '>= 6'"])


class CloneSteps(unittest.TestCase):
    """flows_m10's worker steps on the protocol: the hydration's knobs in the relay (tune, hold),
    the wait for a hydrate call running and the source's read limit, the hydrate calls read from
    the agent's log, the has-data read (GetThinDeviceBm's
    bitmaps mapped through the stripes), the rows a converge may have while a clone hydrates or
    while a volume is degraded with no clone, an agent record's time, and a detach (a normal
    one and a forced one) as the agent's log shows it."""

    def world(self, slices=1):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2', 'dn3')):
            r.add_dn(n, 4421 + i, '127.0.0.1', '%s.img' % n, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        r.create_pool('p1', ['cn_a', 'cn_b'], slices=slices)
        r.create_pool('p2', ['cn_b', 'cn_a'], slices=slices)
        args = types.SimpleNamespace(hydrate_batch=8, hydrate_pause_s=0.2)
        return types.SimpleNamespace(record=r, args=args, extent_size=64 * MiB)

    def test_tune_and_hold(self):
        w = self.world()
        rl = flows_m10.goagents.relay_of(w)
        sp = w.record.pool('p2').id
        with mock.patch.object(flows_m10.goagents, 'sync_cns') as sync:
            flows_m10.tune(w, 'p2')
            self.assertEqual(rl.hydrate[(sp, None)], (8, 200))
            flows_m10.hold(w, 'p2')
            self.assertEqual(rl.hydrate[(sp, None)], (flows_m10.HOLD_BATCH,
                                                      flows_m10.HOLD_PAUSE_MS))
            flows_m10.tune(w, 'p2', 1, 0.3)             # held: kept until let go
            self.assertEqual(rl.hydrate[(sp, None)][1], flows_m10.HOLD_PAUSE_MS)
            flows_m10.hold(w, 'p2', False)
            self.assertEqual(rl.hydrate[(sp, None)], (1, 300))
        self.assertEqual(sync.call_count, 0)            # no clone yet: nothing to send

    def test_busy_retry(self):
        busy = flows_m10.lrpc.RpcError(-16, 'Device or resource busy')
        fn = mock.Mock(side_effect=[busy, busy, 'read'])
        with mock.patch.object(flows_m10.time, 'sleep'):
            self.assertEqual(flows_m10.busy_retry(fn, 'x'), 'read')
        self.assertEqual(fn.call_count, 3)
        other = flows_m10.lrpc.RpcError(-19, 'No such device')
        fn = mock.Mock(side_effect=[other, 'read'])
        with self.assertRaises(flows_m10.lrpc.RpcError):    # only busy is tried again
            flows_m10.busy_retry(fn, 'x')
        self.assertEqual(fn.call_count, 1)
        fn = mock.Mock(side_effect=busy)
        with mock.patch.object(flows_m10.time, 'sleep'), \
                self.assertRaises(flows_m10.lrpc.RpcError):  # busy past the bound
            flows_m10.busy_retry(fn, 'x', timeout=0.0)

    def test_wait_hydrate_call_and_read_limit(self):
        """wait_hydrate_call: the clone's lvols read on the primary, round after round, until one
        answers -EBUSY (a hydrate call runs on it): that lvol's alias; another error ends the
        wait; never busy, the bound. source_read_limit: the read limit on the volume's bdev at
        the pool's primary."""
        w = self.world(slices=2)
        r = w.record
        p2 = r.pool('p2')
        a0, a1 = sorted(names.volume_alias(r.cluster, p2.id, x.id, 9) for x in p2.slices)
        busy = flows_m10.lrpc.RpcError(-16, 'Device or resource busy')
        cl = mock.Mock()
        cl.call.side_effect = [{}, {}, {}, busy]
        with mock.patch.object(flows_m10.flows, 'prim_name', return_value='cn_b'), \
                mock.patch.object(flows_m10.flows, 'clients', return_value=lambda _n: cl), \
                mock.patch.object(flows_m10.flows, 'volume_bdev', return_value='bd') as vb, \
                mock.patch.object(common.time, 'sleep'):
            self.assertEqual(flows_m10.wait_hydrate_call(w, 'p2', 9, 'x'), a1)
            self.assertEqual([c.args[1]['name'] for c in cl.call.call_args_list],
                             [a0, a1, a0, a1])
            self.assertEqual({c.args[0] for c in cl.call.call_args_list},
                             {'bdev_lvol_get_allocated_clusters'})
            cl.call.side_effect = flows_m10.lrpc.RpcError(-19, 'No such device')
            with self.assertRaises(common.TestFail):
                flows_m10.wait_hydrate_call(w, 'p2', 9, 'x')
            cl.call.side_effect = None
            cl.call.return_value = {}
            with self.assertRaises(common.TestFail):
                flows_m10.wait_hydrate_call(w, 'p2', 9, 'x', timeout=0.0)
            cl.call.reset_mock()
            v = r.add_volume(r.pool('p1'), 'v1', 64 * MiB)
            flows_m10.source_read_limit(w, r.pool('p1'), v, flows_m10.SLOW_MIB_S)
        cl.call.assert_called_once_with('bdev_set_qos_limit', {
            'name': 'bd', 'r_mbytes_per_sec': flows_m10.SLOW_MIB_S})
        self.assertEqual(vb.call_args.args[2:], (v, 'cn_b'))

    def test_has_data(self):
        w = self.world()
        r = w.record
        p1 = r.pool('p1')
        v = r.add_volume(p1, 'v1', 64 * MiB)
        ss = r.add_subsystem(p1, hosts=[])
        ns = r.add_namespace(p1, ss.id, v.id)
        with self.assertRaises(common.TestFail):        # a namespace passes writes
            flows_m10.has_data(w, 'p1', v.id, 'p2')
        r.set_parked(p1, ns.id)
        # GetThinDeviceBm's sense: a set bit is a cluster that holds no data
        bm = bytes([0b11011010, 0xff, 0b01111111]) + bytes([0xff] * 5)
        with mock.patch.object(flows_m10, 'wait_drained') as wd, \
                mock.patch.object(flows_m10.goagents, 'thin_device_bitmaps',
                                  return_value={0: bm}):
            hd, vcs = flows_m10.has_data(w, 'p1', v.id, 'p2')
        self.assertEqual(wd.call_count, 1)
        self.assertEqual(vcs, [0, 2, 5, 23])
        self.assertEqual(hd, {0: [[0, 1], [2, 1], [5, 1], [23, 1]]})

    def test_hydrate_calls_and_events(self):
        w = self.world()
        r = w.record
        p2 = r.pool('p2')
        alias = names.volume_alias(r.cluster, p2.id, p2.slices[0].id, 9)
        logs = AgentLogs({'cn_b': [
            {'msg': 'tgt rpc', 'method': 'bdev_lvol_hydrate',
             'params': {'name': alias, 'start_cluster': 0, 'num_clusters': 4}},
            {'msg': 'tgt rpc', 'method': 'bdev_lvol_hydrate',
             'params': {'name': alias, 'start_cluster': 4, 'num_clusters': 4},
             'error': 'no answer'},
            {'msg': 'tgt rpc', 'method': 'bdev_lvol_hydrate',
             'params': {'name': 'other/c3-x', 'start_cluster': 0, 'num_clusters': 1}},
            {'msg': 'cn timeline', 'event': 'source_reset', 'clone_id': names.hex16(9),
             'reset': '1.2.3.4:4420 (2)', 'time': '2026-12-19T10:00:01.123456789Z'}]})
        w.agent_records = logs.agent_records
        self.assertEqual(flows_m10.hydrate_calls(w, 'p2', 9, node='cn_b'), (1, 1))
        self.assertEqual(flows_m10.hydrate_targets(w, 'p2', 9, 'cn_b', 0), set(range(8)))
        ev = flows_m10.clone_events(w, 'cn_b', 0, 'source_reset')
        self.assertEqual(len(ev), 1)
        self.assertAlmostEqual(flows_m10.record_time(ev[0]) % 60, 1.123456, places=5)
        self.assertIsNone(flows_m10.record_time({'time': 'yesterday'}))

    def test_allow_rows(self):
        src = {'status': 'missing', 'field': 'clone_id_to_source', 'text': 'no source controller',
               'object': 'x'}
        left = {'status': 'pending', 'field': 'agent_reply', 'code': 4, 'object': 'cn_b leftover',
                'text': 'code 4'}
        p71 = {'status': 'pending', 'field': 'td_id_to_volume.slice_id_to_lvol', 'object': 'a',
               'text': 'its origin is a clone that hydrates still: the take waits'}
        bad = {'status': 'error', 'field': 'grp_id_to_mirror', 'object': 'm', 'text': 'x'}
        self.assertTrue(flows_m10.allow_clone(src) and flows_m10.allow_clone(left))
        self.assertFalse(flows_m10.allow_clone(p71) or flows_m10.allow_clone(bad))
        self.assertTrue(flows_m10.allow_p71(p71))
        self.assertFalse(flows_m10.allow_p71(bad))

    @staticmethod
    def rpc(method, err=None, **params):
        x = {'msg': 'tgt rpc', 'method': method, 'params': params}
        if err:
            x['error'] = err
        return x

    @staticmethod
    def detached(td, forced):
        return {'msg': 'cn timeline', 'event': 'clone_detached', 'td': names.hex16(td),
                'forced': forced}

    def test_detach_problems(self):
        """detach_problems: every slice's lvol a detach that answered before the agent's
        clone_detached event of the volume (a confirming call with no parent counts), the
        event's forced flag; a call that failed or came after the event does not count."""
        w = self.world(slices=2)
        r = w.record
        p2 = r.pool('p2')
        a0, a1 = (names.volume_alias(r.cluster, p2.id, x.id, 9) for x in p2.slices)
        det = 'bdev_lvol_detach_parent_bdev'
        logs = AgentLogs({'cn_b': [
            self.rpc(det, name=a0, parent='src'), self.rpc(det, name=a1),
            self.detached(9, False)]})
        w.agent_records = logs.agent_records
        self.assertEqual(flows_m10.detach_problems(w, 'p2', 9, 'cn_b'), [])
        self.assertEqual(flows_m10.detach_problems(w, 'p2', 9, 'cn_b', forced=False), [])
        self.assertEqual(len(flows_m10.detach_problems(w, 'p2', 9, 'cn_b', forced=True)), 1)
        # a1's call failed and its answer came after the event: a1 is named
        logs.logs['cn_b'] = [self.rpc(det, name=a0, parent='src'),
                             self.rpc(det, 'EIO', name=a1), self.detached(9, False),
                             self.rpc(det, name=a1)]
        probs = flows_m10.detach_problems(w, 'p2', 9, 'cn_b')
        self.assertEqual(len(probs), 1)
        self.assertIn(a1, probs[0])
        # no event: the agent never held it detached
        logs.logs['cn_b'] = [self.rpc(det, name=a0), self.rpc(det, name=a1)]
        self.assertIn('no clone_detached', flows_m10.detach_problems(w, 'p2', 9, 'cn_b')[0])
        # from a mark on
        logs.logs['cn_b'] = [self.rpc(det, name=a0), self.rpc(det, name=a1),
                             self.detached(9, False), self.detached(9, False)]
        self.assertEqual(len(flows_m10.detach_problems(w, 'p2', 9, 'cn_b', since=2)), 2)

    def forced_log(self, r, p2, td, cn, slices, **bad):
        """An agent log of a forced detach of volume td of p2 on CN cn as the agent sends it,
        with the defects named in bad: a part missing (suspend, resume, views, ctrlr), a
        detach with no parent (parent), a hydrate call after the suspend (hydrate), the forced
        pass's reset of the source (reset: a read of the lvols answered busy)."""
        al = [names.volume_alias(r.cluster, p2.id, x.id, td) for x in p2.slices]
        gate = names.ns_gate(r.cluster, cn, p2.id, 5)
        ctrlr = names.clone_src_ctrlr(r.cluster, cn, p2.id, td)
        log = [self.rpc('bdev_lvol_hydrate', name=al[0], start_cluster=0, num_clusters=1)]
        if bad.get('reset'):
            log.append({'msg': 'cn timeline', 'event': 'source_reset',
                        'clone_id': names.hex16(td), 'why': 'forced_detach',
                        'cause': 'a read of the clone\'s lvols answered busy'})
        if not bad.get('suspend'):
            log.append(self.rpc('dnv_gate_suspend', name=gate, deadline_ms=10000,
                                action='resume'))
        if bad.get('hydrate'):
            log.append(self.rpc('bdev_lvol_hydrate', name=al[0], start_cluster=1,
                                num_clusters=1))
        for a in al:
            log.append(self.rpc('bdev_lvol_detach_parent_bdev', name=a,
                                parent='' if bad.get('parent') else ctrlr + 'n1'))
        if not bad.get('resume'):
            log.append(self.rpc('dnv_gate_resume', name=gate))
        log.append(self.detached(td, True))
        if slices > 1 and not bad.get('views'):
            for x in p2.slices:
                log.append(self.rpc('dnv_stripe_view_delete',
                                    name=names.clone_view(r.cluster, cn, p2.id, td, x.idx)))
        if not bad.get('ctrlr'):
            log.append(self.rpc('bdev_nvme_detach_controller', name=ctrlr))
        return log

    def test_forced_detach_problems(self):
        """forced_detach_problems: the gate suspended (deadline, action resume) before the
        detaches and resumed after, one detach per slice naming its parent, no hydrate call from
        the suspend on (one before it, the call in flight the stop waited for, is fine), no
        reset of the clone's source, the event forced, the views deleted and the source's
        controller detached after."""
        for slices in (1, 4):
            w = self.world(slices=slices)
            r = w.record
            p2 = r.pool('p2')
            cn = r.cn('cn_b').id
            exp = types.SimpleNamespace(ns=5)
            logs = AgentLogs({'cn_b': self.forced_log(r, p2, 9, cn, slices)})
            w.agent_records = logs.agent_records
            self.assertEqual(flows_m10.forced_detach_problems(w, 'p2', 9, exp, 'cn_b'), [],
                             slices)
            parts = ['suspend', 'hydrate', 'parent', 'resume', 'ctrlr', 'reset'] + (
                ['views'] if slices > 1 else [])
            for part in parts:
                logs.logs['cn_b'] = self.forced_log(r, p2, 9, cn, slices, **{part: True})
                self.assertTrue(flows_m10.forced_detach_problems(w, 'p2', 9, exp, 'cn_b'),
                                (slices, part))
            # a reset of another clone's source is not this one's
            logs.logs['cn_b'] = self.forced_log(r, p2, 9, cn, slices)
            logs.logs['cn_b'].insert(0, {'msg': 'cn timeline', 'event': 'source_reset',
                                         'clone_id': names.hex16(10)})
            self.assertEqual(flows_m10.forced_detach_problems(w, 'p2', 9, exp, 'cn_b'), [])
            # a second detach of a slice is not the forced path's one
            logs.logs['cn_b'] = self.forced_log(r, p2, 9, cn, slices)
            logs.logs['cn_b'].insert(-1, self.rpc('bdev_lvol_detach_parent_bdev', name=(
                names.volume_alias(r.cluster, p2.id, p2.slices[0].id, 9))))
            self.assertTrue(flows_m10.forced_detach_problems(w, 'p2', 9, exp, 'cn_b'))
            # a normal detach's event
            logs.logs['cn_b'] = [x if x.get('event') != 'clone_detached' else
                                 self.detached(9, False)
                                 for x in self.forced_log(r, p2, 9, cn, slices)]
            self.assertTrue(flows_m10.forced_detach_problems(w, 'p2', 9, exp, 'cn_b'))

    def test_allow_degraded_and_volume_rows(self):
        """allow_degraded: allow_clone's rows, and the volume's own rows while its lvols are
        degraded with no clone (the lvol's error with RES_REASON_VOLUME_DEGRADED, the pending
        rows of the volume and of its namespaces' gates, the stripe's missing row), of its pool
        only, never another missing row; volume_rows picks
        a field's rows of one id of one pool."""
        w = self.world()
        r = w.record
        p1, p2 = r.pool('p1'), r.pool('p2')
        v = r.add_volume(p2, 'v3', 64 * MiB)
        ss = r.add_subsystem(p2, hosts=[])
        ns = r.add_namespace(p2, ss.id, v.id)
        alias = names.volume_alias(r.cluster, p2.id, p2.slices[0].id, v.id)
        gate = names.ns_gate(r.cluster, r.cn('cn_a').id, p2.id, ns.id)
        lv = {'status': 'error', 'field': 'td_id_to_volume.slice_id_to_lvol', 'object': alias,
              'ids': (v.id, p2.slices[0].id), 'reason': flows_m10.DEGRADED, 'text': 'degraded'}
        gr = {'status': 'pending', 'field': 'ns_id_to_gate', 'object': gate, 'ids': (ns.id,),
              'reason': 'RES_REASON_NONE', 'text': 'volume not ready: no base'}
        other = dict(lv, object=names.volume_alias(r.cluster, p1.id, p1.slices[0].id, v.id))
        lost = dict(lv, reason='RES_REASON_VOLUME_LOST')
        allow = flows_m10.allow_degraded(w, 'p2', v.id)
        self.assertTrue(allow(lv) and allow(gr))
        self.assertTrue(allow({'status': 'pending', 'field': 'agent_reply', 'code': 4,
                               'object': 'cn_a leftover'}))
        self.assertFalse(allow(other) or allow(lost))
        self.assertFalse(allow(dict(gr, ids=(ns.id + 1,))))
        self.assertFalse(allow(dict(lv, ids=(v.id + 1, p2.slices[0].id))))
        st = {'status': 'missing', 'field': 'td_id_to_volume.stripe_info',
              'object': names.stripe(r.cluster, r.cn('cn_a').id, p2.id, v.id), 'ids': (v.id,),
              'reason': 'RES_REASON_NONE', 'text': 'no stripe'}
        self.assertTrue(allow(st))
        self.assertFalse(allow(dict(st, ids=(v.id + 1,))))
        self.assertFalse(allow(dict(st, object=names.stripe(r.cluster, r.cn('cn_a').id, p1.id,
                                                             v.id))))
        self.assertFalse(allow(dict(lv, status='missing', reason='RES_REASON_NONE',
                                    text='no lvol')))
        rows = [lv, gr, other, dict(lv, ids=(v.id + 1, 0))]
        self.assertEqual(flows_m10.volume_rows(rows, p2, v.id,
                                               'td_id_to_volume.slice_id_to_lvol'), [lv])
        self.assertEqual(flows_m10.volume_rows(rows, p2, ns.id, 'ns_id_to_gate'), [gr])


class SinglePath(unittest.TestCase):
    """flows_m11.single_path (a): the old primary's deposed teardown (its agent's timeline: the
    freeze, then 'deposed') came with the single-path write in flight."""

    def deposition(self, evs, t0, alive=True):
        wr = types.SimpleNamespace(t0=t0, res=None, is_alive=lambda: alive)
        p = types.SimpleNamespace(name='p1')
        with mock.patch.object(flows_m11.fo, 'pool_timeline', return_value=evs) as tl:
            out = flows_m11._deposition(object(), 'cn_a', 7, p, wr)
        self.assertEqual(tl.call_args[0][1:], ('cn_a', 7, p))
        return out

    def test_in_flight_at_the_freeze(self):
        evs = [{'event': 'term', 'mono': 9.0}, {'event': 'frozen', 'mono': 14.5},
               {'event': 'unloaded', 'mono': 14.6}, {'event': 'deposed', 'mono': 14.75},
               {'event': 'frozen', 'mono': 30.0}]
        self.assertEqual(self.deposition(evs, 10.25), {'in_flight_s': 4.25,
                                                       'teardown_s': 0.25})

    def test_not_in_flight(self):
        evs = [{'event': 'frozen', 'mono': 14.5}, {'event': 'deposed', 'mono': 14.75}]
        with self.assertRaises(common.TestFail):        # the write went after the freeze
            self.deposition(evs, 15.0)
        with self.assertRaises(common.TestFail):        # it never went
            self.deposition(evs, None)
        with self.assertRaises(common.TestFail):        # the teardown ended it
            self.deposition(evs, 10.0, alive=False)
        with self.assertRaises(common.TestFail):        # no deposed teardown logged
            self.deposition([{'event': 'frozen', 'mono': 14.5}], 10.0)


class SuiteAgreement(unittest.TestCase):
    """The flows, the suite's cases and the recorded cases of scripts/vm-run.sh agree."""

    @classmethod
    def setUpClass(cls):
        spec = importlib.util.spec_from_file_location(
            'run_lab', os.path.join(LAB, 'tests', 'run_lab.py'))
        cls.run_lab = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.run_lab)

    def test_suite_cases_are_the_flows(self):
        self.assertEqual(self.run_lab.S.name, 'lab')
        self.assertEqual([n for n, _ in self.run_lab.S.cases], list(flows_go.LAB_FLOWS))
        self.assertEqual(flows_m5.LAB_FLOWS, flows.M4_FLOWS + flows_m5.M5_FLOWS)
        self.assertEqual(flows_m6.LAB_FLOWS, flows_m5.LAB_FLOWS + flows_m6.M6_FLOWS)
        self.assertEqual(flows_m7.LAB_FLOWS, flows_m6.LAB_FLOWS + flows_m7.M7_FLOWS)
        self.assertEqual(flows_m8.LAB_FLOWS, flows_m7.LAB_FLOWS + flows_m8.M8_FLOWS)
        self.assertEqual(flows_m8.M8_FLOWS, ('stripe_no_space',))
        self.assertEqual(flows_m8.ONE_SLICE_FLOWS, flows_m6.M6_FLOWS)
        self.assertEqual(flows_m8.sliced_flows(),
                         flows.M4_FLOWS + flows_m5.M5_FLOWS + flows_m7.M7_FLOWS
                         + flows_m8.M8_FLOWS)
        # the clone and transfer cases after the stripe case; clone, clone_takeover and
        # clone_force_delete also at several slices
        self.assertEqual(flows_m10.LAB_FLOWS, flows_m8.LAB_FLOWS + flows_m10.M10_FLOWS)
        self.assertEqual(flows_m10.ONE_SLICE_FLOWS,
                         flows_m8.ONE_SLICE_FLOWS + flows_m10.M10_ONE_SLICE)
        self.assertEqual(flows_m10.sliced_flows(),
                         flows_m8.sliced_flows() + ('clone', 'clone_takeover',
                                                    'clone_force_delete'))
        for n in flows_m10.M10_FLOWS:
            self.assertTrue(callable(getattr(flows_m10, n)), n)
        # single_path after the clone and transfer cases, at one slice only
        self.assertEqual(flows_m11.LAB_FLOWS, flows_m10.LAB_FLOWS + flows_m11.M11_FLOWS)
        self.assertEqual(flows_m11.ONE_SLICE_FLOWS,
                         flows_m10.ONE_SLICE_FLOWS + flows_m11.M11_FLOWS)
        # the cases the Go agents add, after single_path, every one at one slice only but
        # shared_volume
        self.assertEqual(flows_go.LAB_FLOWS, flows_m11.LAB_FLOWS + flows_go.GO_FLOWS)
        self.assertEqual(flows_go.ONE_SLICE_FLOWS,
                         flows_m11.ONE_SLICE_FLOWS + flows_go.GO_ONE_SLICE)
        self.assertEqual(flows_go.sliced_flows(), flows_m11.sliced_flows() + ('shared_volume',))
        # the suite's own description (--help, --list) states both counts
        self.assertIn('"lab", %d at one slice.' % len(flows_go.LAB_FLOWS), self.run_lab.__doc__)
        self.assertIn('%d cases at four slices' % len(flows_go.sliced_flows()),
                      self.run_lab.__doc__)
        for n in flows_go.GO_FLOWS:
            self.assertTrue(callable(getattr(flows_go, n)), n)
        for n in flows.M4_FLOWS:
            self.assertTrue(callable(getattr(flows, n)), n)
        for n in flows_m5.M5_FLOWS:
            self.assertTrue(callable(getattr(flows_m5, n)), n)
        for n in flows_m6.M6_FLOWS:
            self.assertTrue(callable(getattr(flows_m6, n)), n)
            self.assertIn(n, flows_m6.M6_WORLD)
        for n in flows_m7.M7_FLOWS:
            self.assertTrue(callable(getattr(flows_m7, n)), n)
        for n in flows_m8.M8_FLOWS:
            self.assertTrue(callable(getattr(flows_m8, n)), n)

    def test_every_case_builds_its_world_and_calls_its_flow(self):
        """Each case of the suite run with a stand-in World and stand-in flows: the World is
        built with arguments world.World takes and needs that are lab options, the flow called
        with arguments its own signature takes (a renamed World parameter or flow argument
        otherwise shows only on the lane, as a TypeError)."""
        sig = inspect.signature(world.World)
        made = []

        class StandIn:
            def __init__(self, *a, **kw):
                b = sig.bind(*a, **kw)            # TypeError on a call World does not take
                world.options(None, b.arguments.get('needs'))   # ValueError: no lab option
                made.append(b.arguments.get('needs'))

            def __enter__(self):
                return self

            def __exit__(self, *_e):
                return False

        def stand_in_for(fn, called):
            fsig = inspect.signature(fn)

            def run(*a, **kw):
                fsig.bind(*a, **kw)               # TypeError on a call the flow does not take
                called.append(fn.__name__)
            run.world_needs = getattr(fn, 'world_needs', None)
            return run

        mods = [(flows, flows.M4_FLOWS), (flows_m5, flows_m5.M5_FLOWS),
                (flows_m6, flows_m6.M6_FLOWS), (flows_m7, flows_m7.M7_FLOWS),
                (flows_m8, flows_m8.M8_FLOWS), (flows_m10, flows_m10.M10_FLOWS),
                (flows_m11, flows_m11.M11_FLOWS), (flows_go, flows_go.GO_FLOWS)]
        for name, case in self.run_lab.S.cases:
            called = []
            made.clear()
            with mock.patch.object(self.run_lab.world, 'World', StandIn):
                patches = [mock.patch.object(m, n, stand_in_for(getattr(m, n), called))
                           for m, ns in mods for n in ns]
                for x in patches:
                    x.start()
                try:
                    case(mock.Mock(tdir='/nonexistent/%s' % name))
                finally:
                    for x in patches:
                        x.stop()
            self.assertEqual(called, [name], name)
            self.assertEqual(len(made), 1, name)
            if name in flows_m6.M6_FLOWS:
                self.assertEqual(made[0], flows_m6.M6_WORLD[name], name)
            if name == 'takeover':
                self.assertEqual(made[0], {'addrs': True, 'dn_disk_gib': 8})
            if name == 'stripe_no_space':
                self.assertEqual(made[0], {'slices': 4})

    def test_one_slice_cases_refused_at_several_slices(self):
        """At --slices above 1 a leg-operation case fails at once, before its World is made; at
        one slice it runs; the other cases do not refuse."""
        made = []

        class StandIn:
            def __init__(self, *a, **kw):
                made.append(kw.get('needs'))

            def __enter__(self):
                return self

            def __exit__(self, *_e):
                return False
        cases = dict(self.run_lab.S.cases)
        for slices in (4, 2):
            for name in flows_go.ONE_SLICE_FLOWS:
                made.clear()
                ctx = mock.Mock(tdir='/nonexistent/%s' % name,
                                args=world.options(None, {'slices': slices}))
                mod = flows_m6 if name in flows_m6.M6_FLOWS else (
                    flows_m11 if name in flows_m11.M11_FLOWS else
                    flows_go if name in flows_go.GO_FLOWS else flows_m10)
                with mock.patch.object(self.run_lab.world, 'World', StandIn), \
                        mock.patch.object(mod, name) as fn:
                    with self.assertRaises(common.TestFail) as e:
                        cases[name](ctx)
                    fn.assert_not_called()
                self.assertEqual(made, [], name)
                msg = str(e.exception)
                self.assertIn('one slice only', msg)
                # it names the one-slice cases from the lists, and no outside ids
                self.assertNotRegex(msg, r'\bplan\b|\bM\d+\b')
                if name in flows_m11.ONE_SLICE_FLOWS:
                    for n in flows_m10.M10_ONE_SLICE + flows_m11.M11_FLOWS:
                        self.assertIn(n, msg)
        for name in ('md_leg_fail_readd', 'host_io', 'stripe_no_space', 'clone', 'transfer'):
            made.clear()
            mod = flows_m6 if name in flows_m6.M6_FLOWS else (
                flows_m8 if name in flows_m8.M8_FLOWS else
                flows_m10 if name in flows_m10.M10_FLOWS else flows)
            slices = 1 if name in flows_go.ONE_SLICE_FLOWS else 4
            ctx = mock.Mock(tdir='/nonexistent/%s' % name,
                            args=world.options(None, {'slices': slices}))
            with mock.patch.object(self.run_lab.world, 'World', StandIn), \
                    mock.patch.object(mod, name) as fn:
                cases[name](ctx)
                fn.assert_called_once()
            self.assertEqual(len(made), 1, name)

    def vm_run_text(self):
        with open(os.path.join(ROOT, 'scripts', 'vm-run.sh')) as f:
            return f.read()

    def test_vm_run_records_the_cases(self):
        text = self.vm_run_text()
        m = re.search(r'^\s*\[lab\]="([^"]*)"', text, re.M)
        self.assertIsNotNone(m, 'no LANE_CASES[lab] list in scripts/vm-run.sh')
        self.assertEqual(m.group(1).split(), list(flows_go.LAB_FLOWS))
        m = re.search(r'^LAB_ONE_SLICE="([^"]*)"', text, re.M)
        self.assertIsNotNone(m, 'no LAB_ONE_SLICE list in scripts/vm-run.sh')
        self.assertEqual(m.group(1).split(), list(flows_go.ONE_SLICE_FLOWS))

    def vm_run_bash(self, body):
        """body run by bash after vm-run.sh's lane case lists and its lane_* functions (taken
        from the script's text; the script itself is not run), with a usage_die that exits 2:
        (exit status, stdout lines, stderr)."""
        text = self.vm_run_text()
        cases = re.search(r'^declare -A LANE_CASES=\(.*?^\)$', text, re.S | re.M).group(0)
        one = re.search(r'^LAB_ONE_SLICE=.*$', text, re.M).group(0)
        funcs = text[text.index('# lane_opt NAME'):text.index('LANE_EXPECT=\nlane=')]
        script = '\n'.join(['set -euo pipefail', 'usage_die() { printf "%s\\n" "$*" >&2; exit 2; }',
                            cases, one, funcs, body])
        res = subprocess.run(['bash', '-c', script], capture_output=True, text=True, timeout=30)
        return res.returncode, res.stdout.split(), res.stderr

    def test_vm_run_expects_the_cases_of_a_run(self):
        """scripts/vm-run.sh's expected cases (lane_expect) and a lab run's arguments at
        several slices (lane_sliced_args): every recorded case at one slice; at --slices 4 or
        --slices=4 all but the one-slice cases, which a run without --only leaves out and a
        run that names one is refused."""
        lab = ['lab.%s' % n for n in flows_go.LAB_FLOWS]
        sliced = ['lab.%s' % n for n in flows_go.sliced_flows()]
        for args in ('--repeat 2', '--slices 1', '--slices=1', ''):
            self.assertEqual(self.vm_run_bash('lane_expect lab %s' % args)[:2], (0, lab), args)
        for args in ('--slices 4', '--slices=4 --repeat 1', '--slices=2'):
            self.assertEqual(self.vm_run_bash('lane_expect lab %s' % args)[:2], (0, sliced),
                             args)
        self.assertEqual(self.vm_run_bash('lane_expect lab --slices=4 --only=host_io,snapshot,'
                                          'stripe_no_space')[:2],
                         (0, ['lab.host_io', 'lab.snapshot', 'lab.stripe_no_space']))
        self.assertEqual(self.vm_run_bash('lane_expect lab --slices 4 --only md_leg_fail_readd'
                                          )[:2], (0, []))
        self.assertEqual(self.vm_run_bash('lane_expect stripe --slices 4')[1][:1],
                         ['stripe.layout'])
        # a run's arguments at several slices
        rc, out, _e = self.vm_run_bash('lane_args=(--slices=4 --repeat 1); lane_sliced_args; '
                                       'printf "%s\\n" "${lane_args[@]}"')
        self.assertEqual((rc, out), (0, ['--only', ','.join(flows_go.sliced_flows()),
                                         '--slices=4', '--repeat', '1']))
        rc, out, _e = self.vm_run_bash('lane_args=(--only host_io --slices 4); '
                                       'lane_sliced_args; printf "%s\\n" "${lane_args[@]}"')
        self.assertEqual((rc, out), (0, ['--only', 'host_io', '--slices', '4']))
        for args in ('--slices=4 --only=host_io,scrub', '--only leg_repair --slices 2',
                     '--slices=four'):
            rc, _o, err = self.vm_run_bash('lane_args=(%s); lane_sliced_args' % args)
            self.assertEqual(rc, 2, args)
            self.assertTrue(err.strip(), args)
        for args, want in (('lab --slices 4', 0), ('lab --slices=2 --repeat 1', 0),
                           ('lab --slices 1', 1), ('lab', 1), ('stripe --slices 4', 1),
                           ('lab --slices=x', 0)):
            rc, _o, _e = self.vm_run_bash('lane_sliced %s' % args)
            self.assertEqual(rc, want, args)

    def test_stage_carries_the_lab(self):
        with open(os.path.join(ROOT, 'scripts', 'stage-files.txt')) as f:
            entries = [ln.split() for ln in f if ln.strip() and not ln.startswith('#')]
        self.assertIn(['dnv', 'repo', 'lab/', 'dnv/lab/'], entries)


class NoSpaceRoom(unittest.TestCase):
    """no_space's end (_no_space_room): every slice at its ceiling and every store full, the
    host process unmaps the last member cluster the fills wrote in each slice, through the
    stripe's map, and each store lists one free cluster after it; a store that frees nothing
    fails the case. no_space gives the stores that room before the shared end."""

    TOTAL = 128

    class Stores:
        """Every slice's store full of volume v1's clusters; a whole-cluster unmap of the
        volume frees its member cluster (frees False: nothing)."""

        def __init__(self, p, total, frees):
            self.p, self.total, self.frees = p, total, frees
            self.alloc = [set(range(total)) for _ in p.slices]
            self.unmaps = []

        def state(self, _w, _pool, slc=0):
            used = len(self.alloc[slc])
            return flows.Result(free=self.total - used, total=self.total, used=used)

        def clusters(self, _w, _pool, _td):
            return [set(x) for x in self.alloc]

        def discard(self, lba, count, zeroout=False):
            cpb = self.p.cluster_size // flows.BLOCK
            self.unmaps.append((lba, count))
            if self.frees and not zeroout and count == cpb and lba % cpb == 0:
                i, m = flows.locate_cluster(self.p, lba // cpb)
                self.alloc[i].discard(m)
            return {'ok': True}

    def end(self, n, frees=True):
        p = types.SimpleNamespace(slices=[object()] * n, cluster_size=MiB, stripe_unit=MiB)
        st = self.Stores(p, self.TOTAL, frees)
        full = [st.state(None, p, i) for i in range(n)]
        with mock.patch.object(flows, 'store_state', st.state), \
                mock.patch.object(flows, '_volume_clusters', st.clusters):
            got = flows._no_space_room(None, p, types.SimpleNamespace(td=1),
                                       types.SimpleNamespace(discard=st.discard), full)
        return p, st, got

    def test_room_in_every_slice(self):
        cpb = MiB // flows.BLOCK
        for n in (1, 4):
            p, st, got = self.end(n)
            self.assertEqual(sorted(got), list(range(n)))
            self.assertEqual(st.unmaps, [(got[i] * cpb, cpb) for i in range(n)])
            for i in range(n):
                self.assertEqual(flows.locate_cluster(p, got[i]), (i, self.TOTAL - 1))
                self.assertEqual(st.state(None, p, i).free, 1)

    def test_a_store_that_frees_nothing_fails(self):
        for n in (1, 4):
            with self.assertRaises(common.TestFail):
                self.end(n, frees=False)

    def test_before_the_end(self):
        src = inspect.getsource(flows.no_space)
        self.assertLess(src.index('_no_space_room('), src.index('finish('))


class PoolRatio(unittest.TestCase):
    """A pool's metadata ratio: the World's --md-ratio (sizes.MD_RATIO by default) unless the
    flow gives one; the leg-operation cases' pool keeps 100 (flows_m6.M6_RATIO)."""

    class Stop(Exception):
        pass

    def world(self, **over):
        w = mock.Mock(args=world.options(None, over or None), record=mock.Mock())
        w.cn_names.return_value = ('cn_a', 'cn_b')
        w.record.create_pool.side_effect = self.Stop
        return w

    def ratio_of(self, w, **kw):
        with self.assertRaises(self.Stop):
            flows.create_pool(w, **kw)
        return w.record.create_pool.call_args.kwargs['ratio']

    def test_the_default_follows_sizes(self):
        self.assertEqual(world.DEFAULTS['md_ratio'], sz.MD_RATIO)
        self.assertEqual(world.options().md_ratio, 10)
        self.assertEqual(self.ratio_of(self.world()), 10)

    def test_an_option_or_a_flow_gives_another(self):
        self.assertEqual(self.ratio_of(self.world(md_ratio=25)), 25)
        self.assertEqual(self.ratio_of(self.world(), ratio=100), 100)
        self.assertEqual(self.ratio_of(self.world(md_ratio=25), ratio=100), 100)

    def test_m6_keeps_its_ratio(self):
        w = self.world()
        with mock.patch.object(flows_m6.fo, 'start_world', return_value=None), \
                mock.patch.object(flows_m6.flows, 'create_pool', side_effect=self.Stop) as cp:
            with self.assertRaises(self.Stop):
                flows_m6.setup(w)
        self.assertEqual(cp.call_args.kwargs['ratio'], flows_m6.M6_RATIO)
        self.assertEqual(cp.call_args.kwargs['max_data_groups'], flows_m6.MAX_DG)


class Provisioned(unittest.TestCase):
    """Side.provisioned comes from the DN's report (SideInfo.ready, read back by the DN syncup
    with provision True), never from the scripted worker itself: create_pool with a prefill
    writes into the sides before any report is read, then fails when a side is not reported
    ready."""

    def world(self):
        r = model.Record(None, creation_epoch=1765000000)
        for i in range(3):
            r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.%d' % (i + 2), '/img/dn%d' % i,
                     4 * sz.GiB)
        r.add_cn('cn_a', 4430, '127.0.1.1')
        r.add_cn('cn_b', 4431, '127.0.1.2')
        r.provision_all = mock.Mock(side_effect=AssertionError('the worker set provisioned'))
        w = types.SimpleNamespace(args=world.options(), record=r,
                                  cn_names=lambda: ['cn_a', 'cn_b'])
        return w

    def run_create(self, w, ready):
        r = w.record
        calls = []

        def sync_dns(w_, names_=None, provision=True, what='', **_kw):
            calls.append(('sync_dns', provision))
            if provision and ready:
                p = r.pools[0]
                for _s, _g, lg in r.legs(p):
                    if not lg.side.provisioned:
                        r.set_provisioned(p, lg.side)       # as apply_side_reply does
            return {}

        def sync_cns(w_, names_=None, what='', until=None, **_kw):
            calls.append(('sync_cns',))
            p = r.pools[0]
            for sl in p.slices:
                for g in sl.groups():
                    g.created = True
                sl.store_created = True
            return {}

        def prefill(w_, p):
            calls.append(('prefill', [lg.side.provisioned for _s, _g, lg in r.legs(p)]))
            return {'seed': 1}
        with mock.patch.object(flows, 'sync_dns', sync_dns), \
                mock.patch.object(flows, 'sync_cns', sync_cns), \
                mock.patch.object(flows, 'marks', lambda w_: {}), \
                mock.patch.object(flows, 'wait_served', lambda w_, pool: 0.0), \
                mock.patch.object(flows, 'prim_name', lambda w_, p: 'cn_a'), \
                mock.patch.object(flows, 'rpc_sequences', lambda w_, m: {}):
            res = flows.create_pool(w, 'p1', legs=2, dns=['dn1', 'dn2', 'dn3'], slices=1,
                                    prefill=prefill)
        return res, calls

    def test_prefill_then_the_reports(self):
        w = self.world()
        res, calls = self.run_create(w, ready=True)
        self.assertEqual([c[0] for c in calls], ['sync_dns', 'prefill', 'sync_dns', 'sync_cns'])
        self.assertEqual(calls[0], ('sync_dns', False))
        self.assertFalse(any(calls[1][1]))              # the prefill writes before provisioning
        self.assertEqual(calls[2], ('sync_dns', True))
        self.assertEqual(res.seeds, {'seed': 1})
        w.record.provision_all.assert_not_called()

    def test_a_side_not_reported_ready_fails(self):
        w = self.world()
        with self.assertRaises(common.TestFail) as cm:
            self.run_create(w, ready=False)
        self.assertIn('not reported ready by their DNs', str(cm.exception))


class HostProcessCalls(unittest.TestCase):
    """The host process's names take the pool (names.spdk_host_bdev(sp, ss, nsid)): ids are per
    pool, so a call that passes only the subsystem's id names another pool's bdev or fails."""

    def test_spdk_loads_name_their_pool(self):
        bad = []
        for fn in sorted(os.listdir(os.path.join(LAB, 'dnvlab'))):
            if not fn.endswith('.py'):
                continue
            path = os.path.join(LAB, 'dnvlab', fn)
            with open(path) as f:
                tree = ast.parse(f.read(), path)
            for n in ast.walk(tree):
                if not (isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)
                        and n.func.attr == 'for_world'):
                    continue
                v = n.func.value
                if (v.attr if isinstance(v, ast.Attribute) else getattr(v, 'id', None)) \
                        != 'SpdkLoad':
                    continue
                given = len(n.args) + sum(1 for k in n.keywords if k.arg in ('sp', 'ss', 'nsid'))
                if given < 4:       # w, sp, ss, nsid
                    bad.append('%s:%d' % (fn, n.lineno))
        self.assertEqual(bad, [], 'SpdkLoad.for_world without w, sp, ss, nsid')


if __name__ == '__main__':
    unittest.main()
