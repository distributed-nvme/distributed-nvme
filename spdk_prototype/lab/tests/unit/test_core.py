# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.rpc (no socket: the transport is replaced), dnvlab.node and dnvlab.model
(files in a temporary folder)."""

import argparse
import errno
import json
import os
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvlab import model, names, node, rpc  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import dnv_rpc  # noqa: E402


class Rpc(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.log = rpc.RpcLog(os.path.join(self.tmp.name, 'rpc-cn_a.jsonl'), 'cn_a')
        self.c = rpc.RecordingClient('/nonexistent/x.sock', 'cn_a', self.log)

    def tearDown(self):
        self.log.close()
        self.tmp.cleanup()

    def lines(self):
        with open(self.log.path) as f:
            return [json.loads(x) for x in f]

    def test_records_and_elides(self):
        with mock.patch.object(dnv_rpc.Client, 'call', return_value=True) as m:
            self.c.dnv_mirror_set_data_regions('m', 0, 8, b'\x01')
            self.c.call('bdev_get_bdevs')
        self.assertEqual(m.call_count, 2)
        ls = self.lines()
        self.assertEqual([x['method'] for x in ls], ['dnv_mirror_set_data_regions',
                                                     'bdev_get_bdevs'])
        self.assertTrue(ls[0]['params']['bitmap'].startswith('<elided'))
        self.assertEqual(ls[0]['node'], 'cn_a')
        self.assertEqual(ls[0]['actor'], rpc.AGENT)
        self.assertIs(ls[0]['result'], True)
        self.assertEqual([r['seq'] for r in self.log.records], [1, 2])

    def test_send_hook_runs_before_the_answer(self):
        """A send hook sees a call before it is sent (the record holds it only once it is
        answered), with its parameters; off_send removes it."""
        seen = []

        def hook(rec, params):
            seen.append((rec['method'], dict(params or {}), len(self.log.records)))
        self.log.on_send(hook)
        with mock.patch.object(dnv_rpc.Client, 'call', return_value=True):
            self.c.call('bdev_lvol_delete', {'name': 'lvs/c3-x'})
            self.log.off_send(hook)
            self.c.call('bdev_lvol_delete', {'name': 'lvs/c3-y'})
        self.assertEqual(seen, [('bdev_lvol_delete', {'name': 'lvs/c3-x'}, 0)])
        self.assertEqual(len(self.log.records), 2)

    def test_timeout_at_least(self):
        """A long call's wait raised for the block only, on the client the call goes over: this
        one, or the calling thread's twin within twinned() (which copied the timeout when it was
        made); never lowered; a client without a timeout keeps none."""
        self.assertEqual(self.c.timeout, 60.0)
        with self.c.timeout_at_least(600.0):
            self.assertEqual(self.c.timeout, 600.0)
        self.assertEqual(self.c.timeout, 60.0)
        with self.c.timeout_at_least(5.0):
            self.assertEqual(self.c.timeout, 60.0)
        seen = []
        with mock.patch.object(dnv_rpc.Client, 'call', autospec=True,
                               side_effect=lambda cl, m, p=None: seen.append(cl.timeout)):
            with self.c.twinned() as t:
                with self.c.timeout_at_least(600.0):
                    self.c.call('bdev_lvol_load_lvstore', {'bdev_name': 'x'})
                    self.assertEqual(t.timeout, 600.0)
                    self.assertEqual(self.c.timeout, 60.0)
                self.assertEqual(t.timeout, 60.0)
        self.assertEqual(seen, [600.0])
        # back after a call that raised (a refused load, a timeout), plain and over a twin
        for exc in (dnv_rpc.RpcError(-84, 'Invalid or incomplete multibyte or wide character'),
                    TimeoutError('no response')):
            with self.assertRaises(type(exc)):
                with self.c.timeout_at_least(600.0):
                    raise exc
            self.assertEqual(self.c.timeout, 60.0)
            with self.c.twinned() as t:
                with self.assertRaises(type(exc)):
                    with self.c.timeout_at_least(600.0):
                        raise exc
                self.assertEqual(t.timeout, 60.0)
        self.c.timeout = None
        with self.c.timeout_at_least(600.0):
            self.assertIsNone(self.c.timeout)

    def test_read_only_mode(self):
        mark = self.log.mark()
        with mock.patch.object(dnv_rpc.Client, 'call', return_value=[]) as m:
            with self.c.reads_only():
                self.c.call('dnv_mirror_get')
                with self.assertRaises(rpc.WriteRefused):
                    self.c.dnv_mirror_stop('m')
            self.c.dnv_mirror_stop('m')
        self.assertEqual(m.call_count, 2)          # the refused call was never sent
        self.assertEqual(self.log.methods_since(mark), ['dnv_mirror_get', 'dnv_mirror_stop',
                                                        'dnv_mirror_stop'])
        w = self.log.writes_since(mark)
        self.assertEqual(len(w), 2)
        self.assertTrue(w[0].get('refused'))
        self.assertFalse(w[1].get('refused'))

    def test_twinned(self):
        """Within twinned(), the calling thread's calls go over a twin (its own connection, the
        same log, node, actor and read-only mode) that releases the step's lock while a call
        waits; another thread's calls stay on the client itself."""
        lock = threading.Lock()
        seen = []

        def call(client, method, params=None):
            seen.append((client, method, lock.locked(), threading.current_thread().name))
            return []
        mark = self.log.mark()
        with mock.patch.object(dnv_rpc.Client, 'call', autospec=True, side_effect=call):
            with self.c.reads_only():
                with self.c.twinned(unlock=lock) as t:
                    self.assertIsNot(t, self.c)
                    self.assertTrue(t.read_only)
                    self.assertEqual((t.node, t.log, t.actor, t.sock),
                                     (self.c.node, self.c.log, self.c.actor, self.c.sock))
                    with lock:
                        self.c.call('dnv_mirror_get')
                        with self.assertRaises(rpc.WriteRefused):
                            self.c.dnv_mirror_stop('m')
                    other = threading.Thread(target=self.c.call, args=('bdev_get_bdevs',),
                                             name='other')
                    other.start()
                    other.join()
            self.c.call('dnv_concat_get')
        self.assertEqual([(c is t, m, locked, n == 'other') for c, m, locked, n in seen],
                         [(True, 'dnv_mirror_get', False, False),
                          (False, 'bdev_get_bdevs', False, True),
                          (False, 'dnv_concat_get', False, False)])
        self.assertEqual(self.log.methods_since(mark), ['dnv_mirror_get', 'dnv_mirror_stop',
                                                        'bdev_get_bdevs', 'dnv_concat_get'])
        self.assertTrue(self.log.writes_since(mark)[0].get('refused'))
        self.assertIsNone(getattr(self.c._tl, 'twin', None))

    def test_twin_records_before_the_lock(self):
        """A twin's call is timed and recorded before it takes its helper's lock back: another
        helper holding the lock once the answer came (its own code: rows, probe, reports) adds
        nothing to the call's 'ms' and does not move its place in the log."""
        lock = threading.Lock()
        held = threading.Event()
        hold_s = 0.4
        seen = {}
        helpers = []

        def other_helper():
            with lock:
                held.set()
                time.sleep(hold_s)
                seen['logged'] = self.log.methods_since(mark)

        def call(client, method, params=None):
            t = threading.Thread(target=other_helper, name='other')
            helpers.append(t)
            t.start()
            self.assertTrue(held.wait(5.0))     # the answer comes while the other holds it
            return []
        mark = self.log.mark()
        with mock.patch.object(dnv_rpc.Client, 'call', autospec=True, side_effect=call):
            with self.c.twinned(unlock=lock):
                with lock:
                    t0 = time.monotonic()
                    self.c.call('dnv_mirror_get')
                    waited = time.monotonic() - t0
        for t in helpers:
            t.join()
        self.assertGreaterEqual(waited, hold_s * 0.9)  # the call did wait for the lock
        rec = self.log.since(mark)
        self.assertEqual([r['method'] for r in rec], ['dnv_mirror_get'])
        self.assertLess(rec[0]['ms'], hold_s * 1000.0 / 2)
        self.assertEqual(seen['logged'], ['dnv_mirror_get'])

    def test_errors_recorded(self):
        err = dnv_rpc.RpcError(-16, 'Device or resource busy', method='x')
        with mock.patch.object(dnv_rpc.Client, 'call', side_effect=err):
            with self.assertRaises(dnv_rpc.RpcError):
                self.c.dnv_concat_delete('cc')
        self.assertEqual(self.lines()[-1]['error'], {'code': -16,
                                                     'message': 'Device or resource busy'})

    def test_quiet_reads(self):
        c = rpc.RecordingClient('/nonexistent/x.sock', 'cn_a', self.log, actor=rpc.RESPONDER,
                                log_reads=False)
        with mock.patch.object(dnv_rpc.Client, 'call', return_value=[]):
            c.call('dnv_mirror_get', {'name': 'm'})
            c.call('dnv_mirror_set_data_regions', {'name': 'm', 'token': 3, 'region_count': 1,
                                                   'bitmap': 'AQ=='})
        self.assertEqual([x['method'] for x in self.lines()], ['dnv_mirror_set_data_regions'])

    def test_get_one_missing(self):
        nf = dnv_rpc.RpcError(-32602, "Subsystem with NQN 'x' not found", method='x')
        with mock.patch.object(dnv_rpc.Client, 'call', side_effect=nf):
            self.assertIsNone(self.c.get_subsystem('x'))
        with mock.patch.object(dnv_rpc.Client, 'call',
                               side_effect=dnv_rpc.RpcError(-19, 'No such device')):
            self.assertIsNone(self.c.get_mirror('m'))
            self.assertEqual(self.c.bdev_lvol_get_lvols(lvs_name='x'), [])
        with mock.patch.object(dnv_rpc.Client, 'call',
                               side_effect=dnv_rpc.RpcError(-5, 'Input/output error')):
            with self.assertRaises(dnv_rpc.RpcError):
                self.c.get_mirror('m')
        # bdev_nvme_get_controllers {name} of an unknown name (spdk-26.09 bdev_nvme_rpc.c)
        gone = dnv_rpc.RpcError(-22, 'Controller x does not exist', method='x')
        self.assertFalse(rpc.is_not_found(gone))
        with mock.patch.object(dnv_rpc.Client, 'call', side_effect=gone):
            self.assertIsNone(self.c.get_nvme_controller('x'))
            with self.assertRaises(dnv_rpc.RpcError):
                self.c.get_mirror('x')          # -EINVAL refuses everywhere else
        with mock.patch.object(dnv_rpc.Client, 'call',
                               side_effect=dnv_rpc.RpcError(-22, 'Invalid argument')):
            with self.assertRaises(dnv_rpc.RpcError):
                self.c.get_nvme_controller('x')
        with mock.patch.object(dnv_rpc.Client, 'call', return_value=[{'name': 'x'}]):
            self.assertEqual(self.c.get_nvme_controller('x'), {'name': 'x'})

    def test_iostat_params(self):
        with mock.patch.object(dnv_rpc.Client, 'call', return_value={'bdevs': []}) as m:
            self.c.bdev_get_iostat('a/b')
            self.c.bdev_get_iostat()
        self.assertEqual(m.call_args_list[0].args[1:], ('bdev_get_iostat', {'names': ['a/b']}))
        self.assertEqual(m.call_args_list[1].args[1:], ('bdev_get_iostat', None))

    def test_iostat_only_through_the_client(self):
        """Every bdev_get_iostat of the lab goes through RecordingClient.bdev_get_iostat, the one
        place that knows SPDK v26.09's form ({names: [...]}; {name} is refused -32603): no
        module sends the method by name itself."""
        import ast
        pkg = os.path.dirname(os.path.abspath(rpc.__file__))
        found = []
        for f in sorted(os.listdir(pkg)):
            if not f.endswith('.py') or f == 'rpc.py':
                continue
            with open(os.path.join(pkg, f)) as fh:
                tree = ast.parse(fh.read())
            for n in ast.walk(tree):
                if (isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)
                        and n.func.attr in ('call', '_call') and n.args
                        and any(isinstance(a, ast.Constant) and a.value == 'bdev_get_iostat'
                                for a in n.args)):
                    found.append('%s:%d' % (f, n.lineno))
        self.assertEqual(found, [])

    def test_remove_host_timeout(self):
        t = dnv_rpc.RpcError(-32603, 'Timeout reached during host removal')
        self.assertTrue(rpc.is_remove_host_timeout(t))
        self.assertFalse(rpc.is_errno(t, errno.ETIMEDOUT))
        self.assertFalse(rpc.is_remove_host_timeout(dnv_rpc.RpcError(-32603, 'Internal error')))
        self.assertFalse(rpc.is_remove_host_timeout(dnv_rpc.RpcError(-110, 'Timed out')))

    def test_errno(self):
        self.assertEqual(rpc.errno_of(dnv_rpc.RpcError(-16, 'x')), errno.EBUSY)
        self.assertEqual(rpc.errno_of(dnv_rpc.RpcError(-32602, os.strerror(errno.EINVAL))),
                         errno.EINVAL)
        self.assertIsNone(rpc.errno_of(dnv_rpc.RpcError(-32602, 'Invalid parameters')))
        self.assertIsNone(rpc.errno_of(ValueError('x')))
        self.assertTrue(rpc.is_errno(dnv_rpc.RpcError(-11, 'x'), errno.EAGAIN, errno.EBUSY))
        self.assertTrue(rpc.is_method_missing(dnv_rpc.RpcError(-32601, 'Method not found')))
        self.assertFalse(rpc.is_not_found(dnv_rpc.RpcError(-32602, 'Invalid parameters')))

    def test_read_methods_are_reads(self):
        for m in rpc.READ_METHODS:
            self.assertTrue(m.endswith(('_get', 'get_bdevs', 'get_iostat', 'get_controllers',
                                        'get_lvstores', 'get_lvols', 'used_clusters',
                                        'allocated_clusters', 'get_subsystems',
                                        'get_transports', 'get_listeners', 'get_qpairs',
                                        'get_methods', 'get_version', 'get_io_paths')), m)


class Node(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.tmp.cleanup()

    def test_revision_gate(self):
        st = node.DnStore(os.path.join(self.tmp.name, 'dn1'), 0xabc, 1)
        self.assertEqual(st.put_dn({'revision': 2, 'x': 1}), 'new')
        self.assertEqual(st.put_dn({'revision': 2, 'x': 2}), 'same')
        self.assertEqual(st.put_dn({'revision': 3, 'x': 3}), 'newer')
        with self.assertRaises(node.Refused):
            st.put_dn({'revision': 1, 'x': 4})
        self.assertEqual(st.get_dn()['x'], 3)
        self.assertEqual(st.dn_file(), 'dn-%016x-%016x.json' % (0xabc, 1))

    def test_sides_and_fences(self):
        st = node.DnStore(os.path.join(self.tmp.name, 'dn1'), 0xabc, 1)
        st.put_side({'revision': 1, 'sp': names.hex16(1), 'side': names.hex16(7)})
        st.put_side({'revision': 1, 'sp': names.hex16(1), 'side': names.hex16(9)})
        self.assertEqual(len(st.sides()), 2)
        st.drop_side(1, 7)
        self.assertEqual([s['side'] for s in st.sides()], [names.hex16(9)])
        self.assertIsNone(st.fence(1))
        st.write_fence(1, 3, 'h')
        self.assertEqual(st.fence(1), {'term': 3, 'host': 'h'})
        self.assertEqual(list(st.fences()), [names.hex16(1)])

    def test_fence_decision(self):
        rec = {'term': 3, 'host': 'A'}
        self.assertEqual(node.fence_decision(None, 1, 'A'), 'new')
        self.assertEqual(node.fence_decision(rec, 2, 'A'), 'refuse_lower')
        self.assertEqual(node.fence_decision(rec, 3, 'B'), 'refuse_other')
        self.assertEqual(node.fence_decision(rec, 3, 'A'), 'idempotent')
        self.assertEqual(node.fence_decision(rec, 4, 'A'), 'self')
        self.assertEqual(node.fence_decision(rec, 4, 'B'), 'new')

    def test_term_gate(self):
        st = node.CnStore(os.path.join(self.tmp.name, 'cn_a'), 0xabc, 1)
        self.assertIsNone(st.term(5, 2))
        self.assertIsNone(st.raise_term(5, 2, 3))
        self.assertEqual(st.term(5, 2), 3)
        self.assertEqual(st.raise_term(5, 2, 3), 3)
        with self.assertRaises(node.Refused):
            st.raise_term(5, 2, 2)
        syn = {'revision': 9, 'sp': names.hex16(5), 'cntlr': names.hex16(2), 'term': 2}
        with self.assertRaises(node.Refused):
            st.put_cntlr(syn)
        self.assertEqual(st.put_cntlr(dict(syn, term=3)), 'new')
        self.assertEqual(st.term_file(5, 2), 'term-%016x-%016x-%016x-%016x' % (0xabc, 1, 5, 2))
        st.drop_term(5, 2)
        self.assertIsNone(st.term(5, 2))

    def test_made_seen_rows(self):
        st = node.CnStore(os.path.join(self.tmp.name, 'cn_a'), 0xabc, 1)
        st.add_made(5, 'groups', 'g1')
        st.add_made(5, 'groups', 'g1')
        st.add_made(5, 'stores', 's1')
        self.assertEqual(st.made(5), {'groups': ['g1'], 'stores': ['s1'], 'lvols': []})
        st.drop_made(5, 'groups', 'g1')
        self.assertEqual(st.made(5)['groups'], [])
        self.assertFalse(st.past_grace('x', 30, now=1000.0))
        self.assertFalse(st.past_grace('x', 30, now=1020.0))
        self.assertTrue(st.past_grace('x', 30, now=1031.0))
        # a first sight is recorded no later than now (rounding 1000.0006 up would make it
        # 1000.001, after a pass at 1000.0008, and a grace of 0 would not be past)
        self.assertEqual(st.first_seen('z', now=1000.0006), 1000.0)
        self.assertTrue(st.past_grace('z', 0.0, now=1000.0008))
        st.forget(keep=['y'])
        self.assertEqual(st.seen(), {})
        rows = node.Rows()
        rows.ok('a')
        rows.pending('b', 'legs missing')
        self.assertFalse(rows.all_ok())
        self.assertEqual([r['object'] for r in rows.problems()], ['b'])
        self.assertEqual(rows.summary(), {'ok': 1, 'pending': 1})
        st.wipe()
        self.assertEqual(st.files(), [])


class Model(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.tmp.name, 'etcd.json')
        r = model.Record(self.path, creation_epoch=1765000000)
        for i in range(3):
            r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.1', '/img/dn%d' % i, 4 * sz.GiB)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.add_cn('cn_b', 4430, '127.0.0.1')
        self.r = r

    def tearDown(self):
        self.tmp.cleanup()

    def test_pool_ids_and_syncups(self):
        r = self.r
        p = r.create_pool('p1', ['cn_a', 'cn_b'])
        self.assertEqual((p.id, p.term, p.md_size), (1, 1, 8 * sz.MiB))
        self.assertEqual([c.id for c in p.cntlrs], [1, 2])
        s = p.slices[0]
        self.assertEqual(s.id, 3)
        md = s.md_group
        self.assertEqual(md.id, 4)
        self.assertEqual([(lg.id, lg.side.id) for lg in md.legs], [(5, 6), (7, 8), (9, 10)])
        self.assertEqual(s.data_groups[0].id, 11)
        self.assertEqual(md.legs[0].side.size, 9 * sz.MiB)
        self.assertEqual(s.data_groups[0].legs[0].side.size, 257 * sz.MiB)
        self.assertEqual(r.primary(p).cn, r.cn('cn_a').id)
        v = r.add_volume(p, 'v1', sz.GiB)
        ss = r.add_subsystem(p, hosts=[names.KERNEL_HOST_NQN])
        ns = r.add_namespace(p, ss, v)
        self.assertEqual((v.id, ss.id, ns.id, ns.idx), (18, 19, 20, 1))
        self.assertEqual(ss.serial, names.hex16(19))
        sy = r.syncup_cntlr(p, 'cn_b')
        self.assertEqual(sy['role'], 'standby')
        self.assertEqual(sy['cntlid'], [15000, 19999])
        self.assertEqual(sy['host_nqn'], names.cntlr_host_nqn(r.cluster, 1, 2))
        self.assertEqual([g['kind'] for g in sy['slices'][0]['groups']], ['meta', 'data'])
        self.assertEqual(sy['subsystems'][0]['namespaces'][0]['idx'], 1)
        sides = r.syncup_sides('dn1')
        self.assertEqual(len(sides), 2)
        self.assertEqual(sides[0]['fence'], {'term': 1, 'host': names.cntlr_host_nqn(r.cluster,
                                                                                     1, 1)})
        self.assertEqual(sides[0]['size_mib'], 9)
        rev = p.revision
        t = r.promote(p, 'cn_b')
        self.assertEqual((t, p.revision), (2, rev + 1))
        self.assertEqual(r.syncup_side(p, md.legs[0])['fence']['host'],
                         names.cntlr_host_nqn(r.cluster, 1, 2))
        # the record survives a reload
        r2 = model.Record.load(self.path)
        self.assertEqual(r2.to_dict(), r.to_dict())
        self.assertEqual(r2.syncup_cntlr(p.name, 'cn_a'), r.syncup_cntlr(p, 'cn_a'))

    def test_metadata_ratio(self):
        """A pool made with the defaults has metadata ratio 10: at 1 GiB data groups 2044
        metadata pages in an 8 MiB region (6140 in 24 MiB at ratio 100);
        the ratio is kept in the record and its sizes follow it."""
        r = self.r
        p = r.create_pool('p1', ['cn_a'], data_size=sz.GiB)
        self.assertEqual((p.ratio, p.md_size), (10, 8 * sz.MiB))
        self.assertEqual(r.sizes(p).md_len, 2044)
        self.assertEqual(p.slices[0].md_group.legs[0].side.size, 9 * sz.MiB)
        q = r.create_pool('p2', ['cn_a'], data_size=sz.GiB, ratio=100)
        self.assertEqual((q.ratio, q.md_size), (100, 24 * sz.MiB))
        self.assertEqual(r.sizes(q).md_len, 6140)
        r2 = model.Record.load(self.path)
        self.assertEqual([(x.ratio, r2.sizes(x).md_len) for x in (r2.pool('p1'), r2.pool('p2'))],
                         [(10, 2044), (100, 6140)])

    def test_timers(self):
        """A pool made with the defaults has a lease of 4 s, a leg deadline of 2 s and the gate's
        hold of 10 s (decision row 140), kept in the record and sent in its syncup, from which
        the CN agent passes them at the mirrors' create and start; a pool made with its own keeps
        them."""
        r = self.r
        p = r.create_pool('p1', ['cn_a', 'cn_b'])
        self.assertEqual((p.lease_ms, p.deadline_ms, p.hold_ms), (4000, 2000, 10000))
        sy = r.syncup_cntlr(p, 'cn_a')
        self.assertEqual((sy['lease_ms'], sy['deadline_ms'], sy['hold_ms']), (4000, 2000, 10000))
        q = r.create_pool('p2', ['cn_a'], lease_ms=15000)
        self.assertEqual((q.lease_ms, q.deadline_ms), (15000, 2000))
        r2 = model.Record.load(self.path)
        self.assertEqual([(x.lease_ms, x.deadline_ms) for x in (r2.pool('p1'), r2.pool('p2'))],
                         [(4000, 2000), (15000, 2000)])

    def test_growth_and_limits(self):
        r = self.r
        p = r.create_pool('p1', ['cn_a', 'cn_b'], max_data_groups=2, legs=2)
        s = p.slices[0]
        g = r.add_data_group(p, s)
        self.assertEqual(len(g.legs), 2)
        with self.assertRaises(model.RecordError):
            r.add_data_group(p, s)
        r.set_group_created(p, g)
        self.assertTrue(r.group(p, g.id).created)
        r.set_store_created(p, s.id)
        v = r.add_volume(p, 'v1', 64 * sz.MiB)
        r.set_volume_created(p, v, s)
        self.assertEqual(v.created, {names.hex16(s.id): True})
        ss = r.add_subsystem(p)
        for i in range(4):
            r.add_namespace(p, ss, v)
        with self.assertRaises(model.RecordError):
            r.add_namespace(p, ss, v)
        with self.assertRaises(model.RecordError):
            r.remove_volume(p, v)
        with self.assertRaises(model.RecordError):
            r.create_pool('p1', ['cn_a'])
        with self.assertRaises(model.RecordError):
            r.add_subsystem(p, nqn=names.leg_nqn(r.cluster, 1, 1))
        with self.assertRaises(model.RecordError):
            r.cntlr(p, 99)


class WorldAddrs(unittest.TestCase):
    """What one loopback address per process (--addrs) changes at start-up (no process is
    started)."""

    def setUp(self):
        from dnvlab import world
        self.quiet = mock.patch.object(world, 'log')
        self.quiet.start()

    def tearDown(self):
        self.quiet.stop()

    def test_zero_copy_off(self):
        from dnvlab import world
        with tempfile.TemporaryDirectory() as d:
            with mock.patch.object(world, 'IMG_ROOT', os.path.join(d, 'img')):
                plain = world.World(mock.Mock(tdir=os.path.join(d, 'a'), args=None, procs={}),
                                    epoch=1765000000)
                own = world.World(mock.Mock(tdir=os.path.join(d, 'b'), procs={},
                                            args=argparse.Namespace(addrs=True)),
                                  epoch=1765000001)
            self.assertEqual(plain.addr('dn1'), world.LOCALHOST)
            self.assertEqual(own.addr('dn1'), '127.0.0.21')
            self.assertEqual(own.listen('cn_a'), ('127.0.0.11', 4420))
            # SPDK keeps socket zero copy off on 127.0.0.1 only: off on every process with
            # an address of its own, before the framework starts
            for name in ('dn1', 'cn_a', 'host'):
                self.assertIn(('sock_impl_set_options', world.SOCK_NO_ZCOPY), own.pre_init(name))
                self.assertNotIn('sock_impl_set_options', [m for m, _p in plain.pre_init(name)])
            self.assertFalse(world.SOCK_NO_ZCOPY['enable_zerocopy_send_server'])


class WorldNeeds(unittest.TestCase):
    """The options a case cannot run without (a flow's world_needs) over the run's."""

    def setUp(self):
        from dnvlab import world
        self.quiet = mock.patch.object(world, 'log')
        self.quiet.start()

    def tearDown(self):
        self.quiet.stop()

    def test_options(self):
        from dnvlab import world
        self.assertFalse(world.options().addrs)
        self.assertTrue(world.options(None, {'addrs': True}).addrs)
        run = argparse.Namespace(addrs=False, pools=1)
        ns = world.options(run, {'addrs': True})
        self.assertEqual((ns.addrs, ns.pools), (True, 1))
        self.assertFalse(run.addrs)             # the run's own options are not changed

    def test_takeover_has_addresses(self):
        from dnvlab import flows_m5, world
        self.assertEqual(flows_m5.takeover.world_needs, {'addrs': True})
        with tempfile.TemporaryDirectory() as d:
            ctx = mock.Mock(tdir=os.path.join(d, 'a'), procs={},
                            args=argparse.Namespace(addrs=False))
            with mock.patch.object(world, 'IMG_ROOT', os.path.join(d, 'img')):
                w = world.World(ctx, epoch=1765000000, needs=flows_m5.takeover.world_needs)
            self.assertTrue(w.args.addrs)
            self.assertEqual(w.listen('dn2'), ('127.0.0.22', 4422))
            self.assertEqual(w.record.cn('cn_b').addr, '127.0.0.12')


class WorldClose(unittest.TestCase):
    """world.World's close: a clean-up's problems fail a case that had passed (no process is
    started; the images' folder is a temporary one)."""

    def setUp(self):
        from dnvlab import world
        self.quiet = mock.patch.object(world, 'log')
        self.quiet.start()

    def tearDown(self):
        self.quiet.stop()

    def world(self, d, name):
        from dnvlab import world
        ctx = mock.Mock(tdir=os.path.join(d, name), args=None, procs={})
        with mock.patch.object(world, 'IMG_ROOT', os.path.join(d, 'img')):
            return world.World(ctx, epoch=1765000000)

    def test_cleanup_problems(self):
        import common
        with tempfile.TemporaryDirectory() as d:
            w = self.world(d, 'a')
            w.on_close(lambda: ['nvme disconnect -n x: failed'], 'kernel host: disconnect')
            w.on_close(lambda: None, 'flow clients: close')
            with self.assertRaises(common.TestFail) as cm:
                with w:
                    pass
            self.assertIn('nvme disconnect -n x: failed', str(cm.exception))
            self.assertFalse(w.passed)
            # a case that failed keeps its own exception
            w = self.world(d, 'b')

            def boom():
                raise OSError('no such controller')
            w.on_close(boom, 'kernel host: disconnect')
            with self.assertRaises(KeyError):
                with w:
                    raise KeyError('the flow failed')
            # nothing to report: the case passes
            w = self.world(d, 'c')
            w.on_close(lambda: [], 'spdk host: detach')
            with w:
                pass
            self.assertTrue(w.passed)


if __name__ == '__main__':
    unittest.main()
