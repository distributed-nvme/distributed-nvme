# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of lab/dnvlab/flows_go.py, the cases the Go agents add: their pure parts (the
agents' mirror and forced-start calls read from their records, the ANA samples' overlap rule,
the timeline order and the lease wait after an agent restart, the rows by reason, a group cut's
outcome, a side's extent on its DN's disk, the probes' command lines, the typed slots), the
ballast that fills a local store, the ANA sampler over stand-in clients, the suite's
registration (the order, the one-slice refusal, the flow looked up when the case runs), and a
static check of every method call on the objects the cases use (test_calls' method_problems).
No socket, no SPDK, no device."""

import errno
import os
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, '..', '..'))
sys.path.insert(0, HERE)

from dnvlab import flows_go as fg  # noqa: E402
from dnvlab import flows_m11, goagents, pbconv, world  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)
import test_calls  # noqa: E402

S = pbconv.schema()


def rec(method, error=None, **params):
    x = {'method': method, 'params': params}
    if error:
        x['error'] = {'message': error, 'code': -5}
    return x


class Calls(unittest.TestCase):

    def test_mirror_calls(self):
        recs = [rec('dnv_mirror_start', name='m1', term=2), rec('bdev_lvol_create', name='m1'),
                rec('dnv_mirror_create', name='m2', wipe=True), rec('dnv_mirror_stop', name='m1'),
                rec('dnv_mirror_delete', name='other'), {'method': 'dnv_mirror_delete',
                                                         'params': '{"name": "m2"}'}]
        got = fg.mirror_calls(recs, ['m1', 'm2'])
        self.assertEqual([m for m, _p in got['m1']], ['dnv_mirror_start', 'dnv_mirror_stop'])
        self.assertEqual([m for m, _p in got['m2']], ['dnv_mirror_create', 'dnv_mirror_delete'])
        self.assertEqual(fg.mirror_calls([], ['x']), {'x': []})

    def test_forced_starts(self):
        unread = ('dnv_mirror_start: nothing written: start refused: leg unreadable (read error, '
                  'no valid superblock, or newer major version): leg x (code -5)')
        recs = [rec('dnv_mirror_start', name='m', term=3),                 # not forced
                rec('dnv_mirror_start', unread, name='m', term=3, force=True),
                rec('dnv_mirror_start', 'write failed', name='m', term=3, force=True),
                rec('dnv_mirror_start', name='n', term=3, force=True),
                rec('dnv_mirror_start', name='m', term=4, force=True),
                rec('dnv_mirror_start', name='m', term=5, force=True, dry_run=True),
                {'method': 'dnv_mirror_start', 'params': {'name': 'm', 'term': 5, 'force': True},
                 'error': {'message': 'dnv_mirror_start: timed out', 'code': None}}]
        self.assertEqual(fg.forced_starts(recs, 'm'), [(3, 'unwritten'), (3, 'failed'),
                                                       (4, 'ok'), (5, 'failed')])
        self.assertEqual(fg.forced_starts(recs, 'z'), [])
        self.assertEqual(fg.MIRROR_NOTHING_WRITTEN, 'nothing written: ')

    def test_calls_naming(self):
        recs = [rec('bdev_lvol_create', lvol_name='c3-01', lvs_name='s'),
                rec('bdev_lvol_delete', name='s/c3-01'), rec('bdev_lvol_delete', name='s/c3-02'),
                rec('bdev_lvol_create_lvstore', bdev_name='x', lvs_name='dnv-1')]
        self.assertEqual(len(fg.calls_naming(recs, 'bdev_lvol_create', 'c3-01')), 1)
        self.assertEqual(len(fg.calls_naming(recs, 'bdev_lvol_delete', 'c3-01')), 1)
        self.assertEqual(len(fg.calls_naming(recs, 'bdev_lvol_delete', 'c3-0')), 0)
        self.assertEqual(len(fg.calls_naming(recs, 'bdev_lvol_create_lvstore', 'dnv-1')), 1)

    def test_built_under(self):
        recs = [rec('nvmf_create_subsystem'), rec('dnv_gate_create'),
                rec('bdev_nvme_attach_controller'), rec('dnv_mirror_start')]
        self.assertEqual(fg.built_under(recs), ['bdev_nvme_attach_controller',
                                                'dnv_mirror_start'])


class Ana(unittest.TestCase):

    def test_overlap(self):
        good = [(0.0, 'optimized', 'inaccessible'), (0.1, 'optimized', 'optimized'),
                (0.2, 'inaccessible', 'optimized')]
        self.assertEqual(fg.ana_overlap_problems(good), [])
        self.assertEqual(fg.ana_transitions(good), {'new_optimized': 0.1,
                                                    'old_inaccessible': 0.2, 'overlap_s': 0.1})
        both = [(0.0, 'optimized', 'inaccessible'), (0.1, 'inaccessible', 'inaccessible'),
                (0.2, 'inaccessible', 'optimized')]
        probs = fg.ana_overlap_problems(both)
        self.assertTrue(any('no path optimized' in x for x in probs), probs)
        early = [(0.0, 'inaccessible', 'none'), (0.1, 'inaccessible', 'optimized')]
        self.assertTrue(fg.ana_overlap_problems(early))
        # a listener not listed is no optimized path either
        self.assertTrue(fg.ana_overlap_problems([(0.0, 'none', 'inaccessible')]))
        # a read that failed proves nothing
        self.assertEqual(fg.ana_overlap_problems([(0.0, 'error', 'inaccessible'),
                                                  (0.1, 'optimized', 'error')]), [])
        self.assertEqual(fg.ana_transitions([])['overlap_s'], None)


class Timeline(unittest.TestCase):

    def ev(self, name, term, t=0.0):
        return {'event': name, 'term': term, 'mono': t}

    def test_order(self):
        evs = [self.ev('term', 2), self.ev('released', 3), self.ev('term', 3)]
        self.assertEqual(fg.event_order_problems(evs, 'released', 'term', 3), [])
        self.assertTrue(fg.event_order_problems(evs[::-1], 'released', 'term', 3))
        self.assertTrue(fg.event_order_problems(evs, 'released', 'term', 4))
        self.assertTrue(fg.event_order_problems(evs[:2], 'released', 'term', 3))

    def test_lease_wait_after_restart(self):
        f = fg.lease_wait_after_restart_problems
        self.assertEqual(f([self.ev('lease_waited', 2, 107.5)], 100.0, 4000, 3000, 2), [])
        self.assertTrue(f([self.ev('lease_waited', 2, 105.0)], 100.0, 4000, 3000, 2))
        self.assertTrue(f([self.ev('lease_skipped', 2, 120.0)], 100.0, 4000, 3000, 2))
        self.assertTrue(f([self.ev('lease_waited', 1, 120.0)], 100.0, 4000, 3000, 2))
        self.assertEqual(f([self.ev('lease_waited', 2, 106.97)], 100.0, 4000, 3000, 2), [])


class Rows(unittest.TestCase):

    def test_reasons_and_leftovers(self):
        rows = [{'status': 'error', 'reason': fg.REASON_LOST, 'ids': (5, 9)},
                {'status': 'ok', 'reason': fg.REASON_LOST},
                {'status': 'pending', 'reason': 'RES_REASON_NONE', 'code': 4,
                 'text': 'code 4: d4-1 left'}, {'status': 'ok', 'text': 'x'}]
        self.assertEqual(len(fg.reason_rows(rows, fg.REASON_LOST)), 2)
        self.assertEqual(len(fg.reason_rows(rows, fg.REASON_LOST, 'error')), 1)
        self.assertEqual(fg.leftover_text(rows), 'code 4: d4-1 left')
        self.assertEqual(fg.leftover_text(rows[:2]), '')

    def test_all_lost(self):
        lost = [{'field': 'grp_id_to_mirror', 'status': 'error', 'reason': fg.REASON_DPR},
                {'field': 'agent_reply', 'status': 'error', 'reason': ''}]
        self.assertTrue(fg.all_lost(lost))
        self.assertFalse(fg.all_lost(lost[1:]))
        self.assertFalse(fg.all_lost(lost + [{'field': 'x', 'status': 'ok', 'reason': ''}]))

    def test_cut_outcome(self):
        self.assertEqual(fg.cut_outcome({}), 'gone')
        self.assertEqual(fg.cut_outcome({'m': {'state': 'running', 'lease': {'held': True}}}),
                         'kept')
        self.assertEqual(fg.cut_outcome({'m': {'state': 'frozen'}}), 'deposed')
        self.assertEqual(fg.cut_outcome({'m': {'state': 'running', 'lease': {'held': False}},
                                         'n': {'state': 'running'}}), 'deposed')

    def test_pause_entry(self):
        e = fg.pause_entry({'max_pause_ms': 1234.5, 'max_ok_pause_ms': 2000, 'ios': 9,
                            'write_failures': 1, 'read_failures': 0})
        self.assertEqual(e, {'pause_s': 1.234, 'ok_pause_s': 2.0, 'ios': 9, 'write_failures': 1,
                             'read_failures': 0})
        self.assertEqual(fg.pause_entry(None)['pause_s'], 0.0)


class Disk(unittest.TestCase):

    def test_locate_extent(self):
        cs = 64
        disk = bytearray(cs * 8)
        head = b'side-head-' + bytes(range(6))
        disk[5 * cs:5 * cs + len(head)] = head

        def read_at(o, n):
            return bytes(disk[o:o + n])
        self.assertEqual(fg.locate_extent(read_at, head, cs, 8), 5 * cs)
        self.assertIsNone(fg.locate_extent(read_at, b'nothing!', cs, 8))
        self.assertIsNone(fg.locate_extent(read_at, head, cs, 5))       # past the clusters given
        disk[0:len(head)] = head                                       # cluster 0 is metadata
        self.assertEqual(fg.locate_extent(read_at, head, cs, 8), 5 * cs)

    def test_xor(self):
        page = fg.SB_SIGNATURE + b'\x00' * 8
        bad = fg.xor_bytes(page, 0xff, fg.DN_SIGNATURE_BYTES)
        self.assertNotEqual(bad[:8], fg.SB_SIGNATURE)
        self.assertEqual(bad[8:], page[8:])
        self.assertEqual(fg.xor_bytes(bad, 0xff, fg.DN_SIGNATURE_BYTES), page)
        self.assertEqual(fg.xor_bytes(b'\x01\x02', 0x03), b'\x02\x01')

    def test_fill_until_full(self):
        """fill writes until ENOSPC (in ever smaller chunks), then syncs; unfill removes it."""
        room = {'left': 70 * 1024 + 700}
        calls = []

        def write(fd, buf):
            if room['left'] <= 0:
                raise OSError(errno.ENOSPC, 'No space left on device')
            n = min(len(buf), room['left'])
            room['left'] -= n
            calls.append(n)
            return n
        with mock.patch.object(fg.os, 'open', return_value=7), \
                mock.patch.object(fg.os, 'write', side_effect=write), \
                mock.patch.object(fg.os, 'fsync') as fs, \
                mock.patch.object(fg.os, 'close') as cl:
            n = fg.fill('/nonexistent/store')
        self.assertEqual(n, 70 * 1024 + 700)
        fs.assert_called_once_with(7)
        cl.assert_called_once_with(7)
        self.assertEqual(calls[0], 64 * 1024)
        with mock.patch.object(fg.os, 'write', side_effect=OSError(errno.EIO, 'io')), \
                mock.patch.object(fg.os, 'open', return_value=7), \
                mock.patch.object(fg.os, 'close'):
            with self.assertRaises(OSError):
                fg.fill('/nonexistent/store')
        with mock.patch.object(fg.os, 'unlink', side_effect=FileNotFoundError()) as ul:
            fg.unfill('/nonexistent/store')
        ul.assert_called_once_with(os.path.join('/nonexistent/store', fg.BALLAST))

    def test_write_everywhere(self):
        """crafted_store_image's writes: the block at every BLOCK of the range, in chunks
        through one descriptor (the last chunk shorter), closed at the end; a failed write
        fails the case and still closes it. The load's answer and the log line the case reads
        are the fork's (blobstore/spdk/lib/blob/blobstore.c)."""
        block = bytes(range(256)) * (fg.BLOCK // 256)
        writes = []

        def probe(dev, off, data, fd=None):
            writes.append((dev, off, len(data), fd))
            self.assertEqual(data, block * (len(data) // fg.BLOCK))
            return {'ok': True}
        size = 2 * fg.CRAFT_CHUNK + 3 * fg.BLOCK
        with mock.patch.object(fg.lhost, 'open_dev', return_value=9) as op, \
                mock.patch.object(fg.lhost, 'write_probe', side_effect=probe), \
                mock.patch.object(fg.os, 'close') as cl:
            self.assertEqual(fg._write_everywhere('/dev/x', size, block), 3)
        op.assert_called_once_with('/dev/x', write=True, direct=True)
        cl.assert_called_once_with(9)
        self.assertEqual(writes, [('/dev/x', 0, fg.CRAFT_CHUNK, 9),
                                  ('/dev/x', fg.CRAFT_CHUNK, fg.CRAFT_CHUNK, 9),
                                  ('/dev/x', 2 * fg.CRAFT_CHUNK, 3 * fg.BLOCK, 9)])
        with mock.patch.object(fg.lhost, 'open_dev', return_value=9), \
                mock.patch.object(fg.lhost, 'write_probe', return_value={'ok': False}), \
                mock.patch.object(fg.os, 'close') as cl:
            with self.assertRaises(common.TestFail):
                fg._write_everywhere('/dev/x', size, block)
        cl.assert_called_once_with(9)
        self.assertEqual(fg.LOAD_NO_STORE, -84)
        src = os.path.join(HERE, '..', '..', '..', 'blobstore', 'spdk', 'lib', 'blob',
                           'blobstore.c')
        with open(src) as f:
            self.assertIn('SPDK_NOTICELOG("%s ' % fg.LAYOUT_NOTICE, f.read())


class Commands(unittest.TestCase):

    def test_probe_command(self):
        cmd = fg.probe_command('/bin/agent', 'dn', '/var/tmp/x.sock', '127.0.0.1:25521',
                               '127.0.0.21', 4421, '/s', 'info', disk='/img', disk_kind='aio',
                               blk4k=True)
        self.assertEqual(cmd[:2], ['/bin/agent', 'dn'])
        self.assertEqual(cmd[cmd.index('--disk') + 1], '/img')
        self.assertIn('--blk4k', cmd)
        self.assertEqual(cmd[cmd.index('--tr-svc-id') + 1], '4421')
        self.assertNotIn('--test-hold-dir', cmd)
        cn = fg.probe_command('/bin/agent', 'cn', '/sock', 'a:1', '127.0.0.11', 4440, '/s',
                              'debug', hold_dir='/h')
        self.assertNotIn('--disk', cn)
        self.assertEqual(cn[cn.index('--test-hold-dir') + 1], '/h')
        self.assertEqual(cn[cn.index('--log-level') + 1], 'debug')
        self.assertNotIn('--leg-src-addr', cn)
        # a CN probe given a leg source address takes it where the World puts a node's
        src = fg.probe_command('/bin/agent', 'cn', '/sock', 'a:1', '127.0.0.11', 4440, '/s',
                               'debug', hold_dir='/h', leg_src_addr='127.0.0.11')
        self.assertEqual(src[src.index('--log-level') + 2:],
                         ['--leg-src-addr', '127.0.0.11', '--test-hold-dir', '/h'])
        self.assertNotIn('--leg-src-addr', fg.probe_command(
            '/bin/agent', 'dn', '/s', 'a:1', '127.0.0.21', 4421, '/s', 'info', disk='/img',
            leg_src_addr='127.0.0.21'))
        # every flag of a probe is one the World gives a node's agent
        flags = {x for x in cmd + src if x.startswith('--')}
        self.assertLessEqual(flags - {'--blk4k'}, {
            '--disk', '--disk-kind', '--tgt-socket', '--grpc-network', '--grpc-address',
            '--tr-type', '--adr-fam', '--tr-addr', '--tr-svc-id', '--local-store', '--log-level',
            '--leg-src-addr', '--test-hold-dir'})
        # a Probe passes its node's address exactly when the World has an address per node
        with tempfile.TemporaryDirectory() as d, mock.patch.object(fg.world, 'AgentProc'):
            for per_node in (True, False):
                w = mock.Mock(dir=d, args=types.SimpleNamespace(agent_log_level='info'))
                w.agent_addr.return_value = '127.0.0.11:24440'
                w.grpc_port.return_value = 24440
                w.listen.return_value = ('127.0.0.11', 4440)
                w.sock.return_value = '/sock'
                w.per_node_addrs.return_value = per_node
                pc = fg.Probe(w, 'cn-on-dn', 'cn', 'cn_a', k=5, sock='/dn.sock').cmd
                self.assertEqual('--leg-src-addr' in pc, per_node, per_node)
                if per_node:
                    self.assertEqual(pc[pc.index('--leg-src-addr') + 1], '127.0.0.11')
                pd = fg.Probe(w, 'dn-on-cn', 'dn', 'cn_a', k=6, disk='/img').cmd
                self.assertNotIn('--leg-src-addr', pd)

    def test_machine_commands(self):
        self.assertEqual(fg.tmpfs_mount_cmd('/a', 512),
                         ['mount', '-t', 'tmpfs', '-o', 'size=512k,mode=0700', 'tmpfs', '/a'])
        self.assertEqual(fg.tmpfs_umount_cmd('/a'), ['umount', '-l', '/a'])
        self.assertIn('label: gpt', fg.sfdisk_script())


class Slots(unittest.TestCase):

    def info(self, slots):
        """A CntlrInfo of one group (id 7) with slots [(leg id, state name, failure)]."""
        ci = S.CntlrInfo()
        mi = ci.grp_id_to_mirror_info[7]
        mi.state = pbconv.enum_value('MirrorState', 'MIRROR_STATE_RUNNING')
        for i, (lid, st, why) in enumerate(slots):
            s = mi.slot_list.add()
            s.slot, s.leg_id = i, lid
            s.state = pbconv.enum_value('MirrorSlotState', st)
            if why:
                s.failure.reason = pbconv.enum_value('LegFailReason', why)
        return ci

    def test_failed_legs(self):
        reasons = [v.name for v in S.DESCRIPTOR.enum_types_by_name['LegFailReason'].values]
        why = next(x for x in reasons if not x.endswith('_NONE') and 'UNSPECIFIED' not in x)
        ci = self.info([(1, 'MIRROR_SLOT_STATE_HEALTHY', None),
                        (2, 'MIRROR_SLOT_STATE_OUT', why),
                        (3, 'MIRROR_SLOT_STATE_FILLING', None)])
        self.assertEqual(fg._failed_legs(ci, [7]), {2, 3})
        self.assertEqual(fg._failed_legs(ci, [8]), set())
        got = fg._slot_failures(ci, [7], {2, 3})
        self.assertEqual(got[names_hex(2)], why)
        self.assertIsNone(got[names_hex(3)])


def names_hex(i):
    from dnvlab import names
    return names.hex16(i)


class Sampler(unittest.TestCase):

    def test_samples_old_then_new(self):
        states = {'old': ['optimized', 'optimized', 'inaccessible'],
                  'new': ['inaccessible', 'optimized', 'optimized']}
        seen = []

        class Client:
            def __init__(self, name):
                self.name = name
                self.i = 0

            def call(self, method, params=None):
                seen.append(self.name)
                st = states[self.name][min(self.i, 2)]
                self.i += 1
                port = {'old': 4420, 'new': 4430}[self.name]
                return [{'address': {'traddr': '127.0.0.1', 'trsvcid': str(port)},
                         'ana_states': [{'ana_group': 1, 'ana_state': st}]}]

            def close(self):
                pass
        w = types.SimpleNamespace(
            client=lambda n, actor=None, log_reads=True: Client(n),
            listen=lambda n: ('127.0.0.1', {'old': 4420, 'new': 4430}[n]))
        exp = types.SimpleNamespace(nqn='nqn.x', nsid=1)
        s = fg.AnaSampler(w, exp, 'old', 'new', every=0.001)
        s.start()
        while len(s.samples) < 4:
            pass
        got = s.finish()
        self.assertEqual([(o, n) for _t, o, n in got[:3]],
                         [('optimized', 'inaccessible'), ('optimized', 'optimized'),
                          ('inaccessible', 'optimized')])
        self.assertEqual(seen[:2], ['old', 'new'])
        self.assertEqual(fg.ana_overlap_problems(got), [])


class Registration(unittest.TestCase):

    class Suite:
        def __init__(self):
            self.cases = []

        def case(self, name):
            def deco(fn):
                self.cases.append((name, fn))
                return fn
            return deco

    def test_lists(self):
        self.assertEqual(fg.GO_FLOWS[:5], fg.GO_CORE)
        self.assertEqual(set(fg.GO_CORE), {'agent_restart', 'data_plane_restart', 'reply_codes',
                                           'hold_flip_handover', 'non_destructive_create'})
        self.assertEqual(len(set(fg.GO_FLOWS)), len(fg.GO_FLOWS))
        self.assertFalse(set(fg.GO_FLOWS) & set(flows_m11.LAB_FLOWS))
        self.assertEqual(fg.LAB_FLOWS, flows_m11.LAB_FLOWS + fg.GO_FLOWS)
        # every case recorded at one slice but shared_volume, which runs at several too
        self.assertEqual(fg.GO_ONE_SLICE, tuple(n for n in fg.GO_FLOWS if n != 'shared_volume'))
        self.assertEqual(fg.sliced_flows(), flows_m11.sliced_flows() + ('shared_volume',))
        for n in fg.GO_FLOWS:
            self.assertTrue(callable(getattr(fg, n)), n)
            self.assertIn(n, fg.__doc__)
            needs = getattr(getattr(fg, n), 'world_needs', None)
            world.options(None, needs)          # every need a lab option
        self.assertEqual(fg.shared_dn_process.world_needs, {'dn_shared': True})

    def test_register(self):
        s = self.Suite()
        ran = []

        def run_flow(ctx, fn):
            ran.append(fn)
            return 'ran'
        self.assertEqual(fg.register(s, run_flow), fg.GO_FLOWS)
        self.assertEqual([n for n, _ in s.cases], list(fg.GO_FLOWS))
        cases = dict(s.cases)
        for n, fn in s.cases:
            self.assertEqual(fn.__name__, n)
            self.assertTrue(fn.__doc__)
        ctx = mock.Mock(tdir='/nonexistent', args=world.options(None, {'slices': 1}))
        stand_in = mock.Mock()
        with mock.patch.object(fg, 'agent_restart', stand_in):
            self.assertEqual(cases['agent_restart'](ctx), 'ran')
        self.assertIs(ran[-1], stand_in)            # looked up when the case runs
        ctx4 = mock.Mock(tdir='/nonexistent', args=world.options(None, {'slices': 4}))
        for n in fg.GO_ONE_SLICE:
            with self.assertRaises(common.TestFail) as e:
                cases[n](ctx4)
            self.assertIn('one slice only', str(e.exception))
        self.assertEqual(len(ran), 1)
        # shared_volume runs at several slices
        with mock.patch.object(fg, 'shared_volume', stand_in):
            self.assertEqual(cases['shared_volume'](ctx4), 'ran')
        self.assertEqual(len(ran), 2)


class MethodCalls(unittest.TestCase):
    """Every attribute read and method call on the objects flows_go's cases use (the World,
    the record, the Case, the loads, the probes, the clients, the sampler, the rows, the fence
    round's answer) names something of its class and binds to its signature
    (test_calls.method_problems): such a mistake otherwise shows only on the lane."""

    RECEIVERS = {
        'w': 'world.World', 'c.w': 'world.World', 'self.w': 'world.World',
        'r': 'model.Record', 'c.r': 'model.Record', 'w.record': 'model.Record',
        'c': 'flows_go.Case', 'cc': 'flows_m10.Case',
        'ld': 'loads.SpdkLoad', 'pr': 'flows_go.Probe', 'pc': 'flows_go.Probe',
        'pd': 'flows_go.Probe', 'force_groups.pr': None,
        'tc': 'rpc.RecordingClient', 'cl': 'rpc.RecordingClient',
        'samp': 'flows_go.AnaSampler', 'rows': 'goagents.Rows', 'fr': 'goagents.FenceRound',
        'agent_restart.hold': 'faults.EventHold', 'self.proc': 'world.AgentProc',
        'self.client': 'goagents.Client', 'c.sh': 'host.SpdkHost',
    }

    def test_every_method_call_binds(self):
        with open(os.path.join(HERE, '..', '..', 'dnvlab', 'flows_go.py')) as f:
            src = f.read()
        probs = test_calls.method_problems(src, self.RECEIVERS, 'flows_go.py')
        self.assertEqual(probs, [])

    def test_the_receivers_are_classes(self):
        import inspect
        for recv, path in self.RECEIVERS.items():
            if path is not None:
                self.assertTrue(inspect.isclass(test_calls._class(path)), (recv, path))

    def test_module_calls_bind(self):
        with open(os.path.join(HERE, '..', '..', 'dnvlab', 'flows_go.py')) as f:
            self.assertEqual(test_calls.call_problems(f.read(), 'flows_go.py'), [])


class GateHoldResumedEnd(unittest.TestCase):
    """gate_hold_resumed's injected failures go up through slice 0's concat on the primary:
    it counts exactly them on the data group's mirror, nothing on another member; the case
    ends with a planned handover to the standby before the shared end."""

    def errors(self, errs0, errs, n):
        p = types.SimpleNamespace(slices=[types.SimpleNamespace(data_groups=['d0'])])
        c = types.SimpleNamespace(w=None, A='cn_a', r=types.SimpleNamespace(pool=lambda _n: p))
        with mock.patch.object(fg.flows, 'mirror_name', return_value='dm'), \
                mock.patch.object(fg, '_ghr_member_errors', return_value=dict(errs)):
            return fg._ghr_data_errors(c, errs0, n, 'x')

    def test_the_data_mirror_counts_each_failure(self):
        base = {'md': 0, 'dm': 0}
        self.assertEqual(self.errors(base, {'md': 0, 'dm': 1}, fg.GHR_FAILS_A),
                         {'md': 0, 'dm': 1})
        n = fg.GHR_FAILS_A + fg.GHR_FAILS_B
        self.assertEqual(self.errors(base, {'md': 0, 'dm': 3}, n), {'md': 0, 'dm': 3})
        for bad in ({'md': 0, 'dm': 2}, {'md': 0, 'dm': 4}, {'md': 1, 'dm': 3}, {'dm': 3}):
            with self.assertRaises(common.TestFail):
                self.errors(base, bad, n)

    def test_a_handover_before_the_end(self):
        import inspect
        src = inspect.getsource(fg.gate_hold_resumed)
        self.assertLess(src.index('_ghr_data_errors(c, errs0, GHR_FAILS_A + GHR_FAILS_B'),
                        src.index('fo.handover('))
        self.assertLess(src.index('fo.handover('), src.index('flows.finish('))


class Imports(unittest.TestCase):

    def test_goagents_codes(self):
        """The codes the cases name are the agents' (common.ReplyCode*, goagents)."""
        self.assertEqual((goagents.CODE_STALE_REVISION, goagents.CODE_UNKNOWN_OBJECT,
                          goagents.CODE_INVALID_CONF, goagents.CODE_LEFTOVER,
                          goagents.CODE_SAVE_FAILED, goagents.CODE_STARTING,
                          goagents.CODE_STALE_TERM), (1, 2, 3, 4, 5, 6, 7))

    def test_reasons_exist(self):
        have = {v.name for v in S.DESCRIPTOR.enum_types_by_name['ResReason'].values}
        for r in (fg.REASON_DPR, fg.REASON_LOST, fg.REASON_NOT_ADOPTED, fg.REASON_LOAD_FAILED):
            self.assertIn(r, have)


if __name__ == '__main__':
    unittest.main()
