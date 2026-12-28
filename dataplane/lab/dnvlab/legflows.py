# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The worker's leg operations on the Go agents: the building blocks of the leg-operation flows
(flows_m6.py). The scripted worker changes the record (a leg's role, a hold, a forced-start or a
lineage confirmation, a scrub request) and converges the nodes through their syncups; the
primary's CN agent issues the mirror's RPCs. Decisions read the agents' typed reports
(CntlrInfo: the mirrors' slots, the held legs, the scrub; InspectGrp); the checks (a fill's
watch, the oracle) read the nodes' SPDK and the agents' logs. Test tools only where named (a
fault, a check). Run only on the lane; the pure parts (fill timeouts, a leg's out bounds, the
slot lookups, the typed mirror's reading, a fill's start between two samples, the forced
start's refusals) are tested in lab/tests/unit/test_legflows.py.

  converge(w)                         one round: every live CN (primaries first: its SyncupCn
                                      and SyncupCntlrs), then the DNs (SyncupDn and SyncupSides,
                                      each with its pool's fence), the primaries again when a
                                      side's confirmation changed, then a check round of every
                                      live CN (the agents run their fence watch themselves);
                                      error rows fail unless allowed, pending rows are the
                                      round's business
  converge_until(w, pool, pred, timeout)
                                      rounds every 1 s until pred(record, statuses) holds,
                                      statuses the pool's mirrors as the primary's typed report
                                      gives them (typed_statuses); poll(statuses) between
                                      rounds every 100 ms with the mirrors as the node lists
                                      them (a check: a FillWatch, a fault at a fill's middle)
  new_leg_side(w, pool, group, dn)    the record's joining leg (replaces, hold), its side made
                                      and not provisioned, wrapped (wrap: the DN agent's wrap
                                      file), prefilled with dnvtest's pattern at blocks 0-1 and
                                      the first 16 blocks of every region (flows._prefill_leg),
                                      then provisioned (the side's report read back) and
                                      exported; the agent attaches it at the next round
  FillWatch(w, pool, group, new)      a fill's counters, answer, F3, bytes and modes, sampled
                                      every 100 ms on its own thread, the fill's start
                                      bracketed by the two samples around it
  fail_leg(w, pool, leg, how)         a leg failed by rpc, an error, a delay, a killed or
                                      dropped DN, a removed listener; polls until it is out
  readd, replace_leg, repair_leg, cancel_leg, scrub        the operations (their docstrings)
  confirm_forced_start(w, pool, group, legs)   the person's confirmation behind its guards:
                                      no mirror of the group runs on a reachable CN, no joining
                                      leg, and the primary's InspectGrp dry run loses no
                                      acknowledged write
  confirm_lineage_wipe(w, pool, group)   the person's confirmation of the held legs' wipe,
                                      from the primary's typed held legs
  takeover_same(w, pool)              kill -9 of the primary's machine, the machine started
                                      again, the same cntlr promoted, the fence round, a
                                      converge round, the term served, the promotion checked
                                      (failover.promotion_checks by the leg operations' lease
                                      rule)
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
from . import bitmap, faults, faults_m6, flows, goagents, loads, model, names, oracle, pbconv
from . import failover as fo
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
SAMPLE_S = 0.1                  # a FillWatch's samples
ROUND_S = 1.0                   # a converge round
FILL_BASE_S = 30.0              # a fill's timeout: 30 s + its regions at the rate cap
FILL_UNCAPPED_S = 120.0
OUT_BOUND_S = {'rpc': 5.0, 'error_write': 20.0, 'error_read': 20.0, 'kill_dn': 20.0,
               'remove_listener': 20.0}  # a delay and a dropped DN: out_bound_s, by the pool
OUT_SLACK_S = 5.0               # fail_leg's wait beyond a delay's or a cut's bound
RESET_OUT_S = 1.5               # a stuck leg after its deadline: the reset, the exclusion
PROBE_MARGIN_S = 3.0            # an idle leg cut off: beyond the quarter lease and the probe
SCRUB_TIMEOUT_S = 300.0
LINEAGE_HELD_S = 120.0          # a lineage hold's typed report
ALLOC_PER_S = 2.0
ALLOC_BLOCK = 5                 # the block written in each cluster
MSG_RESPONDER = 'cn data bitmap'    # the CN agent's record of a data-bitmap answer
# the CN agent's timeline events right after the RPC that starts a leg's fill
FILL_EVENTS = ('leg_readd', 'leg_add', 'leg_replace', 'lineage_wiped')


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


def find_slot(st, bdev, uuid=None, leg_id=None):
    """The slot of a mirror status (dnv_mirror_get's, or mirror_dict's of a typed report)
    holding bdev, or the leg leg_id (a typed slot names its leg), or uuid; None."""
    for x in (st or {}).get('legs') or ():
        if x.get('state') == 'empty' and not x.get('bdev'):
            continue
        if bdev and x.get('bdev') == bdev:
            return x
    if leg_id:
        for x in (st or {}).get('legs') or ():
            if x.get('state') != 'empty' and x.get('leg_id') == leg_id:
                return x
    if uuid:
        for x in (st or {}).get('legs') or ():
            if x.get('state') != 'empty' and (x.get('uuid') or '').lower() == uuid.lower():
                return x
    return None


def _lower(enum, number, prefix):
    name = pbconv.enum_name(enum, number)
    return name[len(prefix):].lower() if name.startswith(prefix) else name


def mirror_dict(mi):
    """A typed MirrorInfo as a mirror status dict of dnv_mirror_get's shape (state, term,
    generation, clean_start, forced, lease, resync, scrub, legs [{slot, leg_id, uuid, state,
    fill, failure, missed_regions}]), so that one lookup serves both; None for no mirror."""
    if mi is None:
        return None
    state = _lower('MirrorState', mi.state, 'MIRROR_STATE_')
    if state == 'none':
        return None
    legs = []
    for s in mi.slot_list:
        d = {'slot': s.slot, 'leg_id': s.leg_id or None, 'uuid': s.uuid or None,
             'state': _lower('MirrorSlotState', s.state, 'MIRROR_SLOT_STATE_'),
             'missed_regions': s.missed_regions, 'missed_unknown': s.missed_unknown}
        if s.HasField('fill'):
            d['fill'] = {'mode': _lower('FillMode', s.fill.mode, 'FILL_MODE_'),
                         'done': s.fill.done, 'total': s.fill.total}
        if s.HasField('failure'):
            d['failure'] = {'reason': _lower('LegFailReason', s.failure.reason,
                                             'LEG_FAIL_REASON_'),
                            'nvme_sct': s.failure.nvme_sct, 'nvme_sc': s.failure.nvme_sc}
        legs.append(d)
    return {'state': state, 'term': mi.term, 'generation': mi.generation,
            'clean_start': mi.clean_start, 'forced': mi.forced,
            'lease': {'held': mi.lease.held, 'serving': mi.lease.serving},
            'resync': {'active': mi.resync.active, 'done': mi.resync.done,
                       'total': mi.resync.total},
            'scrub': scrub_dict(mi.scrub), 'legs': legs}


def scrub_dict(sc):
    """A typed MirrorInfo.Scrub as a dict: active, done, total, mismatches, regions (the
    mismatched regions the report lists), done_epoch."""
    return {'active': sc.active, 'done': sc.done, 'total': sc.total, 'mismatches': sc.mismatches,
            'regions': list(sc.mismatch_region_list), 'done_epoch': sc.done_epoch}


def describe(st):
    """A mirror status's slots in a line (either shape)."""
    if not st:
        return 'no mirror'
    out = []
    for x in st.get('legs') or ():
        who = x.get('bdev') or (names.hex16(x['leg_id']) if x.get('leg_id') else x.get('uuid'))
        f = x.get('fill') or {}
        out.append('%s %s%s' % (who, x.get('state'), (' %s %s/%s' % (
            f.get('mode'), f.get('done'), f.get('total'))) if f else ''))
    return '%s: %s' % (st.get('state'), ', '.join(out) or 'no leg')


def started(prev, cur):
    """True if a fill started between two samples of a leg's slot (prev, cur: slot dicts or
    None for no slot): the slot filling where it was not, a fill whose total changed or whose
    progress went back (a new fill in the gap), or the slot healthy where it was out, absent or
    removed (a fill that started and ended in the gap). A copy or compare that has done nothing
    yet waits for its data bitmap (the mirror's LS_F_WAIT_BITMAP: its total counts the regions
    writes marked meanwhile, and the answer, which the primary's agent sends a moment later,
    sets it): its total changing in the same mode is that wait, not a new fill. Pure."""
    ps = (prev or {}).get('state')
    cs = (cur or {}).get('state')
    if cs == 'filling':
        if ps != 'filling':
            return True
        pf, cf = (prev or {}).get('fill') or {}, (cur or {}).get('fill') or {}
        if (cf.get('done') or 0) < (pf.get('done') or 0):
            return True
        waiting = not pf.get('done') and pf.get('mode') in ('copy', 'compare') and \
            pf.get('mode') == cf.get('mode')
        return pf.get('total') is not None and cf.get('total') is not None and \
            pf['total'] != cf['total'] and not waiting
    return cs == 'healthy' and ps in (None, 'out', 'removed', 'empty')


def survivor_window(surv_pre, surv_post, surv_a, surv_c):
    """(lo, hi) of the survivor's bytes_written from the fill's start to the new leg's last
    reading (pure): the start lies between the samples right before (surv_pre) and right
    after (surv_post) it, the new leg's last reading between the survivor's readings surv_a
    and surv_c taken around it. None if one is missing."""
    if None in (surv_pre, surv_post, surv_a, surv_c):
        return None
    return surv_a - surv_post, surv_c - surv_pre


def forced_start_refusals(running, joining, dry_run, silent=()):
    """Why a forced start of a group may not be confirmed (pure): running, the CNs whose mirror
    of the group runs (their fresh typed reports); silent, the CNs that gave no fresh
    report and are neither cut from the lab nor down (their mirror may run unseen); joining, the
    given legs that are joining (never a member); dry_run, the primary's InspectGrp dry run of
    the start (ForcedStartDryRun: its refusal no override passes, and each refusal an override
    passes that the request's overrides did not name: a leg left out may hold acknowledged
    writes the given legs lack, or a given leg is a copy target). Texts; [] = it may."""
    out = []
    if running:
        out.append('its mirror runs on %s: no forced start' % ', '.join(sorted(running)))
    for n, why in sorted(dict(silent).items()):
        out.append('%s gives no fresh report (%s): its mirror may run' % (n, why))
    for lid in joining:
        out.append('leg %s is joining (never a member): not given to a forced start'
                   % names.hex16(lid))
    if dry_run is not None:
        if dry_run.refusal:
            out.append('the dry run refuses it: %s' % dry_run.refusal)
        for x in dry_run.refusal_list:
            if not x.overridden:
                out.append('%s: %s' % (pbconv.enum_name('ForcedStartOverride', x.override),
                                       x.text))
    return out


def held_legs(info, grp, legs=None):
    """[(leg, forced term, forced generation)] of the legs of group grp the lineage rule holds,
    as a primary's typed info (CntlrInfo.held_leg_list) reports them (of legs only, when
    given). Pure."""
    want = None if legs is None else {names.id_of(getattr(x, 'id', x)) for x in legs}
    gid = names.id_of(getattr(grp, 'id', grp))
    return [(h.leg_id, h.forced_term, h.forced_generation) for h in info.held_leg_list
            if h.grp_id == gid and (want is None or h.leg_id in want)]


# the worker's timeline events that can leave the CN's controller of a DN's leg resetting or
# reconnecting (faults.event; each names the node): a kill, a SIGSTOP ('fault'), a cut or a
# listener's removal ('fault'), a restart, a SIGCONT, a delay set (the leg's deadline resets it).
# A start whose fill fails is expected only after one of these on the new leg's DN, earlier in the
# case (last_start). Not an injected error ('inject': the DN answers it with a status, nothing
# resets) nor a delay cleared.
DN_FAULT_EVENTS = ('fault', 'restart', 'cont', 'delay')


def last_start(bs, c0, c1, new_now):
    """A fill started more than once (pure): bs the brackets of one new leg (FillWatch.brackets,
    one per start the watch saw), c0 the mirror's counters when the watch began, c1 now,
    new_now the new leg's bytes_written now. A start fails when its fill does (the leg out
    again with its missed map, or a joining leg's slot dropped), and the agent starts it again
    on a later pass (a re-add, or a remove and an add when the re-add is refused; an add after a
    remove; a replace again after a replace dropped the new leg); the fill that completed is
    measured from its own start, and each start's counts are the counters' change up to the next
    start (sampled right before it). None for a fill started once (the watch's own readings
    serve); else {restarts, starts: [{event, state_pre (the slot right before it), missed_pre,
    copied, compared, equalized}, ...], bytes_new, copied, compared, equalized (the last
    start's)}, None where a reading is missing."""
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


def fill_events(events, mirror, legs):
    """{leg (16 hex digits): [event, ...]} of the CN agent's timeline events (failover
    .timeline_events) right after an RPC that started a fill of a leg of legs in mirror
    (FILL_EVENTS; a lineage wipe whose add comes next pass left out), in their order. Pure."""
    out = {h: [] for h in legs}
    for e in events:
        if e.get('event') not in FILL_EVENTS or e.get('mirror') != mirror or e.get('add'):
            continue
        if e.get('leg') in out:
            out[e['leg']].append(e['event'])
    return out


def answers_of(records, mirror, offset=None):
    """The CN agent's data-bitmap answers of mirror its log records hold ("cn data bitmap"
    with a token): [{'token', 'regions' (how many), 'region_count', 'how', 'mono'}], in order.
    Pure."""
    off = fo.mono_offset() if offset is None else offset
    out = []
    for rec in records:
        if rec.get('msg') != MSG_RESPONDER or rec.get('mirror') != mirror or \
                rec.get('token') is None:
            continue
        out.append({'token': rec.get('token'), 'regions': rec.get('regions'),
                    'region_count': rec.get('region_count'), 'how': rec.get('how'),
                    'mono': fo.log_mono(rec, off)})
    return out


def answered_set(kind, region_count, answer, f3_before, f3_after):
    """The regions an answer gave (pure): a metadata mirror's every region; a data mirror's the
    regions F3 mapped when the lab's reads before and after the fill agree and hold as many as
    the answer counted (the agent's responder answers F3 as it reads it then); None when that
    cannot be told."""
    if answer is None:
        return None
    n = answer.get('regions')
    if kind == model.META:
        return list(range(region_count)) if n == region_count else None
    if f3_before is None or f3_after is None or sorted(f3_before) != sorted(f3_after):
        return None
    return sorted(f3_after) if n == len(f3_after) else None


# -- clients -------------------------------------------------------------------------------------

class QuietClients(flows.Clients):
    """flows.Clients whose reads are not logged (100 ms polls), reset with the others when a
    node's process is killed."""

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
    """{mirror: status (None if missing)} of the pool's mirrors on its primary, as the node lists
    them (a check); {} while the primary does not answer."""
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


def typed_statuses(w, pool):
    """{mirror: status dict (mirror_dict) or None} of the pool's mirrors on its primary as its
    last typed report gives them (goagents.cntlr_info): what the worker decides on; {} without a
    primary or a report."""
    r = w.record
    p = r.pool(pool)
    pr = r.primary(p)
    if pr is None:
        return {}
    info = goagents.cntlr_info(w, p, pr)
    if info is None:
        return {}
    cid = r.cn(pr.cn).id
    out = {}
    for _s, g in r.groups(p):
        mi = info.grp_id_to_mirror_info[g.id] if g.id in info.grp_id_to_mirror_info else None
        out[names.group_mirror(r.cluster, cid, p.id, g.id)] = mirror_dict(mi)
    return out


def leg_bdev(w, pool, leg):
    r = w.record
    p = r.pool(pool)
    return names.leg_bdev(r.cluster, r.cn(r.primary(p).cn).id, p.id, getattr(leg, 'id', leg))


def slot_of(w, pool, leg, sts=None):
    """(the leg's slot or None, its mirror's status) on the primary: sts either shape (default
    the node's listing, statuses())."""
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
    return find_slot(st, leg_bdev(w, p, lid), uuid, lid), st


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
    """Poll the node's listing (100 ms) until the leg's slot is in one of states ('absent': no
    slot); its slot."""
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
    return goagents.cn_order(w, fo.live_cns(w))


def converge(w, allow=None, dns=None, what='converge', watch=True):
    """One round: every live CN's syncups (primaries first: goagents.push_cn), every reachable
    DN's (dns, default every one: goagents.push_dn, each SyncupSide with its pool's fence), the
    primaries' SyncupCntlr again when a side's confirmation changed (3.5: the confirmations
    relayed), then a check round of each live CN (watch: the agents' own fence watch shows in
    their rows). An error row of the syncups fails unless allow(row); {node: rows}, the check
    rounds' rows with problems under '<cn> watch'."""
    r = w.record
    rows = {}
    for n in _cn_order(w):
        rows[n] = goagents.push_cn(w, n)[0]
    changed = False
    for n in (dns if dns is not None else w.dn_names()):
        if goagents.reachable(w, n):
            rs, _n, fence_changed = goagents.push_dn(w, n)
            rows[n] = rs
            changed = changed or fence_changed
    if changed:
        for n in _cn_order(w):
            for p, ct in r.cntlrs_on(n):
                if ct.role == model.PRIMARY:
                    goagents.push_cntlr(w, p, ct, rows[n])
    if watch:
        for n in _cn_order(w):
            try:
                ws = fo.check_round(w, n)
            except (goagents.AgentCallError, TimeoutError, EOFError) as e:
                log('%s: check round of %s: %s', what, n, e)
                continue
            if ws.problems():
                rows[n + ' watch'] = ws
    errs = ['%s: %s %s: %s' % (n, x['object'], x['status'], x['text'])
            for n, rs in rows.items() if not n.endswith(' watch') for x in rs
            if x['status'] == 'error' and not (allow is not None and allow(x))]
    check(not errs, '%s: %s' % (what, '; '.join(errs[:8])))
    return rows


def converge_until(w, pool, pred, timeout, what, allow=None, dns=None, poll=None,
                   every=ROUND_S):
    """Converge rounds (every `every` s) until pred(record, statuses) holds, statuses the pool's
    mirrors as the primary's typed report gives them (typed_statuses: the worker's decision);
    between rounds every 100 ms poll(the node's listing, statuses()) when poll is given (a
    check). The last typed statuses. TestFail naming the legs after timeout."""
    deadline = time.monotonic() + timeout
    t0 = time.monotonic()
    while True:
        converge(w, allow, dns, what)
        t_next = time.monotonic() + every
        while True:
            if poll is not None:
                poll(statuses(w, pool))
            sts = typed_statuses(w, pool)
            if pred(w.record, sts):
                log('%s: done in %.1f s', what, time.monotonic() - t0)
                return sts
            if time.monotonic() >= t_next:
                break
            time.sleep(POLL_S)
        if time.monotonic() >= deadline:
            raise TestFail('%s: not done within %.0f s: %s' % (
                what, timeout, '; '.join('%s: %s' % (m[-20:], describe(st))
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
        return find_slot(st, leg_bdev(w, p, old), old.uuid, old.id) is None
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
            s = find_slot(st, leg_bdev(w, p, lg), lg.uuid, lg.id)
            if s is None or s.get('state') != 'healthy' or s.get('fill'):
                return False
        return True
    return fn


# -- new legs --------------------------------------------------------------------------------------

def new_leg_side(w, pool, group, dn_name, replaces=None, hold=False, prefill=True, wrap=None,
                 stale=False):
    """A joining leg of group on DN dn_name (replaces: a leg of the group; hold), its side made and
    not provisioned (the DN's syncup with provision False: its report is not read into the record),
    wrapped (wrap: 'error' or 'delay', the DN agent's wrap file, read before the side's export),
    prefilled (dnvtest's pattern at blocks 0-1 and the first 16 blocks of every region: the
    controls of the raw compare; it also leaves a head no valid superblock survives, which does
    not matter: the agent's replace passes wipe), stale (another array's superblock planted over
    the prefill: data_leg_replace e), then provisioned (the DN's syncup, its side's report read
    into the record) and exported. (Leg, its prefill seed)."""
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
    flows.sync_dns(w, [dn_name], what='DN converge (%s)' % what)
    check(r.leg(p, lg.id).side.provisioned, '%s: the side is not reported ready' % what)
    faults.event(w, 'new_leg', leg=names.hex16(lg.id), dn=dn_name,
                 replaces=None if replaces is None else names.hex16(getattr(replaces, 'id',
                                                                            replaces)))
    return lg, seed


# -- a fill's watch ------------------------------------------------------------------------------

class FillWatch:
    """A fill: at its start and at done(), the mirror's counters, F3's regions (a data mirror)
    and bytes_written of the new legs' sides; every SAMPLE_S, on the watch's own thread (its own
    clients), a sample of the mirror's status (the new legs' slots, the counters), the
    survivor's and the new legs' bytes_written and, until every new leg started, F3. A fill's
    start (started(): the slot filling where it was not, or healthy where it was out or absent)
    is bracketed by the two samples around it, so that the bytes check of oracle.fill_problems
    counts the survivor's writes from the fill's start and a catch-up is bounded by what the leg
    missed right before its re-add. A fill the agent started again (its fill failed; a
    later pass started it again: last_start) is measured from its last start, and each start's
    counts are kept: the sample before a later start holds the counters and the new leg's bytes;
    done() names the worker's last fault on the new leg's DN before it (dn_fault_before). Each
    start's RPC comes from the CN agent's timeline (fill_events), the data-bitmap answers from its
    log (answers_of). new: the leg(s) that fill (joining, or returning); survivor: a leg kept
    healthy throughout (default: the first other member leg healthy at the start)."""

    def __init__(self, w, pool, group, new, survivor=None, every=SAMPLE_S):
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
            s = find_slot(st, self.bdevs[lg.id], lg.uuid, lg.id)
            self.missed_before[lg.id] = (s or {}).get('missed_regions')
        if survivor is None:
            for lg in model.member_legs(self.g):
                if lg.id in self.bdevs:
                    continue
                s = find_slot(st, leg_bdev(w, self.p, lg), lg.uuid, lg.id)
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
        self.mark = w.agent_mark(self.pc)
        self.t0 = time.monotonic()
        self.f3_0 = self._f3_regions()
        self.io0 = {lg.id: self._bytes(lg.id) for lg in self.new}
        self.t1 = None
        self.modes = []
        self.totals = {}
        self.first_totals = {}
        self.passes = 0
        self.polls = 0
        self.samples = 0
        self.states = {lg.id: [] for lg in self.new}
        self.brackets = {h: [] for h in self.hexes}
        self._prev = None
        self._lock = threading.Lock()
        self._stop = threading.Event()
        self._err = None
        self.every = float(every)
        self._thread = threading.Thread(target=self._run, daemon=True, name='fillwatch')
        self._thread.start()
        w.on_close(lambda: (self.close(), [])[1], 'fill watch of %s: stop' % self.mname[-24:])

    # -- readings (the main thread's: quiet clients) --------------------------------------------

    def _bytes(self, lid, client=None):
        """bytes_written of a watched leg's side on its DN, or None."""
        dname, alias = self.sides[lid]
        if not self.w.alive(dname):
            return None
        try:
            c = client if client is not None else quiet(self.w, dname)
            e = lin.iostat_entry(c.bdev_get_iostat(alias), alias)
            return int(e.get('bytes_written') or 0)
        except Exception as e:  # noqa: BLE001 - a DN down: no bytes
            if client is None:
                log('iostat of %s on %s: %s', alias, dname, lrpc.err_text(e))
            return None

    def _surv_bytes(self, clients=None):
        if self.survivor is None:
            return None
        return self._bytes(self.survivor.id, (clients or {}).get(self.sides[self.survivor.id][0]))

    def _f3_regions(self, client=None):
        """The data mirror's regions F3 maps now (bitmap.member_regions through the concat on
        the primary), sorted; None for the metadata mirror or when F3 cannot be read (no
        concat or store up yet)."""
        if self.kind != model.DATA:
            return None
        r, p = self.w.record, self.p
        try:
            c = client if client is not None else quiet(self.w, self.pc)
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
            if client is None:
                log('F3 of %s: %s', self.mname[-24:], lrpc.err_text(e))
            return None

    # -- the sampler (its own thread and clients) -----------------------------------------------

    def _run(self):
        w = self.w
        c = w.client(self.pc, actor=lrpc.TEST, log_reads=False, timeout=10.0)
        dcs = {}
        for dname, _alias in self.sides.values():
            if dname not in dcs:
                dcs[dname] = w.client(dname, actor=lrpc.TEST, log_reads=False, timeout=10.0)
        try:
            while not self._stop.is_set():
                try:
                    s = self._sample(c, dcs)
                except Exception as e:  # noqa: BLE001 - a sample missed, the next one counts
                    if self._err != str(e):
                        self._err = str(e)
                        log('fill watch of %s: a sample failed: %s', self.mname[-24:],
                            lrpc.err_text(e))
                    s = None
                if s is not None:
                    self.take(s)
                self._stop.wait(self.every)
        finally:
            for x in [c] + list(dcs.values()):
                try:
                    x.close()
                except Exception:  # noqa: BLE001
                    pass

    def _sample(self, c, dcs):
        st = c.get_mirror(self.mname) or {}
        with self._lock:
            want_f3 = any(not self.brackets[h] for h in self.hexes)
        return {'mono': round(time.monotonic(), 6),
                'slots': {lg.id: find_slot(st, self.bdevs[lg.id], lg.uuid, lg.id)
                          for lg in self.new},
                'counters': dict(st.get('counters') or {}),
                'surv': self._surv_bytes(dcs),
                'new': {lg.id: self._bytes(lg.id, dcs.get(self.sides[lg.id][0]))
                        for lg in self.new},
                'f3': self._f3_regions(c) if want_f3 else None}

    def take(self, s):
        """One sample (a dict: mono, slots {leg id: slot or None}, counters, surv, new {leg id:
        bytes}, f3): the legs' states, modes and totals, and a bracket for each leg whose fill
        started since the sample before."""
        with self._lock:
            prev, self._prev = self._prev, s
            self.samples += 1
            for lg in self.new:
                cur = s['slots'].get(lg.id)
                self._note(lg, cur)
                if prev is None:
                    continue
                before = prev['slots'].get(lg.id)
                if not started(before, cur):
                    continue
                h = names.hex16(lg.id)
                f = (cur or {}).get('fill') or {}
                b = {'event': None, 'surv_pre': prev.get('surv'), 'surv_post': s.get('surv'),
                     'pre_mono': prev['mono'], 'post_mono': s['mono'],
                     'ms': round(1000.0 * (s['mono'] - prev['mono']), 1),
                     'missed_pre': (before or {}).get('missed_regions'),
                     'state_pre': (before or {}).get('state'), 'f3_pre': prev.get('f3'),
                     'state_post': (cur or {}).get('state'), 'mode0': f.get('mode'),
                     'total0': f.get('total')}
                if self.brackets[h]:
                    # a later start: the counters and the new leg's bytes of the sample before it
                    b['counters_pre'] = prev.get('counters')
                    b['new_pre'] = (prev.get('new') or {}).get(lg.id)
                    self.first_totals.pop(lg.id, None)
                if f.get('total') is not None:
                    self.first_totals.setdefault(lg.id, f.get('total'))
                self.brackets[h].append(b)

    def _note(self, lg, s):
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

    def poll(self, sts):
        """A reading the caller made (converge_until's poll): counted; the watch takes its own
        samples."""
        if sts.get(self.mname):
            self.polls += 1

    def close(self):
        """Stop the sampler."""
        self._stop.set()
        if self._thread.is_alive() and self._thread is not threading.current_thread():
            self._thread.join(10.0)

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
        recs = w.agent_records(self.pc, self.mark)
        off = fo.mono_offset()
        evs = fill_events(fo.timeline_events(recs, off), self.mname, self.hexes)
        for h, bs in self.brackets.items():
            for i, b in enumerate(bs):
                if b.get('event') is None:
                    b['event'] = evs[h][i] if i < len(evs[h]) else None
        answers = answers_of(recs, self.mname, off)
        rec = answers[-1] if answers else None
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
            per[h] = {'rpcs': max(len(bs), len(evs[h])), 'missed_pre': start.get('missed_pre'),
                      'total0': self.first_totals.get(lg.id), 'bracket_ms': start.get('ms'),
                      'event': start.get('event') or (evs[h][-1] if evs[h] else None)}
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
        answered = answered_set(self.kind, self.region_count, rec, f3_pre, f3_1)
        mb = self.missed_before
        out = {'mirror': self.mname, 'kind': self.kind, 'legs': len(self.new),
               'new': [names.hex16(x.id) for x in self.new],
               'survivor': None if sv is None else names.hex16(sv), 'mode': mode,
               'modes': list(self.modes), 'token': None if rec is None else rec['token'],
               'answered': answered,
               'answer_count': None if rec is None else rec.get('regions'),
               'record': None if rec is None else dict(rec),
               'answers': len(answers),
               'answer_sizes': [a.get('regions') for a in answers],
               'answer_sets': [answered] if answered is not None and len(answers) == 1 else [],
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
               'passes': self.passes, 'polls': self.polls, 'samples': self.samples,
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
            self.mname[-24:], mode, out['answer_count'],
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
    """Fail a leg: hold it first if hold; how: 'rpc' (dnv_mirror_fail_leg, a test tool on the
    primary), 'error_write', 'error_read' (an injection into its error wrapper: the next such
    IO fails), 'delay' (kw write_us), 'kill_dn', 'drop_dn' (its DN cut), 'remove_listener'.
    Polls its slot on the node until out (bound: out_bound_s). {t_fault, t_out, reason,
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
    """Move a leg to dn_name by the mirror's replace: a new joining leg
    replacing it, the rate if given, converge rounds until the new leg is a healthy member and
    the old one gone (its side dropped by its DN, unless dns leaves that DN out of the rounds);
    during(statuses) at every poll while it fills (a fault at the fill's middle; the node's
    listing). (new Leg, FillResult)."""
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
    joins, the old one leaves: one repair whose new leg takes the old one's place; the agent
    adds, then removes), 'remove_add' (the same record change at 3 used slots: the agent
    removes the dead leg first), 'replace' (replaces=leg); 'auto': add_remove below 3 legs,
    remove_add at 3. The record change only: the caller converges (FillWatch first). The new
    Leg (with .prefill_seed)."""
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
    """A joining leg cancelled (leaving: its repair or migration asks the abort): the agent
    fails its fill (the replace drops it, or an add leaves an out non-member it removes);
    converge rounds until it is gone from the record (the primary's report read back)."""
    r = w.record
    p = r.pool(pool)
    lg = leg if isinstance(leg, model.Leg) else r.leg(p, leg)
    remember_group(w, p, lg)
    r.leave_leg(p, lg)
    lid = lg.id

    def gone(rec, _sts):
        return all(x.id != lid for _s, _g, x in rec.legs(rec.pool(p.id)))
    converge_until(w, p, gone, timeout, 'cancel of leg %s' % names.hex16(lid), allow=allow)


_scrub_epochs = {}


def _scrub_epoch(sp, grp):
    """A new request epoch of a group's scrub (unix seconds, above the group's last one)."""
    k = (sp, grp)
    e = max(int(time.time()), _scrub_epochs.get(k, 0) + 1)
    _scrub_epochs[k] = e
    return e


def scrub(w, pool, group, action='start', regions=None, rate=None, timeout=SCRUB_TIMEOUT_S):
    """A scrub of the group's mirror. start: the worker's request (the group's scrub
    request_epoch in the primary's SyncupCntlr, AR16), syncup rounds until the primary's typed
    report of the mirror names that epoch done (MirrorInfo.scrub.done_epoch), the result read
    then (the report lists the mismatched regions of the requested group), the request ended;
    the scrub's dict (scrub_dict: active, done, total, mismatches, regions, done_epoch) with
    epoch and seconds. stop and repair are test tools on the primary (dnv_mirror_scrub, regions,
    rate: the product's scrub reports mismatches and repairs nothing), polled on the node until
    scrub.active is false; the node's scrub status then."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    pc = flows.prim_name(w, p)
    mname, _pc = oracle.mirror_of(w, p, g)
    t0 = time.monotonic()
    if action == 'start':
        relay = goagents.relay_of(w)
        epoch = _scrub_epoch(p.id, g.id)
        relay.set_scrub(p.id, g.id, epoch)
        faults.event(w, 'scrub', pool=p.name, group=names.hex16(g.id), epoch=epoch)
        try:
            info = fo._primary_until(
                w, p, lambda i: g.id in i.grp_id_to_mirror_info and
                i.grp_id_to_mirror_info[g.id].scrub.done_epoch == epoch, timeout,
                'scrub of %s (epoch %d)' % (mname[-24:], epoch))
        finally:
            relay.set_scrub(p.id, g.id, None)
        sc = scrub_dict(info.grp_id_to_mirror_info[g.id].scrub)
        goagents.push_cntlr(w, p, r.primary(p))
        sc.update(epoch=epoch, seconds=round(time.monotonic() - t0, 3))
        log('scrub of %s: %s', mname[-24:], sc)
        return sc
    flows.clients(w)(pc).dnv_mirror_scrub(mname, action, rate_mib_s=rate,
                                          regions=None if regions is None else list(regions))
    c = quiet(w, pc)
    if action == 'stop':
        return (c.get_mirror(mname) or {}).get('scrub')
    seen = {'active': False}

    def over():
        # ended: seen active, then not; or never seen active (a short one between two polls)
        # 2 s after the call
        st = c.get_mirror(mname) or {}
        s = st.get('scrub') or {}
        if s.get('active'):
            seen['active'] = True
            return None
        return st if seen['active'] or time.monotonic() - t0 >= 2.0 else None
    st = common.wait_until(over, timeout, 0.1, 'scrub (%s) of %s to end' % (action, mname))
    sc = dict(st.get('scrub') or {})
    sc['seconds'] = round(time.monotonic() - t0, 3)
    log('scrub %s of %s: %s', action, mname[-24:], sc)
    return sc


def mirror_runs(w, pool, group, timeout=None):
    """The forced start guard's read of group's mirror on every CN of the pool: (running, silent).
    running: the CNs whose fresh typed report (goagents.fresh_cntlr_info: an observation the agent
    made after this call began, never its latest one) shows the mirror running or stopping; silent:
    {CN: why} of those that gave no fresh report, not cut from the lab (w.cut_cns: a partitioned CN
    gets no call, and the new term's fence takes its legs) and with their machine up (World .alive:
    a CN whose dnv_tgt is down runs no mirror)."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    running, silent = [], {}
    for ct in p.cntlrs:
        n = r.cn(ct.cn).name
        if n in (getattr(w, 'cut_cns', None) or ()):
            log('confirm_forced_start: %s is cut from the lab: not read', n)
            continue
        alive = getattr(w, 'alive', None)
        if alive is not None and not alive(n):
            log('confirm_forced_start: %s\'s dnv_tgt is down: no mirror runs there', n)
            continue
        if not goagents.reachable(w, n):
            silent[n] = 'its agent does not run'
            continue
        try:
            info = goagents.fresh_cntlr_info(w, p, ct, **({} if timeout is None
                                                           else {'timeout': timeout}))
        except TimeoutError as e:
            silent[n] = str(e)
            continue
        mi = info.grp_id_to_mirror_info[g.id] if g.id in info.grp_id_to_mirror_info else None
        if mi is not None and pbconv.enum_name('MirrorState', mi.state) in (
                'MIRROR_STATE_RUNNING', 'MIRROR_STATE_STOPPING'):
            running.append(n)
    return running, silent


def confirm_forced_start(w, pool, group, legs, accept_loss=False):
    """The person's confirmation of a forced start, refused (model.RecordError, nothing
    written) when (forced_start_refusals): the group's mirror runs on a CN (each cntlr's
    typed report of a read the agent made after the confirmation began, fresh_cntlr_info; a CN
    cut from the lab gets no call and is fenced by the new term, one whose machine is down runs
    no mirror; any other CN that gives no fresh report refuses it); a given leg is joining; the
    primary's InspectGrp dry run of the start from legs (the first, then the others as extra
    legs; a fresh read of the legs' superblocks) refuses it, or, without accept_loss, names a
    leg left out that may hold acknowledged writes the given legs lack (the override OLDER_LEG;
    with accept_loss passed and sent with the start). Otherwise the overrides kept for the start
    (the group's ForcedStart.override_list), the record's confirmation and a fresh term (the
    primary promoted). The new term; the caller runs the fence round and the converges."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    ids = [names.id_of(getattr(x, 'id', x)) for x in legs]
    if not ids:
        raise model.RecordError('a forced start needs at least one leg')
    running, silent = mirror_runs(w, p, g)
    joining = [lid for lid in ids if r.leg(p, lid).role == model.JOINING]
    overrides = ['older_leg'] if accept_loss else []
    dry = None
    if not running and not silent and not joining:
        dry = goagents.inspect_group(w, p, g, leg=ids[0], extra=ids[1:],
                                     overrides=overrides).dry_run
    probs = forced_start_refusals(running, joining, dry, silent)
    if probs:
        raise model.RecordError('forced start of group %s from %s: %s'
                                % (names.hex16(g.id), [names.hex16(x) for x in ids],
                                   '; '.join(probs)))
    goagents.relay_of(w).set_force_overrides(p.id, g.id, overrides)
    term = r.confirm_forced_start(p, g, ids)
    faults.event(w, 'forced_confirmed', group=names.hex16(g.id), term=term,
                 legs=[names.hex16(x) for x in ids], overrides=overrides)
    log('forced start of group %s from %s confirmed for term %d%s', names.hex16(g.id),
        [names.hex16(x) for x in ids], term, ' (older_leg passed)' if overrides else '')
    return term


def confirm_lineage_wipe(w, pool, group, legs=None, timeout=LINEAGE_HELD_S):
    """The person's confirmation of the wipe of the legs of group the lineage rule holds (of legs
    only, when given): the primary's typed report of its held legs (CntlrInfo.held_leg_list:
    each leg's forced-start record) read by syncup rounds (failover.cntlr_until) until one names
    them (timeout), then the record's confirmation of exactly those records
    (Record.confirm_lineage_wipe), which the next SyncupCntlr carries (Group.lineage_ok_list).
    [(leg, forced term, forced generation)]."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    pr = r.primary(p)
    check(pr is not None, 'pool %s has no primary' % p.name)
    want = None if legs is None else {names.id_of(getattr(x, 'id', x)) for x in legs}

    def named(info):
        got = held_legs(info, g, legs)
        return bool(got) and (want is None or {x[0] for x in got} >= want)
    try:
        info = fo.cntlr_until(w, p, pr, named, timeout, 'legs held by the lineage rule')
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    got = held_legs(info, g, legs)
    r.confirm_lineage_wipe(p, g, got)
    faults.event(w, 'lineage_confirmed', group=names.hex16(g.id),
                 legs=[[names.hex16(a), b, c] for a, b, c in got])
    log('lineage wipe of %s in group %s confirmed', [names.hex16(a) for a, _b, _c in got],
        names.hex16(g.id))
    return got


def takeover_same(w, pool, allow=None, inspect_fn=None):
    """kill -9 of the pool's primary machine, inspect_fn() (between the kill and the promotion:
    nothing writes to a leg), the machine started again, the same cntlr promoted (a new term),
    the fence round, a converge round (unclean starts, dirty load, token 0, the lease wait from
    the receipt of the confirmations of the legs given, ANA), the term served, then the promotion
    checks by the leg operations' rule (failover.promotion_checks, complete=False: the lease wait
    from the timeline and from the RPCs, every attach after its DN's confirmation). {term,
    fault_mono, s, inspect, inspect_s, lease_wait_s, rows, timeline}."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    pr = r.primary(p)
    t0 = faults.kill(w, pc)
    ti = time.monotonic()
    ins = inspect_fn() if inspect_fn is not None else None
    inspect_s = time.monotonic() - ti
    flows.start_cn_again(w, pc)
    faults.event(w, 'restart', node=pc)
    mark = w.agent_mark(pc)
    term = r.promote(p, pr)
    faults.event(w, 'promote', term=term, node=pc, pool=p.name)
    fo._fence(w, p, 'takeover of %s by %s' % (p.name, pc))
    rows = converge(w, allow=allow, what='takeover of %s by %s (term %d)' % (p.name, pc, term))
    fo._served(w, p, pr, term, fo.SERVED_S, 'takeover of %s by %s: term %d served'
               % (p.name, pc, term))
    lw = fo.promotion_checks(w, p, pc, mark, mark, term, complete=False, expect='wait')
    out = {'term': term, 'fault_mono': t0, 's': round(time.monotonic() - t0, 3),
           'inspect': ins, 'inspect_s': round(inspect_s, 3), 'lease_wait_s': lw,
           'rows': {n: flows.problem_rows(x) for n, x in rows.items()},
           'timeline': [e for e in fo.agent_timeline(w, pc, mark)
                        if e['sp'] == names.hex16(p.id)]}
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
    other(cluster, block, seed): a cluster of its volume another write took (data_leg_replace (a)'s
    held write), checked by verify() instead of sampled as never written. verify(): each written
    block reads its seed, every other block of those clusters reads zeros."""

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
    and the aborts of the killed CN's commands; lab/README.md, the SPDK host's ANA transition
    timeout). The kernel host may fail none in any phase. Each phase samples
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
    """{gate: {state, queued, holds}} of the pool's gates on its primary (the node's listing)."""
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
    """The record's leg list follows the mirror (the node's listing): each group's member legs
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
            s = find_slot(st, leg_bdev(w, p, lg), lg.uuid, lg.id)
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
    from . import status as lstatus
    c = quiet(w, dname)
    store = alias.split('/')[0]
    return alias not in lstatus.lvols(c, store)


def timed(fn, *a, **kw):
    """(fn's result, seconds)."""
    t0 = time.monotonic()
    res = fn(*a, **kw)
    return res, round(time.monotonic() - t0, 3)
