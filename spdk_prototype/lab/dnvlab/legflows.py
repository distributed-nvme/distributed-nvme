# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The worker's leg operations: the building blocks of the leg-operation flows (flows_m6.py). The
worker changes the record (a leg's role, a hold, a forced-start confirmation) and converges the
nodes; the primary's CN agent issues the mirror's RPCs (legs.py). Test tools only where named (a
fault, a check). Run only on the lane; the pure parts (fill timeouts, a leg's out bounds, the slot
lookups, the loss guard) are tested in lab/tests/unit/test_legflows.py.

  converge(w)                         one round: every live CN (primaries first: cn.sync),
                                      then the DNs (dn.sync), then the CNs' fence watch
                                      (check()); error rows fail unless allowed, pending rows
                                      are the round's business
  converge_until(w, pool, pred, timeout)
                                      rounds every 1 s until pred(record, statuses) holds,
                                      polling the pool's mirrors every 100 ms between them
                                      (poll(statuses) is called at each: a FillWatch, a fault
                                      at a fill's middle)
  new_leg_side(w, pool, group, dn)    the record's joining leg (replaces, hold), its side made
                                      and not provisioned, wrapped (wrap), prefilled with
                                      dnvtest's pattern at blocks 0-1 and the first 16 blocks
                                      of every region (flows._prefill_leg), then provisioned
                                      and exported; the agent attaches it at the next round
  FillWatch(w, pool, group, new)      a fill's counters, answer, F3, bytes and modes,
                                      read also right before and after the agent's RPC that
                                      starts it (watch_hooks: the CN agent's test hooks)
  fail_leg(w, pool, leg, how)         a leg failed by rpc, an error, a delay, a killed or
                                      dropped DN, a removed listener; polls until it is out
  readd, replace_leg, repair_leg, cancel_leg, scrub        the operations (their docstrings)
  confirm_forced_start(w, pool, group, legs)   the person's confirmation and the lab's
                                      guards
  takeover_same(w, pool)              kill -9 of the primary's process, the same cntlr
                                      promoted, converged (the takeover of flows.data_bitmap
                                      part b), the promotion checked (failover.promotion_checks
                                      by the leg operations' lease rule)
  AllocWriter(w, exp)                 one 4 KiB write into each next cluster of a fresh volume,
                                      2 per second: a steady stream of metadata writes,
                                      in bursts (resume(n)) out of the case's budget
  Loads(w, ...)                       the case's journaled loads, per phase (no failed IO
                                      but at the ANATT of an outage phase)
  op_check(w, pool, phase, ...)       the oracle after an operation
"""

import os
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, cn, dn, faults, faults_m6, flows, loads, model, names, oracle
from . import hostcheck as hck
from . import inspect as lin
from . import rpc as lrpc
from . import sizes as sz
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import TestFail, check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
POLL_S = 0.1                    # a mirror's status during a fill or a fault (the deadline
                                # poller's grain, mirror/design/DESIGN.md 5.7)
ROUND_S = 1.0                   # a converge round
FILL_BASE_S = 30.0              # a fill's timeout: 30 s + its regions at the rate cap
FILL_UNCAPPED_S = 120.0
OUT_BOUND_S = {'rpc': 5.0, 'error_write': 20.0, 'error_read': 20.0, 'kill_dn': 20.0,
               'remove_listener': 20.0}  # a delay and a dropped DN: out_bound_s, by the pool
OUT_SLACK_S = 5.0               # fail_leg's wait beyond a delay's or a cut's bound
RESET_OUT_S = 1.5               # a stuck leg after its deadline: the reset, the exclusion
PROBE_MARGIN_S = 3.0            # an idle leg cut off: beyond the quarter lease and the probe
REPLACE_DEADLINE_S = 600
SCRUB_TIMEOUT_S = 300.0
ALLOC_PER_S = 2.0
ALLOC_BLOCK = 5                 # the block written in each cluster


# -- pure helpers ----------------------------------------------------------------------------------

def deadline_out_s(p):
    """How soon a stuck leg is out: the pool's leg deadline, the reset, the
    exclusion (4.5 s at a deadline of 3 s, 3.5 s at 2 s)."""
    return p.deadline_ms / 1000.0 + RESET_OUT_S


def idle_out_s(p):
    """How soon an idle leg cut off is out: a quarter of the pool's lease idle
    before the lease probe, the probe's deadline (the leg deadline), a margin (8.5 s at a lease
    of 10 s and a deadline of 3 s; 6 s at 4 s and 2 s)."""
    return p.lease_ms / 4000.0 + p.deadline_ms / 1000.0 + PROBE_MARGIN_S


def out_bound_s(p, how):
    """fail_leg's wait for a leg failed by how to go out: a delay's and a dropped DN's follow
    the pool's deadline and lease (deadline_out_s, idle_out_s) plus OUT_SLACK_S; the others
    OUT_BOUND_S (30 s for one it does not name)."""
    if how == 'delay':
        return deadline_out_s(p) + OUT_SLACK_S
    if how == 'drop_dn':
        return idle_out_s(p) + OUT_SLACK_S
    return OUT_BOUND_S.get(how, 30.0)


def fill_timeout(regions, rate_mib_s=0, region_size=sz.REGION_SIZE):
    """A fill's timeout: FILL_BASE_S + its regions at the rate cap, or FILL_UNCAPPED_S."""
    if not rate_mib_s:
        return FILL_UNCAPPED_S
    return FILL_BASE_S + regions * (region_size / MiB) / float(rate_mib_s)


def find_slot(st, bdev, uuid=None):
    """The slot of a dnv_mirror_get status holding bdev (or uuid), or None."""
    for x in (st or {}).get('legs') or ():
        if x.get('state') == 'empty' and not x.get('bdev'):
            continue
        if bdev and x.get('bdev') == bdev:
            return x
    if uuid:
        for x in (st or {}).get('legs') or ():
            if x.get('state') != 'empty' and (x.get('uuid') or '').lower() == uuid.lower():
                return x
    return None


def loss_problems(given, left_out, record_states):
    """The lab's loss guard of a forced start: texts naming a leg left out that may hold
    acknowledged writes the given legs lack. given, left_out: {leg: superblock key (term,
    generation) or None when unreadable}; record_states {leg: the record's last reported state}."""
    out = []
    keys = [k for k in given.values() if k is not None]
    best = max(keys) if keys else None
    for leg, k in sorted(left_out.items()):
        if k is not None:
            if best is None or tuple(k) > tuple(best):
                out.append('leg %s left out holds a newer superblock %s than every given leg '
                           '(%s)' % (leg, tuple(k), best))
        elif record_states.get(leg) == 'healthy' and any(
                record_states.get(g) == 'out' for g in given):
            out.append('leg %s left out cannot be read and was healthy while a given leg was out'
                       % leg)
    return out


def running_elsewhere(statuses_by_cn, uuid):
    """The CNs whose mirror of array uuid runs or stops ({cn: [status, ...]}) (P-25)."""
    out = []
    for name, sts in sorted(statuses_by_cn.items()):
        for st in sts or ():
            if (st.get('uuid') or '').lower() == (uuid or '').lower() and \
                    st.get('state') in ('running', 'stopping'):
                out.append(name)
    return out


# -- clients -------------------------------------------------------------------------------------

class QuietClients(flows.Clients):
    """flows.Clients whose reads are not logged (100 ms polls), reset with the others when a
    node's process is killed (faults.kill forgets every registry of w._flow_clients)."""

    def __call__(self, name):
        c = self._c.get(name)
        if c is None:
            c = self.w.client(name, actor=self.actor, log_reads=False)
            self._c[name] = c
        return c


def quiet(w, name):
    reg = getattr(w, '_flow_clients', None)
    if reg is None:
        reg = {}
        w._flow_clients = reg
    q = reg.get('test-quiet')
    if q is None:
        q = QuietClients(w, lrpc.TEST)
        reg['test-quiet'] = q
    return q(name)


def statuses(w, pool):
    """{mirror: status (None if missing)} of the pool's mirrors on its primary; {} while the
    primary does not answer."""
    r = w.record
    p = r.pool(pool)
    pr = r.primary(p)
    if pr is None:
        return {}
    cnn = r.cn(pr.cn)
    if not w.alive(cnn.name):
        return {}
    try:
        c = quiet(w, cnn.name)
        return {names.group_mirror(r.cluster, cnn.id, p.id, g.id):
                c.get_mirror(names.group_mirror(r.cluster, cnn.id, p.id, g.id))
                for _s, g in r.groups(p)}
    except (OSError, lrpc.RpcError, TimeoutError) as e:
        log('statuses of %s: %s', p.name, lrpc.err_text(e))
        reg = getattr(w, '_flow_clients', {})
        if 'test-quiet' in reg:
            reg['test-quiet'].reset(cnn.name)
        return {}


def leg_bdev(w, pool, leg):
    r = w.record
    p = r.pool(pool)
    return names.leg_bdev(r.cluster, r.cn(r.primary(p).cn).id, p.id, getattr(leg, 'id', leg))


def slot_of(w, pool, leg, sts=None):
    """(the leg's slot or None, its mirror's status) on the primary."""
    r = w.record
    p = r.pool(pool)
    lid = getattr(leg, 'id', leg)
    g = _group_of(r, p, leg)
    mname, _pc = oracle.mirror_of(w, p, g)
    st = (sts if sts is not None else statuses(w, p)).get(mname)
    uuid = getattr(leg, 'uuid', None)
    if uuid is None:
        try:
            uuid = r.leg(p, lid).uuid
        except model.RecordError:
            uuid = None
    return find_slot(st, leg_bdev(w, p, lid), uuid), st


def _group_of(r, p, leg):
    try:
        return r.group_of_leg(p, leg)
    except model.RecordError:
        g = getattr(leg, '_m6_group', None)
        if g is None:
            raise
        return r.group(p, g)


def remember_group(w, pool, leg):
    """Keep the leg's group on the Leg object (for checks after the record dropped it)."""
    leg._m6_group = w.record.group_of_leg(pool, leg).id
    return leg


def wait_slot(w, pool, leg, states, timeout, what='', poll=None):
    """Poll (100 ms) until the leg's slot is in one of states ('absent': no slot); its slot."""
    deadline = time.monotonic() + timeout
    last = None
    while True:
        sts = statuses(w, pool)
        if poll is not None:
            poll(sts)
        s, st = slot_of(w, pool, leg, sts)
        last = (s or {}).get('state', 'absent') if st is not None else None
        if last in states:
            return s
        check(time.monotonic() < deadline, 'leg %s not %s within %.0f s%s (last %s: %s)'
              % (names.hex16(getattr(leg, 'id', leg)), '/'.join(states), timeout,
                 (' (%s)' % what) if what else '', last, common.describe_legs(st or {})))
        time.sleep(POLL_S)


# -- converge rounds -------------------------------------------------------------------------------

def _cn_order(w):
    from . import failover as fo
    live = fo.live_cns(w)
    return sorted(live, key=lambda n: 0 if any(ct.role == model.PRIMARY
                                               for _p, ct in w.record.cntlrs_on(n)) else 1)


def converge(w, allow=None, dns=None, what='converge', watch=True):
    """One round: cn.sync of every live CN (primaries first), dn.sync of the DNs (dns, default
    every running one), then each live CN agent's fence watch (check()). An error row fails
    unless allow(row); {node: rows}."""
    rows = {}
    for n in _cn_order(w):
        rows[n] = cn.sync(w, n)
    for n in (dns if dns is not None else w.dn_names()):
        if w.alive(n):
            rows[n] = dn.sync(w, n)
    if watch:
        for n in _cn_order(w):
            ws = cn.agent(w, n).check()
            if ws.problems():
                rows[n + ' watch'] = ws
    errs = ['%s: %s %s: %s' % (n, x['object'], x['status'], x['text'])
            for n, rs in rows.items() if not n.endswith(' watch') for x in rs
            if x['status'] == 'error' and not (allow is not None and allow(x))]
    check(not errs, '%s: %s' % (what, '; '.join(errs[:8])))
    return rows


def converge_until(w, pool, pred, timeout, what, allow=None, dns=None, poll=None,
                   every=ROUND_S):
    """Converge rounds (every `every` s) until pred(record, statuses) holds, polling the pool's
    mirrors every 100 ms between rounds (poll(statuses) each time); the last statuses. TestFail
    naming the legs after timeout."""
    deadline = time.monotonic() + timeout
    t0 = time.monotonic()
    while True:
        converge(w, allow, dns, what)
        t_next = time.monotonic() + every
        while True:
            sts = statuses(w, pool)
            if poll is not None:
                poll(sts)
            if pred(w.record, sts):
                log('%s: done in %.1f s', what, time.monotonic() - t0)
                return sts
            if time.monotonic() >= t_next:
                break
            time.sleep(POLL_S)
        if time.monotonic() >= deadline:
            raise TestFail('%s: not done within %.0f s: %s' % (
                what, timeout, '; '.join('%s: %s' % (m[-20:], common.describe_legs(st or {}))
                                         for m, st in sts.items())))


def legs_healthy(w, pool, legs):
    """pred(): each leg's slot healthy and not filling, its mirror's resync over."""
    def fn(_r, sts):
        for lg in legs:
            s, st = slot_of(w, pool, lg, sts)
            if s is None or s.get('state') != 'healthy' or s.get('fill'):
                return False
            if (st.get('resync') or {}).get('active'):
                return False
        return True
    return fn


def replaced(w, pool, old, new):
    """pred(): the new leg a healthy member (no fill), the old one gone from the record and the
    mirror (the group's other legs may be out meanwhile)."""
    def fn(r, sts):
        p = r.pool(pool)
        if new.role != model.MEMBER or any(x.id == old.id for _s, _g, x in r.legs(p)):
            return False
        s, st = slot_of(w, p, new, sts)
        if s is None or s.get('state') != 'healthy' or s.get('fill'):
            return False
        return find_slot(st, leg_bdev(w, p, old), old.uuid) is None
    return fn


def group_settled(w, pool, group):
    """pred(): the group has no joining or leaving leg, and its mirror holds exactly its member
    legs, healthy, no fill, no resync."""
    def fn(r, sts):
        p = r.pool(pool)
        g = r.group(p, getattr(group, 'id', group))
        if any(lg.role != model.MEMBER for lg in g.legs):
            return False
        mname, _pc = oracle.mirror_of(w, p, g)
        st = sts.get(mname)
        if not st or (st.get('resync') or {}).get('active'):
            return False
        used = [x for x in st.get('legs') or () if x.get('state') not in (None, 'empty')]
        if len(used) != len(g.legs):
            return False
        for lg in g.legs:
            s = find_slot(st, leg_bdev(w, p, lg), lg.uuid)
            if s is None or s.get('state') != 'healthy' or s.get('fill'):
                return False
        return True
    return fn


# -- new legs --------------------------------------------------------------------------------------

def new_leg_side(w, pool, group, dn_name, replaces=None, hold=False, prefill=True, wrap=None,
                 stale=False):
    """A joining leg of group on DN dn_name (replaces: a leg of the group; hold), its side made and
    not provisioned, wrapped (wrap: 'error' or 'delay'), prefilled (dnvtest's pattern at blocks 0-1
    and the first 16 blocks of every region: the controls of the raw compare; it also leaves a head
    no valid superblock survives, which does not matter: the agent's replace passes wipe), stale
    (another array's superblock planted over the prefill: data_leg_replace e), then provisioned and
    exported. (Leg, its prefill seed)."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    lg = r.add_leg(p, g.id, dn_name, replaces=None if replaces is None
                   else getattr(replaces, 'id', replaces), hold=hold)
    remember_group(w, p, lg)
    what = 'new leg %s of group %s on %s' % (names.hex16(lg.id), names.hex16(g.id), dn_name)
    flows.sync_dns(w, [dn_name], provision=False, what='DN converge (%s, not provisioned)' % what)
    if wrap:
        faults_m6.wrap_sides(w, p, [lg], wrap)
    seed = None
    if prefill:
        seed = flows._prefill_leg(w, p, lg).get(dn_name)
    if stale:
        flows.plant_stale_superblocks(w, p, legs={lg.id})
    r.set_provisioned(p, lg.id)
    flows.sync_dns(w, [dn_name], what='DN converge (%s)' % what)
    faults.event(w, 'new_leg', leg=names.hex16(lg.id), dn=dn_name,
                 replaces=None if replaces is None else names.hex16(getattr(replaces, 'id',
                                                                            replaces)))
    return lg, seed


# -- a fill's watch ------------------------------------------------------------------------------

# the agent's leg RPCs a FillWatch brackets (cn.CnAgent._before and the timeline's event)
WATCH_BEFORE = ('leg_readd', 'leg_add', 'leg_replace')
WATCH_AFTER = ('leg_readd', 'leg_add', 'leg_replace', 'lineage_wiped')


def _dispatch(reg, key, prev):
    def fn(e):
        for fw in list(reg):
            fw.hook(key, e)
        if prev is not None:
            prev(e)
    return fn


def watch_hooks(agent):
    """The FillWatches registered on a CN agent (a list): one dispatcher per bracketed event
    (before_leg_readd, ..., leg_readd, ..., lineage_wiped) calls each one's hook(key, entry),
    then any hook a test set before."""
    reg = getattr(agent, '_fill_watches', None)
    if reg is None:
        reg = []
        agent._fill_watches = reg
        for key in ['before_' + x for x in WATCH_BEFORE] + list(WATCH_AFTER):
            agent.hooks[key] = _dispatch(reg, key, agent.hooks.get(key))
    return reg


def survivor_window(surv_pre, surv_post, surv_a, surv_c):
    """(lo, hi) of the survivor's bytes_written from the fill's start to the new leg's last
    reading (pure): the start lies between the readings right before (surv_pre) and right
    after (surv_post) the agent's RPC that started the fill, the new leg's last reading between
    the survivor's readings surv_a and surv_c taken around it. None if one is missing."""
    if None in (surv_pre, surv_post, surv_a, surv_c):
        return None
    return surv_a - surv_post, surv_c - surv_pre


# the worker's timeline events that can leave the CN's controller of a DN's leg resetting or
# reconnecting (faults.event; each names the node): a kill, a SIGSTOP ('fault'), a cut or a
# listener's removal ('fault'), a restart, a SIGCONT, a delay set (the leg's deadline resets it).
# A start whose fill fails is expected only after one of these on the new leg's DN, earlier in the
# case (last_start). Not an injected error ('inject': the DN answers it with a status, nothing
# resets) nor a delay cleared.
DN_FAULT_EVENTS = ('fault', 'restart', 'cont', 'delay')


def last_start(bs, c0, c1, new_now):
    """A fill started more than once (pure): bs the brackets of one new leg (FillWatch.brackets,
    one per start the agent made), c0 the mirror's counters when the watch began, c1 now,
    new_now the new leg's bytes_written now. A start fails when its fill does (the leg out
    again with its missed map, or a joining leg's slot dropped), and the agent starts it again
    on a later pass (legs.py's rows: "member out or none, reachable", a re-add, or a remove and
    an add when the re-add is refused; "joining out, reachable", a remove, then the next pass's
    "joining none" add; "joining X' none", a replace again after a replace dropped the new
    leg); the fill that completed is measured from its own start, and each start's
    counts are the counters' change up to the next start (read right before it). None for a
    fill started once (the watch's own readings serve); else {restarts, starts: [{event,
    state_pre (the slot right before it), missed_pre, copied, compared, equalized}, ...],
    bytes_new, copied, compared, equalized (the last start's)}, None where a reading is
    missing."""
    if len(bs) < 2:
        return None
    cnt = [c0] + [b.get('counters_pre') for b in bs[1:]] + [c1]

    def d(i, k):
        a, b = cnt[i], cnt[i + 1]
        return None if a is None or b is None else int(b.get(k) or 0) - int(a.get(k) or 0)
    starts = [{'event': b.get('event'), 'state_pre': b.get('state_pre'),
               'missed_pre': b.get('missed_pre'), 'copied': d(i, 'copied_regions'),
               'compared': d(i, 'compared_regions'), 'equalized': d(i, 'equalized_regions')}
              for i, b in enumerate(bs)]
    n0 = bs[-1].get('new_pre')
    return {'restarts': len(bs) - 1, 'starts': starts,
            'bytes_new': None if None in (n0, new_now) else new_now - n0,
            'copied': starts[-1]['copied'], 'compared': starts[-1]['compared'],
            'equalized': starts[-1]['equalized']}


def dn_fault_before(timeline, node, mono):
    """The worker's last event acting on DN node's path (DN_FAULT_EVENTS) at or before mono, from
    timeline (faults.timeline: dicts with event, mono, node, ...); None if none (pure)."""
    hit = None
    for e in timeline or ():
        if e.get('event') == 'delay' and not e.get('write_us') and not e.get('read_us'):
            continue                    # a delay cleared
        if e.get('node') == node and e.get('event') in DN_FAULT_EVENTS and \
                e.get('mono') is not None and e['mono'] <= mono:
            if hit is None or e['mono'] >= hit['mono']:
                hit = e
    return None if hit is None else {k: hit.get(k) for k in ('event', 'kind', 'node', 'mono')}


class FillWatch:
    """A fill: at its start and at done(), the mirror's counters, the responder's answers with a new
    token, F3's regions (a data mirror) and bytes_written of the new legs' sides; at every poll()
    the new legs' slots (mode, done, total). Around the primary agent's RPC that starts a new leg's
    fill (dnv_mirror_readd_leg, add_leg, replace_leg: hooks right before and right after it,
    watch_hooks) the survivor's bytes_written, F3's regions (data, before) and the slot
    (missed_regions before, the fill's total after): the fill's start is bracketed by two readings
    milliseconds apart, so that the bytes check of oracle.fill_problems counts the survivor's writes
    from the fill's start and a catch-up is bounded by what the leg missed right before its re-add
    (P-11). A fill the agent started again (its fill failed; a later pass started it again:
    last_start) is measured from its last start, and each start's counts are kept: before each later
    start the hook also reads the mirror's counters and the new leg's bytes (no such reading before
    the first start, which the watch's own readings cover), and done() names the worker's last fault
    on the new leg's DN before it (dn_fault_before). new: the leg(s) that fill (joining, or
    returning); survivor: a leg kept healthy throughout (default: the first other member leg healthy
    at the start)."""

    def __init__(self, w, pool, group, new, survivor=None):
        r = w.record
        self.w = w
        self.p = r.pool(pool)
        self.g = r.group(self.p, getattr(group, 'id', group))
        self.kind = self.g.kind
        self.mname, self.pc = oracle.mirror_of(w, self.p, self.g)
        news = new if isinstance(new, (list, tuple)) else [new]
        self.new = [x if isinstance(x, model.Leg) else r.leg(self.p, x) for x in news]
        self.hexes = {names.hex16(lg.id): lg for lg in self.new}
        self.bdevs = {lg.id: leg_bdev(w, self.p, lg) for lg in self.new}
        st = quiet(w, self.pc).get_mirror(self.mname) or {}
        self.region_count = int(st.get('region_count') or 0)
        self.c0 = dict(st.get('counters') or {})
        self.missed_before = {}
        for lg in self.new:
            s = find_slot(st, self.bdevs[lg.id], lg.uuid)
            self.missed_before[lg.id] = (s or {}).get('missed_regions')
        resp = w.responder(self.mname)
        self.resp0 = resp
        self.tokens0 = {q['token'] for q in (resp.requests if resp else [])}
        if survivor is None:
            for lg in model.member_legs(self.g):
                if lg.id in self.bdevs:
                    continue
                s = find_slot(st, leg_bdev(w, self.p, lg), lg.uuid)
                if s is not None and s.get('state') == 'healthy':
                    survivor = lg
                    break
        self.survivor = None if survivor is None else (
            survivor if isinstance(survivor, model.Leg) else r.leg(self.p, survivor))
        self.sides = {}
        for lg in self.new + ([self.survivor] if self.survivor else []):
            d = r.dn(lg.side.dn)
            self.sides[lg.id] = (d.name, names.side_alias(r.cluster, d.id, self.p.id,
                                                          lg.side.id))
        self.t0 = time.monotonic()
        self.f3_0 = self._f3_regions()
        self.io0 = {lg.id: self._bytes(lg.id) for lg in self.new}
        self.t1 = None
        self.modes = []
        self.totals = {}
        self.first_totals = {}
        self.passes = 0
        self.polls = 0
        self.states = {lg.id: [] for lg in self.new}
        self._pre = {}                  # leg hex -> the reading right before its last RPC
        self.brackets = {}              # leg hex -> [bracket of each RPC that started a fill]
        self.agent = cn.agent(w, self.pc)
        self._reg = watch_hooks(self.agent)
        self._reg.append(self)

    def _bytes(self, lid):
        """bytes_written of a watched leg's side on its DN, or None."""
        dname, alias = self.sides[lid]
        if not self.w.alive(dname):
            return None
        try:
            e = lin.iostat_entry(quiet(self.w, dname).bdev_get_iostat(alias), alias)
            return int(e.get('bytes_written') or 0)
        except Exception as e:  # noqa: BLE001 - a DN down: no bytes
            log('iostat of %s on %s: %s', alias, dname, lrpc.err_text(e))
            return None

    def _surv_bytes(self):
        return None if self.survivor is None else self._bytes(self.survivor.id)

    def _f3_regions(self):
        """The data mirror's regions F3 maps now (bitmap.member_regions through the concat on
        the primary), sorted; None for the metadata mirror or when F3 cannot be read (no
        concat or store up yet)."""
        if self.kind != model.DATA:
            return None
        r, p = self.w.record, self.p
        try:
            c = quiet(self.w, self.pc)
            sl = r.slice_of(p, self.g)
            cst = c.get_concat(names.slice_concat(r.cluster, r.cn(self.pc).id, p.id, sl.id))
            if not cst:
                return None
            mem = next((m for m in bitmap.concat_layout(cst) if m.bdev == self.mname), None)
            if mem is None:
                return None
            f3 = bitmap.used_clusters(c, names.slice_store(r.cluster, p.id, sl.id))
            return sorted(bitmap.member_regions(f3.ranges, mem.offset, mem.size,
                                                p.cluster_size, p.region_size))
        except Exception as e:  # noqa: BLE001 - not up yet: no reading
            log('F3 of %s: %s', self.mname[-24:], lrpc.err_text(e))
            return None

    def _slot_now(self, lg):
        """lg's slot now; None without one; {'state': 'unread'} if the status was not read."""
        try:
            st = quiet(self.w, self.pc).get_mirror(self.mname) or {}
        except Exception as e:  # noqa: BLE001
            log('status of %s: %s', self.mname[-24:], lrpc.err_text(e))
            return {'state': 'unread'}
        return find_slot(st, self.bdevs[lg.id], lg.uuid)

    def _counters_now(self):
        """The mirror's counters now (a dict), or None."""
        try:
            return dict((quiet(self.w, self.pc).get_mirror(self.mname) or {}).get('counters')
                        or {})
        except Exception as e:  # noqa: BLE001
            log('counters of %s: %s', self.mname[-24:], lrpc.err_text(e))
            return None

    def hook(self, key, e):
        """watch_hooks' call at a bracketed event of the agent (in its converge, right before
        or right after its RPC): readings for a new leg of this mirror."""
        if e.get('mirror') != self.mname or e.get('leg') not in self.hexes:
            return
        if key == 'lineage_wiped' and e.get('add'):
            return                      # the add comes next pass
        lg = self.hexes[e['leg']]
        try:
            if key.startswith('before_'):
                pre = {'event': e['event']}
                if e['leg'] in self.brackets:
                    # a later start (last_start): the counters and the new leg's bytes too,
                    # first (the leg is out: neither moves before the RPC), so that the slot's
                    # missed_regions and the survivor's bytes stay the readings nearest the RPC
                    pre['counters'] = self._counters_now()
                    pre['new'] = self._bytes(lg.id)
                s = self._slot_now(lg)
                pre['f3'] = self._f3_regions()
                pre['missed'] = (s or {}).get('missed_regions')
                pre['state'] = (s or {}).get('state')
                pre['surv'] = self._surv_bytes()
                pre['mono'] = time.monotonic()
                self._pre[e['leg']] = pre
                return
            surv = self._surv_bytes()
            t = time.monotonic()
            s = self._slot_now(lg)
            pre = self._pre.pop(e['leg'], None) or {}
            f = (s or {}).get('fill') or {}
            b = {'event': key, 'surv_pre': pre.get('surv'), 'surv_post': surv,
                 'pre_mono': pre.get('mono'), 'post_mono': round(t, 6),
                 'ms': None if pre.get('mono') is None else round(1000.0 * (t - pre['mono']), 1),
                 'missed_pre': pre.get('missed'), 'state_pre': pre.get('state'),
                 'f3_pre': pre.get('f3'), 'state_post': (s or {}).get('state'),
                 'mode0': f.get('mode'), 'total0': f.get('total')}
            if e['leg'] in self.brackets:
                # a later start: its readings before, and the total of its own fill
                b['counters_pre'], b['new_pre'] = pre.get('counters'), pre.get('new')
                self.first_totals.pop(lg.id, None)
            if f.get('total') is not None:
                self.first_totals.setdefault(lg.id, f.get('total'))
            self.brackets.setdefault(e['leg'], []).append(b)
        except Exception as x:  # noqa: BLE001 - never break the agent's step
            log('fill watch of %s: the %s reading failed: %s', self.mname[-24:], key,
                lrpc.err_text(x))

    def poll(self, sts):
        st = sts.get(self.mname)
        if not st:
            return
        self.polls += 1
        for lg in self.new:
            s = find_slot(st, self.bdevs[lg.id], lg.uuid)
            state = (s or {}).get('state', 'absent')
            seq = self.states[lg.id]
            if not seq or seq[-1] != state:
                seq.append(state)
            f = (s or {}).get('fill')
            if state == 'filling' and f:
                if f.get('mode') and (not self.modes or self.modes[-1] != f['mode']):
                    self.modes.append(f['mode'])
                tot = f.get('total')
                if self.totals.get(lg.id) not in (None, tot):
                    self.passes += 1
                self.totals[lg.id] = tot
                if tot is not None:
                    self.first_totals.setdefault(lg.id, tot)
                if self.t1 is None:
                    self.t1 = time.monotonic()

    def close(self):
        """Unregister from the agent's hooks."""
        if self in self._reg:
            self._reg.remove(self)

    def done(self, exact=True):
        """The FillResult (a dict, oracle.fill_problems' input)."""
        w = self.w
        self.close()
        st = quiet(w, self.pc).get_mirror(self.mname) or {}
        c1 = st.get('counters') or {}
        # the survivor read on both sides of the new leg's reading (survivor_window)
        sa = self._surv_bytes()
        io2 = {lg.id: self._bytes(lg.id) for lg in self.new}
        sc = self._surv_bytes()
        f3_1 = self._f3_regions()
        if not self.region_count:
            # watched before the mirror ran (a start to come): its counters start at 0
            self.region_count = int(st.get('region_count') or 0)

        def d(k):
            return int(c1.get(k) or 0) - int(self.c0.get(k) or 0)
        resp = w.responder(self.mname)
        reqs = [q for q in (resp.requests if resp else [])
                if resp is not self.resp0 or q['token'] not in self.tokens0]
        rec = reqs[-1] if reqs else None
        mode = self.modes[-1] if self.modes else None
        if mode is None:
            mode = 'compare' if d('compared_regions') else ('copy' if rec else 'catchup')
        one = self.new[0] if len(self.new) == 1 else None
        bn = None
        if one is not None and self.io0.get(one.id) is not None and io2.get(one.id) is not None:
            bn = io2[one.id] - self.io0[one.id]
        sv = self.survivor.id if self.survivor is not None else None
        per = {}
        for h, lg in sorted(self.hexes.items()):
            bs = self.brackets.get(h) or []
            start = bs[-1] if bs else {}        # the start of the fill that ran last
            per[h] = {'rpcs': len(bs), 'missed_pre': start.get('missed_pre'),
                      'total0': self.first_totals.get(lg.id), 'bracket_ms': start.get('ms'),
                      'event': start.get('event')}
        win = None
        f3_pre = None
        ls = None
        if one is not None:
            bs = self.brackets.get(names.hex16(one.id)) or []
            if bs:
                win = survivor_window(bs[-1].get('surv_pre'), bs[-1].get('surv_post'), sa, sc)
                f3_pre = bs[-1].get('f3_pre')
            ls = last_start(bs, self.c0, c1, io2.get(one.id))
            if ls is not None:
                bn = ls['bytes_new']
                at = bs[-1].get('pre_mono') or bs[-1].get('post_mono') or time.monotonic()
                ls['fault'] = dn_fault_before(faults.timeline(w), self.sides[one.id][0], at)
        if f3_pre is None and self.f3_0 is not None:
            f3_pre = self.f3_0
        mb = self.missed_before
        out = {'mirror': self.mname, 'kind': self.kind, 'legs': len(self.new),
               'new': [names.hex16(x.id) for x in self.new],
               'survivor': None if sv is None else names.hex16(sv), 'mode': mode,
               'modes': list(self.modes), 'token': None if rec is None else rec['token'],
               'answered': None if rec is None else list(rec.get('region_set') or ()),
               'record': None if rec is None else {k: rec.get(k) for k in (
                   'ranges', 'member_offset', 'member_size', 'used_clusters', 'time',
                   'answered', 'how', 'regions')},
               'answers': len(reqs),
               'answer_sizes': [len(q.get('region_set') or ()) for q in reqs],
               'answer_sets': [sorted(q.get('region_set') or ()) for q in reqs],
               'f3_before': f3_pre, 'f3_after': f3_1,
               'copied': d('copied_regions'),
               'compared': d('compared_regions'), 'equalized': d('equalized_regions'),
               'writes': d('writes'), 'write_zeroes': d('write_zeroes'), 'unmaps': d('unmaps'),
               'bytes_new': bn,
               'bytes_surv_lo': None if win is None else win[0],
               'bytes_surv_hi': None if win is None else win[1],
               'per_leg': per,
               'missed_pre': per[names.hex16(one.id)]['missed_pre'] if one is not None
               else None,
               'total0': per[names.hex16(one.id)]['total0'] if one is not None else None,
               'seconds': round(time.monotonic() - self.t0, 3),
               'fill_seen_s': None if self.t1 is None else round(self.t1 - self.t0, 3),
               'passes': self.passes, 'polls': self.polls,
               'missed_before': mb[one.id] if one is not None else {names.hex16(k): v
                                                                    for k, v in mb.items()},
               'states': {names.hex16(k): v for k, v in self.states.items()},
               'region_count': self.region_count, 'data_bitmap': st.get('data_bitmap'),
               'exact': bool(exact)}
        if ls is not None:
            # started again (last_start): bytes_new, the window, missed_pre, total0 and
            # f3_before are its last start's; copied and the like stay the watch's
            out['restarts'] = ls['restarts']
            out['starts'] = ls['starts']
            out['last'] = {k: ls[k] for k in ('copied', 'compared', 'equalized')}
            out['restart_fault'] = ls['fault']
        log('fill of %s on %s: %s, answered %s, copied %d, compared %d, bytes new %s, '
            'survivor from the start %s, missed before %s, %.1f s%s', out['new'],
            self.mname[-24:], mode, None if rec is None else len(out['answered']),
            out['copied'], out['compared'], bn, win, out['missed_pre'], out['seconds'],
            '' if ls is None else '; started %d times, measured from the last (starts %s; '
            'the last fault on its DN before it %s)' % (
                ls['restarts'] + 1, [(s['event'], s['state_pre'], s['copied'])
                                     for s in ls['starts']], ls['fault']))
        return out


def fill_check(fr, exact=None, hole=True):
    """oracle.fill_problems of a FillResult (the counts and the bytes asserted only for a fill
    no fault hit); TestFail naming each."""
    ex = fr['exact'] if exact is None else exact
    probs = oracle.fill_problems(fr, fr['kind'], fr['region_count'], exact=ex, bytes_check=ex,
                                 hole=fr.get('hole', hole))
    db = fr.get('data_bitmap') or {}
    if fr.get('mode') in ('copy', 'compare') and (db.get('wanted') or not db.get('given')):
        probs.append('data_bitmap %s after the fill (want given, not wanted)' % db)
    check(not probs, 'fill of %s on %s: %s' % (fr['new'], fr['mirror'], '; '.join(probs)))
    return fr


# -- operations ----------------------------------------------------------------------------------

def fail_leg(w, pool, leg, how, hold=False, bound=None, poll=None, **kw):
    """Fail a leg: hold it first if hold; how: 'rpc' (dnv_mirror_fail_leg,
    actor test), 'error_write', 'error_read' (an injection into its error wrapper: the next
    such IO fails), 'delay' (kw write_us), 'kill_dn', 'drop_dn' (its DN cut),
    'remove_listener'. Polls its slot until out (bound: out_bound_s). {t_fault, t_out, reason,
    nvme_sct, nvme_sc, missed}."""
    r = w.record
    p = r.pool(pool)
    lg = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    if hold:
        r.hold_leg(p, lg)
    dname = r.dn(lg.side.dn).name
    if how == 'rpc':
        mname, pc = oracle.mirror_of(w, p, _group_of(r, p, lg))
        t = faults.event(w, 'fault', kind='fail_leg', leg=names.hex16(lg.id))
        flows.clients(w)(pc).dnv_mirror_fail_leg(mname, leg_bdev(w, p, lg))
    elif how in ('error_write', 'error_read'):
        io = 'read' if how == 'error_read' else 'write'
        t = faults_m6.inject(w, p, lg, io, 'failure', kw.pop('num', 1), **kw)
    elif how == 'delay':
        t = faults_m6.set_delay(w, p, lg, write_us=kw.get('write_us', 5000000))
    elif how == 'kill_dn':
        t = faults_m6.kill_dn(w, dname)
    elif how == 'drop_dn':
        t = faults_m6.drop_dn(w, dname)
    elif how == 'remove_listener':
        t = faults_m6.remove_listener(w, p, lg)
    else:
        raise ValueError('how %r' % (how,))
    s = wait_slot(w, p, lg, ('out',), bound or out_bound_s(p, how),
                  'failed by %s' % how, poll=poll)
    f = s.get('failure') or {}
    out = {'how': how, 't_fault': t, 't_out': time.monotonic(),
           'out_s': round(time.monotonic() - t, 3), 'reason': f.get('reason'),
           'nvme_sct': f.get('nvme_sct'), 'nvme_sc': f.get('nvme_sc'),
           'missed': s.get('missed_regions'), 'leg': names.hex16(lg.id)}
    log('leg %s out %.2f s after %s: %s', out['leg'], out['out_s'], how, f)
    return out


def readd(w, pool, legs, survivor=None, timeout=None, allow=None, poll=None, exact=True):
    """Let the agent re-add legs (each held one released): a FillWatch per mirror, converge
    rounds until every leg is healthy and its mirror's resync over. [FillResult] per mirror."""
    r = w.record
    p = r.pool(pool)
    lgs = [x if isinstance(x, model.Leg) else r.leg(p, x) for x in legs]
    by_g = {}
    for lg in lgs:
        by_g.setdefault(r.group_of_leg(p, lg).id, []).append(lg)
    watches = [FillWatch(w, p, gid, ls, survivor=(survivor or {}).get(gid)
                         if isinstance(survivor, dict) else survivor)
               for gid, ls in sorted(by_g.items())]
    for lg in lgs:
        if lg.hold:
            r.hold_leg(p, lg, False)

    def both(sts):
        for fw in watches:
            fw.poll(sts)
        if poll is not None:
            poll(sts)
    converge_until(w, p, legs_healthy(w, p, lgs), timeout or FILL_UNCAPPED_S + 60.0,
                   're-add of %s' % [names.hex16(x.id) for x in lgs], allow=allow, poll=both)
    return [fw.done(exact) for fw in watches]


def replace_leg(w, pool, leg, dn_name, prefill=True, rate=None, during=None, survivor=None,
                allow=None, timeout=None, wrap=None, exact=True, dns=None):
    """Move a leg to dn_name by dnv_mirror_replace_leg: a new joining leg
    replacing it, the rate if given, converge rounds until the new leg is a healthy member and
    the old one gone (its side dropped by its DN, unless dns leaves that DN out of the rounds);
    during(statuses) at every poll while it fills (a fault at the fill's middle). (new Leg,
    FillResult)."""
    r = w.record
    p = r.pool(pool)
    old = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    remember_group(w, p, old)
    g = r.group_of_leg(p, old)
    if rate is not None:
        r.set_rate(p, rate)
        converge(w, allow=allow, what='rate %s' % rate)
    y, seed = new_leg_side(w, p, g, dn_name, replaces=old, prefill=prefill, wrap=wrap)
    y.prefill_seed = seed
    fw = FillWatch(w, p, g, y, survivor=survivor)

    def poll(sts):
        fw.poll(sts)
        if during is not None:
            s, _st = slot_of(w, p, y, sts)
            if s is not None and s.get('state') == 'filling':
                during(sts)
    regions = int((statuses(w, p).get(fw.mname) or {}).get('region_count') or 32)
    converge_until(w, p, replaced(w, p, old, y),
                   timeout or (fill_timeout(regions, rate or 0) + 60.0),
                   'replace of %s by %s' % (names.hex16(old.id), names.hex16(y.id)),
                   allow=allow, poll=poll, dns=dns)
    res = fw.done(exact)
    if rate is not None:
        r.set_rate(p, 0)
        converge(w, allow=allow, dns=dns, what='rate 0')
    return y, res


def repair_leg(w, pool, leg, dn_name, how='auto', prefill=True, wrap=None, hold_new=False):
    """Repair a leg with a new one on dn_name: 'add_remove' (the new leg
    joins, the old one leaves; the agent adds, then removes), 'remove_add' (the same record
    change at 3 used slots: the agent removes the dead leg first), 'replace' (replaces=leg);
    'auto': add_remove below 3 legs, remove_add at 3. The record change only: the caller
    converges (FillWatch first). The new Leg (with .prefill_seed)."""
    r = w.record
    p = r.pool(pool)
    old = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    remember_group(w, p, old)
    g = r.group_of_leg(p, old)
    if how == 'auto':
        how = 'add_remove' if len(model.member_legs(g)) < 3 else 'remove_add'
    if how == 'replace':
        y, seed = new_leg_side(w, p, g, dn_name, replaces=old, prefill=prefill, wrap=wrap,
                               hold=hold_new)
    else:
        y, seed = new_leg_side(w, p, g, dn_name, prefill=prefill, wrap=wrap, hold=hold_new)
        r.leave_leg(p, old)
    y.prefill_seed = seed
    faults.event(w, 'repair', how=how, old=names.hex16(old.id), new=names.hex16(y.id))
    return y


def cancel_leg(w, pool, leg, timeout=60.0, allow=None):
    """A joining leg cancelled (leaving): the agent fails its fill (the replace drops it, or an
    add leaves an out non-member it removes); converge rounds until it is gone from the record."""
    r = w.record
    p = r.pool(pool)
    lg = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    remember_group(w, p, lg)
    r.leave_leg(p, lg)
    lid = lg.id

    def gone(rec, _sts):
        return all(x.id != lid for _s, _g, x in rec.legs(rec.pool(p.id)))
    converge_until(w, p, gone, timeout, 'cancel of leg %s' % names.hex16(lid), allow=allow)


def scrub(w, pool, group, action='start', regions=None, rate=None, timeout=SCRUB_TIMEOUT_S):
    """legs.scrub on the primary's agent (a token-0 refresh first for start), then, for start
    and repair, a poll until scrub.active is false; the mirror's scrub status then."""
    from . import legs
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    pc = flows.prim_name(w, p)
    mname, _pc = oracle.mirror_of(w, p, g)
    legs.scrub(cn.agent(w, pc), p.id, g.id, action, regions=regions, rate_mib_s=rate)
    if action == 'stop':
        return (quiet(w, pc).get_mirror(mname) or {}).get('scrub')
    c = quiet(w, pc)
    t0 = time.monotonic()
    seen = {'active': False}

    def over():
        # ended: seen active, then not; or never seen active (a short one between two polls)
        # 2 s after the call
        st = c.get_mirror(mname) or {}
        sc = st.get('scrub') or {}
        if sc.get('active'):
            seen['active'] = True
            return None
        return st if seen['active'] or time.monotonic() - t0 >= 2.0 else None
    st = common.wait_until(over, timeout, 0.1, 'scrub (%s) of %s to end' % (action, mname))
    sc = dict(st.get('scrub') or {})
    sc['seconds'] = round(time.monotonic() - t0, 3)
    log('scrub %s of %s: %s', action, mname[-24:], sc)
    return sc


def confirm_forced_start(w, pool, group, legs, accept_loss=False):
    """The person's confirmation of a forced start, refused (model.RecordError,
    nothing written) when: the group's mirror runs on a live CN (P-25); a given leg is joining
    (the record's refusal); without accept_loss, a leg left out holds a newer superblock than
    every given leg, or cannot be read and was healthy while a given leg was out. Otherwise
    the record's confirmation and a fresh term (the primary promoted). The new term."""
    from . import failover as fo
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    by_cn = {}
    for n in fo.live_cns(w):
        try:
            by_cn[n] = list(lstatus_mirrors(w, n).values())
        except (OSError, lrpc.RpcError) as e:
            log('confirm_forced_start: %s does not answer (%s)', n, lrpc.err_text(e))
    run = running_elsewhere(by_cn, g.uuid)
    if run:
        raise model.RecordError('group %s: its mirror runs on %s: no forced start (P-25)'
                                % (names.hex16(g.id), ', '.join(run)))
    ids = [getattr(x, 'id', x) for x in legs]
    for lid in ids:
        if r.leg(p, lid).role == model.JOINING:
            raise model.RecordError('leg %s is joining (never a member): not given to a forced '
                                    'start' % names.hex16(lid))
    if not accept_loss:
        given, left = {}, {}
        for lg in g.legs:
            if lg.role == model.JOINING:
                continue
            pk = oracle.side_slots(w, p, lg)
            key = None if pk is None or pk.sb is None else tuple(pk.sb.key)
            (given if lg.id in ids else left)[names.hex16(lg.id)] = key
        probs = loss_problems(given, left, {names.hex16(lg.id): lg.state for lg in g.legs})
        if probs:
            raise model.RecordError('forced start of group %s from %s would lose acknowledged '
                                    'writes: %s' % (names.hex16(g.id),
                                                    [names.hex16(x) for x in ids],
                                                    '; '.join(probs)))
    term = r.confirm_forced_start(p, g, ids)
    faults.event(w, 'forced_confirmed', group=names.hex16(g.id), term=term,
                 legs=[names.hex16(x) for x in ids])
    log('forced start of group %s from %s confirmed for term %d', names.hex16(g.id),
        [names.hex16(x) for x in ids], term)
    return term


def lstatus_mirrors(w, name):
    from . import status as lstatus
    return lstatus.mirrors(quiet(w, name))


def takeover_same(w, pool, allow=None, inspect_fn=None):
    """kill -9 of the pool's primary process, inspect_fn() (between the kill and the promotion:
    nothing writes to a leg), the process started again, the same cntlr promoted (a new term), a
    converge round (unclean starts, dirty load, token 0, one lease after the confirmations of the
    legs given, ANA), then the promotion checks by the leg operations' rule
    (failover.promotion_checks, complete=False: the lease wait from the agent's timeline and from
    the DNs' own confirmations, every attach after its DN's confirmation). {term, fault_mono, s,
    inspect, inspect_s, lease_wait_s, rows, timeline}."""
    from . import failover as fo
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    t0 = faults.kill(w, pc)
    ti = time.monotonic()
    ins = inspect_fn() if inspect_fn is not None else None
    inspect_s = time.monotonic() - ti
    faults.restart(w, pc)
    na = len(cn.agent(w, pc).timeline)
    mark = w.mark(pc)
    term = r.promote(p, pc)
    faults.event(w, 'promote', term=term, node=pc, pool=p.name)
    rows = converge(w, allow=allow, what='takeover of %s by %s (term %d)' % (p.name, pc, term))
    lw = fo.promotion_checks(w, p, pc, na, mark, term, complete=False, expect='wait')
    out = {'term': term, 'fault_mono': t0, 's': round(time.monotonic() - t0, 3),
           'inspect': ins, 'inspect_s': round(inspect_s, 3), 'lease_wait_s': lw,
           'rows': {n: flows.problem_rows(x) for n, x in rows.items()},
           'timeline': [e for e in cn.agent(w, pc).timeline
                        if e['sp'] == names.hex16(p.id) and e['mono'] >= t0]}
    log('takeover of %s by %s (same cntlr): term %d in %.1f s (inspection %.1f s, lease wait '
        '%s s)', p.name, pc, term, out['s'], inspect_s, lw)
    return out


# -- loads ---------------------------------------------------------------------------------------

class AllocWriter(threading.Thread):
    """One 4 KiB write (block ALLOC_BLOCK) into each next cluster of a fresh volume through the host
    process (its own client), per_s per second, journaled; each write allocates a cluster, so the
    store writes metadata steadily. max_clusters is the case's budget (it runs only around the
    faults and fills that need metadata writes): resume(n) lets it write at most n more clusters
    (None: the rest of the budget), then it pauses by itself; a resume the budget cannot cover is a
    set-up TestFail (the thread is started once and ends only at stop()). pause(), stop().
    other(cluster, block, seed): a cluster of its volume another write took (P-40's held write),
    checked by verify() instead of sampled as never written. verify(): each written block reads its
    seed, every other block of those clusters reads zeros."""

    def __init__(self, w, exp, per_s=ALLOC_PER_S, first_cluster=0, max_clusters=48,
                 name='alloc'):
        threading.Thread.__init__(self, daemon=True, name='allocwriter')
        self.w = w
        self.exp = exp
        self.bdev = exp.spdk_bdev
        self.per_s = float(per_s)
        self.first = int(first_cluster)
        self.max = int(max_clusters)
        self.cpb = sz.CLUSTER_SIZE // BLOCK
        self.journal = os.path.join(w.dir, '%s.journal' % name)
        self.seed_base = checker.SEEDS.load_base()
        self.written = {}           # cluster -> seed
        self.failed = []
        self.others = {}            # cluster -> (block, seed): written by another
        self.times = []
        self._go = threading.Event()
        self._stop_ev = threading.Event()
        self._lock = threading.Lock()
        self._limit = 0             # writes (written and failed) at which it pauses itself
        self._begun = False
        w.on_close(self._close, 'alloc writer: stop')

    def _close(self):
        self.stop()
        return []

    def used(self):
        """Clusters written or failed so far (its budget's use)."""
        return len(self.written) + len(self.failed)

    def left(self):
        return max(0, self.max - self.used())

    def run(self):
        c = self.w.client('host', actor=lrpc.TEST, log_reads=False, timeout=60.0)
        j = loads.Journal(self.journal, append=False)
        try:
            while not self._stop_ev.is_set():
                if not self._go.wait(0.2):
                    continue
                with self._lock:
                    k = self.used()
                    if k >= min(self.max, self._limit):
                        self._go.clear()        # its quota or its budget spent: paused
                        continue
                vc = self.first + k
                lba = vc * self.cpb + ALLOC_BLOCK
                seed = self.seed_base + 1 + k
                t = time.monotonic()
                j.write(loads.io_line('I', lba, 1, seed))
                try:
                    res = checker.io(c, self.bdev, 'write', lba, 1, seed)
                    ok = checker.status_ok(res)
                except Exception as e:  # noqa: BLE001 - recorded as a failure
                    ok, res = False, {'error': lrpc.err_text(e)}
                j.write(loads.io_line('W' if ok else 'F', lba, 1, seed))
                if ok:
                    self.written[vc] = seed
                else:
                    self.failed.append((vc, res))
                self.times.append((round(t, 3), round(time.monotonic() - t, 3)))
                self._stop_ev.wait(max(0.0, 1.0 / self.per_s - (time.monotonic() - t)))
        finally:
            j.close()
            c.close()

    def resume(self, n=None):
        """Write again: at most n more clusters (None: the rest of the budget), then pause.
        TestFail (set-up) when the budget has fewer left, or after stop()."""
        check(not self._stop_ev.is_set(), 'alloc writer: a resume after its stop')
        left = self.left()
        check(left >= (1 if n is None else int(n)),
              'set-up: the alloc writer has %d of its %d clusters left, a resume wants %s (each '
              'phase that needs metadata writes takes its share of the budget)'
              % (left, self.max, 'one' if n is None else int(n)))
        check(not self._begun or self.is_alive(), 'alloc writer: its thread ended')
        with self._lock:
            self._limit = self.max if n is None else self.used() + int(n)
            self._go.set()
        if not self._begun:
            self._begun = True
            self.start()

    def pause(self):
        self._go.clear()
        time.sleep(1.0 / self.per_s + 0.5)     # a write in flight ends

    def stop(self):
        self._stop_ev.set()
        self._go.set()
        if self.is_alive():
            self.join(30.0)

    def other(self, cluster, block, seed):
        """Cluster `cluster` of the volume was written by another at block `block` with seed:
        verify() checks it reads that block and zeros elsewhere (it is no cluster of the
        writer's, and not one never written)."""
        self.others[int(cluster)] = (int(block), int(seed))

    def stats(self):
        return {'written': len(self.written), 'failed': len(self.failed),
                'max_write_s': max([d for _t, d in self.times] or [0]),
                'clusters': sorted(self.written), 'others': sorted(self.others),
                'budget': self.max}

    def verify(self, allow_failed=False):
        """Every written cluster reads its seed at ALLOC_BLOCK and zeros elsewhere, every cluster
        another wrote (other()) its block and zeros elsewhere; its stats. TestFail on a failed write
        or a wrong block. allow_failed (a fault that fails IO: the consistency campaign): a failed
        write is indeterminate, the mirror's accepted cost: its cluster reads its seed at
        ALLOC_BLOCK and zeros elsewhere, or zeros everywhere, never anything else."""
        if not allow_failed:
            check(not self.failed, 'alloc writer: failed writes %s' % self.failed[:3])
        c = self.w.client('host', actor=lrpc.TEST, log_reads=False, timeout=60.0)
        bad = []
        try:
            whole = [(vc, ALLOC_BLOCK, seed, '') for vc, seed in self.written.items()]
            whole += [(vc, blk, seed, ' (written by another)')
                      for vc, (blk, seed) in self.others.items()]
            for vc, blk, seed, what in sorted(whole):
                got = checker.seeds_of(checker.read_blocks(c, self.bdev, vc * self.cpb,
                                                           self.cpb))
                want = [seed if i == blk else 0 for i in range(self.cpb)]
                if got != want:
                    bad.append('cluster %d%s: %s' % (vc, what, checker.summarize_seeds(got)))
            for vc, _res in (self.failed if allow_failed else ()):
                seed = self.seed_base + 1 + (vc - self.first)
                got = checker.seeds_of(checker.read_blocks(c, self.bdev, vc * self.cpb,
                                                           self.cpb))
                want = [seed if i == ALLOC_BLOCK else 0 for i in range(self.cpb)]
                if got != want and any(v != 0 for v in got):
                    bad.append('cluster %d (a failed write): %s' % (vc,
                                                                    checker.summarize_seeds(got)))
            # the volume's clusters past the written ones read zeros (never allocated)
            n = self.exp.blocks // self.cpb
            for vc in range(self.first + self.used(), n, max(1, n // 8)):
                if vc in self.written or vc in self.others:
                    continue
                got = checker.seeds_of(checker.read_blocks(c, self.bdev, vc * self.cpb, 16))
                if any(v != 0 for v in got):
                    bad.append('cluster %d (never written): %s' % (vc,
                                                                   checker.summarize_seeds(got)))
        finally:
            c.close()
        check(not bad, 'alloc writer verify: %s' % '; '.join(bad[:5]))
        return self.stats()


class Loads:
    """The case's loads: the SPDK host's journaled load on v1 (qd 16, write 70 %, 8 blocks; one
    journal across phases, a new load name per phase), the AllocWriter (paused between phases;
    resumed only where a phase asks: alloc=n for at most n clusters, True for the rest of its
    budget), and a kernel load where a case asks (its own namespace).

    A phase's loads must fail no IO. A phase started with outage=True (one that
    keeps every path of the pool inaccessible longer than the CNs' ANATT of 10 s: a takeover by
    the same cntlr, takeover_same, which restarts the primary's process and keeps its listener
    inaccessible for the lease wait; a forced start's part (b), the pool unserved from its lease
    loss to the forced start) may fail the SPDK host's IO at its ANA transition timeout and
    nothing else, judged as the failover cases' host check judges it
    (hostcheck.spdk_failure_problems: every path connected and ANA Inaccessible for ANATT
    before the first failure, none after a path came back, ANA Inaccessible completions only,
    and the aborts of the killed CN's commands; FEATURE_MAP section 5, "SPDK initiators and the
    planned handover's pause"). The kernel host may fail none in any phase. Each phase samples
    the SPDK host's paths (hostcheck.PathSampler) and reads its error completions at its start
    and end; pause_guard_s, set by a phase after its takeover (the takeover's guard,
    failover.pause_guard_s), bounds the SPDK host's longest time without a successful IO."""

    def __init__(self, w, exp, aw=None, offset=0, num=None, kernel=None):
        self.w = w
        self.exp = exp
        self.aw = aw
        self.offset = offset
        self.num = num
        self.kernel = kernel            # (KernelHost, exp) or None
        self.phase = 0
        self.sload = None
        self.kload = None
        self.journal = os.path.join(w.dir, 'v1.journal')
        self.results = []
        self.sampler = None             # the SPDK host's paths during a phase
        self.err0 = None                # its error completions at the phase's start
        self.judged = None              # the SPDK load whose failures stop() judged
        self.outage = False             # the phase may fail IO at the ANATT (the docstring)
        self.pause_guard_s = None       # the phase's guard on the SPDK host's pause

    def start(self, what, alloc=False, kernel=False, kernel_kw=None, outage=False):
        if (self.sload is not None and self.sload.running) or \
                (self.kload is not None and self.kload.running):
            # one load on the journal at a time: the running one stopped (no failed IO), the
            # next check verifies the journal
            self.results.append(self.stop())
        first = self.phase == 0
        self.phase += 1
        self.outage = bool(outage)
        self.pause_guard_s = None
        e = self.exp
        self.err0 = hck.nvme_errors(self.w, e.spdk_bdev, 'loads')
        self.sload = loads.SpdkLoad.for_world(
            self.w, e.sp, e.ss, e.nsid, name='v1p%d' % self.phase, offset=self.offset,
            num=self.num, journal=self.journal, assume_zero=first, append=not first)
        self.sload.start()
        self.sampler = hck.PathSampler(client=self.w.client('host', actor=lrpc.TEST,
                                                            log_reads=False, timeout=10.0),
                                       bdev=e.spdk_bdev).start()
        self.w.on_close(lambda s=self.sampler: (s.stop(), [])[1], 'loads: path sampler')
        loads.wait_progress(self.sload, 10)
        if alloc and self.aw is not None:
            self.aw.resume(None if alloc is True else int(alloc))
        self.kload = None
        if kernel and self.kernel is not None and self.kernel[0] is not None:
            kh, kexp = self.kernel
            kw = dict(threads=1, write_pct=100, io_blocks=1)
            kw.update(kernel_kw or {})
            self.kload = loads.KernelLoad.for_world(
                self.w, kh, kexp.nqn, kexp.nsid, name='kv%d' % self.phase,
                append=False, **kw)
            self.kload.start()
            loads.wait_progress(self.kload, 5)
        log('loads: phase %d (%s) started%s', self.phase, what,
            ' (an outage: the SPDK host may fail IO at its ANA transition timeout)'
            if self.outage else '')
        return self

    def stop(self, check_clean=True):
        """Stop the loads (the AllocWriter paused); their stats. check_clean: no failed write or
        read in a load stopped now (a pause, not an error; TestFail), but in a phase started
        with outage=True for the SPDK host's ANA transition timeout (the class's docstring;
        then recorded under 'anatt'); the SPDK host's pause below pause_guard_s if set."""
        out = {'phase': self.phase}
        stopped = []
        if check_clean and self.outage and self.sload is not None and self.sload.running:
            # the samples must show the path back before the load stops (the ANATT rule)
            waited = hck.wait_spdk_path_back(self.sampler, self.sload)
            if waited:
                out['path_back_wait_s'] = waited
                log('loads: waited %.1f s, the loads running, for the SPDK host\'s path back '
                    'in the path samples', waited)
        if self.sload is not None and self.sload.running:
            out['spdk'] = self.sload.stop()
            stopped.append(self.sload)
        samples = []
        if self.sampler is not None:
            out['paths'] = self.sampler.stop()['spdk']
            samples = list(self.sampler.spdk)
            self.sampler = None
        if self.aw is not None:
            self.aw.pause()
            out['alloc'] = self.aw.stats()
        if self.kload is not None and self.kload.running:
            out['kernel'] = self.kload.stop()
            stopped.append(self.kload)
        if check_clean:
            for ld in stopped:
                if ld is not self.sload:
                    ld.assert_clean()
                elif self.outage:
                    self._judge_spdk(out, samples)
                else:
                    ld.assert_clean()
                    self.judged = ld
            if self.sload in stopped and self.pause_guard_s is not None:
                sp = out.get('spdk') or {}
                ok = sp.get('max_ok_pause_ms', sp.get('max_pause_ms'))
                out['pause_guard_ms'] = round(1000.0 * self.pause_guard_s, 1)
                check(ok is not None and ok < 1000.0 * self.pause_guard_s,
                      'load %s: the SPDK host completed no IO successfully for %s ms, the '
                      'guard %.0f ms' % (self.sload.name, ok, 1000.0 * self.pause_guard_s))
        return out

    def _judge_spdk(self, out, samples):
        """The SPDK load just stopped: clean, or its failures bdev_nvme's ANA transition timeout
        and nothing else (hostcheck.spdk_failure_problems); TestFail otherwise."""
        try:
            self.sload.assert_clean()
        except TestFail as e:
            now = hck.nvme_errors(self.w, self.exp.spdk_bdev, 'loads')
            delta = hck.codes_delta(None if self.err0 is None else (self.err0[0] or {}),
                                    None if now is None else now[0])
            why, info = hck.spdk_failure_problems(out.get('spdk'), samples, delta)
            info.update({'assert': str(e), 'codes': delta, 'problems': why,
                         'paths': out.get('paths')})
            out['anatt'] = info
            self.w.save_flow(**{'loads_anatt_%s' % self.sload.name: info})
            check(not why, 'load %s: %s, not the SPDK host\'s ANA transition timeout: %s'
                  % (self.sload.name, e, '; '.join(why)))
            log('load %s: %s IOs failed at the SPDK host\'s ANA transition timeout (%s)',
                self.sload.name, info.get('failures'), e)
        self.judged = self.sload

    def check(self):
        """Stop, then: no failed write or read (a pause, not an error), the journals verified
        (the SPDK one recording, so a later verify catches a read that went back in time), the
        AllocWriter's clusters. Its result."""
        out = self.stop()
        if self.sload is not None:
            if self.sload.stats is not None and self.judged is not self.sload:
                self.sload.assert_clean()
            v = self.sload.verify(record=True)
            out['spdk_verify'] = {k: v.get(k) for k in ('checked', 'ok', 'lost',
                                                        'back_in_time', 'garbage')}
            out['max_pause_ms'] = (out.get('spdk') or {}).get('max_pause_ms')
        if self.aw is not None:
            out['alloc_verify'] = self.aw.verify()
        if self.kload is not None:
            if self.kload.stats is not None:
                self.kload.assert_clean()
            kv = self.kload.verify(record=False)
            out['kernel_verify'] = {k: kv.get(k) for k in ('checked', 'ok', 'lost',
                                                           'back_in_time', 'garbage')}
            out['kernel_max_write_ms'] = (out.get('kernel') or {}).get('max_write_ms')
        self.results.append(out)
        return out


# -- checks --------------------------------------------------------------------------------------

def gate_counters(w, pool):
    """{gate: {state, queued, holds}} of the pool's gates on its primary."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    c = quiet(w, pc)
    out = {}
    for ss, ns in r.namespaces(p):
        gname = names.gate_of(r.cluster, r.cn(pc).id, p.id, ss, ns)
        g = c.get_gate(gname) or {}
        out[gname] = {'state': g.get('state'), 'queued': g.get('queued'),
                      'holds': (g.get('counters') or {}).get('holds')}
    return out


def gate_problems(g0, g1, holds_may_rise=False):
    """Texts of gates not active, holding IO, or whose holds rose since g0 (pure)."""
    out = []
    for gname, x in sorted(g1.items()):
        if x.get('state') != 'active':
            out.append('gate %s: state %s' % (gname, x.get('state')))
        if x.get('queued'):
            out.append('gate %s: queued %s' % (gname, x.get('queued')))
        h0 = (g0 or {}).get(gname, {}).get('holds')
        if not holds_may_rise and h0 is not None and x.get('holds') != h0:
            out.append('gate %s: holds %s -> %s (a leg operation surfaced an error)'
                       % (gname, h0, x.get('holds')))
    return out


def leg_model_problems(w, pool):
    """The record's leg list follows the mirror: each group's member legs
    are exactly its mirror's healthy slots, each leg's uuid the slot's, no joining or leaving
    leg is left."""
    r = w.record
    p = r.pool(pool)
    sts = statuses(w, p)
    out = []
    for _s, g in r.groups(p):
        mname, _pc = oracle.mirror_of(w, p, g)
        st = sts.get(mname)
        if st is None:
            out.append('group %s: no mirror' % names.hex16(g.id))
            continue
        healthy = {x.get('slot') for x in st.get('legs') or () if x.get('state') == 'healthy'}
        mine = set()
        for lg in g.legs:
            if lg.role != model.MEMBER:
                out.append('group %s: leg %s %s' % (names.hex16(g.id), names.hex16(lg.id),
                                                    lg.role))
                continue
            s = find_slot(st, leg_bdev(w, p, lg), lg.uuid)
            if s is None:
                out.append('group %s: member leg %s has no slot' % (names.hex16(g.id),
                                                                    names.hex16(lg.id)))
                continue
            mine.add(s.get('slot'))
            if s.get('uuid') and (lg.uuid or '').lower() != s['uuid'].lower():
                out.append('leg %s: uuid %s in the record, %s in the mirror'
                           % (names.hex16(lg.id), lg.uuid, s['uuid']))
        if mine != healthy:
            out.append('group %s: member slots %s, healthy slots %s' % (
                names.hex16(g.id), sorted(mine), sorted(healthy)))
    return out


def op_check(w, pool, phase, ld=None, fills=(), known=None, controls=None, gates0=None,
             removed=None, groups=None, holds_may_rise=False, compare=True, extra=None):
    """The oracle after an operation: the loads stopped and checked (ld: a Loads), the pool quiet,
    every group's legs compared (known {group id: regions}, controls {group id: {region: (new leg
    id, seed)}}) and its superblocks checked (removed {group id: [legs or (DN, side alias)]}), each
    FillResult of fills checked (oracle.fill_problems), the gates active with nothing queued and no
    hold since gates0, the record's legs following the mirrors. Saved to flow.json as phase_<phase>;
    the result."""
    r = w.record
    p = r.pool(pool)
    out = {'phase': phase}
    if ld is not None:
        out['loads'] = ld.check()
    oracle.quiesce(w, p)
    gs = [r.group(p, getattr(x, 'id', x)) for x in groups] if groups else \
        [g for _s, g in r.groups(p)]
    out['compare'] = {}
    out['superblocks'] = {}
    for g in gs:
        gid = g.id
        if compare:
            out['compare'][names.hex16(gid)] = oracle.compare_legs(
                w, p, g, (known or {}).get(gid, ()), (controls or {}).get(gid),
                what='%s, group %s' % (phase, names.hex16(gid)))
        out['superblocks'][names.hex16(gid)] = oracle.check_superblocks(
            w, p, g, (removed or {}).get(gid, ()))
    out['fills'] = []
    for fr in fills or ():
        fill_check(fr)
        out['fills'].append(fr)
    g1 = gate_counters(w, p)
    probs = gate_problems(gates0, g1, holds_may_rise)
    probs += leg_model_problems(w, p)
    probs += flows.model_problems(w, p)
    out['gates'] = g1
    if extra:
        out.update(extra)
    w.save_flow(**{'phase_%s' % phase: out})
    check(not probs, '%s: %s' % (phase, '; '.join(probs[:10])))
    log('phase %s checked: %d groups compared, %d fills', phase, len(out['compare']),
        len(out['fills']))
    return out


def side_gone(w, dname, alias):
    """True if side alias is no longer an lvol of DN dname's store (its DN converged)."""
    c = quiet(w, dname)
    store = alias.split('/')[0]
    from . import status as lstatus
    return alias not in lstatus.lvols(c, store)


def timed(fn, *a, **kw):
    """(fn's result, seconds)."""
    t0 = time.monotonic()
    res = fn(*a, **kw)
    return res, round(time.monotonic() - t0, 3)
