# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.goagents against an in-process gRPC server that plays the two agent
services by method path (no Go agent, no SPDK): calls, errors and check streams; the rows of a
reply; the replies read back into the record (formatted, provisioned, the relayed fences,
created flags, leg states and roles, the forced-start mark, lineage entries, a clone's
parented and detach);
and the procedures (sync_dn, sync_cn, fence_round, wait_cntlr, clone chunks, has-data, the
inspect)."""

import os
import sys
import threading
import unittest
from concurrent import futures

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import grpc  # noqa: E402

from dnvlab import goagents as ga  # noqa: E402
from dnvlab import model, names, pbconv  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402

S = pbconv.schema()
MiB = sz.MiB
LOOP = '127.0.0.1'


def ev(enum, name):
    return pbconv.enum_value(enum, name)


OK = ev('ResStatus', 'RES_STATUS_OK')
PENDING = ev('ResStatus', 'RES_STATUS_PENDING')
RUNNING = ev('MirrorState', 'MIRROR_STATE_RUNNING')
HEALTHY = ev('MirrorSlotState', 'MIRROR_SLOT_STATE_HEALTHY')
FILLING = ev('MirrorSlotState', 'MIRROR_SLOT_STATE_FILLING')
OUT = ev('MirrorSlotState', 'MIRROR_SLOT_STATE_OUT')


class FakeAgents:
    """Both agent services on one port. Each handler is a method of this object named as the
    RPC; a test replaces one by assigning to self.impl[name]."""

    def __init__(self):
        self.calls = []
        self.metadata = []
        self.lock = threading.Lock()
        self.fence_after = {}       # (sp, leg) -> SyncupSide calls before the fence confirms
        self.side_calls = {}
        self.slot = {}              # leg id -> slot state of the running mirrors
        self.chunks = {}            # (cn, sp, cntlr, clone) -> {(slice, bm): bytes}
        self.detached = set()
        self.parented = set()       # clone ids the primary reports parented
        self.check_rounds = 0
        self.served_after = 0       # CheckCntlr rounds before term_served
        self.forced = False
        self.forced_term = {}       # grp id -> the term the primary reports it force-started at
        self.stopped = False        # no mirror listed (stopped, deleted, or not started)
        self.impl = {}
        self.server = grpc.server(futures.ThreadPoolExecutor(max_workers=16))
        handlers = {}
        for path, m in ga.methods().items():
            if not path.startswith('/'):
                continue
            svc = path.split('/')[1]
            fn = self._dispatch(m.name)
            if m.client_streaming:
                h = grpc.stream_stream_rpc_method_handler(
                    fn, request_deserializer=m.request.FromString,
                    response_serializer=m.reply.SerializeToString)
            else:
                h = grpc.unary_unary_rpc_method_handler(
                    fn, request_deserializer=m.request.FromString,
                    response_serializer=m.reply.SerializeToString)
            handlers.setdefault(svc, {})[m.name] = h
        self.server.add_generic_rpc_handlers(tuple(
            grpc.method_handlers_generic_handler(svc, hs) for svc, hs in handlers.items()))
        self.port = self.server.add_insecure_port('%s:0' % LOOP)
        self.server.start()
        self.address = '%s:%d' % (LOOP, self.port)

    def stop(self):
        self.server.stop(0)

    def _dispatch(self, name):
        def fn(req, ctx):
            with self.lock:
                self.calls.append((name, req))
                self.metadata.append(dict(ctx.invocation_metadata()))
            f = self.impl.get(name) or getattr(self, name)
            return f(req, ctx)
        return fn

    # -- DiskNodeAgent ------------------------------------------------------------------------

    def GetDnSize(self, req, ctx):
        ctx.abort(grpc.StatusCode.UNAVAILABLE, 'starting')

    def SyncupDn(self, req, ctx):
        return S.SyncupDnReply(revision=req.revision, dn_info=S.DnInfo(
            lvstore_info=S.ResInfo(res_name='dnv-store', status=OK),
            listener_info=S.ResInfo(res_name='listener', status=OK)))

    def SyncupSide(self, req, ctx):
        k = (req.side_pointer.sp_id, req.side_pointer.leg_id)
        with self.lock:
            self.side_calls[k] = self.side_calls.get(k, 0) + 1
            n = self.side_calls[k]
        f = req.side_conf.fence
        confirmed = n > self.fence_after.get(k, 0)
        return S.SyncupSideReply(revision=req.revision, side_info=S.SideInfo(
            side_info=S.ResInfo(res_name='d4-side', status=OK),
            export_info=S.ResInfo(res_name='nqn-leg',
                                  status=OK if req.side_conf.provisioned else
                                  ev('ResStatus', 'RES_STATUS_PROVISIONING')),
            fence=S.FenceInfo(term=f.term, host_nqn=f.host_nqn, confirmed=confirmed),
            ready=True))

    def GetSideInfo(self, req, ctx):
        return S.GetSideInfoReply(side_info=S.SideInfo(ready=True))

    # -- ControllerNodeAgent ------------------------------------------------------------------

    def SyncupCn(self, req, ctx):
        return S.SyncupCnReply(revision=req.revision, cn_info=S.CnInfo(
            listener_info=S.ResInfo(res_name='listener', status=OK)))

    def cntlr_info(self, req):
        info = S.CntlrInfo()
        if not req.cntlr.primary:
            return info
        legs = pbconv.request_legs(req)
        for key in req.id_to_slice:
            s = req.id_to_slice[key]
            sid = int(key, 16)
            info.slice_id_to_store[sid].CopyFrom(S.ResInfo(res_name='store', status=OK))
            info.slice_id_to_store_info[sid].CopyFrom(S.StoreInfo(total_data_clusters=10))
            for g in list(s.meta_grp_list) + list(s.data_grp_list):
                if g.grp_id in self.forced_term:
                    info.grp_id_to_forced_term[g.grp_id] = self.forced_term[g.grp_id]
                if self.stopped:
                    continue
                mi = info.grp_id_to_mirror_info[g.grp_id]
                mi.state = RUNNING
                mi.term = req.term
                mi.forced = self.forced
                info.grp_id_to_mirror[g.grp_id].CopyFrom(S.ResInfo(res_name='mirror',
                                                                   status=OK))
                for i, x in enumerate(y for y in legs if y.grp_id == g.grp_id):
                    st = self.slot.get(x.leg_id, HEALTHY)
                    if st is None:
                        continue
                    mi.slot_list.add(slot=i, leg_id=x.leg_id, uuid='uuid-%d' % x.leg_id,
                                     state=st)
            for t in req.td_list:
                info.td_id_to_volume[t.td_id].slice_id_to_lvol[sid].CopyFrom(
                    S.ResInfo(res_name='lvol', status=OK))
        for c in req.clone_list:
            info.clone_id_to_clone_info[c.clone_id].detached = c.clone_id in self.detached
            info.clone_id_to_clone_info[c.clone_id].parented = c.clone_id in self.parented
        info.term_served = req.term
        return info

    def SyncupCntlr(self, req, ctx):
        rep = S.SyncupCntlrReply(revision=req.revision, cntlr_info=self.cntlr_info(req))
        for c in req.clone_list:
            have = self.chunks.get((req.cn_id, req.cntlr_pointer.sp_id,
                                    req.cntlr_pointer.cntlr_id, c.clone_id), {})
            bi = rep.bm_info_list.add(res_id=c.clone_id)
            for s, b in sorted(have):
                bi.chunk_id_list.add(src_slice_idx=s, bm_idx=b)
        return rep

    def CheckCntlr(self, it, ctx):
        for req in it:
            with self.lock:
                self.check_rounds += 1
                n = self.check_rounds
            info = S.CntlrInfo(term_served=5 if n > self.served_after else 0)
            yield S.CheckCntlrReply(revision=req.revision, cntlr_info=info)

    def PushCloneBitmap(self, req, ctx):
        k = (req.cn_id, req.cntlr_pointer.sp_id, req.cntlr_pointer.cntlr_id, req.clone_id)
        self.chunks.setdefault(k, {})[(req.src_slice_idx, req.bm_idx)] = req.bitmap
        return S.PushCloneBitmapReply(agent_reply=S.AgentReply(code=0))

    def GetThinDeviceBm(self, req, ctx):
        if req.slice_idx > 0:
            ctx.abort(grpc.StatusCode.FAILED_PRECONDITION, 'not parked')
        return S.GetThinDeviceBmReply(bitmap=bytes([0x0f]))

    def InspectGrp(self, req, ctx):
        return S.InspectGrpReply(member_list=[S.InspectedMember(leg_id=req.leg_id,
                                                                available=True)])


class FakeWorld:
    """The World's pieces goagents reads: the record, a client per node, liveness."""

    def __init__(self, record, address):
        self.record = record
        self.address = address
        self.clients = {}
        self.dead = set()

    def agent_client(self, name):
        if name not in self.clients:
            self.clients[name] = ga.Client(self.address, timeout=10)
        return self.clients[name]

    def alive(self, name):
        return name not in self.dead

    def dn_names(self):
        return [d.name for d in self.record.dns]

    def cn_names(self):
        return [c.name for c in self.record.cns]

    def close(self):
        for c in self.clients.values():
            c.close()


def record():
    r = model.Record(None, creation_epoch=1765000000)
    for i in range(4):
        r.add_dn('dn%d' % (i + 1), 4421 + i, '127.0.0.%d' % (i + 2), '/img/dn%d' % i, 4 * sz.GiB)
    r.add_cn('cn_a', 4430, '127.0.1.1')
    r.add_cn('cn_b', 4431, '127.0.1.2')
    return r


class Base(unittest.TestCase):

    def setUp(self):
        self.fa = FakeAgents()
        self.r = record()
        self.w = FakeWorld(self.r, self.fa.address)

    def tearDown(self):
        self.w.close()
        self.fa.stop()


class Calls(Base):

    def test_methods(self):
        m = ga.method_info('/ControllerNodeAgent/SyncupCntlr')
        self.assertIs(m, ga.method_info('SyncupCntlr'))
        self.assertIs(m.request, S.SyncupCntlrRequest)
        self.assertTrue(ga.method_info('CheckSide').client_streaming)
        with self.assertRaises(ValueError):
            ga.method_info('CreateStoragePool')

    def test_unary_by_path_and_name(self):
        c = self.w.agent_client('cn_a')
        q = pbconv.syncup_cn(self.r, 'cn_a')
        rep = c.call('/ControllerNodeAgent/SyncupCn', q)
        self.assertIsInstance(rep, S.SyncupCnReply)
        self.assertEqual(rep.revision, q.revision)
        self.assertEqual(c.call('SyncupCn', q).revision, q.revision)
        self.assertEqual(self.fa.calls[-1][0], 'SyncupCn')
        self.assertTrue(self.fa.metadata[-1]['trace_id'].startswith('lab-'))
        c.call('SyncupCn', q, trace_id='lab-x')
        self.assertEqual(self.fa.metadata[-1]['trace_id'], 'lab-x')

    def test_wrong_request_type(self):
        with self.assertRaises(TypeError):
            self.w.agent_client('cn_a').call('SyncupCn', S.SyncupDnRequest())
        with self.assertRaises(ValueError):
            self.w.agent_client('cn_a').call('CheckCn', S.CheckCnRequest())

    def test_grpc_error(self):
        with self.assertRaises(ga.AgentCallError) as e:
            self.w.agent_client('dn1').call('GetDnSize', pbconv.get_dn_size(self.r, 'dn1'))
        self.assertEqual(e.exception.code, 'UNAVAILABLE')
        self.assertEqual(e.exception.details, 'starting')
        self.assertEqual(e.exception.path, '/DiskNodeAgent/GetDnSize')

    def test_no_server(self):
        with ga.Client('%s:1' % LOOP, timeout=2) as c:
            with self.assertRaises(ga.AgentCallError) as e:
                c.call('GetCnInfo', S.GetCnInfoRequest())
        self.assertIn(e.exception.code, ('UNAVAILABLE', 'DEADLINE_EXCEEDED'))

    def test_stream_rounds(self):
        p = self.r.create_pool('p1', ['cn_a'], legs=1)
        self.fa.served_after = 1
        with self.w.agent_client('cn_a').stream('CheckCntlr') as st:
            a = st.round(pbconv.check_cntlr(self.r, p, 'cn_a'))
            b = st.round(pbconv.check_cntlr(self.r, p, 'cn_a'))
        self.assertEqual((a.cntlr_info.term_served, b.cntlr_info.term_served), (0, 5))
        self.assertEqual(self.w.agent_client('cn_a').check(
            'CheckCntlr', pbconv.check_cntlr(self.r, p, 'cn_a')).revision, p.revision)


class RowsOfReplies(unittest.TestCase):

    def test_statuses(self):
        st = ga.lab_status
        self.assertEqual(st('RES_STATUS_OK', 'RES_REASON_NONE'), 'ok')
        self.assertEqual(st('RES_STATUS_PROVISIONING', 'RES_REASON_NONE'), 'ok')
        self.assertEqual(st('RES_STATUS_MISSING', 'RES_REASON_SP_LEVEL'), 'ok')
        self.assertEqual(st('RES_STATUS_MISSING', 'RES_REASON_SOURCE_FAULT'), 'pending')
        self.assertEqual(st('RES_STATUS_MISSING', 'RES_REASON_NONE'), 'missing')
        self.assertEqual(st('RES_STATUS_PENDING', 'RES_REASON_NONE'), 'pending')
        self.assertEqual(st('RES_STATUS_ERROR', 'RES_REASON_VOLUME_LOST'), 'error')
        self.assertEqual(st('RES_STATUS_UNKNOWN', 'RES_REASON_NONE'), 'error')

    def test_cntlr_rows(self):
        info = S.CntlrInfo()
        info.leg_id_to_leg[7].CopyFrom(S.ResInfo(res_name='leg7', status=PENDING,
                                                 details='no fence'))
        info.td_id_to_volume[3].slice_id_to_lvol[2].CopyFrom(S.ResInfo(
            res_name='c3', status=ev('ResStatus', 'RES_STATUS_ERROR'),
            reason=ev('ResReason', 'RES_REASON_VOLUME_LOST')))
        info.grp_id_to_mirror_info[4].state = RUNNING
        rep = S.SyncupCntlrReply(agent_reply=S.AgentReply(code=4, details='left'),
                                 cntlr_info=info)
        rows = ga.Rows()
        rows.add_reply(rep, 'cn_a')
        by = {r['object']: r for r in rows}
        self.assertEqual((by['leg7']['status'], by['leg7']['field'], by['leg7']['ids'],
                          by['leg7']['text']), ('pending', 'leg_id_to_leg', (7,), 'no fence'))
        self.assertEqual((by['c3']['status'], by['c3']['reason'], by['c3']['ids']),
                         ('error', 'RES_REASON_VOLUME_LOST', (3, 2)))
        self.assertEqual(by['c3']['field'], 'td_id_to_volume.slice_id_to_lvol')
        self.assertEqual(by['cn_a leftover']['status'], 'pending')
        self.assertEqual(rows.codes, [4])
        self.assertEqual(len(rows.problems()), 3)
        self.assertEqual(rows.by_field('leg_id_to_leg')[0]['object'], 'leg7')

    def test_refusal_row(self):
        rows = ga.Rows()
        rows.add_reply(S.SyncupDnReply(agent_reply=S.AgentReply(code=1, details='stale')), 'd')
        self.assertEqual([(r['object'], r['status'], r['code']) for r in rows],
                         [('d reply', 'error', 1)])
        self.assertFalse(ga.applied(rows.replies[0]))

    def test_rows_of_the_lab(self):
        """The lab's own rows (a check's, a reaction's) beside the replies', merged."""
        rows = ga.Rows()
        rows.ok('a')
        rows.pending('b', 'legs missing')
        self.assertFalse(rows.all_ok())
        self.assertEqual([r['object'] for r in rows.problems()], ['b'])
        self.assertEqual(rows.summary(), {'ok': 1, 'pending': 1})
        self.assertEqual(rows.of('b')[0]['text'], 'legs missing')
        with self.assertRaises(ValueError):
            ga.row('c', 'bad')
        more = ga.Rows()
        more.add_reply(S.SyncupDnReply(agent_reply=S.AgentReply(code=1, details='stale')), 'd')
        rows.merge(more)
        self.assertEqual((len(rows), rows.codes, len(rows.replies)), (3, [1], 1))
        self.assertEqual(rows.summary(), {'ok': 1, 'pending': 1, 'error': 1})


class Dn(Base):

    def setUp(self):
        Base.setUp(self)
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * MiB)

    def test_sync_dn_formats_and_provisions(self):
        rows = ga.sync_dn(self.w, 'dn1')
        self.assertTrue(self.r.dn('dn1').formatted)
        mine = [lg for _p, _s, _g, lg in self.r.sides_on('dn1')]
        self.assertTrue(all(lg.side.provisioned for lg in mine))
        self.assertFalse(rows.problems())
        dn_calls = [q for n, q in self.fa.calls if n == 'SyncupDn']
        self.assertEqual([q.formatted for q in dn_calls][-1], True)
        relay = ga.relay_of(self.w)
        host = pbconv.primary_host_nqn(self.r, self.p)
        self.assertTrue(all(relay.confirmed_fence(self.p.id, lg.id, self.p.term, host)
                            for lg in mine))
        self.assertLessEqual(len(dn_calls), ga.DN_PASSES)

    def test_sync_dn_without_provision(self):
        ga.sync_dn(self.w, 'dn1', provision=False)
        self.assertFalse(any(lg.side.provisioned for _p, _s, _g, lg in self.r.sides_on('dn1')))

    def test_sync_dns_skips_the_dead(self):
        self.w.dead.add('dn2')
        out = ga.sync_dns(self.w)
        self.assertEqual(sorted(out), ['dn1', 'dn3', 'dn4'])

    def test_reachable(self):
        self.assertTrue(ga.reachable(self.w, 'cn_a'))
        self.w.cut_cns = {'cn_a'}
        self.assertFalse(ga.reachable(self.w, 'cn_a'))
        self.assertEqual(sorted(ga.sync_cns(self.w)), ['cn_b'])
        self.w.agent_alive = lambda n: n != 'cn_b'
        self.assertEqual(sorted(ga.sync_cns(self.w)), [])
        # an agent whose dnv_tgt was killed (a data-plane restart) still gets its syncups
        self.w.cut_cns = set()
        self.w.dead.add('cn_a')
        self.assertTrue(ga.reachable(self.w, 'cn_a'))
        self.assertEqual(sorted(ga.sync_cns(self.w)), ['cn_a'])

    def test_fence_round(self):
        legs = [lg for _s, _g, lg in self.r.legs(self.p)]
        self.fa.fence_after[(self.p.id, legs[0].id)] = 2
        b = self.r.cntlr(self.p, 'cn_b')
        self.r.promote(self.p, b)
        fr = ga.fence_round(self.w, self.p, timeout=10, every=0.01)
        self.assertEqual(fr.term, 2)
        self.assertEqual(fr.host, pbconv.cntlr_host_nqn(self.r.cluster, self.p.id, b.id, 2))
        self.assertEqual(fr.confirmed, sorted(lg.id for lg in legs))
        self.assertEqual((fr.unconfirmed, fr.failed), ([], {}))
        self.assertEqual(self.fa.side_calls[(self.p.id, legs[0].id)], 3)
        self.assertEqual(self.fa.side_calls[(self.p.id, legs[1].id)], 1)
        req = pbconv.syncup_cntlr(self.r, self.p, b, ga.relay_of(self.w))
        self.assertEqual(sorted(req.leg_id_to_fence), sorted(lg.id for lg in legs))

    def test_fence_round_bound(self):
        legs = [lg for _s, _g, lg in self.r.legs(self.p)]
        self.fa.fence_after[(self.p.id, legs[0].id)] = 1000
        fr = ga.fence_round(self.w, self.p, timeout=0.2, every=0.05)
        self.assertEqual(fr.unconfirmed, [legs[0].id])
        self.assertNotIn(legs[0].id, fr.confirmed)

    def test_fence_round_passes_over_a_dead_dn(self):
        self.w.dead.add('dn1')
        fr = ga.fence_round(self.w, self.p, timeout=5, every=0.01)
        on_dn1 = {lg.id for _p, _s, _g, lg in self.r.sides_on('dn1')}
        self.assertFalse(on_dn1 & set(fr.confirmed))
        self.assertEqual(len(fr.confirmed), len(self.r.legs(self.p)) - len(on_dn1))

    def test_no_fence_round_without_primary(self):
        self.r.demote_all(self.p)
        with self.assertRaises(pbconv.ConvError):
            ga.fence_round(self.w, self.p)

    def test_get_side_info(self):
        _s, _g, lg = self.r.legs(self.p)[0]
        self.assertTrue(ga.get_side_info(self.w, self.p, lg).side_info.ready)
        self.assertTrue(self.r.leg(self.p, lg.id).side.provisioned)


class Cn(Base):

    def setUp(self):
        Base.setUp(self)
        self.p = self.r.create_pool('p1', ['cn_a', 'cn_b'], legs=2, data_size=128 * MiB)
        self.v = self.r.add_volume(self.p, 'v1', 64 * MiB)
        self.g = self.p.slices[0].data_groups[0]

    def test_sync_cn_writes_the_reports(self):
        ga.fence_round(self.w, self.p, timeout=5, every=0.01)
        rows = ga.sync_cn(self.w, 'cn_a')
        self.assertFalse(rows.problems())
        self.assertTrue(all(g.created for _s, g in self.r.groups(self.p)))
        self.assertTrue(all(s.store_created for s in self.p.slices))
        self.assertTrue(self.r.volume_created(self.r.volume(self.p, self.v.id)))
        lg = self.g.legs[0]
        self.assertEqual((lg.uuid, lg.state), ('uuid-%d' % lg.id, 'healthy'))
        sent = [q for n, q in self.fa.calls if n == 'SyncupCntlr' and q.cntlr.primary]
        self.assertEqual(len(sent[0].leg_id_to_fence), len(self.r.legs(self.p)))
        self.assertTrue(sent[-1].id_to_slice[names.hex16(self.p.slices[0].id)]
                        .data_grp_list[0].created)
        info = ga.cntlr_info(self.w, self.p, 'cn_a')
        self.assertEqual(info.term_served, self.p.term)
        self.assertEqual(ga.mirror_info(self.w, self.p, self.g).state, RUNNING)

    def test_a_standby_writes_nothing(self):
        rev = self.r.revision
        ga.sync_cn(self.w, 'cn_b')
        self.assertEqual(self.r.revision, rev)
        self.assertIsNotNone(ga.cntlr_info(self.w, self.p, 'cn_b'))

    def test_standby_release_is_sent(self):
        b = self.r.cntlr(self.p, 'cn_b')
        ga.relay_of(self.w).set_release(self.p.id, b.id, 'hold')
        ga.sync_cntlr(self.w, self.p, b)
        q = [q for n, q in self.fa.calls if n == 'SyncupCntlr'][-1]
        self.assertEqual(q.release, ev('ReleaseMode', 'RELEASE_MODE_HOLD'))

    def test_primaries_first(self):
        q = self.r.create_pool('p2', ['cn_b'], legs=1)
        self.assertEqual(ga.cn_order(self.w), ['cn_a', 'cn_b'])
        self.r.demote_all(self.p)
        self.r.demote_all(q)
        self.r.promote(q, 'cn_b')
        self.assertEqual(ga.cn_order(self.w), ['cn_b', 'cn_a'])

    def test_joining_leg_becomes_a_member(self):
        old = self.g.legs[1]
        new = self.r.add_leg(self.p, self.g, 'dn3', replaces=old.id)
        self.fa.slot[new.id] = FILLING
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual((new.role, new.state), (model.JOINING, 'filling'))
        self.fa.slot[new.id] = HEALTHY
        self.fa.slot[old.id] = OUT
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(new.role, model.JOINING)       # the old leg still holds a slot
        self.fa.slot[old.id] = None
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(new.role, model.MEMBER)
        self.assertNotIn(old.id, [lg.id for lg in self.g.legs])

    def test_a_reply_to_another_request_changes_no_role(self):
        old = self.g.legs[1]
        new = self.r.add_leg(self.p, self.g, 'dn3', replaces=old.id)
        relay = ga.relay_of(self.w)
        req = pbconv.syncup_cntlr(self.r, self.p, 'cn_a', relay)
        self.fa.slot[old.id] = None
        rep = self.fa.SyncupCntlr(req, None)
        rep.revision = req.revision - 1
        ga.apply_cntlr_reply(self.r, relay, self.p, 'cn_a', rep, req)
        self.assertEqual(new.role, model.JOINING)
        self.assertTrue(self.g.created)             # a running mirror is proof whatever asked
        rep.revision = req.revision
        ga.apply_cntlr_reply(self.r, relay, self.p, 'cn_a', rep, req)
        self.assertEqual(new.role, model.MEMBER)

    def test_leaving_leg_goes_with_its_slot(self):
        new = self.r.add_leg(self.p, self.g, 'dn3', replaces=self.g.legs[1].id)
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.r.leave_leg(self.p, new)
        self.fa.slot[new.id] = FILLING
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIn(new.id, [lg.id for lg in self.g.legs])
        self.fa.slot[new.id] = None
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertNotIn(new.id, [lg.id for lg in self.g.legs])

    def test_forced_mark_dropped(self):
        """A mark is dropped once the primary reports the forced start at its term
        (CntlrInfo.grp_id_to_forced_term), whatever the mirror's forced flag says and whether or
        not the mirror runs; never from the flag alone, nor from another term."""
        term = self.r.confirm_forced_start(self.p, self.g, [self.g.legs[0].id])
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNotNone(self.g.force)          # not forced yet
        self.fa.forced = True
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNotNone(self.g.force)          # the flag alone: no report of the start
        self.fa.forced_term[self.g.id] = term - 1
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNotNone(self.g.force)          # an earlier forced start's term
        self.fa.forced = False
        self.fa.forced_term[self.g.id] = term
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNone(self.g.force)             # reported, the mirror not forced

    def test_forced_mark_dropped_with_no_mirror(self):
        term = self.r.confirm_forced_start(self.p, self.g, [self.g.legs[0].id])
        self.fa.stopped = True
        self.fa.forced_term[self.g.id] = term
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNone(self.g.force)

    def test_forced_term_recorded(self):
        """The group's forced_term is raised from the primary's report, mark or not, never
        lowered, never above the pool's term, and handed to the next request."""
        relay = ga.relay_of(self.w)
        self.r.promote(self.p, 'cn_a')
        self.r.promote(self.p, 'cn_a')
        self.assertEqual(self.g.forced_term, 0)
        self.fa.forced_term[self.g.id] = self.p.term + 1
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(self.g.forced_term, 0)     # no forced start of this pool gave it
        self.fa.forced_term[self.g.id] = self.p.term
        self.fa.stopped = True
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(self.g.forced_term, self.p.term)
        top = self.p.term
        self.fa.forced_term[self.g.id] = top - 1
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(self.g.forced_term, top)   # never lowered
        del self.fa.forced_term[self.g.id]
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertEqual(self.g.forced_term, top)
        req = pbconv.syncup_cntlr(self.r, self.p, 'cn_a', relay)
        grp = req.id_to_slice[names.hex16(self.p.slices[0].id)].data_grp_list[0]
        self.assertEqual(grp.forced_term, top)
        b = self.r.cntlr(self.p, 'cn_b')
        rev = self.r.revision
        self.fa.forced_term[self.g.id] = top + 5
        ga.sync_cntlr(self.w, self.p, b)            # a standby's report writes nothing
        self.assertEqual((self.g.forced_term, self.r.revision), (top, rev))

    def test_lineage_entry_dropped(self):
        lid = self.g.legs[1].id
        self.r.confirm_lineage_wipe(self.p, self.g, [(lid, 3, 7)])
        self.fa.slot[lid] = OUT
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNotNone(self.g.lineage_ok)
        self.fa.slot[lid] = FILLING
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertIsNone(self.g.lineage_ok)

    def test_snapshot_created_at_once(self):
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        s = self.r.add_volume(self.p, 's1', 0, snapshot_of=self.v.id)
        ga.sync_cntlr(self.w, self.p, 'cn_a')
        self.assertTrue(self.r.volume_created(self.r.volume(self.p, s.id)))

    def test_wait_term_served(self):
        self.fa.served_after = 3
        self.r.promote(self.p, 'cn_a')
        self.r.promote(self.p, 'cn_a')
        self.r.promote(self.p, 'cn_a')
        self.r.promote(self.p, 'cn_a')             # term 5, as the fake answers
        info = ga.wait_term_served(self.w, self.p, timeout=5, every=0.01)
        self.assertEqual(info.term_served, 5)
        self.assertEqual(self.fa.check_rounds, 4)
        self.fa.served_after = 10 ** 6
        with self.assertRaises(TimeoutError):
            ga.wait_cntlr(self.w, self.p, 'cn_a', lambda i: i.released == 9, 0.1, 0.02)

    def test_fresh_cntlr_info(self):
        """A fresh read: check rounds until an observation ended after the agent answered the
        first round (both the agent's clock); the latest observation of an earlier read is not
        taken."""
        obs = [90.0, 95.0, 99.5, 101.0]
        n = []

        def check(it, ctx):
            for req in it:
                n.append(1)
                t = obs[min(len(n), len(obs)) - 1]
                rep = S.CheckCntlrReply(revision=req.revision,
                                        cntlr_info=S.CntlrInfo(term_served=int(t)))
                rep.obs_stamp.answer_time.FromNanoseconds(int((100.0 + 0.1 * len(n)) * 1e9))
                rep.obs_stamp.obs_time.FromNanoseconds(int(t * 1e9))
                yield rep

        self.fa.impl['CheckCntlr'] = check
        info = ga.fresh_cntlr_info(self.w, self.p, 'cn_a', timeout=5, every=0.01)
        self.assertEqual((info.term_served, len(n)), (101, 4))
        # no observation after the call began: TimeoutError naming the last one
        obs[:] = [90.0]
        del n[:]
        with self.assertRaises(TimeoutError) as cm:
            ga.fresh_cntlr_info(self.w, self.p, 'cn_a', timeout=0.1, every=0.02)
        self.assertIn('before the call began', str(cm.exception))

    def test_wait_opens_a_broken_stream_again(self):
        broken = []

        def check(it, ctx):
            if not broken:
                broken.append(1)
                ctx.abort(grpc.StatusCode.UNAVAILABLE, 'restarting')
            yield from self.fa.CheckCntlr(it, ctx)

        self.fa.impl['CheckCntlr'] = check
        for _ in range(4):
            self.r.promote(self.p, 'cn_a')         # term 5, as the fake answers
        info = ga.wait_term_served(self.w, self.p, timeout=5, every=0.01)
        self.assertEqual((info.term_served, broken), (5, [1]))

    def test_inspect_and_has_data(self):
        rep = ga.inspect_group(self.w, self.p, self.g, leg=self.g.legs[0], overrides=['older_leg'])
        self.assertEqual(rep.member_list[0].leg_id, self.g.legs[0].id)
        q = [q for n, q in self.fa.calls if n == 'InspectGrp'][-1]
        self.assertEqual(list(q.override_list), [1])
        self.assertEqual(ga.thin_device_bitmaps(self.w, self.p, self.v.id), {0: bytes([0x0f])})


class Clones(Base):

    def setUp(self):
        Base.setUp(self)
        r = self.r
        self.src = r.create_pool('p1', ['cn_a'], legs=1, data_size=128 * MiB)
        self.dst = r.create_pool('p2', ['cn_b', 'cn_a'], legs=1, data_size=128 * MiB)
        v = r.add_volume(self.src, 'v1', 64 * MiB)
        r.set_volume_created(self.src, v.id, self.src.slices[0].id)
        ss = r.add_subsystem(self.src)
        r.add_namespace(self.src, ss.id, v.id)
        self.x = r.add_transfer(self.src, v.id)

    def test_chunks_pushed_once_and_detach(self):
        c = self.r.add_clone(self.dst, 'c1', self.src, self.x.id, {'0': [[0, 3]]})
        ga.sync_cn(self.w, 'cn_b')
        k = (self.r.cn('cn_b').id, self.dst.id, self.r.primary(self.dst).id, c.id)
        self.assertEqual(self.fa.chunks[k], {(0, 0): bytes([0xf8]) + bytes([0xff] * 7)})
        pushes = len([1 for n, _q in self.fa.calls if n == 'PushCloneBitmap'])
        ga.sync_cn(self.w, 'cn_b')
        self.assertEqual(len([1 for n, _q in self.fa.calls if n == 'PushCloneBitmap']), pushes)
        self.assertTrue(self.r.volume_created(self.r.volume(self.dst, c.id)))
        self.assertTrue(self.r.is_clone_destination(self.dst, c.id))
        self.fa.detached.add(c.id)
        ga.sync_cn(self.w, 'cn_b')
        self.assertFalse(self.r.is_clone_destination(self.dst, c.id))

    def test_parented_from_the_report(self):
        """The scripted worker marks a clone parented once the primary's report shows it (one
        record change), never for a clone latched for deletion; the next request carries it."""
        c = self.r.add_clone(self.dst, 'c1', self.src, self.x.id, {'0': [[0, 3]]})
        ga.sync_cn(self.w, 'cn_b')
        self.assertFalse(self.r.volume(self.dst, c.id).clone['parented'])
        self.fa.parented.add(c.id)
        rev = self.dst.revision
        ga.sync_cn(self.w, 'cn_b')
        self.assertTrue(self.r.volume(self.dst, c.id).clone['parented'])
        self.assertEqual(self.dst.revision, rev + 1)
        sent = [q for n, q in self.fa.calls if n == 'SyncupCntlr' and q.cntlr.primary]
        self.assertTrue(sent[-1].clone_list[0].parented)
        d = self.r.add_clone(self.dst, 'c2', self.src, self.x.id, {'0': [[0, 3]]})
        self.r.latch_clone(self.dst, d.id)
        self.fa.parented.add(d.id)
        ga.sync_cn(self.w, 'cn_b')
        self.assertFalse(self.r.volume(self.dst, d.id).clone['parented'])
        self.assertTrue(self.r.is_clone_destination(self.dst, d.id))

    def test_deleting_clone_gets_no_chunk(self):
        """A clone latched for deletion is in the requests, deleting, and in no chunk push
        plan; the report of its detach drops it."""
        c = self.r.add_clone(self.dst, 'c1', self.src, self.x.id, {'0': [[0, 3]]})
        self.r.latch_clone(self.dst, c.id)
        ga.sync_cn(self.w, 'cn_b')
        self.assertEqual(len([1 for n, _q in self.fa.calls if n == 'PushCloneBitmap']), 0)
        sent = [q for n, q in self.fa.calls if n == 'SyncupCntlr' and q.cntlr.primary]
        self.assertEqual([(y.clone_id, y.deleting) for y in sent[-1].clone_list],
                         [(c.id, True)])
        self.fa.detached.add(c.id)
        ga.sync_cn(self.w, 'cn_b')
        self.assertFalse(self.r.is_clone_destination(self.dst, c.id))

    def test_no_chunk_while_has_data_unknown(self):
        self.r.add_clone(self.dst, 'c1', self.src, self.x.id, None)
        ga.sync_cn(self.w, 'cn_b')
        self.assertEqual(self.fa.chunks, {})

    def test_push_to_every_cntlr(self):
        c = self.r.add_clone(self.dst, 'c1', self.src, self.x.id, {'0': [[1, 1]]})
        ga.sync_cns(self.w)
        n = ga.push_clone_chunks(self.w, self.dst, c)
        self.assertEqual(n, 2)
        self.assertEqual(len([k for k in self.fa.chunks if k[1] == self.dst.id]), 2)


if __name__ == '__main__':
    unittest.main()
