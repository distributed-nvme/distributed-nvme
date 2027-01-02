# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The scripted worker's side of the Go agents' gRPC: calls by method path, the agents' typed
replies read back into the record, and the worker's procedures built from them.

The agents are dnv-agent-test dn (one per DN disk) and dnv-agent-test cn (one per CN), each
serving DiskNodeAgent or ControllerNodeAgent of pb/schema.proto on its own address. Calls go by
method path ('/ControllerNodeAgent/SyncupCntlr', or the method's name alone), with the message
classes of the generated module (pbconv.schema(): build/pb/schema_pb2.py, which make -C
dataplane pb writes from the repository's pb/schema.proto with apt's protoc 3.21). grpc is
imported at the first call, so that the module itself imports with the standard library and the
protobuf runtime alone.

  Client(address)            one agent's channel: call(method, request) answers the typed reply
                             or raises AgentCallError (its code is the gRPC status name);
                             stream(method) opens a check stream (Stream.round(request)); close()
  method_info(method)        the path, the request and reply classes, the streaming flags

The World gives each node's client (World.agent_client(name), cached per node) and the agent's
address (World.agent_addr(name)). The scripted worker's memory beside the record is the World's
pbconv.Relay (relay_of(w)).

Reading the replies back (the record's flags that an agent's report sets, written here by the
scripted worker from typed fields, never by an agent):

  apply_dn_reply             Dn.formatted from an OK lvstore row
  apply_side_reply           Side.provisioned from SideInfo.ready; the relay's fence of the leg
                             from SideInfo.fence
  apply_cntlr_reply          (a primary's reply) Group.created from a running mirror; Slice
                             .store_created from the store's typed fields; Volume.created once its
                             lvol stands in every slice; the legs' uuid and state from the mirror's
                             slots; a joining leg made a member once its slot is healthy and the
                             leg it replaces holds no slot (that leg leaves the record), a leaving
                             leg dropped once the running mirror holds it in no slot; a forced
                             start's mark dropped once the primary reports that its node
                             force-started the group at the mark's term
                             (CntlrInfo.grp_id_to_forced_term), whether or not the mirror runs
                             now, and the group's forced_term raised to that term (never lowered,
                             never above the pool's term); a lineage confirmation's entry dropped
                             once its leg fills or is healthy again; a clone marked parented
                             once CloneInfo.parented shows its copy started (dnv's
                             markClonesParented: not for a clone latched for deletion or
                             parented already), and detached once CloneInfo.detached shows it.
                             Every cntlr's typed info (term served, released, mirrors, gates,
                             stores) is kept in the relay.

Rows. Each reply's ResInfo rows become the lab's row dicts (Rows): object (the row's
res_name), status (ok, missing, pending, error), text (details), time, and beside them field
(the info message's field), ids (the map keys on the way), res_status and reason (the schema's
names). OK and PROVISIONING (deliberately not built) read ok, MISSING with the reason SP_LEVEL
(the level suppresses it) ok, MISSING with SOURCE_FAULT pending; a reply code other than 0 adds
a row: 4 (leftover objects) pending, 6 (starting) pending, others error.

The procedures (the scripted worker's mechanics on the protocol):

  sync_dn(w, name)           SyncupDn, then every SyncupSide of the DN, the replies applied;
                             again while they changed the record, at most 3 passes
  sync_cn(w, name)           SyncupCn, then every SyncupCntlr of the CN (primaries first), the
                             replies applied and missing clone chunks pushed; again while they
                             changed the record, at most 2 passes
  sync_dns, sync_cns         the same over the World's reachable DNs or CNs (reachable(): the
                             agent runs, the node not cut from the lab; CNs holding a primary
                             first)
  sync_cntlr(w, pool, ct)    one SyncupCntlr, applied
  fence_round(w, pool)       every side of the pool its SyncupSide with the pool's fence, every
                             side at once, again until every answering side reports the fence
                             confirmed at the term and host, or the bound
  wait_cntlr(w, pool, ct, pred)   check rounds of the cntlr until pred(CntlrInfo) holds
  fresh_cntlr_info(w, pool, ct)   a CntlrInfo the agent observed after the call began (check
                             rounds until an observation ends after the first round's answer)
  fresh_cntlr_reply(w, pool, ct)  the same round's whole reply, the read's verdict with it
  wait_term_served, wait_released  the same for term_served and released at the pool's term
  thin_device_bitmaps(w, pool, td)  GetThinDeviceBm of every slice on the pool's primary
  push_clone_chunks(w, pool, v)     the clone's has-data chunks to every cntlr of the pool
  inspect_group(w, pool, grp, ...)  InspectGrp on the primary (a forced start's dry run)
"""

import queue
import threading
import time
import uuid as _uuid
from collections import namedtuple

from . import model
from . import names
from . import pbconv

schema = pbconv.schema
ConvError = pbconv.ConvError

CALL_TIMEOUT_S = 75.0           # above the worker's 60 s syncup bound: an agent's poll stops at
#                                 30 s inside the call
HOLD_BOUND_S = 120.0            # a test hold's own bound in the agent (cnagent holdBound)
HELD_CALL_TIMEOUT_S = CALL_TIMEOUT_S + HOLD_BOUND_S   # a call to an agent the case holds at an
#                                 event (World.hold): the converge waits there while the case acts
MAX_MSG = 64 * 1024 * 1024      # common.GrpcMaxMsgSize
TRACE_KEY = 'trace_id'          # common.TraceIdMetadataKey
SERVICES = ('DiskNodeAgent', 'ControllerNodeAgent')
DN_PASSES = 3
CN_PASSES = 2
FENCE_ROUND_S = 120.0           # the DN agent's own bound of a fence's controller poll
WAIT_EVERY_S = 0.5
FRESH_S = 15.0                  # a fresh read of a cntlr (fresh_cntlr_info): one read of the
#                                 node's stack, well inside it

# AgentReply codes (common.ReplyCode*)
CODE_OK = 0
CODE_STALE_REVISION = 1
CODE_UNKNOWN_OBJECT = 2
CODE_INVALID_CONF = 3
CODE_LEFTOVER = 4
CODE_SAVE_FAILED = 5
CODE_STARTING = 6
CODE_STALE_TERM = 7
APPLIED_CODES = (CODE_OK, CODE_LEFTOVER)

_grpc = None


def grpc_module():
    """grpc, imported at first use."""
    global _grpc
    if _grpc is None:
        import grpc
        _grpc = grpc
    return _grpc


def new_trace_id():
    return 'lab-' + _uuid.uuid4().hex[:16]


# -- methods ------------------------------------------------------------------------------------

MethodInfo = namedtuple('MethodInfo', 'path name request reply client_streaming '
                                      'server_streaming')
_methods = None


def methods():
    """{path: MethodInfo} of the agents' services, and {name: MethodInfo} beside them."""
    global _methods
    if _methods is None:
        S = schema()
        out = {}
        for svc in SERVICES:
            for m in S.DESCRIPTOR.services_by_name[svc].methods:
                info = MethodInfo('/%s/%s' % (svc, m.name), m.name,
                                  getattr(S, m.input_type.name), getattr(S, m.output_type.name),
                                  m.client_streaming, m.server_streaming)
                out[info.path] = info
                out[m.name] = info
        _methods = out
    return _methods


def method_info(method):
    """The MethodInfo of a path ('/DiskNodeAgent/SyncupDn') or a method name ('SyncupDn')."""
    m = methods().get(method)
    if m is None:
        raise ValueError('no agent method %r' % (method,))
    return m


# -- clients ------------------------------------------------------------------------------------

class AgentCallError(Exception):
    """A call that failed at the gRPC level (no reply): code is the gRPC status name
    ('UNAVAILABLE', 'DEADLINE_EXCEEDED', 'FAILED_PRECONDITION', ...)."""

    def __init__(self, address, path, code, details):
        Exception.__init__(self, '%s %s: %s %s' % (address, path, code, details))
        self.address = address
        self.path = path
        self.code = code
        self.details = details


def _call_error(address, path, e):
    code = e.code() if hasattr(e, 'code') else None
    name = getattr(code, 'name', None) or str(code)
    details = e.details() if hasattr(e, 'details') else str(e)
    return AgentCallError(address, path, name, details)


class Client:
    """One agent's gRPC channel (address 'addr:port')."""

    def __init__(self, address, timeout=CALL_TIMEOUT_S):
        grpc = grpc_module()
        self.address = address
        self.timeout = timeout
        self.channel = grpc.insecure_channel(address, options=[
            ('grpc.max_receive_message_length', MAX_MSG),
            ('grpc.max_send_message_length', MAX_MSG)])
        self._stubs = {}
        self._lock = threading.Lock()

    def __repr__(self):
        return 'Client(%s)' % self.address

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    def _stub(self, m):
        with self._lock:
            s = self._stubs.get(m.path)
            if s is None:
                kind = (self.channel.stream_stream if m.client_streaming or m.server_streaming
                        else self.channel.unary_unary)
                s = kind(m.path, request_serializer=m.request.SerializeToString,
                         response_deserializer=m.reply.FromString)
                self._stubs[m.path] = s
            return s

    def call(self, method, request, timeout=None, trace_id=None):
        """The typed reply of a unary call; AgentCallError on a gRPC error."""
        m = method_info(method)
        if m.client_streaming or m.server_streaming:
            raise ValueError('%s streams: use stream()' % m.path)
        if not isinstance(request, m.request):
            raise TypeError('%s takes %s, not %s' % (m.path, m.request.__name__,
                                                     type(request).__name__))
        try:
            return self._stub(m)(request, timeout=self.timeout if timeout is None else timeout,
                                 metadata=((TRACE_KEY, trace_id or new_trace_id()),))
        except grpc_module().RpcError as e:
            raise _call_error(self.address, m.path, e) from None

    def stream(self, method, trace_id=None):
        """A check stream (CheckDn, CheckSide, CheckCn, CheckCntlr): Stream.round(request)."""
        m = method_info(method)
        if not (m.client_streaming and m.server_streaming):
            raise ValueError('%s is unary: use call()' % m.path)
        return Stream(self, m, trace_id or new_trace_id())

    def check(self, method, request, timeout=None):
        """One round of a fresh check stream (the agent answers its latest observation)."""
        with self.stream(method) as s:
            return s.round(request, timeout)

    def close(self):
        self.channel.close()


class Stream:
    """A bidirectional check stream: each round sends one request and reads one reply."""

    def __init__(self, client, m, trace_id):
        self.client = client
        self.m = m
        self._out = queue.Queue()
        self._in = queue.Queue()

        def requests():
            while True:
                x = self._out.get()
                if x is None:
                    return
                yield x

        self._call = client._stub(m)(requests(), metadata=((TRACE_KEY, trace_id),))
        self._reader = threading.Thread(target=self._read, daemon=True)
        self._reader.start()

    def _read(self):
        try:
            for reply in self._call:
                self._in.put(reply)
            self._in.put(EOFError('%s %s: the stream ended' % (self.client.address,
                                                               self.m.path)))
        except grpc_module().RpcError as e:
            self._in.put(_call_error(self.client.address, self.m.path, e))
        except Exception as e:      # noqa: BLE001  (handed to the reader of the round)
            self._in.put(e)

    def round(self, request, timeout=None):
        """Send request, answer the next reply (AgentCallError, EOFError, or TimeoutError)."""
        if not isinstance(request, self.m.request):
            raise TypeError('%s takes %s' % (self.m.path, self.m.request.__name__))
        self._out.put(request)
        try:
            x = self._in.get(timeout=self.client.timeout if timeout is None else timeout)
        except queue.Empty:
            raise TimeoutError('%s %s: no reply' % (self.client.address, self.m.path)) from None
        if isinstance(x, Exception):
            raise x
        return x

    def close(self):
        self._out.put(None)
        try:
            self._call.cancel()
        except Exception:       # noqa: BLE001
            pass

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()


# -- the World's pieces -------------------------------------------------------------------------

def relay_of(w):
    """The World's Relay (made on first use, with the World's extent_size when it has one)."""
    rl = getattr(w, 'pb_relay', None)
    if rl is None:
        rl = pbconv.Relay(extent_size=getattr(w, 'extent_size', None) or pbconv.EXTENT_SIZE)
        w.pb_relay = rl
    return rl


def client_of(w, name):
    """The World's client of node name's agent."""
    return w.agent_client(name)


def reachable(w, name):
    """True if the scripted worker sends node name its calls: the node's agent runs
    (World.agent_alive; World.alive, its dnv_tgt, for a World with no agents) and the node is
    not cut from the lab (w.cut_cns: a partitioned CN gets no call). An agent whose dnv_tgt
    was killed (World.kill_tgt, a data-plane restart) still answers and gets its syncups: it
    reports the restart."""
    if name in (getattr(w, 'cut_cns', None) or ()):
        return False
    f = getattr(w, 'agent_alive', None) or getattr(w, 'alive', None)
    return f is None or bool(f(name))


_alive = reachable


# -- rows ---------------------------------------------------------------------------------------

ROW_STATUSES = ('ok', 'missing', 'pending', 'error')


def row(obj, status, text=''):
    """One row dict made by the lab itself (a check's or a reaction's row)."""
    if status not in ROW_STATUSES:
        raise ValueError('row status %r' % (status,))
    return {'object': obj, 'status': status, 'text': text, 'time': round(time.time(), 3)}


class Rows(list):
    """The rows of one reply or one pass: row dicts {object, status, text, time, ...}, with the
    replies they came from (replies) and the codes those carried (codes)."""

    def __init__(self, *a):
        list.__init__(self, *a)
        self.replies = []
        self.codes = []

    def ok(self, obj, text=''):
        self.append(row(obj, 'ok', text))

    def missing(self, obj, text=''):
        self.append(row(obj, 'missing', text))

    def pending(self, obj, text=''):
        self.append(row(obj, 'pending', text))

    def error(self, obj, text=''):
        self.append(row(obj, 'error', text))

    def all_ok(self):
        return all(r['status'] == 'ok' for r in self)

    def problems(self):
        return [r for r in self if r['status'] != 'ok']

    def of(self, obj):
        return [r for r in self if r['object'] == obj]

    def summary(self):
        out = {}
        for r in self:
            out[r['status']] = out.get(r['status'], 0) + 1
        return out

    def add_reply(self, reply, what=''):
        self.replies.append(reply)
        self.extend(reply_rows(reply, what))
        ar = getattr(reply, 'agent_reply', None)
        self.codes.append(ar.code if ar is not None else CODE_OK)
        return reply

    def merge(self, other):
        self.extend(other)
        self.replies.extend(getattr(other, 'replies', ()))
        self.codes.extend(getattr(other, 'codes', ()))
        return self

    def by_field(self, field):
        return [r for r in self if r.get('field') == field]


def _status_names():
    S = schema()
    return {v.number: v.name for v in S.DESCRIPTOR.enum_types_by_name['ResStatus'].values}


def lab_status(res_status, reason):
    """The lab's row status of a ResStatus name and a ResReason name."""
    if res_status in ('RES_STATUS_OK', 'RES_STATUS_PROVISIONING'):
        return 'ok'
    if res_status == 'RES_STATUS_MISSING':
        if reason == 'RES_REASON_SP_LEVEL':
            return 'ok'
        if reason == 'RES_REASON_SOURCE_FAULT':
            return 'pending'
        return 'missing'
    if res_status == 'RES_STATUS_PENDING':
        return 'pending'
    return 'error'


def _ts(stamp):
    if stamp is not None and stamp.HasField('obs_time'):
        return round(stamp.obs_time.seconds + stamp.obs_time.nanos / 1e9, 3)
    return round(time.time(), 3)


def res_row(res, field, ids, t=None):
    """The lab's row dict of one ResInfo."""
    st = pbconv.enum_name('ResStatus', res.status)
    rs = pbconv.enum_name('ResReason', res.reason)
    obj = res.res_name or ' '.join([field] + [names.hex16(i) for i in ids])
    return {'object': obj, 'status': lab_status(st, rs), 'text': res.details,
            'time': round(time.time(), 3) if t is None else t, 'field': field,
            'ids': tuple(ids), 'res_status': st, 'reason': rs, 'epoch': res.epoch}


def info_rows(info, t=None, field_prefix='', ids=()):
    """The row dicts of every ResInfo of an info message (DnInfo, SideInfo, CnInfo, CntlrInfo),
    its maps and their nested messages included, in field order."""
    S = schema()
    out = []
    if info is None:
        return out
    for fd in info.DESCRIPTOR.fields:
        name = field_prefix + fd.name
        if fd.message_type is None:
            continue
        if fd.message_type.GetOptions().map_entry:
            vfd = fd.message_type.fields_by_name['value']
            if vfd.message_type is None:
                continue
            m = getattr(info, fd.name)
            for k in sorted(m):
                v = m[k]
                if vfd.message_type.full_name == S.ResInfo.DESCRIPTOR.full_name:
                    out.append(res_row(v, name, ids + (k,), t))
                else:
                    out.extend(info_rows(v, t, name + '.', ids + (k,)))
        elif fd.label != fd.LABEL_REPEATED:
            if fd.message_type.full_name == S.ResInfo.DESCRIPTOR.full_name:
                if info.HasField(fd.name):
                    out.append(res_row(getattr(info, fd.name), name, ids, t))
    return out


_INFO_FIELDS = ('dn_info', 'side_info', 'cn_info', 'cntlr_info')


def reply_info(reply):
    """The info message a reply carries (dn_info, side_info, cn_info or cntlr_info), or None."""
    for f in _INFO_FIELDS:
        if f in reply.DESCRIPTOR.fields_by_name and reply.HasField(f):
            return getattr(reply, f)
    return None


def reply_rows(reply, what=''):
    """The row dicts of a reply: its info's rows, and a row for a code other than 0."""
    t = _ts(getattr(reply, 'obs_stamp', None)) if 'obs_stamp' in \
        reply.DESCRIPTOR.fields_by_name and reply.HasField('obs_stamp') else None
    out = info_rows(reply_info(reply), t)
    ar = getattr(reply, 'agent_reply', None)
    if ar is not None and ar.code != CODE_OK:
        st = 'pending' if ar.code in (CODE_LEFTOVER, CODE_STARTING) else 'error'
        obj = {CODE_LEFTOVER: 'leftover', CODE_STARTING: 'starting'}.get(ar.code, 'reply')
        out.append({'object': ('%s %s' % (what, obj)).strip(), 'status': st,
                    'text': 'code %d: %s' % (ar.code, ar.details),
                    'time': round(time.time(), 3), 'field': 'agent_reply', 'ids': (),
                    'res_status': '', 'reason': '', 'epoch': 0, 'code': ar.code})
    return out


def applied(reply):
    """True if the agent applied the request the reply answers (code 0 or 4)."""
    ar = getattr(reply, 'agent_reply', None)
    return ar is None or ar.code in APPLIED_CODES


# -- reading the replies back into the record --------------------------------------------------

def _rev(r):
    return r.revision


def apply_dn_reply(r, relay, dn, reply):
    """Dn.formatted from the DN's reply (an OK lvstore row); the number of record changes."""
    if not applied(reply) or not reply.HasField('dn_info'):
        return 0
    d = r.dn(dn)
    with relay.lock:
        relay.dn_info[d.id] = reply.dn_info
    lv = reply.dn_info.lvstore_info if reply.dn_info.HasField('lvstore_info') else None
    if lv is not None and lv.status == pbconv.enum_value('ResStatus', 'RES_STATUS_OK') \
            and not d.formatted:
        r.set_formatted(d)
        return 1
    return 0


SideApplied = namedtuple('SideApplied', 'changes fence_changed')


def apply_side_reply(r, relay, pool, leg, reply, provision=True):
    """Side.provisioned (provision) from SideInfo.ready, the relay's fence of the leg from
    SideInfo.fence; SideApplied(record changes, whether the leg's confirmation changed)."""
    if not applied(reply) or not reply.HasField('side_info'):
        return SideApplied(0, False)
    p = r.pool(pool)
    lid = names.id_of(getattr(leg, 'id', leg))
    si = reply.side_info
    with relay.lock:
        relay.side_info[(p.id, lid)] = si
    fence_changed = False
    if si.HasField('fence'):
        fence_changed = relay.note_fence(p.id, lid, si.fence.term, si.fence.host_nqn,
                                         si.fence.confirmed)
    n = 0
    if provision and si.ready:
        try:
            lg = r.leg(p, lid)
        except model.RecordError:
            lg = None
        if lg is not None and not lg.side.provisioned:
            r.set_provisioned(p, lg.side)
            n = 1
    return SideApplied(n, fence_changed)


SLOT_STATES = {'MIRROR_SLOT_STATE_HEALTHY': 'healthy', 'MIRROR_SLOT_STATE_FAILING': 'failing',
               'MIRROR_SLOT_STATE_OUT': 'out', 'MIRROR_SLOT_STATE_FILLING': 'filling',
               'MIRROR_SLOT_STATE_REMOVED': 'removed', 'MIRROR_SLOT_STATE_EMPTY': 'absent'}


def slot_state(slot):
    """The record's leg state of a MirrorInfo.Slot."""
    return SLOT_STATES.get(pbconv.enum_name('MirrorSlotState', slot.state), 'absent')


def _running(mi):
    return mi is not None and mi.state == pbconv.enum_value('MirrorState',
                                                            'MIRROR_STATE_RUNNING')


def _group_slots(mi):
    """{leg id: Slot} of a mirror's slots that name a leg."""
    return {s.leg_id: s for s in mi.slot_list if s.leg_id}


def _req_group(req, gid):
    if req is None:
        return None
    for key in req.id_to_slice:
        s = req.id_to_slice[key]
        for g in list(s.meta_grp_list) + list(s.data_grp_list):
            if g.grp_id == gid:
                return g
    return None


def apply_cntlr_reply(r, relay, pool, cntlr, reply, request=None):
    """Read a cntlr's reply (SyncupCntlr, CheckCntlr or GetCntlrInfo) back: the typed info kept
    in the relay; a primary's reports written into the record (the module's docstring lists
    them). request: the SyncupCntlrRequest the reply answers (default the last one sent to the
    cntlr), whose leg roles and confirmations the reply's reports are read against. The number
    of record changes."""
    if not applied(reply) or not reply.HasField('cntlr_info'):
        return 0
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    info = reply.cntlr_info
    with relay.lock:
        relay.cntlr_info[(p.id, ct.id)] = (reply.revision, info)
        if request is None:
            request = relay.sent_cntlr.get((p.id, ct.id))
    primary = request.cntlr.primary if request is not None else ct.role == model.PRIMARY
    if not primary or ct.role != model.PRIMARY:
        return 0
    rev0 = _rev(r)
    # leg roles and lineage entries are read only against the request the reply answers
    answers = request is not None and reply.revision == request.revision
    roles = {x.leg_id: x for x in pbconv.request_legs(request)} if answers else {}
    ok = pbconv.enum_value('ResStatus', 'RES_STATUS_OK')
    for s, g in list(r.groups(p)):
        # the forced start the primary's node acted on (dnv's worker, AR13): a mark at that
        # term is dropped, and the group's forced term raised, whatever the mirror does now
        acted = info.grp_id_to_forced_term.get(g.id, 0)
        f = g.force
        if f is not None and acted and acted == int(f.get('term', 0)):
            r.report(p, 'forced', g.id, term=acted)
        if g.forced_term < acted <= p.term:
            r.report(p, 'forced_term', g.id, term=acted)
        mi = info.grp_id_to_mirror_info[g.id] if g.id in info.grp_id_to_mirror_info else None
        if not _running(mi):
            continue
        if not g.created:
            r.set_group_created(p, g.id)
        slots = _group_slots(mi)
        for lg in list(g.legs):
            if answers and lg.id not in roles:
                continue
            sl = slots.get(lg.id)
            r.report(p, 'leg', lg.id, uuid=(sl.uuid or None) if sl is not None else None,
                     state=slot_state(sl) if sl is not None else 'absent')
        for lg in list(g.legs):
            x = roles.get(lg.id)
            if x is None or x.grp_id != g.id:
                continue
            sl = slots.get(lg.id)
            if x.role == 'joining' and sl is not None and slot_state(sl) == 'healthy' and \
                    (not x.replaces or x.replaces not in slots):
                if x.replaces and any(o.id == x.replaces for o in g.legs):
                    r.report(p, 'leg_gone', x.replaces)
                if lg.role == model.JOINING:
                    r.report(p, 'leg', lg.id, role=model.MEMBER)
            elif x.role == 'leaving' and sl is None:
                r.report(p, 'leg_gone', lg.id)
        rg = _req_group(request, g.id) if answers else None
        lo = g.lineage_ok
        if lo is not None and rg is not None:
            sent = {e.leg_id for e in rg.lineage_ok_list}
            have = {lg.id for lg in g.legs}
            for e in list(lo.get('legs') or ()):
                if not isinstance(e, dict) or int(e['id']) not in sent:
                    continue
                lid = int(e['id'])
                sl = slots.get(lid)
                if lid not in have or (sl is not None and
                                       slot_state(sl) in ('filling', 'healthy')):
                    r.report(p, 'lineage_wiped', g.id, leg=lid)
    for s in p.slices:
        row = info.slice_id_to_store[s.id] if s.id in info.slice_id_to_store else None
        if not s.store_created and (s.id in info.slice_id_to_store_info or
                                    (row is not None and row.status == ok)):
            r.set_store_created(p, s.id)
    for v in list(p.volumes):
        if r.volume_created(v) or v.id not in info.td_id_to_volume:
            continue
        lv = info.td_id_to_volume[v.id].slice_id_to_lvol
        if all(s.id in lv and lv[s.id].status == ok for s in p.slices):
            if v.snapshot_of is not None:
                r.set_snapshot_created(p, v.id)
            else:
                for s in p.slices:
                    if not v.created.get(names.hex16(s.id)):
                        r.set_volume_created(p, v.id, s.id)
    for v in pbconv.clones_of(r, p):
        if v.id not in info.clone_id_to_clone_info:
            continue
        ci = info.clone_id_to_clone_info[v.id]
        # The agent detaches a clone only once its request says the copy started (parented),
        # which the worker writes from the primary's report; a clone latched for deletion is
        # detached without it.
        if ci.parented and not v.clone.get('parented') and not v.clone.get('deleting'):
            r.set_clone_parented(p, v.id)
        if ci.detached:
            r.set_clone_detached(p, v.id)
    return _rev(r) - rev0


def cntlr_info(w, pool, cntlr):
    """The cntlr's last typed info the scripted worker read (CntlrInfo), or None."""
    r = w.record
    p = r.pool(pool)
    x = relay_of(w).cntlr(p.id, r.cntlr(p, cntlr).id)
    return None if x is None else x[1]


def mirror_info(w, pool, grp, cntlr=None):
    """The MirrorInfo of group grp in the last info of cntlr (default the pool's primary), or
    None."""
    r = w.record
    p = r.pool(pool)
    ct = cntlr if cntlr is not None else r.primary(p)
    if ct is None:
        return None
    info = cntlr_info(w, p, ct)
    gid = names.id_of(getattr(grp, 'id', grp))
    if info is None or gid not in info.grp_id_to_mirror_info:
        return None
    return info.grp_id_to_mirror_info[gid]


# -- the procedures -----------------------------------------------------------------------------

def _dn_name(r, dn):
    return r.dn(dn).name


def push_dn(w, name, sides=True, provision=True, rows=None):
    """One pass: the DN's SyncupDn, then (sides) each of its SyncupSide, every reply applied.
    Answers (rows, record changes, fence confirmations changed)."""
    r = w.record
    relay = relay_of(w)
    c = client_of(w, name)
    rows = Rows() if rows is None else rows
    rev0 = _rev(r)
    reply = c.call('SyncupDn', pbconv.syncup_dn(r, name, relay))
    rows.add_reply(reply, name)
    apply_dn_reply(r, relay, name, reply)
    fence_changed = False
    if sides:
        for p, lg, req in pbconv.syncup_sides(r, name, relay):
            rep = c.call('SyncupSide', req)
            rows.add_reply(rep, name)
            fence_changed |= apply_side_reply(r, relay, p, lg, rep, provision).fence_changed
    return rows, _rev(r) - rev0, fence_changed


def sync_dn(w, name, provision=True, passes=DN_PASSES):
    """push_dn again while it changed the record (a store formatted, a side provisioned), at
    most passes times. The last pass's Rows."""
    rows = Rows()
    for _ in range(max(1, passes)):
        rows, changed, _f = push_dn(w, name, provision=provision)
        if not changed:
            break
    return rows


def sync_dns(w, names_=None, provision=True, passes=DN_PASSES):
    """sync_dn of every running DN of the World (or of names_). {name: Rows}."""
    out = {}
    for n in (names_ or w.dn_names()):
        if _alive(w, n):
            out[n] = sync_dn(w, n, provision=provision, passes=passes)
    return out


def _remember_sent(relay, p, ct, req):
    with relay.lock:
        relay.sent_cntlr[(p.id, ct.id)] = req


def push_cntlr(w, pool, cntlr, rows=None, chunks=True):
    """One SyncupCntlr of the cntlr, applied, and its missing clone chunks pushed. Answers
    (rows, record changes + chunks pushed)."""
    r = w.record
    relay = relay_of(w)
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    name = r.cn(ct.cn).name
    rows = Rows() if rows is None else rows
    req = pbconv.syncup_cntlr(r, p, ct, relay)
    _remember_sent(relay, p, ct, req)
    reply = client_of(w, name).call('SyncupCntlr', req)
    rows.add_reply(reply, name)
    n = apply_cntlr_reply(r, relay, p, ct, reply, req)
    if chunks and applied(reply):
        n += _push_missing_chunks(w, p, ct, req, reply)
    return rows, n


def _push_missing_chunks(w, p, ct, req, reply):
    r = w.record
    relay = relay_of(w)
    have = {}
    for bi in reply.bm_info_list:
        have[bi.res_id] = {(c.src_slice_idx, c.bm_idx) for c in bi.chunk_id_list}
    n = 0
    for c in req.clone_list:
        try:
            v = r.volume(p, c.clone_id)
        except model.RecordError:
            continue
        # a clone latched for deletion is in no chunk push plan: it copies nothing more
        if v.clone is None or v.clone.get('deleting'):
            continue
        chunks = pbconv.clone_chunks(r, p, v)
        for key, b in sorted(chunks.items()):
            memo = (p.id, ct.id, v.id) + key
            if key in have.get(v.id, ()) and relay.pushed.get(memo) == b:
                continue
            n += push_clone_chunks(w, p, v, cntlrs=[ct], chunks={key: b})
    return n


def push_cn(w, name, rows=None):
    """One pass: the CN's SyncupCn, then each of its SyncupCntlr (primaries first), applied.
    Answers (rows, record changes)."""
    r = w.record
    relay = relay_of(w)
    rows = Rows() if rows is None else rows
    rev0 = _rev(r)
    reply = client_of(w, name).call('SyncupCn', pbconv.syncup_cn(r, name))
    rows.add_reply(reply, name)
    if applied(reply) and reply.HasField('cn_info'):
        with relay.lock:
            relay.cn_info[r.cn(name).id] = reply.cn_info
    pushed = 0
    order = sorted(r.cntlrs_on(name), key=lambda x: 0 if x[1].role == model.PRIMARY else 1)
    for p, ct in order:
        _rows, n = push_cntlr(w, p, ct, rows)
        pushed += n
    return rows, (_rev(r) - rev0) + pushed


def sync_cn(w, name, passes=CN_PASSES):
    """push_cn again while it changed the record (objects reported made, chunks pushed), at
    most passes times. The last pass's Rows."""
    rows = Rows()
    for _ in range(max(1, passes)):
        rows, changed = push_cn(w, name)
        if not changed:
            break
    return rows


def cn_order(w, names_=None):
    """The World's CNs (or names_), those holding a primary first."""
    r = w.record
    order = list(names_ or w.cn_names())
    order.sort(key=lambda n: 0 if any(ct.role == model.PRIMARY for _, ct in r.cntlrs_on(n))
               else 1)
    return order


def sync_cns(w, names_=None, passes=CN_PASSES):
    """sync_cn of every running CN of the World (or of names_), primaries first. {name:
    Rows}."""
    out = {}
    for n in cn_order(w, names_):
        if _alive(w, n):
            out[n] = sync_cn(w, n, passes=passes)
    return out


def sync_cntlr(w, pool, cntlr):
    """One SyncupCntlr of the cntlr, applied; its Rows."""
    rows, _n = push_cntlr(w, pool, cntlr)
    return rows


FenceRound = namedtuple('FenceRound', 'term host confirmed unconfirmed failed seconds rows')


def fence_round(w, pool, timeout=FENCE_ROUND_S, every=WAIT_EVERY_S, dns=None):
    """The pool's fence round: every side of the pool on a running DN (or on dns) its
    SyncupSide with the pool's fence, every side at once, sent again to the sides not yet
    confirmed until every answering side reports the fence confirmed at the pool's term and
    its primary's host NQN, or timeout. A side that does not answer is not waited for. Answers
    FenceRound(term, host, confirmed legs, unconfirmed legs, {leg: error text}, seconds,
    rows)."""
    r = w.record
    relay = relay_of(w)
    p = r.pool(pool)
    host = pbconv.primary_host_nqn(r, p)
    if host is None:
        raise ConvError('pool %s has no primary: no fence' % p.name)
    term = p.term
    t0 = time.monotonic()
    by_dn = {}
    for _s, _g, lg in r.legs(p):
        dname = _dn_name(r, lg.side.dn)
        if (dns is None or dname in dns) and _alive(w, dname):
            by_dn.setdefault(dname, []).append(lg.id)
    last = {}
    failed = {}
    todo = {lid for ids in by_dn.values() for lid in ids}
    confirmed = set()
    while True:
        results = {}

        def run(dname, lid):
            try:
                rep = client_of(w, dname).call('SyncupSide', pbconv.syncup_side(r, p, lid, relay))
                results[lid] = (dname, rep, None)
            except (AgentCallError, model.RecordError) as e:
                results[lid] = (dname, None, str(e))

        # one call per side, all at once: the DN agent takes its fence lock per (DN, pool) and
        # lets it go before a wait, so a side's controller poll never holds another's
        threads = [threading.Thread(target=run, args=(d, lid), daemon=True)
                   for d, ids in sorted(by_dn.items()) for lid in ids if lid in todo]
        for th in threads:
            th.start()
        for th in threads:
            th.join()
        for lid in sorted(results):
            dname, rep, err = results[lid]
            if rep is None:
                failed[lid] = err
                todo.discard(lid)
                continue
            failed.pop(lid, None)
            last[lid] = (dname, rep)
            apply_side_reply(r, relay, p, lid, rep)
            if relay.confirmed_fence(p.id, lid, term, host):
                confirmed.add(lid)
                todo.discard(lid)
        if not todo or time.monotonic() - t0 >= timeout:
            break
        time.sleep(every)
    rows = Rows()
    for lid in sorted(last):
        rows.add_reply(last[lid][1], last[lid][0])
    return FenceRound(term, host, sorted(confirmed), sorted(todo), failed,
                      round(time.monotonic() - t0, 3), rows)


def wait_cntlr(w, pool, cntlr, pred, timeout, every=WAIT_EVERY_S, what='', resend=False):
    """Check rounds of the cntlr (a CheckCntlr stream), each reply applied, until pred(CntlrInfo)
    holds; resend: a SyncupCntlr before the first round. Answers the CntlrInfo; TimeoutError
    names what after timeout."""
    r = w.record
    relay = relay_of(w)
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    name = r.cn(ct.cn).name
    if resend:
        push_cntlr(w, p, ct)
    t0 = time.monotonic()
    last = None
    st = None
    try:
        while True:
            reply = None
            try:
                if st is None:
                    st = client_of(w, name).stream('CheckCntlr')
                reply = st.round(pbconv.check_cntlr(r, p, ct))
            except (AgentCallError, TimeoutError, EOFError) as e:
                # a stream of a restarted agent (or a closed client) is opened again
                last = str(e)
                if st is not None:
                    st.close()
                st = None
            if reply is not None and applied(reply) and reply.HasField('cntlr_info'):
                apply_cntlr_reply(r, relay, p, ct, reply)
                if pred(reply.cntlr_info):
                    return reply.cntlr_info
                last = 'revision %d' % reply.revision
            elif reply is not None:
                last = 'code %d: %s' % (reply.agent_reply.code, reply.agent_reply.details)
            if time.monotonic() - t0 >= timeout:
                raise TimeoutError('%s: cntlr %s of pool %s after %.0f s (last: %s)'
                                   % (what or 'wait', names.hex16(ct.id), p.name, timeout, last))
            time.sleep(every)
    finally:
        if st is not None:
            st.close()


def stamp_seconds(stamp, field):
    """A google.protobuf.Timestamp field of an ObsStamp in seconds (the agent's clock), or None
    when unset."""
    if stamp is None or not stamp.HasField(field):
        return None
    ts = getattr(stamp, field)
    return ts.seconds + ts.nanos / 1e9


def fresh_cntlr_info(w, pool, cntlr, timeout=FRESH_S, every=0.1):
    """A CntlrInfo of the cntlr observed after this call began, applied: the CntlrInfo of
    fresh_cntlr_reply's reply."""
    return fresh_cntlr_reply(w, pool, cntlr, timeout=timeout, every=every).cntlr_info


def fresh_cntlr_reply(w, pool, cntlr, timeout=FRESH_S, every=0.1):
    """A CheckCntlr reply of the cntlr whose observation was made after this call began, its
    CntlrInfo applied: check rounds of a CheckCntlr stream (a round starts a read when none
    runs) until a reply's observation ended (ObsStamp.obs_time) after the agent answered the
    first round (its answer_time): both times of the agent's own clock. Answers the reply, with
    its agent_reply (the read's verdict); TimeoutError when no such reply came within timeout
    (the agent does not answer, or answers starting or with no observation)."""
    r = w.record
    relay = relay_of(w)
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    name = r.cn(ct.cn).name
    t0 = time.monotonic()
    begun = None
    last = None
    st = None
    try:
        while True:
            reply = None
            try:
                if st is None:
                    st = client_of(w, name).stream('CheckCntlr')
                reply = st.round(pbconv.check_cntlr(r, p, ct))
            except (AgentCallError, TimeoutError, EOFError) as e:
                last = str(e)
                if st is not None:
                    st.close()
                st = None
            if reply is not None:
                stamp = reply.obs_stamp if reply.HasField('obs_stamp') else None
                if begun is None:
                    begun = stamp_seconds(stamp, 'answer_time')
                obs = stamp_seconds(stamp, 'obs_time')
                if applied(reply) and reply.HasField('cntlr_info'):
                    apply_cntlr_reply(r, relay, p, ct, reply)
                    if begun is not None and obs is not None and obs > begun:
                        return reply
                    last = 'an observation of %s, before the call began' % (
                        'no time' if obs is None else '%.3f' % obs)
                else:
                    last = 'code %d: %s' % (reply.agent_reply.code, reply.agent_reply.details)
            if time.monotonic() - t0 >= timeout:
                raise TimeoutError('a fresh read: cntlr %s of pool %s on %s after %.0f s (last: '
                                   '%s)' % (names.hex16(ct.id), p.name, name, timeout, last))
            time.sleep(every)
    finally:
        if st is not None:
            st.close()


def wait_term_served(w, pool, cntlr=None, term=None, timeout=120.0, every=WAIT_EVERY_S):
    """wait_cntlr until the cntlr (default the pool's primary) reports term_served equal to
    term (default the pool's term)."""
    r = w.record
    p = r.pool(pool)
    ct = cntlr if cntlr is not None else r.primary(p)
    t = p.term if term is None else int(term)
    return wait_cntlr(w, p, ct, lambda i: i.term_served == t, timeout, every,
                      what='term %d served' % t)


def wait_released(w, pool, cntlr, term=None, timeout=60.0, every=WAIT_EVERY_S):
    """wait_cntlr until the cntlr reports released equal to term (default the pool's term)."""
    p = w.record.pool(pool)
    t = p.term if term is None else int(term)
    return wait_cntlr(w, p, cntlr, lambda i: i.released == t, timeout, every,
                      what='released at term %d' % t)


def thin_device_bitmaps(w, pool, td, cntlr=None):
    """{slice idx: bytes} of volume td's has-data bitmaps (GetThinDeviceBm of every slice, from
    cluster 0 to the slice's end) on cntlr (default the pool's primary): a bit set where the
    cluster holds no data (pbconv.bitmap_clusters reads the clusters that hold some)."""
    r = w.record
    p = r.pool(pool)
    ct = cntlr if cntlr is not None else r.primary(p)
    if ct is None:
        raise ConvError('pool %s has no primary' % p.name)
    ct = r.cntlr(p, ct)
    c = client_of(w, r.cn(ct.cn).name)
    return {s.idx: c.call('GetThinDeviceBm', pbconv.thin_device_bm(r, p, ct, td, s.idx)).bitmap
            for s in p.slices}


def push_clone_chunks(w, pool, v, cntlrs=None, chunks=None):
    """PushCloneBitmap of clone volume v's has-data chunks (default pbconv.clone_chunks) to
    every cntlr of the pool (or cntlrs); the number pushed. A refusal raises AgentRefused."""
    r = w.record
    relay = relay_of(w)
    p = r.pool(pool)
    v = r.volume(p, getattr(v, 'id', v))
    if chunks is None:
        chunks = pbconv.clone_chunks(r, p, v)
    n = 0
    for ct in (cntlrs if cntlrs is not None else list(p.cntlrs)):
        ct = r.cntlr(p, ct)
        c = client_of(w, r.cn(ct.cn).name)
        for req in pbconv.push_clone_bitmaps(r, p, ct, v, chunks):
            reply = c.call('PushCloneBitmap', req)
            if reply.agent_reply.code != CODE_OK:
                raise AgentRefused(r.cn(ct.cn).name, 'PushCloneBitmap', reply.agent_reply)
            with relay.lock:
                relay.pushed[(p.id, ct.id, v.id, req.src_slice_idx, req.bm_idx)] = req.bitmap
            n += 1
    return n


class AgentRefused(Exception):
    """A reply whose code refuses the request."""

    def __init__(self, node, method, agent_reply):
        Exception.__init__(self, '%s %s: code %d: %s' % (node, method, agent_reply.code,
                                                         agent_reply.details))
        self.node = node
        self.method = method
        self.code = agent_reply.code
        self.details = agent_reply.details


def inspect_group(w, pool, grp, leg=None, extra=(), overrides=(), cntlr=None):
    """InspectGrp of group grp on cntlr (default the pool's primary): every leg's superblock
    and, with leg, a forced start's dry run. The InspectGrpReply."""
    r = w.record
    p = r.pool(pool)
    ct = cntlr if cntlr is not None else r.primary(p)
    if ct is None:
        raise ConvError('pool %s has no primary' % p.name)
    ct = r.cntlr(p, ct)
    return client_of(w, r.cn(ct.cn).name).call(
        'InspectGrp', pbconv.inspect_grp(r, p, ct, grp, leg, extra, overrides))


def get_cntlr_info(w, pool, cntlr, read_io_stats=False):
    """GetCntlrInfo of the cntlr (the agent's latest observation), applied; the reply."""
    r = w.record
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    reply = client_of(w, r.cn(ct.cn).name).call('GetCntlrInfo',
                                                pbconv.get_cntlr_info(r, p, ct, read_io_stats))
    apply_cntlr_reply(r, relay_of(w), p, ct, reply)
    return reply


def get_side_info(w, pool, leg):
    """GetSideInfo of leg's side, applied; the reply."""
    r = w.record
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    reply = client_of(w, _dn_name(r, lg.side.dn)).call('GetSideInfo',
                                                      pbconv.get_side_info(r, p, lg))
    apply_side_reply(r, relay_of(w), p, lg, reply)
    return reply
