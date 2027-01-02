# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The worker's failover steps on the Go agents: the timer rule checked at the start of every
failover case, the budget per fault, the takeover timings and the checks read from them, and
the steps the failover flows (flows_m5.py) compose: a planned handover (HOLD, then FLIP), a
takeover, a cut from the lab, the fence watch's wait, the out legs coming back, a standby added,
hosts, park and levels. The scripted worker speaks only the agents' gRPC (goagents): syncups,
check rounds and typed reads; the checks read the nodes' SPDK and the agents' logs. The pure
parts (timer rule, budgets, timings, the agents' log records, the lease-wait, lease-skip and
attach-after-fence checks, the RPC sequence matcher) are tested in
lab/tests/unit/test_failover.py.

Timers: D the leg deadline (2 s, model.DEADLINE_MS), L the lease (4 s, model.LEASE_MS; both decision
row 140), M the lease margin after the receipt of the last fence confirmation (3 s, the request's
margin_ms: at least D), H the gate's hold-on-error deadline (10 s, at most 19 s), C the gate's age
cap (20 s, fixed), R the deposed teardown's suspend deadline (5 s, RELEASE_DEADLINE_MS), the
planned handover's HOLD (20 s, HOLD_DEADLINE_MS: the gate's longest suspend), the re-stack's 20 s,
T_io the host's IO timeout (Linux nvme_core.io_timeout, 30 s by default, read on the lane). A pool
keeps the lease and the deadline it was made with (its record); the World's --lease-ms and
--deadline-ms give a new pool's. The rule (check_timers, before any process starts; the case fails
if one does not hold):

    D < L;  H <= 19000 ms;  every suspend deadline in [1, 20000] ms;  L + H < T_io;
    C < T_io;  M >= 0.5 s;  M >= D (the lab's choice of margin);
    D + 0.1 s < 11 L / 16;  M >= L / 16 + 0.5 s (decision row 140)

The last two come from the old primary's freeze bound. Its gates fail every IO from its lease's
expiry, one lease after the send of its last successful leg IO, whatever its process does, and
its lease flag is set one lease poll P (L/16) and the poller's lateness later (decision row 141).
An idle leg is probed after L/4, and a hung probe ends by L/4 + P + D + 0.1 s (the deadline
poller), so D + 0.1 s < 11 L / 16 keeps one hung probe inside the lease. The margin covers P,
which the freeze of the old primary's mirrors waits for, on top of the floor for clock rate and
delay.

Budgets (budget()): per fault, the longest time one host command can stay at a target (only that
runs against T_io: a command the host failed over and queued in its multipath head is not timed),
the pause a host should see, and the regression guard a case asserts (None: recorded only). A
planned handover's pause is the HOLD: the old primary's gates queue the hosts' IO while the new
primary is fenced, built and served (its starts are clean, so it opens without the lease wait);
the FLIP then fails the queue with the path status and the hosts retry on the new path. A
takeover's pause is one lease, the margin and the bring-up.

The agents' logs (JSON lines, World.agent_records): the CN agent writes a "cn timeline" record
per timeline event (term, legs_attached, mirrors_started, store_loaded, stripe_created,
gates_attached, lease_skipped, lease_waited, ana_optimized, released, frozen, ...: event, sp_id,
cntlr_id, term and the event's own fields), every agent a "tgt rpc" record per call to its
dnv_tgt (method, params, duration_ms, error; written when the call ends), the DN agent "dn fence
confirmed" (or "dn fence taken as confirmed") once a pool's fence holds on it (sp_id, term,
host_nqn). Their times are the wall clock of the one machine; timeline_events and rpc_records
turn them into the lab's monotonic time (log_mono), so that the checks compare them with the
worker's own events. The fence is the DNs' (the worker's fence round, goagents.fence_round): each
DN's confirmation of the term becomes a fence_confirmed event of the timeline (fence_events: its
time, and whether every DN of the pool had confirmed by then, all), whatever its time against the
new primary's term event.

Timings: the new primary's timeline merged with the worker's (faults.timeline: fault, promote,
released, fence_confirmed, ...); timing() gives each step in seconds after the fault and total_s =
ana_optimized - fault - the inspection between them. Every promotion (promotion_checks, per pool)
checks the lease wait twice, from the timeline (lease_wait_problems: the pool's first
ana_optimized after its term event comes one lease plus the margin after the last confirmation of
the last complete fence pass of the term before it) and from the RPCs (lease_wait_dn_problems: the
first call that set a listener of the pool optimized started one lease plus the margin after the
latest confirmation the DNs' agents recorded for the term); the CN agent counts its wait from its
own receipt of the request that completed the confirmations, which comes after them. And
attach_problems(): every attach of the pool's legs came after its DN's confirmation (a missing
lease wait would pass every case otherwise: on the lane the old primary is dead, fenced and
frozen, or released first).

The wait skipped on evidence (decision row 139; the CN agent's step 13): which of the two rules
holds is read from the new primary's own mirrors (mirror_statuses, skip_expected). When every
mirror of the pool runs under the term with a clean start (dnv_mirror_get's clean_start,
start_evidence) and every DN of the pool confirmed the term before the agent decided (the fence
pass of the decision: the last fence_confirmed before its lease_skipped or lease_waited, all),
the agent opens without the wait: the checks want lease_skipped and no lease_waited, and the
listener optimized no earlier than the last fence confirmation, in the timeline
(lease_skip_problems) and by the RPCs (open_after_fence_problems). Otherwise the wait above holds,
and a lease_skipped is a problem that names the mirrors that were no evidence (lease_problems). A
caller may state which one its promotion must take (expect: 'skip' for a planned handover, 'wait'
for a takeover).

Pause guards (pause_guard_s, pause_problems): the longest a host may pause in a failover part,
the budget's guard (T_io; a kind whose budget has none is guarded as a takeover) plus the time
the case itself holds the failover (an inspection, a held fence, a silence window and
snapshots, a park, a level held), against the kernel host's longest IO and the SPDK host's
longest time without a successful IO (a host failing IO at its ANA transition timeout makes no
progress: its failures do not end the pause).

Steps (each syncs what it changes and fails on a row that is not ok, unless allowed):

  start_world(w, kh)        the CN processes' dup_host_policy (restrict_per_listener: the Go CN
                            agent refuses another), the timer rule, then flows.start_world, the
                            policy read back from every CN
  handover(w, pool, to)     the old primary's term served (row 151, within FenceRoundIntervals
                            x cntlr_interval; past it a takeover instead when the caller asks,
                            else the case fails), promote, the old primary's SyncupCntlr with
                            release HOLD and its typed released (the demotion hold, within the
                            release deadline + 2 s), the fence round, the new primary's converge
                            and its term served (clean starts: no lease wait), the old one's FLIP
                            until its gates hold no base, within what is left of the HOLD's
                            deadline, its writes read from the old agent's log (flip_problems),
                            the DNs'; its promotion checked to have skipped
  takeover(w, pool, to)     kill -9 of the primary's machine (or a fault the caller made), an
                            optional inspection, promote, the fence round (every side of the
                            pool its SyncupSide with the new fence, the confirmations awaited),
                            the new primary's converge with the relayed confirmations and its
                            term served (unclean starts, dirty load, one lease and the margin),
                            the DNs'; its promotion checked to have waited (expect)
  cut(w, cn) / uncut        a CN left out of the lab: no call of the scripted worker reaches it
                            (goagents.reachable); its machine runs on, its agent's own fence
                            watch is the only actor there
  watch(w, cns, until)      the wait for the CN agents' own fence watch: check rounds of the
                            reachable ones, until until() holds (a check of the node's objects)
  legs_back(w, pool)        the out legs re-added by the primary's agent (its leg step; the
                            worker writes nothing to a mirror): syncups and check rounds until
                            every leg of the pool is healthy and no resync runs
  hold_fence / release_fence    a DN whose fence the test holds: the worker sends it nothing
  add_standby, set_hosts, park, set_level   one record change and the converges (a level going
                            down: CNs, then DNs; up: DNs, then CNs, so that the DNs export the
                            legs before the CN attaches them)
"""

import re
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, flows, goagents, model, names, pbconv, world
from . import status as lstatus
from . import hostcheck
from . import rpc as lrpc
from common import TestFail, check, log  # noqa: E402  (mirror/test/harness)

Result = flows.Result

# -- timers ---------------------------------------------------------------------------------------

IO_TIMEOUT_MS = 30000           # Linux nvme_core.io_timeout's default (assumed without the host)
GATE_HOLD_MAX_MS = 19000        # gate DESIGN 1 item 11
GATE_SUSPEND_MAX_MS = 20000     # gate DESIGN 5.1
GATE_AGE_CAP_MS = 20000         # gate DESIGN 5.4, fixed
LEASE_MARGIN_MIN_S = 0.5        # a margin for clock rate and delay (CONTRACTS 5 item 6)
LEASE_MARGIN_S = pbconv.MARGIN_MS / 1000.0     # the request's margin_ms (common.DefaultMarginMs)
RELEASE_DEADLINE_MS = 5000      # the deposed teardown's gate suspend (cnagent releaseDeadlineMs)
HOLD_DEADLINE_MS = 20000        # the planned handover's HOLD (common.MaxGateSuspendMs)
RESTACK_DEADLINE_MS = 20000     # the gates' suspend while a slice is re-stacked in place
UNLOAD_TRIES = 20               # a store unload answered -EBUSY or -ENOMEM, sent again
LEASE_POLLS = 16                # the mirror's lease poller runs every lease / 16 (dnv_lease_poll)
DEADLINE_POLL_MS = 100          # the mirror's deadline poller (DNV_DEADLINE_POLL_US)
PROBE_SHARE = (11, 16)          # a hung probe of an idle leg ends within 11/16 of the lease
KATO_S = 5                      # the kernel host's keep-alive (unconfirmed: read on the lane)
SPDK_HOST_KATO_S = 10           # bdev_nvme's keep-alive in the host process
BRING_UP_S = 3.0                # a bring-up's own time on the lane (attach, starts, load)
PAUSE_GUARD_S = 1.0             # a host that should see no pause: its longest
WORKER_SUSPEND_MS = (10000, 8000)   # the failover cases' suspends (planned_handover c, host_cut)
SERVED_S = 120.0                # a new primary's term served (the lease wait is asynchronous)
FENCE_ROUND_INTERVALS = 5       # common.FenceRoundIntervals
CNTLR_INTERVAL_S = 2            # the default cntlr_interval (common.DefaultHealthCheckInterval)
HANDOVER_SERVED_S = FENCE_ROUND_INTERVALS * CNTLR_INTERVAL_S    # a planned handover's wait for
#                                 the old primary's term served (row 151), then a takeover instead
RELEASED_S = RELEASE_DEADLINE_MS / 1000.0 + 2.0     # the old primary's released after the HOLD
#                                 (the release deadline + 2 s)
DEMOTION_HOLD_S = 3.0           # common.DemotionHoldTimeout: the product's demotion hold of a
#                                 takeover, after which its fence round goes on
HANDOVER_RELEASE_S = 15.0       # common.HandoverReleaseTimeout: the product's wait for a planned
#                                 handover's release, after which its fence round goes on (a
#                                 longer release is logged)
FLIP_LATE_S = 30.0              # a FLIP sent past the HOLD's deadline: its wait, for a clean
#                                 standby only (the handover has failed already)
ROUND_S = 1.0                   # a syncup round of legs_back, wait_resync

FAULT_KINDS = ('handover', 'takeover', 'deposed_fenced', 'deposed_admitted', 'hung', 'park',
               'read_only', 'host_cut', 'level')


def timers_of(lease_ms, deadline_ms, hold_ms, margin_s, suspends_ms=(), io_timeout_ms=None):
    """The timer values of the rule, in ms (margin in s)."""
    return {'lease_ms': int(lease_ms), 'deadline_ms': int(deadline_ms), 'hold_ms': int(hold_ms),
            'lease_margin_s': float(margin_s), 'suspends_ms': sorted(int(x) for x in suspends_ms),
            'age_cap_ms': GATE_AGE_CAP_MS,
            'io_timeout_ms': int(io_timeout_ms if io_timeout_ms is not None else IO_TIMEOUT_MS)}


def timer_problems(t):
    """The timer rules (the module's docstring: the lab's choice of margin among them, and the two
    of decision row 140 from the old primary's freeze bound) that t does not hold."""
    out = []
    if not t['deadline_ms'] < t['lease_ms']:
        out.append('leg deadline %d ms is not below the lease %d ms'
                   % (t['deadline_ms'], t['lease_ms']))
    # decision row 140: an idle leg is probed after a quarter lease, and a hung probe ends by L/4 +
    # P + D + the deadline poller's 0.1 s (P the lease poll, L/16); that must stay below L, or one
    # hung probe outlives the lease: D + 0.1 s < 11 L / 16 (stronger than D < L)
    share = t['lease_ms'] * PROBE_SHARE[0] / float(PROBE_SHARE[1])
    if not t['deadline_ms'] + DEADLINE_POLL_MS < share:
        out.append('leg deadline %d ms + %d ms is not below %d/%d of the lease %d ms (%g ms)'
                   % (t['deadline_ms'], DEADLINE_POLL_MS, PROBE_SHARE[0], PROBE_SHARE[1],
                      t['lease_ms'], share))
    if not 0 < t['hold_ms'] <= GATE_HOLD_MAX_MS:
        out.append('gate hold %d ms outside (0, %d]' % (t['hold_ms'], GATE_HOLD_MAX_MS))
    for s in t['suspends_ms']:
        if not 1 <= s <= GATE_SUSPEND_MAX_MS:
            out.append('a suspend deadline of %d ms outside [1, %d]' % (s, GATE_SUSPEND_MAX_MS))
    if not t['lease_ms'] + t['hold_ms'] < t['io_timeout_ms']:
        out.append('lease + hold %d ms is not below the host IO timeout %d ms'
                   % (t['lease_ms'] + t['hold_ms'], t['io_timeout_ms']))
    if not t['age_cap_ms'] < t['io_timeout_ms']:
        out.append('the gate age cap %d ms is not below the host IO timeout %d ms'
                   % (t['age_cap_ms'], t['io_timeout_ms']))
    if not t['lease_margin_s'] >= LEASE_MARGIN_MIN_S:
        out.append('lease margin %.1f s below %.1f s' % (t['lease_margin_s'], LEASE_MARGIN_MIN_S))
    if not t['lease_margin_s'] * 1000.0 >= t['deadline_ms']:
        out.append('lease margin %.1f s below the leg deadline %d ms'
                   % (t['lease_margin_s'], t['deadline_ms']))
    # decision row 140: the margin covers the old primary's lease poll (P, L/16) on top of the floor
    # for clock rate and delay
    poll_s = t['lease_ms'] / 1000.0 / LEASE_POLLS
    if not t['lease_margin_s'] >= poll_s + LEASE_MARGIN_MIN_S:
        out.append('lease margin %g s below a lease poll %g s + %g s'
                   % (t['lease_margin_s'], poll_s, LEASE_MARGIN_MIN_S))
    return out


def budget(kind, t, stop_s=0.0, park_s=0.0, window_s=0.0):
    """{'at_target_s', 'pause_s', 'guard_s', 'bound'} of a fault (FAULT_KINDS) under timers t:
    the longest time one host command can stay at a target, the host's expected pause, and
    the regression guard on the pause a case asserts (None: recorded only)."""
    L = t['lease_ms'] / 1000.0
    D = t['deadline_ms'] / 1000.0
    H = t['hold_ms'] / 1000.0
    C = t['age_cap_ms'] / 1000.0
    M = t['lease_margin_s']
    T = t['io_timeout_ms'] / 1000.0
    fenced = min(H, L + L / 16.0, C)
    if kind == 'handover':
        # the HOLD queues the hosts' IO at the old primary's gates until the FLIP, at most the
        # gate's longest suspend; no lease wait: the new primary's starts are clean
        return {'at_target_s': HOLD_DEADLINE_MS / 1000.0, 'pause_s': BRING_UP_S, 'guard_s': T,
                'bound': 'the HOLD: the FLIP fails the queue with the path status, at the latest '
                         'the suspend deadline (%d s)' % (HOLD_DEADLINE_MS // 1000)}
    if kind == 'takeover':
        return {'at_target_s': 0.0, 'pause_s': L + M + BRING_UP_S, 'guard_s': T,
                'bound': 'on the lane the RST at once; on hardware keep-alive (%d s)' % KATO_S}
    if kind == 'deposed_fenced':
        return {'at_target_s': fenced, 'pause_s': window_s + BRING_UP_S, 'guard_s': None,
                'bound': 'hold on error or the lease loss, whichever first; the age cap'}
    if kind == 'deposed_admitted':
        return {'at_target_s': 0.0, 'pause_s': L + M + BRING_UP_S, 'guard_s': T,
                'bound': 'the freeze fails new and held IO'}
    if kind == 'hung':
        return {'at_target_s': min(stop_s + fenced, C), 'pause_s': window_s + BRING_UP_S,
                'guard_s': None, 'bound': 'the stop, then as fenced while serving'}
    if kind == 'park':
        return {'at_target_s': 0.0, 'pause_s': park_s, 'guard_s': None,
                'bound': 'listener inaccessible and fail_all: nothing waits at the target'}
    if kind == 'read_only':
        return {'at_target_s': 0.0, 'pause_s': 0.0, 'guard_s': PAUSE_GUARD_S,
                'bound': 'writes fail at once (retried by the host)'}
    if kind == 'host_cut':
        return {'at_target_s': D, 'pause_s': 0.0, 'guard_s': PAUSE_GUARD_S,
                'bound': 'the cut host: its IO in flight; the other host: none'}
    if kind == 'level':
        return {'at_target_s': D, 'pause_s': window_s, 'guard_s': None,
                'bound': 'as a deposed teardown: the release drains'}
    raise ValueError('fault kind %r' % (kind,))


def at_target_problems(t, **kw):
    """The fault kinds whose longest time at a target is not below the host's IO timeout."""
    out = []
    for k in FAULT_KINDS:
        b = budget(k, t, **kw)
        if not b['at_target_s'] * 1000.0 < t['io_timeout_ms']:
            out.append('%s: %.1f s at a target, the host times out at %d ms'
                       % (k, b['at_target_s'], t['io_timeout_ms']))
    return out


# -- the agents' logs (pure) -----------------------------------------------------------------------

MSG_TIMELINE = 'cn timeline'
MSG_DN_FENCE = ('dn fence confirmed', 'dn fence taken as confirmed')
_TIME_RE = re.compile(r'^(\d{4})-(\d\d)-(\d\d)[T ](\d\d):(\d\d):(\d\d)(?:\.(\d+))?'
                      r'(Z|[+-]\d\d:?\d\d)?$')


def log_epoch(text):
    """The Unix time (seconds, float) of a log record's time, RFC 3339 with up to nanoseconds
    (Go's slog), or None if it does not parse."""
    m = _TIME_RE.match(str(text or '').strip())
    if m is None:
        return None
    import calendar
    y, mo, d, h, mi, s, frac, tz = m.groups()
    t = calendar.timegm((int(y), int(mo), int(d), int(h), int(mi), int(s), 0, 0, 0))
    if frac:
        t += int(frac) / float(10 ** len(frac))
    if tz and tz != 'Z':
        sign = -1 if tz[0] == '+' else 1
        hh, mm = int(tz[1:3]), int(tz[-2:])
        t += sign * (hh * 3600 + mm * 60)
    return t


def mono_offset():
    """The wall clock minus the monotonic clock now: a log time minus it is the lab's
    monotonic time (the one machine's clocks)."""
    return time.time() - time.monotonic()


def log_mono(rec, offset=None):
    """The lab's monotonic time of a log record (its time field), or None."""
    t = log_epoch(rec.get('time'))
    if t is None:
        return None
    return round(t - (mono_offset() if offset is None else offset), 6)


def _sp_hex(v):
    """A record's sp_id as 16 hex digits (the CN agent writes it so, the DN agent as a
    number)."""
    if isinstance(v, int):
        return names.hex16(v)
    return str(v or '')


def timeline_events(records, offset=None):
    """The timeline events of a CN agent's log records ("cn timeline"), as the checks read
    them: {'event', 'mono', 'sp' (16 hex digits), 'term', 'cntlr', and the event's own fields},
    by time."""
    off = mono_offset() if offset is None else offset
    out = []
    for rec in records:
        if rec.get('msg') != MSG_TIMELINE or not rec.get('event'):
            continue
        mono = log_mono(rec, off)
        if mono is None:
            continue
        e = {k: v for k, v in rec.items() if k not in ('time', 'level', 'msg', 'sp_id',
                                                       'cntlr_id', 'trace_id')}
        e.update(event=rec['event'], mono=mono, sp=_sp_hex(rec.get('sp_id')),
                 cntlr=rec.get('cntlr_id'), term=rec.get('term'))
        out.append(e)
    return sorted(out, key=lambda e: e['mono'])


def rpc_records(records, offset=None):
    """The calls of an agent's log records ("tgt rpc") as the checks read them: {'method',
    'params', 'mono' (the call's start: its record's time less its duration), 'end',
    'error'}."""
    off = mono_offset() if offset is None else offset
    out = []
    for rec in records:
        if rec.get('msg') != world.MSG_TGT_RPC:
            continue
        end = log_mono(rec, off)
        if end is None:
            continue
        start = end - float(rec.get('duration_ms') or 0) / 1000.0
        out.append({'method': rec.get('method'), 'params': rec.get('params') or {},
                    'mono': round(start, 6), 'end': end, 'error': rec.get('error')})
    return sorted(out, key=lambda x: x['mono'])


def dn_confirm_time(records, sp, term, offset=None):
    """The time (lab monotonic) of the first confirmation of pool sp's fence at term a DN
    agent's log records hold ("dn fence confirmed", or "taken as confirmed"), or None."""
    want = _sp_hex(sp if isinstance(sp, str) else names.id_of(sp))
    off = mono_offset() if offset is None else offset
    best = None
    for rec in records:
        if rec.get('msg') not in MSG_DN_FENCE or _sp_hex(rec.get('sp_id')) != want:
            continue
        if int(rec.get('term') or -1) != int(term):
            continue
        t = log_mono(rec, off)
        if t is not None and (best is None or t < best):
            best = t
    return best


def fence_events(confirms, n_dns, term, sp=None):
    """The fence_confirmed events of the DNs' confirmations of a term (confirms: {DN: mono}):
    one per DN, by time, with last its time and all whether every one of the pool's n_dns DNs
    had confirmed by then; term and sp (16 hex digits) as given."""
    out = []
    for i, (dn, t) in enumerate(sorted(confirms.items(), key=lambda x: x[1])):
        e = {'event': 'fence_confirmed', 'mono': t, 'last': t, 'all': i + 1 >= n_dns,
             'term': term, 'dn': dn}
        if sp is not None:
            e['sp'] = sp
        out.append(e)
    return out


# -- timings and the checks read from them (pure) --------------------------------------------------

def merge_timelines(*timelines):
    """Every event of the timelines, by time."""
    return sorted((e for tl in timelines for e in tl), key=lambda e: e['mono'])


def timing(events, t0, exclude_s=0.0):
    """{'steps': {event: seconds after t0 of its first occurrence at or after t0}, 'total_s':
    ana_optimized - t0 - exclude_s (None if it did not go optimized)}."""
    steps = {}
    for e in sorted(events, key=lambda x: x['mono']):
        if e['mono'] + 1e-6 < t0:
            continue
        steps.setdefault(e['event'], round(e['mono'] - t0, 3))
    ana = steps.get('ana_optimized')
    return {'steps': steps,
            'total_s': None if ana is None else round(ana - exclude_s, 3)}


def _term_events(events, term, sp=None):
    """The events of a new primary's timeline (of pool sp only, when given) from the term event
    of term on (all of them without one), by time, and before them the fence_confirmed events
    of term (the DNs confirm a term before the new primary takes it)."""
    if sp is not None:
        events = [e for e in events if e.get('sp') == sp]
    evs = sorted(events, key=lambda e: e['mono'])
    start = next((i for i, e in enumerate(evs) if e['event'] == 'term'
                  and e.get('term') is not None and int(e['term']) == int(term)), 0)
    pre = [e for e in evs[:start] if e['event'] == 'fence_confirmed'
           and e.get('term') is not None and int(e['term']) == int(term)]
    return pre + evs[start:]


def lease_wait_problems(events, term, lease_ms, margin_s, sp=None, eps=0.002, complete=True):
    """In a new primary's timeline (events: its entries and the fence's; of pool sp only, 16 hex
    digits, when given: a converge that promotes several pools interleaves their events), the
    first ana_optimized after the term event of term must come no earlier than the last
    confirmation of its last complete fence pass before it plus one lease and the margin.
    complete False: the leg operations' rule (a pass that confirmed the legs given to a start
    serves, a DN down or not), the last fence pass of any kind before it."""
    evs = _term_events(events, term, sp)
    ana = next((e for e in evs if e['event'] == 'ana_optimized'), None)
    if ana is None:
        return ['term %d: never went optimized' % term]
    fences = [e for e in evs if e['event'] == 'fence_confirmed'
              and (e.get('all') or not complete) and e['mono'] <= ana['mono']]
    if not fences:
        return ['term %d: optimized without a%s fence pass' % (term,
                                                               ' complete' if complete else '')]
    last = fences[-1].get('last')
    if last is None:
        return ['term %d: the fence pass has no confirmation time' % term]
    want = float(last) + lease_ms / 1000.0 + margin_s
    if ana['mono'] + eps < want:
        return ['term %d: optimized %.3f s after the last fence confirmation, want at least '
                '%.3f s (one lease and the margin)' % (term, ana['mono'] - float(last),
                                                       lease_ms / 1000.0 + margin_s)]
    return []


LEASE_STEP = ('lease_skipped', 'lease_waited')


def decision_pass(evs):
    """Step 13 of a term in a new primary's timeline (evs: _term_events, by time): (i, fence),
    i the index of its decision, the first lease_skipped or lease_waited before the first
    ana_optimized (without either the first ana_optimized, without that len(evs)), and fence
    the pass it was decided in, the last fence_confirmed before i (None: none). A skip needs
    that pass to have confirmed every leg, a wait counts from that pass's latest confirmation,
    so a decision is judged by its own pass, not by an earlier pass of the term."""
    ana = next((i for i, e in enumerate(evs) if e['event'] == 'ana_optimized'), len(evs))
    i = next((i for i, e in enumerate(evs[:ana]) if e['event'] in LEASE_STEP), ana)
    fences = [e for e in evs[:i] if e['event'] == 'fence_confirmed']
    return i, (fences[-1] if fences else None)


def pass_problems(fence):
    """[] when the fence pass of step 13 (decision_pass) confirmed every leg (all), else why
    the pass is no evidence."""
    if fence is None:
        return ['no fence pass before the lease step']
    if not fence.get('all'):
        return ['the fence pass of the lease step did not confirm every leg']
    return []


def start_evidence(mirrors, term):
    """Step 13's evidence for opening a term without the lease wait (decision row 139):
    mirrors, {name: status (dnv_mirror_get) or None} of every group of every slice of the
    pool. (True, []) when each one runs under term and reports clean_start true: its start
    under this term decided clean (the instance before it stopped in order and nothing started
    the mirror again before this term's start). Otherwise (False, why): each mirror that is not
    (missing, not running, at another term, created, started unclean or forced). A pool with
    no mirror is no evidence."""
    why = []
    for name in sorted(mirrors):
        st = mirrors[name]
        if not st:
            why.append('mirror %s not running' % name)
        elif st.get('state') != 'running':
            why.append('mirror %s %s' % (name, st.get('state')))
        elif st.get('term') != term:
            why.append('mirror %s at term %s' % (name, st.get('term')))
        elif st.get('forced'):
            why.append('mirror %s: a forced start' % name)
        elif st.get('clean_start') is not True:
            why.append('mirror %s: clean_start %s (created, or an unclean start)'
                       % (name, st.get('clean_start')))
    if not mirrors:
        why.append('no mirror')
    return not why, why


def skip_expected(events, mirrors, term, sp=None):
    """Whether a promotion of term had to open without the lease wait (step 13, decision row
    139): (True, []) when every mirror of the pool, as the new primary itself reports them
    (mirrors: {name: dnv_mirror_get status or None}), runs under term with a clean start
    (start_evidence) and the fence pass in which the new primary decided (decision_pass over its
    timeline, events, of pool sp when given) confirmed every leg (all). Otherwise (False, why):
    the mirrors that are no evidence, or the pass (pass_problems)."""
    _ok, why = start_evidence(mirrors, term)
    _i, fence = decision_pass(_term_events(events, term, sp))
    why = why + pass_problems(fence)
    return not why, why


def lease_skip_problems(events, term, sp=None, eps=0.002):
    """A promotion that opened without the lease wait (step 13): in the new primary's timeline
    (of pool sp when given), between the term event of term and its first ana_optimized, a
    lease_skipped and no lease_waited; the fence pass the skip was decided in (decision_pass)
    confirmed every leg, and the ana_optimized comes no earlier than that pass's last
    confirmation (the wait's lower bound of one lease and the margin is gone, the fence's is
    not)."""
    evs = _term_events(events, term, sp)
    ana = next((i for i, e in enumerate(evs) if e['event'] == 'ana_optimized'), None)
    if ana is None:
        return ['term %d: never went optimized' % term]
    before = evs[:ana]
    out = []
    if not any(e['event'] == 'lease_skipped' for e in before):
        out.append('term %d: every mirror started clean, but no lease_skipped before the '
                   'listener went optimized' % term)
    waited = [e for e in before if e['event'] == 'lease_waited']
    if waited:
        out.append('term %d: every mirror started clean, but the agent waited one lease '
                   '(lease_waited)' % term)
    _i, fence = decision_pass(evs)
    bad = pass_problems(fence)
    if bad:
        out += ['term %d: %s' % (term, x) for x in bad]
    elif fence.get('last') is None:
        out.append('term %d: the fence pass has no confirmation time' % term)
    elif evs[ana]['mono'] + eps < float(fence['last']):
        out.append('term %d: optimized %.3f s before the last fence confirmation'
                   % (term, float(fence['last']) - evs[ana]['mono']))
    return out


def open_after_fence_problems(confirms, optimized, term, eps=0.002):
    """A promotion that skipped the lease wait, checked from the RPCs: the first call that set
    a listener of the pool optimized (optimized: its mono, None: none) started no earlier than
    the latest confirmation of the term the DNs' agents recorded (confirms: {DN port (str):
    mono})."""
    if optimized is None:
        return ['term %d: no RPC set a listener of the pool optimized' % term]
    if not confirms:
        return ['term %d: no DN recorded a confirmation of the term' % term]
    last = max(confirms.values())
    if optimized + eps < last:
        return ['term %d: the listener set optimized %.3f s before the DNs\' last confirmation '
                '(port %s)' % (term, last - optimized, max(confirms, key=confirms.get))]
    return []


def lease_problems(events, mirrors, term, lease_ms, margin_s, confirms, optimized, sp=None,
                   complete=True, expect=None, eps=0.002):
    """The lease wait of a promotion of term (decision row 139), by what the new primary's mirrors
    report (mirrors: {name: status or None}) and when the DNs confirmed (skip_expected):
    - every mirror started clean, and the fence pass the agent decided in confirmed every leg: the
      listener may go optimized without the lower bound of one lease and the margin, but after the
      last fence confirmation, in the timeline (events) and by the RPCs (confirms, optimized:
      lease_skip_problems, open_after_fence_problems);
    - otherwise the wait's rule holds with the pool's lease and the margin (lease_wait_problems
      with complete, lease_wait_dn_problems), and a lease_skipped event is a problem that names
      the mirrors that are no evidence.
    expect: 'skip' (a planned handover: the promotion must have skipped) or 'wait' (a
    takeover, a deposed or forced promotion: it must not have), or None (either, by the
    mirrors). [] when it holds."""
    ok, why = skip_expected(events, mirrors, term, sp)
    out = []
    if expect == 'skip' and not ok:
        out.append('term %d: the promotion should skip the lease wait, but %s'
                   % (term, '; '.join(why)))
    elif expect == 'wait' and ok:
        out.append('term %d: the promotion should wait one lease, but every mirror started '
                   'clean and the fence pass of the lease step confirmed every leg' % term)
    if ok:
        out += lease_skip_problems(events, term, sp, eps)
        out += open_after_fence_problems(confirms, optimized, term, eps)
        return out
    out += lease_wait_problems(events, term, lease_ms, margin_s, sp=sp, eps=eps,
                               complete=complete)
    out += lease_wait_dn_problems(confirms, optimized, term, lease_ms, margin_s, eps)
    evs = _term_events(events, term, sp)
    if any(e['event'] == 'lease_skipped' for e in evs):
        out.append('term %d: the lease wait was skipped, but %s' % (term, '; '.join(why)))
    return out


def lease_wait_dn_problems(confirms, optimized, term, lease_ms, margin_s, eps=0.002):
    """The lease wait checked from the RPCs. confirms: {DN port (str): mono} of the term's
    confirmations as the DNs' agents recorded them (confirms_by_port); optimized: the mono at
    which the first call that set a listener of the pool optimized started (None: none). It must
    start no earlier than the latest confirmation plus one lease and the margin (a wait counted
    from an earlier confirmation, or from a wrong time, would open early)."""
    if optimized is None:
        return ['term %d: no RPC set a listener of the pool optimized' % term]
    if not confirms:
        return ['term %d: no DN recorded a confirmation of the term' % term]
    last = max(confirms.values())
    if optimized + eps < last + lease_ms / 1000.0 + margin_s:
        return ['term %d: the listener set optimized %.3f s after the DNs\' last confirmation '
                '(port %s), want at least %.3f s (one lease and the margin)'
                % (term, optimized - last, max(confirms, key=confirms.get),
                   lease_ms / 1000.0 + margin_s)]
    return []


def first_optimized(records, nqns):
    """The mono of the first nvmf_subsystem_listener_set_ana_state call (rpc_records) that set a
    listener of one of the subsystems nqns optimized and was not refused, or None."""
    nqns = set(nqns)
    for rec in sorted(records, key=lambda x: x['mono']):
        prm = rec.get('params') or {}
        if (rec.get('method') == 'nvmf_subsystem_listener_set_ana_state'
                and prm.get('ana_state') == 'optimized' and prm.get('nqn') in nqns
                and not rec.get('error')):
            return rec['mono']
    return None


def pool_attaches(records, ctrlrs):
    """The bdev_nvme_attach_controller calls of the leg controllers ctrlrs (names) only: the
    attaches of one pool in a converge that brings up several."""
    ctrlrs = set(ctrlrs)
    return [x for x in records if x.get('method') == 'bdev_nvme_attach_controller'
            and (x.get('params') or {}).get('name') in ctrlrs]


def pause_guard_s(t, kind, own_s=0.0):
    """The guard on a host's pause in a failover part of kind (FAULT_KINDS): the budget's
    guard_s (T_io for a handover, a takeover, a deposed primary still admitted; a kind with
    none, whose pause the case shapes, is guarded as a takeover: T_io) plus own_s, the time the
    case itself holds the failover before its promotion's converge or inside its pause."""
    g = budget(kind, t)['guard_s']
    if g is None:
        g = t['io_timeout_ms'] / 1000.0
    return g + float(own_s)


def pause_problems(res, guard_s, what):
    """Texts of a host check result (HostCheck.end) whose kernel host's longest IO or SPDK
    host's longest time without a successful IO is not below guard_s (missing hosts are not
    judged)."""
    out = []
    lim = guard_s * 1000.0
    k = (res or {}).get('kernel') or {}
    if k.get('max_io_ms') is not None and not k['max_io_ms'] < lim:
        out.append('%s: a kernel host IO took %.0f ms, the guard %.0f ms'
                   % (what, k['max_io_ms'], lim))
    s = (res or {}).get('spdk') or {}
    ok = s.get('max_ok_pause_ms', s.get('max_pause_ms'))
    if ok is not None and not ok < lim:
        out.append('%s: the SPDK host completed no IO successfully for %.0f ms, the guard %.0f ms'
                   % (what, ok, lim))
    return out


def attach_problems(records, confirm_by_port, eps=0.0):
    """Every bdev_nvme_attach_controller call (rpc_records: params.trsvcid, mono at the call's
    start) must start at or after its DN's confirmation ({DN port (str): mono})."""
    out = []
    for rec in records:
        if rec.get('method') != 'bdev_nvme_attach_controller':
            continue
        port = str((rec.get('params') or {}).get('trsvcid'))
        t = confirm_by_port.get(port)
        if t is None:
            out.append('%s: attached through port %s, whose DN confirmed nothing'
                       % ((rec.get('params') or {}).get('name'), port))
        elif rec['mono'] + eps < t:
            out.append('%s: attached %.3f s before its DN (port %s) confirmed the fence'
                       % ((rec.get('params') or {}).get('name'), t - rec['mono'], port))
    return out


def match_sequence(have, pattern):
    """Problems of a method sequence against a pattern [(method, lo, hi)]: each entry matches
    lo to hi consecutive calls of its method, in order; nothing else may come between or
    after. [] = it matches."""
    i = 0
    out = []
    for method, lo, hi in pattern:
        n = 0
        while i < len(have) and have[i] == method and n < hi:
            i += 1
            n += 1
        if n < lo:
            out.append('want %d to %d x %s at call %d, got %d (next: %s)'
                       % (lo, hi, method, i, n, have[i] if i < len(have) else 'the end'))
            return out
    if i < len(have):
        out.append('unexpected calls from call %d: %s' % (i, have[i:i + 6]))
    return out


def teardown_pattern(orderly, gates=1, stores=1, concats=1, mirrors=2, ctrlrs=6, ana_groups=1,
                     freeze=1, gate_steps=None, detach_lo=None, set_mode=(1, 1), stripes=0):
    """The pattern (match_sequence) of a teardown's write calls, as the CN agent makes them: a
    planned handover's HOLD (orderly: the listener kept optimized, each gate suspended with its
    queue (a snapshot barrier's suspend resumed first), the stores unloaded clean, the mirrors
    stopped in order) or the deposed teardown (freeze first, the listener inaccessible, each gate
    in fail_all and suspended with the release's deadline, abandoned unloads, mirror deletes).
    gate_steps: one gate's calls (default as said); detach_lo: fewer detaches allowed
    (controllers bdev_nvme deleted already); stripes: the pool's stripes (a volume over several
    slices), deleted after the gates and before the stores. An unload answered -EBUSY or -ENOMEM
    is sent again (UNLOAD_TRIES calls per store at most)."""
    pat = []
    if not orderly:
        pat.append(('dnv_mirror_freeze', 1, max(1, freeze)))
        pat.append(('nvmf_subsystem_listener_set_ana_state', 0, ana_groups))
        one = gate_steps or [('dnv_gate_set_mode',) + tuple(set_mode), ('dnv_gate_suspend', 1, 1)]
    else:
        one = gate_steps or [('dnv_gate_resume', 0, 1), ('dnv_gate_suspend', 1, 1)]
    for _ in range(gates):
        pat.extend(one)
    if stripes:
        pat.append(('dnv_stripe_delete', stripes, stripes))
    pat += [('bdev_lvol_unload_lvstore', stores, stores * UNLOAD_TRIES),
            ('dnv_concat_delete', concats, concats),
            ('dnv_mirror_stop' if orderly else 'dnv_mirror_delete', mirrors, mirrors),
            ('bdev_nvme_detach_controller', ctrlrs if detach_lo is None else detach_lo, ctrlrs)]
    return pat


GATE_WATCH_EVENT = flows.GATE_WATCH_EVENT   # the CN agent's timeline event of its gate watch
GATE_WATCH_ERROR = 'error'                  # its why for a gate held on an error of its base
MSG_GATE_WATCH_FAILED = 'cn gate watch failed'  # the CN agent's record of a call of its gate
#   watch that failed (gate, why, error): the error starts with WATCH_RESUME_FAILED when the
#   resume itself failed (no event, no memo: the next round sends it again), with
#   WATCH_NOT_LISTED when the gate's listing after an answered resume failed or missed it (the
#   resume is the watch's: its memo and its event follow the record)
WATCH_RESUME_FAILED = 'resume the hold:'
WATCH_NOT_LISTED = 'not listed:'


def watch_failures(records, sp):
    """The gate watch's failure records (MSG_GATE_WATCH_FAILED) of pool sp (16 hex digits) in a
    CN agent's records, in order, each (gate, why, error, early: it comes before the pool's
    first frozen timeline event) (pure)."""
    out = []
    early = True
    for rec in records:
        if (rec.get('msg') == MSG_TIMELINE and rec.get('event') == 'frozen'
                and rec.get('sp_id') == sp):
            early = False
        elif (rec.get('msg') == MSG_GATE_WATCH_FAILED
              and str(rec.get('cntlr') or '').split('-')[2:3] == [sp]):
            out.append((rec.get('gate'), rec.get('why'), str(rec.get('error') or ''), early))
    return out


def deposed_split(calls, events, failed, gates, watch=True):
    """The writes of a primary deposed by a fence, split at its freeze, with what its gate watch
    may send before it (pure). Fenced legs fail the IO up to the gates, which hold it; while the
    pool's lease still reads held, the watch resumes each held gate once (its memo keeps a second
    resume away for the gate hold; a resume that failed sets none and is sent again), and once
    the lease is lost the fence watch freezes and tears down, and the gate watch sends nothing
    more. calls: the node's agent's write calls since a mark, in order, each (method, the params'
    name, answered: no error); events: the pool's timeline events on that node since the mark,
    in order, each (event, gate, why); failed: watch_failures of the node's records since the
    mark; gates: the pool's gate names on the node; watch: whether the watch may act before the
    freeze (False: a primary deposed while every leg still admits it, whose gates hold nothing).
    With watch: before the first dnv_mirror_freeze only dnv_gate_resume, each of a gate of gates,
    none after the gate's answered one; the answered ones exactly the gates of the
    GATE_WATCH_EVENT events (why error) before the pool's frozen event; the failed ones exactly
    the gates of the failure records (why error) of a failed resume; besides those, only a
    failure record of a failed listing (why error), at most one per gate, of a gate whose resume
    was answered; every failure record before the frozen event; no GATE_WATCH_EVENT from it on.
    Without watch: no call before the freeze, no GATE_WATCH_EVENT, no failure record. (problems,
    the methods from the first freeze on, which teardown_pattern(False) matches; every method
    when no freeze came)."""
    meths = [c[0] for c in calls]
    i = meths.index('dnv_mirror_freeze') if 'dnv_mirror_freeze' in meths else 0
    pre = calls[:i]
    k = next((j for j, e in enumerate(events) if e[0] == 'frozen'), len(events))
    seen = [e for e in events[:k] if e[0] == GATE_WATCH_EVENT]
    late = [e for e in events[k:] if e[0] == GATE_WATCH_EVENT]
    out = []
    if not watch:
        if pre:
            out.append('calls before the freeze: %s' % [m for m, _g, _ok in pre])
        if seen or late:
            out.append('%s events: %s' % (GATE_WATCH_EVENT, seen + late))
        if failed:
            out.append('the gate watch\'s failure records: %s' % failed)
        return out, meths[i:]
    other = [m for m, _g, _ok in pre if m != 'dnv_gate_resume']
    if other:
        out.append('calls before the freeze other than the gate watch\'s dnv_gate_resume: %s'
                   % other)
    resumed = [(g, ok) for m, g, ok in pre if m == 'dnv_gate_resume']
    stray = sorted({str(g) for g, _ok in resumed if g not in gates})
    if stray:
        out.append('dnv_gate_resume before the freeze of gates not of the pool: %s' % stray)
    again = sorted({str(g) for j, (g, _ok) in enumerate(resumed)
                    if (g, True) in resumed[:j]})
    if again:
        out.append('a dnv_gate_resume after the gate\'s answered one before the freeze: %s'
                   % again)
    why = [e for e in seen if e[2] != GATE_WATCH_ERROR]
    if why:
        out.append('gate watch events before the freeze for another reason than an error: %s'
                   % why)
    answered = sorted(str(g) for g, ok in resumed if ok)
    if answered != sorted(str(e[1]) for e in seen):
        out.append('the answered dnv_gate_resume before the freeze name %s, the %s events '
                   'before the frozen event %s' % (answered, GATE_WATCH_EVENT,
                                                   sorted(str(e[1]) for e in seen)))

    def kind(f, start):
        return f[3] and f[1] == GATE_WATCH_ERROR and f[2].startswith(start)
    refused = sorted(str(f[0]) for f in failed if kind(f, WATCH_RESUME_FAILED))
    unanswered = sorted(str(g) for g, ok in resumed if not ok)
    if unanswered != refused:
        out.append('the failed dnv_gate_resume before the freeze name %s, the gate watch\'s '
                   'records of a failed resume %s' % (unanswered, refused))
    unlisted = [str(f[0]) for f in failed if kind(f, WATCH_NOT_LISTED)]
    bad = sorted({g for g in unlisted if g not in answered or unlisted.count(g) > 1})
    if bad:
        out.append('the gate watch\'s records of a failed listing name %s, of no answered '
                   'resume before the freeze or more than once' % bad)
    rest = [f for f in failed if not kind(f, WATCH_RESUME_FAILED)
            and not kind(f, WATCH_NOT_LISTED)]
    if rest:
        out.append('the gate watch\'s other failure records: %s' % rest)
    if late:
        out.append('%s events from the frozen event on: %s' % (GATE_WATCH_EVENT, late))
    return out, meths[i:]


def build_order_problems(events, sp, slices, stripes):
    """The order of a promotion's build of pool sp (16 hex digits) over several slices
    (stripe/design/DESIGN.md 13.4), from the timeline events: every slice's store loaded (one
    store_loaded per slice), then the stripes (stripe_created; stripes: the names a gate of the
    pool's namespaces needs, each made), then the gates attached (the first gates_attached of the
    pool). [] if it holds."""
    ev = [e for e in events if e.get('sp') == sp]
    gi = next((i for i, e in enumerate(ev) if e['event'] == 'gates_attached'), None)
    if gi is None:
        if stripes:
            return ['no gates_attached event of pool %s' % sp]
        gi = len(ev)                    # a pool that serves no namespace attaches no gate
    loaded = [i for i, e in enumerate(ev[:gi]) if e['event'] == 'store_loaded']
    made = [(i, e.get('stripe')) for i, e in enumerate(ev[:gi]) if e['event'] == 'stripe_created']
    out = []
    if len(loaded) != slices:
        out.append('%d store_loaded events before the gates attached, want %d (every slice)'
                   % (len(loaded), slices))
    if loaded and made and min(i for i, _n in made) < max(loaded):
        out.append('a stripe made (event %d) before the last store loaded (event %d)'
                   % (min(i for i, _n in made), max(loaded)))
    missing = sorted(set(stripes) - {n for _i, n in made})
    if missing:
        out.append('stripes %s not made before the gates attached' % missing)
    return out


def gates_no_base(info, pool_ns_ids, xfer_ids=()):
    """True if a cntlr's typed info (CntlrInfo) shows every gate of the namespaces
    pool_ns_ids and of the transfers xfer_ids with no base (or no gate): no_base, or suspended
    in mode fail_all (the HOLD closed its base, the FLIP failed its queue by the mode; the
    HOLD's deadline alone ends the state, status.gate_released)."""
    no_base = pbconv.enum_value('GateState', 'GATE_STATE_NO_BASE')
    none = pbconv.enum_value('GateState', 'GATE_STATE_NONE')
    suspended = pbconv.enum_value('GateState', 'GATE_STATE_SUSPENDED')
    fail_all = pbconv.enum_value('GateMode', 'GATE_MODE_FAIL_ALL')
    for m, ids in ((info.ns_id_to_gate_info, pool_ns_ids), (info.xfer_id_to_gate_info, xfer_ids)):
        for i in ids:
            if i not in m or m[i].state in (no_base, none):
                continue
            if m[i].state == suspended and m[i].mode == fail_all:
                continue
            return False
    return True


# -- options --------------------------------------------------------------------------------------

def add_args(ap):
    """The failover cases' options (run_lab.py adds them after world.add_args)."""
    g = ap.add_argument_group('lab M5')
    g.add_argument('--parts', help='a debug run of some parts of a case: a,b,... (the recorded '
                   'run runs them all)')
    g.add_argument('--park-s', type=float,
                   help='park length (default the host IO timeout + 5 s)')
    g.add_argument('--hold-fence-s', type=float, default=15.0,
                   help='takeover (c): how long a fence is held (default %(default)s)')


def opt(w, name, default=None):
    v = getattr(w.args, name, None)
    return default if v is None else v


def parts(w, all_parts):
    """The parts of a case to run (--parts; all by default), in the case's order."""
    want = opt(w, 'parts')
    if not want:
        return list(all_parts)
    sel = [x.strip() for x in str(want).split(',') if x.strip()]
    bad = [x for x in sel if x not in all_parts]
    check(not bad, '--parts %s: the case has parts %s' % (','.join(bad), ','.join(all_parts)))
    log('--parts: only %s of %s (a debug run, not a recorded one)', sel, list(all_parts))
    return [x for x in all_parts if x in sel]


def cn_policy(w):
    """'restrict' (restrict_per_listener) or 'allow' for the CN processes of a failover case
    (world.cn_restrict: --cn-dup-host, else restrict)."""
    return 'restrict' if world.cn_restrict(w.args) else 'allow'


def dup_host_policy(w, name):
    """The dup_host_policy CN process name runs with (framework_get_config), or None (not in
    the config: SPDK's default, allow)."""
    c = w.client(name, actor=lrpc.START)
    try:
        cfg = c.call('framework_get_config', {'name': 'nvmf'}) or []
    finally:
        c.close()
    for e in cfg:
        if isinstance(e, dict) and e.get('method') == 'nvmf_set_config':
            return (e.get('params') or {}).get('dup_host_policy')
    return None


def check_timers(w, kh=None):
    """The timer rule (module docstring) over the World's options, the request's margin, the
    agents' suspends, the failover cases' own suspends and the kernel host's IO timeout (sysfs;
    30 s assumed without a kernel host). Saved to flow.json (timers, host_params); TestFail
    before any process starts if a rule does not hold."""
    hp = hostcheck.host_params() if kh is not None else None
    io_ms = (hp or {}).get('io_timeout_ms') or IO_TIMEOUT_MS
    a = w.args
    t = timers_of(a.lease_ms, a.deadline_ms, a.hold_ms, LEASE_MARGIN_S,
                  (RELEASE_DEADLINE_MS, HOLD_DEADLINE_MS, RESTACK_DEADLINE_MS)
                  + WORKER_SUSPEND_MS, io_ms)
    probs = timer_problems(t) + at_target_problems(t)
    budgets = {k: budget(k, t) for k in FAULT_KINDS}
    w.save_flow(timers=t, budgets=budgets,
                host_params=hp if hp is not None else {'io_timeout_ms': IO_TIMEOUT_MS,
                                                       'assumed': 'no kernel host'})
    check(not probs, 'timer rule: %s' % '; '.join(probs))
    return t


def start_world(w, kh=None):
    """The failover cases' start: the CNs' dup_host_policy (restrict_per_listener: the Go CN
    agent refuses a dnv_tgt with another), the timer rule, the machines, the policy read back
    from each CN. The timers."""
    pol = cn_policy(w)
    check(pol == 'restrict', 'the failover cases run the Go CN agent, which refuses a dnv_tgt '
          'without dup_host_policy restrict_per_listener (--cn-dup-host allow)')
    w.args.cn_restrict = True
    t = check_timers(w, kh)
    flows.start_world(w)
    got = {n: dup_host_policy(w, n) or 'allow' for n in w.cn_names()}
    bad = {n: v for n, v in got.items() if v != 'restrict_per_listener'}
    check(not bad, 'CN dup_host_policy %s, want restrict_per_listener' % bad)
    w.save_flow(cn_dup_host_policy=got)
    return t


# -- the lab's view of the nodes -------------------------------------------------------------

def _cut(w):
    """The nodes the scripted worker sends no call (goagents.reachable reads it): the CNs cut
    from the lab, the DNs whose fence the test holds."""
    s = getattr(w, 'cut_cns', None)
    if s is None:
        s = set()
        w.cut_cns = s
    return s


def live_cns(w):
    """The CNs that get the scripted worker's calls (goagents.reachable: dnv_tgt and the agent
    run, not cut from the lab)."""
    return [n for n in w.cn_names() if goagents.reachable(w, n)]


def cut(w, name, pool=None):
    """CN name is cut from the lab: no call of the scripted worker reaches it (no syncup, no
    check round) until uncut(); its machine runs on, and its agent's own loops (the fence watch,
    the data-bitmap answers) are the only actors there. pool: kept for the callers that name the
    pool the cut is about. The time (a "fault")."""
    _cut(w).add(name)
    log('%s is cut from the lab (no call of the worker reaches it)', name)
    return faults.event(w, 'fault', kind='cut', node=name,
                        pool=None if pool is None else w.record.pool(pool).name)


def uncut(w, name):
    _cut(w).discard(name)
    faults.event(w, 'uncut', node=name)


def hold_fence(w, dns):
    """The fences of DNs dns (names) held by the test: the scripted worker sends them no
    call (goagents.reachable), so their sides never confirm a new term and a new primary attaches
    none of their legs; release_fence lets them go. The time."""
    for n in dns:
        _cut(w).add(n)
    log('the fences of %s are held (no call of the worker reaches them)', sorted(dns))
    return faults.event(w, 'hold_fence', dns=sorted(dns))


def release_fence(w, dns):
    for n in dns:
        _cut(w).discard(n)
    faults.event(w, 'release_fence', dns=sorted(dns))


def sync_cns(w, what='CN converge', allow=None):
    """flows.sync_cns of the live CNs only."""
    return flows.sync_cns(w, live_cns(w), what=what, allow=allow)


def other_cn(w, pool):
    """The CN of the pool's first standby cntlr."""
    r = w.record
    st = r.standbys(pool)
    check(st, 'pool %s has no standby' % r.pool(pool).name)
    return r.cn(st[0].cn).name


def marks(w, nodes=None):
    """{node: the position of its agent's log} (World.agent_mark): the marks promotion_checks,
    agent_writes and flows.rpc_sequences read from."""
    return flows.marks(w, nodes)


def agent_writes(w, node, mark, actor=None):
    """The methods of node's agent's write calls to its dnv_tgt since mark (its log). actor:
    kept for the callers; an agent's calls are all its own."""
    return w.agent_writes_since(node, mark)


def check_round(w, name):
    """One check round of CN name: CheckCntlr of each of its cntlrs (the agent's latest
    observation), each reply read back (goagents.apply_cntlr_reply); the Rows."""
    r = w.record
    relay = goagents.relay_of(w)
    rows = goagents.Rows()
    c = goagents.client_of(w, name)
    for p, ct in r.cntlrs_on(name):
        rep = c.check('CheckCntlr', pbconv.check_cntlr(r, p, ct))
        rows.add_reply(rep, name)
        goagents.apply_cntlr_reply(r, relay, p, ct, rep)
    return rows


def confirms_by_dn(w, pool, term=None):
    """{DN name: the time (lab monotonic) of its first confirmation of the pool's fence at term
    (default the pool's)} of the pool's DNs whose agents recorded one (their logs)."""
    r = w.record
    p = r.pool(pool)
    t = p.term if term is None else int(term)
    off = mono_offset()
    out = {}
    for d in r.dns_of(p):
        got = dn_confirm_time(w.agent_records(d.name), p.id, t, off)
        if got is not None:
            out[d.name] = got
    return out


def confirms_by_port(w, pool, term=None):
    """{DN port (str): the confirmation time} of the pool's term (default the current one) on
    each of its DNs, from the DN agents' logs."""
    r = w.record
    return {str(r.dn(n).port): t for n, t in confirms_by_dn(w, pool, term).items()}


def agent_timeline(w, name, since=0):
    """The timeline events of node name's CN agent from its log mark since (timeline_events)."""
    return timeline_events(w.agent_records(name, since))


def pool_timeline(w, name, since, pool):
    """The timeline events of pool on node name's CN agent from its log mark since."""
    sp = names.hex16(w.record.pool(pool).id)
    return [e for e in agent_timeline(w, name, since) if e.get('sp') == sp]


def agent_rpc_records(w, name, since=0):
    """The calls of node name's agent to its dnv_tgt from its log mark since (rpc_records)."""
    return rpc_records(w.agent_records(name, since))


def mirror_statuses(w, pool, cn_name):
    """{mirror: its status as CN cn_name answers dnv_mirror_get (None: not there)} of every
    group of every slice of the pool: what the new primary itself reports (lease_problems)."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(cn_name)
    out = {}
    for _s, g in r.groups(p):
        m = flows.mirror_name(w, p, g, cn_name)
        out[m] = cl.get_mirror(m)
    return out


def fence_timeline(w, pool, term):
    """The fence_confirmed events of the pool's term (fence_events of the DNs' confirmations)."""
    r = w.record
    p = r.pool(pool)
    return fence_events(confirms_by_dn(w, p, term), len(r.dns_of(p)), term, names.hex16(p.id))


def promotion_checks(w, pool, new, n_timeline, mark, term, complete=True, expect=None):
    """The checks of a promotion of pool to CN new (its agent's timeline from log mark
    n_timeline, its calls from log mark mark: World.agent_mark taken before the promotion): the
    lease wait by lease_problems, which reads the pool's mirrors from the new primary itself
    (mirror_statuses) and the DNs' confirmations from their agents' logs: every mirror started
    clean and every DN confirmed before the decision, the wait skipped (lease_skipped) and the
    listener optimized after the last confirmation; otherwise the wait from the timeline and from
    the RPCs, one lease and the margin, and no lease_skipped. expect: 'skip' (a planned
    handover), 'wait' (a takeover, a deposed or forced promotion) or None (by the mirrors). Then
    the attaches of the pool's legs after their DN's confirmation; each filtered to the pool, so
    that a converge that promotes several pools is checked per pool. complete False: the wait
    judged by the leg operations' rule (lease_wait_problems), for the leg-operation cases'
    promotions (a takeover by the same cntlr, possibly with a DN down; a forced start's fresh
    term). Over several slices the build's order too: every slice's store loaded, then the
    stripes of the pool's namespaces, then the gates attached (build_order_problems). The lease
    wait in seconds (gates attached to the end of step 13: lease_waited, or lease_skipped), or
    None."""
    r = w.record
    p = r.pool(pool)
    sp = names.hex16(p.id)
    off = mono_offset()
    tl = [e for e in timeline_events(w.agent_records(new, n_timeline), off) if e['sp'] == sp]
    recs = rpc_records(w.agent_records(new, mark), off)
    byd = confirms_by_dn(w, p, term)
    confirms = {str(r.dn(n).port): t for n, t in byd.items()}
    events = tl + fence_events(byd, len(r.dns_of(p)), term, sp)
    nqns = [ss.nqn for ss in p.subsystems]
    margin_s = goagents.relay_of(w).margin_ms / 1000.0
    probs = lease_problems(events, mirror_statuses(w, p, new), term, p.lease_ms, margin_s,
                           confirms, first_optimized(recs, nqns), sp=sp, complete=complete,
                           expect=expect)
    cid = r.cn(new).id
    ctrlrs = [names.leg_ctrlr(r.cluster, cid, p.id, lg.id) for _s, _g, lg in r.legs(p)]
    probs += attach_problems(pool_attaches(recs, ctrlrs), confirms)
    if len(p.slices) > 1:
        want = [names.stripe(r.cluster, cid, p.id, ns.td) for _ss, ns in r.namespaces(p)]
        probs += build_order_problems(tl, sp, len(p.slices), want)
    check(not probs, '%s, pool %s term %d: %s' % (new, p.name, term, '; '.join(probs)))
    lw = [e for e in tl if e['event'] in ('gates_attached', 'lease_waited', 'lease_skipped')]
    if len(lw) >= 2 and lw[0]['event'] == 'gates_attached' and lw[-1]['event'] in (
            'lease_waited', 'lease_skipped'):
        return round(lw[-1]['mono'] - lw[0]['mono'], 3)
    return None


# -- failovers ------------------------------------------------------------------------------------

def cntlr_until(w, pool, cntlr, pred, timeout, what, every=ROUND_S):
    """Syncup rounds of the cntlr: its SyncupCntlr (the worker sends a request again while the
    agent's report says it waits), then check rounds for `every` seconds, until pred(its
    CntlrInfo) holds; the CntlrInfo. TimeoutError naming what after timeout."""
    r = w.record
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    deadline = time.monotonic() + timeout
    while True:
        goagents.push_cntlr(w, p, ct)
        left = max(0.0, deadline - time.monotonic())
        try:
            return goagents.wait_cntlr(w, p, ct, pred, min(every, left), what=what)
        except TimeoutError as e:
            if time.monotonic() >= deadline:
                raise TimeoutError('%s: not done within %.0f s (%s)' % (what, timeout, e)) \
                    from None


def _served(w, p, ct, term, timeout, what):
    """The cntlr reports term served (cntlr_until: its lease wait is asynchronous); the seconds
    waited. TestFail after timeout."""
    t0 = time.monotonic()
    try:
        cntlr_until(w, p, ct, lambda i: i.term_served == int(term), timeout, what)
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    return round(time.monotonic() - t0, 3)


def _fence(w, p, what, dns=None):
    """The pool's fence round (goagents.fence_round), recorded in the worker's timeline; its
    FenceRound."""
    faults.event(w, 'fence_begin', term=p.term, pool=p.name)
    fr = goagents.fence_round(w, p, dns=dns)
    faults.event(w, 'fence_confirmed', term=fr.term, pool=p.name, legs=len(fr.confirmed),
                 unconfirmed=[names.hex16(x) for x in fr.unconfirmed])
    log('%s: the fence round of %s at term %d: %d legs confirmed, %d not, %d DN calls failed, '
        '%.1f s', what, p.name, fr.term, len(fr.confirmed), len(fr.unconfirmed), len(fr.failed),
        fr.seconds)
    return fr


def fence_result(fr):
    """The Result's view of a FenceRound."""
    if fr is None:
        return None
    return {'term': fr.term, 'host': fr.host, 'fenced': [names.hex16(x) for x in fr.confirmed],
            'unconfirmed': [names.hex16(x) for x in fr.unconfirmed],
            'failed': {names.hex16(k): v for k, v in fr.failed.items()}, 's': fr.seconds}


def handover(w, pool, to_cn=None, what='handover', after_release=None, allow=None,
             unserved='fail', expect='skip'):
    """A planned handover (decision row 153), each wait by cntlr_until (the request again each
    round, check rounds between): the old primary's term served (row 151), within
    HANDOVER_SERVED_S (past it, unserved 'takeover' takes the pool over instead, without HOLD or
    FLIP: handover_unserved; 'fail' fails the case: a planned handover case wants the handover);
    promote to_cn (default the first standby); the old primary's SyncupCntlr as a standby with
    release HOLD at the new term (its listener kept, its gates queueing, its stack released in
    order) and its typed released, within RELEASED_S of the HOLD (a release past
    the product's wait for it, HANDOVER_RELEASE_S, is logged); after_release() (a check right
    after it); the fence round; the new primary's converge until its term is served (every
    mirror started clean, so no lease wait) and its rows ok (allow()ed); the old primary's FLIP
    until its gates hold no base, within what is left of the HOLD's deadline (HOLD_DEADLINE_MS
    from the HOLD: past it the old gates fail their queues by themselves, so a gate with no base
    proves nothing of the FLIP), and the FLIP's own writes in the old agent's log (flip_problems:
    each gate's queue failed with the path status after the listener went inaccessible, before
    the HOLD's deadline); the DNs'; promotion_checks with expect ('skip': every mirror stopped in
    order by the HOLD; 'wait' where a mirror of the pool carries no_orderly, set by a write
    that failed on every healthy leg, whose instance never writes the orderly-stop flag, mirror
    DESIGN 5.2 step 8 and 10). A release that does not
    end in time does not stop it: the worker goes on (the new starts are then unclean) and then
    fails, naming it. A Result: term, old, new, fault_mono, release_s (HOLD to released),
    release_rows, served_wait_s, fence, timing, total_s, lease_wait_s, settle_s (the FLIP),
    flip_s (the FLIP's bound), rpcs, marks, after_release, rows_new, rows_old, unserved
    (False)."""
    r = w.record
    p = r.pool(pool)
    relay = goagents.relay_of(w)
    old = flows.prim_name(w, p)
    new = to_cn or other_cn(w, p)
    check(old in live_cns(w), '%s: the primary %s gets no call: a planned handover needs it '
          '(a takeover does not)' % (what, old))
    check(unserved in ('fail', 'takeover'), 'handover: unserved %r' % (unserved,))
    check(expect in ('skip', 'wait'), 'handover: expect %r' % (expect,))
    old_ct = r.primary(p)
    new_ct = r.cntlr(p, new)
    m = marks(w)
    nw = len(faults.timeline(w))
    # decision row 151: no handover before the primary serves its term
    t_a1 = time.monotonic()
    try:
        cntlr_until(w, p, old_ct, lambda i: i.term_served == p.term, HANDOVER_SERVED_S,
                    '%s: the primary %s serves term %d' % (what, old, p.term))
    except TimeoutError as e:
        if unserved != 'takeover':
            raise TestFail('%s (3.5: a primary that does not serve its term within %.0f s is '
                           'taken over instead of handed over)' % (e, HANDOVER_SERVED_S)) \
                from None
        return handover_unserved(w, p, new, what, allow, round(time.monotonic() - t_a1, 3))
    served_wait_s = round(time.monotonic() - t_a1, 3)
    t0 = faults.event(w, 'fault', kind='handover', node=old, pool=p.name)
    term = r.promote(p, new_ct)
    faults.event(w, 'promote', term=term, node=new, pool=p.name)
    relay.set_release(p.id, old_ct.id, 'hold')
    t_hold, t_hold_wall = time.monotonic(), time.time()
    rel = goagents.sync_cntlr(w, p, old_ct)
    rel_probs = []
    release_s = None
    try:
        cntlr_until(w, p, old_ct, lambda i: i.released == term,
                    max(0.0, t_hold + RELEASED_S - time.monotonic()),
                    '%s: the release of %s at term %d' % (what, old, term))
        release_s = round(time.monotonic() - t_hold, 3)
        if release_s > RELEASED_S:
            # the HOLD's own call took the time (the agent releases inside its pass)
            rel_probs.append('released %.1f s after the HOLD, past %.0f s (B.4: the release '
                             'deadline + 2 s)' % (release_s, RELEASED_S))
    except TimeoutError as e:
        rel_probs.append('%s (B.4: the release deadline + 2 s from the HOLD)' % e)
    faults.event(w, 'released', node=old, term=term, ok=not rel_probs)
    if release_s is not None and release_s > HANDOVER_RELEASE_S:
        log('%s: the release of %s took %.1f s, past the product\'s wait for a planned '
            'handover\'s release (%.0f s), whose fence round would have gone on before it ended',
            what, old, release_s, HANDOVER_RELEASE_S)
    after = after_release() if after_release is not None else None
    fence = _fence(w, p, what)
    goagents.sync_cn(w, new)
    _served(w, p, new_ct, term, SERVED_S, '%s: the new primary %s serves term %d'
            % (what, new, term))
    rows_new = flows.sync_cns(w, [new], what='%s: %s (primary, term %d)' % (what, new, term),
                              allow=allow)[new]
    # FLIP: the old primary's listener inaccessible, its gates' queues failed with the path
    # status, so that the hosts retry on the new path; all of it before the HOLD's own
    # deadline, which fails the queues by itself (and would leave no path optimized)
    t1 = time.monotonic()
    relay.set_release(p.id, old_ct.id, 'flip')
    ns_ids = [ns.id for _ss, ns in r.namespaces(p)]
    xfers = [ss.id for ss in p.subsystems if ss.transfer is not None]
    flip_s = round(t_hold + HOLD_DEADLINE_MS / 1000.0 - t1, 3)
    flip_probs = []
    seen = {}

    def no_base(i):
        if i.released == term and 'released' not in seen:
            seen['released'] = round(time.monotonic() - t_hold, 3)
        return gates_no_base(i, ns_ids, xfers)
    if flip_s <= 0:
        flip_probs.append('the FLIP of %s was sent %.1f s after the HOLD, past the HOLD\'s '
                          'deadline (%d ms): its gates had failed their queues by themselves'
                          % (old, t1 - t_hold, HOLD_DEADLINE_MS))
    try:
        cntlr_until(w, p, old_ct, no_base, flip_s if flip_s > 0 else FLIP_LATE_S,
                    '%s: the FLIP of %s' % (what, old))
    except TimeoutError as e:
        flip_probs.append('%s (within %.1f s: what was left of the HOLD\'s deadline)'
                          % (e, max(flip_s, 0.0)))
    settle_s = round(time.monotonic() - t1, 3)
    relay.set_release(p.id, old_ct.id, None)
    rows_old = flows.sync_cns(w, [old], what='%s: %s (standby, term %d)' % (what, old, term))[old]
    faults.event(w, 'flipped', node=old, term=term, ok=not flip_probs)
    flip_probs += flip_problems(flip_records(w, old, m[old], p), flip_gates(w, p, old),
                                t_hold_wall + HOLD_DEADLINE_MS / 1000.0)
    flows.sync_dns(w, what='DN converge (%s of %s, term %d)' % (what, p.name, term))
    if rel_probs and 'released' in seen:
        rel_probs.append('released %.1f s after the HOLD' % seen['released'])
    check(not rel_probs, '%s: the release of %s did not end in time (the worker went on): %s'
          % (what, old, '; '.join(rel_probs)))
    check(not flip_probs, '%s: %s' % (what, '; '.join(flip_probs)))
    lease_wait_s = promotion_checks(w, p, new, m[new], m[new], term, expect=expect)
    tm = timing(merge_timelines(pool_timeline(w, new, m[new], p), faults.timeline(w)[nw:]), t0)
    res = Result(pool=p.name, term=term, old=old, new=new, fault_mono=t0,
                 release_s=release_s, release_rows=len(rel),
                 served_wait_s=served_wait_s, fence=fence_result(fence), timing=tm,
                 total_s=tm['total_s'], lease_wait_s=lease_wait_s,
                 rpcs=flows.rpc_sequences(w, m), marks=m, after_release=after,
                 rows_new=flows.problem_rows(rows_new), rows_old=flows.problem_rows(rows_old),
                 settle_s=settle_s, flip_s=flip_s, unserved=False)
    log('%s of %s: %s -> %s, term %d, optimized after %s s (released %.1f s after the HOLD, '
        'lease wait %s s, the FLIP %s s of %s s left of the HOLD)', what, p.name, old, new, term,
        tm['total_s'], release_s, lease_wait_s, settle_s, flip_s)
    return res


def handover_unserved(w, pool, new, what, allow, served_wait_s):
    """Decision row 151's fallback: the old primary did not report its term served within
    HANDOVER_SERVED_S, so the pool is taken over (takeover, kill False: no HOLD, no FLIP; an
    unserved term only deletes its mirrors, row 151, so no orderly stop is lost), and the old
    primary, alive, gets its standby SyncupCntlr (release NONE) and tears down. takeover's
    Result with unserved True, served_wait_s and rows_old."""
    r = w.record
    p = r.pool(pool)
    old = flows.prim_name(w, p)
    log('%s: %s did not report term %d served within %.0f s: a takeover instead (3.5)', what,
        old, p.term, HANDOVER_SERVED_S)
    faults.event(w, 'fault', kind='handover_unserved', node=old, pool=p.name, term=p.term)
    res = takeover(w, p, new, kill=False, allow=allow, expect=None,
                   what='%s (term %d not served: a takeover)' % (what, p.term))
    rows_old = flows.sync_cns(w, [old], what='%s: %s (standby, term %d)'
                              % (what, old, res.term), allow=allow)[old]
    res.update(unserved=True, served_wait_s=served_wait_s,
               rows_old=flows.problem_rows(rows_old))
    return res


def flip_gates(w, pool, cn_name):
    """{gate: (subsystem NQN, ANA group)} of pool's host-facing namespaces on CN cn_name that a
    FLIP fails (every one not parked: a parked gate fails its IO already, its ANA group
    inaccessible; a transfer's gate is left to gates_no_base)."""
    r = w.record
    p = r.pool(pool)
    return {gate_name(w, p, ns, cn_name): (ss.nqn, ns.idx)
            for ss, ns in r.namespaces(p)
            if ss.transfer is None and not getattr(ns, 'parked', False)}


def flip_records(w, cn_name, mark, pool):
    """The calls of CN cn_name's agent to its dnv_tgt (faults.agent_rpcs' form: method, params,
    error, t) logged after its "released" timeline event of pool (from its log mark on; every
    call since the mark when it logged none): the FLIP's and what came after it."""
    sp = names.hex16(w.record.pool(pool).id)
    recs = w.agent_records(cn_name, mark)
    at = next((i for i, rec in enumerate(recs) if rec.get('msg') == faults.MSG_TIMELINE
               and rec.get('event') == 'released' and rec.get('sp_id') == sp), -1)
    out = []
    for rec in recs[at + 1:]:
        if rec.get('msg') != 'tgt rpc':
            continue
        x = {'method': rec.get('method'), 'params': rec.get('params') or {},
             't': faults.record_wall(rec)}
        if rec.get('error'):
            x['error'] = faults.error_of(rec.get('error'))
        out.append(x)
    return out


def flip_problems(recs, gates, deadline_wall):
    """What the FLIP's writes (recs, flip_records') lack (pure): for each gate of gates ({gate:
    (subsystem NQN, ANA group)}), its ANA group set inaccessible
    (nvmf_subsystem_listener_set_ana_state, answered), then the gate's queue failed at once with
    the path status (dnv_gate_set_mode fail_all with ANA_SCT/ANA_SC, answered), both before
    deadline_wall (the HOLD's deadline on the wall clock of the one machine; the record's time
    is the call's answer). A gate whose queue the HOLD's deadline failed has no base at the FLIP
    and gets no such call."""
    out = []
    ana = {}
    for i, x in enumerate(recs):
        prm = x.get('params') or {}
        if x.get('method') == 'nvmf_subsystem_listener_set_ana_state' and not x.get('error') \
                and str(prm.get('ana_state')) == 'inaccessible':
            ana.setdefault((prm.get('nqn'), prm.get('anagrpid')), (i, x.get('t')))
    for gate, (nqn, idx) in sorted(gates.items()):
        fail = next(((i, x) for i, x in enumerate(recs)
                     if x.get('method') == 'dnv_gate_set_mode'
                     and (x.get('params') or {}).get('name') == gate
                     and (x.get('params') or {}).get('mode') == 'fail_all'), None)
        if fail is None:
            out.append('gate %s: no dnv_gate_set_mode fail_all after the release (its queue '
                       'was not failed by the FLIP)' % gate)
            continue
        i, x = fail
        prm = x.get('params') or {}
        if x.get('error'):
            out.append('gate %s: the FLIP\'s fail_all failed: %s'
                       % (gate, x['error'].get('message')))
        if (prm.get('nvme_sct'), prm.get('nvme_sc')) != (flows.ANA_SCT, flows.ANA_SC):
            out.append('gate %s: the FLIP failed its queue with status %s/%s, want the path '
                       'status %d/%d' % (gate, prm.get('nvme_sct'), prm.get('nvme_sc'),
                                         flows.ANA_SCT, flows.ANA_SC))
        a = ana.get((nqn, idx))
        if a is None:
            out.append('gate %s: its ANA group %s/%s was not set inaccessible by the FLIP'
                       % (gate, nqn, idx))
        elif a[0] > i:
            out.append('gate %s: its queue failed before its ANA group went inaccessible'
                       % gate)
        if x.get('t') is not None and x['t'] > deadline_wall:
            out.append('gate %s: the FLIP\'s fail_all answered %.1f s past the HOLD\'s '
                       'deadline' % (gate, x['t'] - deadline_wall))
    return out


def released_gates(w, pool, cn_name):
    """The gates of pool on CN cn_name that are suspended with no base: a release's suspend (the
    fail action) that has not reached its deadline yet (a read of the node)."""
    p = w.record.pool(pool)
    out = []
    for name, g in lstatus.gates(flows.clients(w)(cn_name)).items():
        b = names.parse_bdev(name)
        if b is None or b.cluster != w.c or not b.ids or b.ids[0] != p.id:
            continue
        if g.get('state') == 'suspended' and g.get('base') is None:
            out.append(name)
    return out


def takeover(w, pool, to_cn=None, kill=True, inspect_fn=None, fence_first=True,
             after_fence=None, allow=None, what='takeover', checks=True, expect='wait'):
    """A takeover: kill -9 of the primary's machine (kill False: the caller made the fault and
    recorded it), inspect_fn() between the fault and the promotion (timed apart as inspect_s),
    promote to_cn; with fence_first (RW24) the fence round, then after_fence(its FenceRound),
    then the new primary's converge (the relayed confirmations), its term served (one lease and
    the margin: SERVED_S) and its rows (allow()ed); without, the new primary's converge first
    (no confirmation yet: no leg attached), then the DNs' (each SyncupSide carries the new
    fence), then the new primary's again. Then the DNs'; with checks, promotion_checks with
    expect (default 'wait': the old primary never stopped its mirrors in order, so the new
    primary's starts are unclean and it waits one lease; None judges by the mirrors). A Result:
    term, old, new, timing, total_s (without inspect_s), inspect, fence, rows, rpcs."""
    r = w.record
    p = r.pool(pool)
    old = flows.prim_name(w, p)
    new = to_cn or other_cn(w, p)
    new_ct = r.cntlr(p, new)
    m = marks(w)
    nw = len(faults.timeline(w))
    if kill:
        t0 = faults.kill(w, old)
    else:
        t0 = next((e['mono'] for e in reversed(faults.timeline(w)) if e['event'] == 'fault'),
                  None)
        if t0 is None:
            t0 = faults.event(w, 'fault', kind=what, node=old)
    ins, inspect_s = None, 0.0
    if inspect_fn is not None:
        ti = time.monotonic()
        ins = inspect_fn()
        inspect_s = time.monotonic() - ti
    term = r.promote(p, new_ct)
    faults.event(w, 'promote', term=term, node=new, pool=p.name)
    fence = None
    if fence_first:
        fence = _fence(w, p, what)
        if after_fence is not None:
            after_fence(fence)
        goagents.sync_cn(w, new)
    else:
        goagents.sync_cn(w, new)
        goagents.sync_dns(w)
        goagents.sync_cn(w, new)
    _served(w, p, new_ct, term, SERVED_S, '%s: the new primary %s serves term %d'
            % (what, new, term))
    rows = flows.sync_cns(w, [new], what='%s: %s (primary, term %d)' % (what, new, term),
                          allow=allow)[new]
    flows.sync_dns(w, what='DN converge (%s of %s, term %d)' % (what, p.name, term))
    lease_wait_s = promotion_checks(w, p, new, m[new], m[new], term, expect=expect) if checks \
        else None
    tm = timing(merge_timelines(pool_timeline(w, new, m[new], p), faults.timeline(w)[nw:]), t0,
                inspect_s)
    res = Result(pool=p.name, term=term, old=old, new=new, fault_mono=t0, timing=tm,
                 total_s=tm['total_s'],
                 inspect=ins, inspect_s=round(inspect_s, 3), lease_wait_s=lease_wait_s,
                 fence=fence_result(fence), rows=flows.problem_rows(rows),
                 rpcs=flows.rpc_sequences(w, m), marks=m)
    log('%s of %s: %s -> %s, term %d, optimized %s s after the fault (inspection %.1f s apart)',
        what, p.name, old, new, term, tm['total_s'], inspect_s)
    return res


def come_back(w, name, what='back as a standby'):
    """A killed CN's machine started again and converged (its syncups make it a standby): its
    rows."""
    flows.start_cn_again(w, name)
    faults.event(w, 'restart', node=name)
    uncut(w, name)
    return flows.sync_cns(w, [name], what='%s: %s' % (name, what))[name]


def watch(w, names_, until, every=1.0, bound=120.0):
    """The wait for the CN agents' own fence watch (each agent's 1 s loop deposes a primary
    whose lease is lost, whatever the worker does): every `every` seconds a check round of each
    of names_ the worker reaches (a cut CN gets none: its agent is the only actor there), until
    until() holds (a check that reads the node's objects; TestFail after bound). {cn: the check
    rounds' rows that were not ok}."""
    out = {}
    deadline = time.monotonic() + bound
    while True:
        for n in names_:
            if not goagents.reachable(w, n):
                continue
            try:
                probs = flows.problem_rows(check_round(w, n))
            except (goagents.AgentCallError, TimeoutError, EOFError) as e:
                probs = [{'object': n, 'status': 'error', 'text': str(e)}]
            if probs:
                out.setdefault(n, []).extend(probs)
        if until():
            return out
        check(time.monotonic() < deadline, 'fence watch of %s: not done after %.0f s (%s)'
              % (names_, bound, {k: flows.rows_text(v)[:300] for k, v in out.items()}))
        time.sleep(every)


def pool_objects(w, name, pool):
    """{'ctrlrs', 'mirrors', 'concats', 'stores'} of pool on CN name, as the node lists them: its
    leg controllers, mirrors and concats (names of the CN and the pool) and the pool's slice
    stores on its process."""
    r = w.record
    p = r.pool(pool)
    cid = r.cn(name).id
    cl = flows.clients(w)(name)

    def mine(n, kind):
        b = names.parse_dm(n)
        return b is not None and b.cluster == w.c and b.node == cid and b.kind == kind and \
            b.ids and b.ids[0] == p.id
    out = {'ctrlrs': sorted(n for n in lstatus.nvme_controllers(cl) if mine(n, names.KIND_LEG)),
           'mirrors': sorted(n for n in lstatus.mirrors(cl) if mine(n, names.KIND_GROUP)),
           'concats': sorted(n for n in lstatus.concats(cl) if mine(n, names.KIND_CONCAT))}
    stores = []
    for n in lstatus.lvstores(cl):
        st = names.parse_store(n)
        if st is not None and st.kind == 'slice' and st.cluster == w.c and st.ids and \
                st.ids[0] == p.id:
            stores.append(n)
    out['stores'] = sorted(stores)
    return out


def no_stack(w, name, pool):
    """until() of watch: CN name holds no leg controller, mirror, concat or store of pool (a read
    of the node; a stripe writes nothing of its own: one a gate still held at the deposed
    teardown stays, its members closed, which the CN's next converge tears down before it builds
    anything)."""
    def fn():
        objs = pool_objects(w, name, pool)
        return not any(objs[k] for k in ('ctrlrs', 'mirrors', 'concats', 'stores'))
    return fn


def gates_released(w, name, pool):
    """until() of watch: every gate of pool's namespaces on CN name is no_base (a read of the
    node). A deposed CN's teardown suspends each gate with the fail action and the release's
    deadline (RELEASE_DEADLINE_MS) after its base is gone; the gate releases at that deadline,
    and only then is the teardown over (the pool-sound check wants no_base off the primary)."""
    def fn():
        r = w.record
        p = r.pool(pool)
        gs = lstatus.gates(flows.clients(w)(name))
        return all((gs.get(names.gate_of(r.cluster, r.cn(name).id, p.id, ss, ns)) or {})
                   .get('state') == 'no_base' for ss, ns in r.namespaces(p))
    return fn


def out_legs(w, pool, name=None, state='out'):
    """{mirror: [leg bdev in state out]} on the pool's primary (or CN name), as the node lists
    them; state: another leg state ('filling': the legs the agent re-added)."""
    r = w.record
    p = r.pool(pool)
    pc = name or flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    out = {}
    for _s, g in r.groups(p):
        m = flows.mirror_name(w, p, g, pc)
        st = cl.get_mirror(m) or {}
        out[m] = [lg.get('bdev') for lg in st.get('legs') or ()
                  if lg.get('state') == state and lg.get('bdev')]
    return out


# -- the primary's legs, by its typed reports ---------------------------------------------------

SLOT_OUT = 'MIRROR_SLOT_STATE_OUT'
SLOT_FILLING = 'MIRROR_SLOT_STATE_FILLING'
SLOT_HEALTHY = 'MIRROR_SLOT_STATE_HEALTHY'


def slot_counts(info, grp_ids):
    """{'out': {grp: [leg ids]}, 'filling': {...}, 'other': {...}, 'resync': [grp], 'missing':
    [grp]} of the groups grp_ids in a primary's typed info (CntlrInfo): its slots that name a
    leg by state, the mirrors whose resync runs, the groups with no mirror reported."""
    out = {'out': {}, 'filling': {}, 'other': {}, 'resync': [], 'missing': []}
    for gid in grp_ids:
        if gid not in info.grp_id_to_mirror_info:
            out['missing'].append(gid)
            continue
        mi = info.grp_id_to_mirror_info[gid]
        if mi.resync.active:
            out['resync'].append(gid)
        for s in mi.slot_list:
            if not s.leg_id:
                continue
            st = pbconv.enum_name('MirrorSlotState', s.state)
            key = {SLOT_OUT: 'out', SLOT_FILLING: 'filling'}.get(st)
            if key is None and st != SLOT_HEALTHY:
                key = 'other'
            if key is not None:
                out[key].setdefault(gid, []).append(s.leg_id)
    return out


def legs_settled(info, grp_ids):
    """True if every slot of the groups grp_ids that names a leg is healthy with no fill and
    no resync runs (a primary's typed info)."""
    c = slot_counts(info, grp_ids)
    if c['missing'] or c['resync'] or c['out'] or c['filling'] or c['other']:
        return False
    for gid in grp_ids:
        for s in info.grp_id_to_mirror_info[gid].slot_list:
            if s.leg_id and s.HasField('fill'):
                return False
    return True


def _primary_until(w, pool, pred, timeout, what, every=ROUND_S):
    """cntlr_until of the pool's primary; TestFail after timeout."""
    r = w.record
    p = r.pool(pool)
    pr = r.primary(p)
    check(pr is not None, '%s: pool %s has no primary' % (what, p.name))
    try:
        return cntlr_until(w, p, pr, pred, timeout, what, every)
    except TimeoutError as e:
        raise TestFail(str(e)) from None


def legs_back(w, pool, timeout=flows.REGION_WAIT_S):
    """The pool's out legs back: the primary's agent re-adds an out leg by itself in its leg step
    (the worker writes nothing to a mirror); syncup rounds of the primary until every slot of the
    pool's mirrors that names a leg is healthy with no fill and no resync runs (its typed
    reports; timeout REGION_WAIT_S: a full compare may run). {'out_legs': the legs out at the
    start, 'legs': {mirror: [leg]}, 'filling': the legs filling at the start, 's'}."""
    r = w.record
    p = r.pool(pool)
    pr = r.primary(p)
    check(pr is not None, 'pool %s has no primary' % p.name)
    t0 = time.monotonic()
    gids = [g.id for _s, g in r.groups(p)]
    rep = goagents.get_cntlr_info(w, p, pr)
    c = slot_counts(rep.cntlr_info, gids) if rep.HasField('cntlr_info') else \
        {'out': {}, 'filling': {}}
    pc = r.cn(pr.cn)
    legs = {names.group_mirror(r.cluster, pc.id, p.id, g): [names.hex16(x) for x in ids]
            for g, ids in c['out'].items()}
    _primary_until(w, p, lambda i: legs_settled(i, gids), timeout,
                   'pool %s: the out legs back' % p.name)
    n = sum(len(v) for v in c['out'].values())
    nf = sum(len(v) for v in c['filling'].values())
    if n or nf:
        log('pool %s: %d out legs and %d filling back on %s in %.1f s', p.name, n, nf, pc.name,
            time.monotonic() - t0)
    return {'out_legs': n, 'legs': legs, 'filling': nf, 's': round(time.monotonic() - t0, 3)}


def wait_resync(w, pool, timeout=flows.REGION_WAIT_S):
    """Every mirror of the pool's primary reports no resync (its typed reports); the seconds
    waited."""
    r = w.record
    p = r.pool(pool)
    gids = [g.id for _s, g in r.groups(p)]
    t0 = time.monotonic()

    def done(i):
        return all(g in i.grp_id_to_mirror_info and not i.grp_id_to_mirror_info[g].resync.active
                   for g in gids)
    _primary_until(w, p, done, timeout, 'pool %s: the resync over' % p.name)
    return round(time.monotonic() - t0, 3)


# -- hosts, park, levels, standbys -----------------------------------------------------------------

def add_standby(w, pool, cn_name, allow=None):
    """A standby cntlr of pool on CN cn_name (Record.add_cntlr) and the CNs' converges; the
    cntlr."""
    ct = w.record.add_cntlr(pool, cn_name)
    sync_cns(w, 'CN converge (standby on %s)' % cn_name, allow)
    return ct


def set_hosts(w, pool, ss, hosts, allow=None):
    """The subsystem's host list and the CNs' converges; {cn: rows}."""
    w.record.set_hosts(pool, ss, list(hosts))
    return sync_cns(w, 'CN converge (hosts %s)' % list(hosts), allow)


def park(w, pool, ns, value=True, allow=None):
    """Park (value False: unpark) a namespace and converge the CNs (rows allow()ed); {cn:
    rows}."""
    w.record.set_parked(pool, ns, value)
    return sync_cns(w, 'CN converge (%s)' % ('park' if value else 'unpark'), allow)


def set_level(w, pool, level, allow_cn=None, allow_dn=None):
    """The pool's level and the converges: going down the CNs first (a CN detaches its legs
    before the DNs delete their exports), going up the DNs first (they export the legs before
    the CN attaches them). {'cn': {..}, 'dn': {..}, 's'}."""
    r = w.record
    p = r.pool(pool)
    cur = p.level
    r.set_level(p, level)
    down = model.LEVELS.index(level) > model.LEVELS.index(cur)
    t0 = time.monotonic()
    what = 'level %s -> %s' % (cur, level)
    if down:
        rc = sync_cns(w, 'CN converge (%s)' % what, allow_cn)
        rd = flows.sync_dns(w, what='DN converge (%s)' % what, allow=allow_dn)
    else:
        rd = flows.sync_dns(w, what='DN converge (%s)' % what, allow=allow_dn)
        rc = sync_cns(w, 'CN converge (%s)' % what, allow_cn)
    faults.event(w, 'level', level=level, pool=p.name)
    return {'cn': rc, 'dn': rd, 's': round(time.monotonic() - t0, 3)}


def gate_name(w, pool, ns, cn_name):
    r = w.record
    p = r.pool(pool)
    return names.ns_gate(r.cluster, r.cn(cn_name).id, p.id, getattr(ns, 'id', ns))


def gate_get(w, cn_name, gname):
    return flows.clients(w)(cn_name).get_gate(gname)


def suspend_gate(w, cn_name, gname, deadline_ms, action='resume'):
    """dnv_gate_suspend as a test tool (actor worker: a snapshot barrier's suspend)."""
    return flows.clients(w, lrpc.WORKER)(cn_name).dnv_gate_suspend(gname, deadline_ms, action)


def resume_gate(w, cn_name, gname):
    return flows.clients(w, lrpc.WORKER)(cn_name).dnv_gate_resume(gname)


def gate_ok(gname, status):
    """allow() of a row of gate gname with the given status (a check_rows filter)."""
    return lambda row: row['object'].startswith(gname) and row['status'] == status


def any_of(*fns):
    return lambda row: any(f(row) for f in fns)


def rows_like(status, *needles):
    """allow(): a row of status whose object or text holds every needle."""
    def fn(row):
        s = '%s %s' % (row['object'], row['text'])
        return row['status'] == status and all(n in s for n in needles)
    return fn
