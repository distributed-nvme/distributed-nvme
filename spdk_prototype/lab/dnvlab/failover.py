# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The worker's failover steps: the timer rule checked at the start of every failover case, the
budget per fault, the takeover timings and the checks read from them, and the steps the failover
flows (flows_m5.py) compose: a planned handover, a takeover, a cut from the lab, the fence watch,
the re-add of out legs, a standby added, hosts, park and levels. The pure parts (timer rule,
budgets, timings, the lease-wait, lease-skip and attach-after-fence checks, the RPC sequence
matcher, the held fence) are tested in lab/tests/unit/test_failover.py.

Timers: D the leg deadline (2 s, model.DEADLINE_MS), L the lease (4 s, model.LEASE_MS; both decision
row 140), M the lease margin after the last fence confirmation (3 s, cn.LEASE_MARGIN_S: at least D),
H the gate's hold-on-error deadline (10 s, at most 19 s), C the gate's age cap (20 s, fixed), R the
release's suspend deadline (5 s, cn.RELEASE_DEADLINE_MS), the re-stack's 20 s, T_io the host's IO
timeout (Linux nvme_core.io_timeout, 30 s by default, read on the lane). A pool keeps the lease and
the deadline it was made with (its record); the World's --lease-ms and --deadline-ms give a new
pool's. The rule (check_timers, before any process starts; the case fails if one does not hold):

    D < L;  H <= 19000 ms;  every suspend deadline in [1, 20000] ms;  L + H < T_io;
    C < T_io;  M >= 0.5 s;  M >= D (the lab's choice of margin);
    D + 0.1 s < 11 L / 16;  M >= L / 16 + 0.5 s (decision row 140)

The last two come from the old primary's freeze bound. Its lease flag is set no later than one
lease, one lease poll P (L/16) and the poller's lateness after its last leg completion. An idle
leg is probed after L/4, and a hung probe ends by L/4 + P + D + 0.1 s (the deadline poller), so
D + 0.1 s < 11 L / 16 keeps one hung probe inside the lease. The margin covers P on top of the
floor for clock rate and delay; what is left of it is the stall of the old primary that the
wait tolerates (M - P).

Budgets (budget()): per fault, the longest time one host command can stay at a target (only that
runs against T_io: a command the host failed over and queued in its multipath head is not timed),
the pause a host should see, and the regression guard a case asserts (None: recorded only). A
planned handover's pause is the bring-up alone: its new primary's starts are clean and it opens
without the lease wait (cn.py step 13); a takeover's is one lease, the margin and the bring-up.

Timings: the new primary's timeline (cn.CnAgent.timeline) merged with the worker's (faults.timeline:
fault, promote, fence_begin, ...); timing() gives each step in seconds after the fault and total_s =
ana_optimized - fault - the inspection between them. Every promotion (promotion_checks, per pool)
checks the lease wait twice, from the agent's timeline (lease_wait_problems: the pool's first
ana_optimized after its term event comes after a complete fence pass and one lease plus the margin
after that pass's last confirmation) and independently of the agent's own bookkeeping
(lease_wait_dn_problems: the first RPC that set a listener of the pool optimized started one lease
plus the margin after the latest confirmation the DNs' agents recorded for the term), and
attach_problems() that every attach of the pool's legs came after its DN's confirmation (a missing
lease wait would pass every case otherwise: on the lane the old primary is dead, fenced and frozen,
or released first).

The wait skipped on evidence (decision row 139; cn.py step 13): which of the two rules holds is read
from the new primary's own mirrors, not from its agent (mirror_statuses, skip_expected). When every
mirror of the pool runs under the term with a clean start (dnv_mirror_get's clean_start,
cn.start_evidence) and the fence pass the agent decided step 13 in confirmed every leg
(decision_pass: the last fence pass before its lease_skipped or lease_waited), the agent opens
without the wait: the checks want lease_skipped and no lease_waited, and the listener optimized no
earlier than the last fence confirmation, in the timeline (lease_skip_problems) and by the DNs' own
confirmations (open_after_fence_problems). Otherwise the wait above holds, and a lease_skipped is a
problem that names the mirrors that were no evidence (lease_problems). A caller may state which one
its promotion must take (expect: 'skip' for a planned handover, 'wait' for a takeover).

Pause guards (pause_guard_s, pause_problems): the longest a host may pause in a failover part,
the budget's guard (T_io; a kind whose budget has none is guarded as a takeover) plus the time
the case itself holds the failover (an inspection, a held fence, a silence window and
snapshots, a park, a level held), against the kernel host's longest IO and the SPDK host's
longest time without a successful IO (a host failing IO at its ANA transition timeout makes no
progress: its failures do not end the pause).

Steps (each syncs what it changes and fails on a row that is not ok, unless allowed):

  start_world(w, kh)        the CN processes' dup_host_policy (world.cn_restrict:
                            restrict_per_listener, as in every case; --cn-dup-host allow for an
                            evidence run), the timer rule, then flows.start_world, the policy
                            read back from every CN
  handover(w, pool, to)     the old primary's release(), promote, the new primary's converge
                            (fence, attach, clean starts, clean load, no lease wait: the clean
                            starts are the evidence, optimized), the old one's (standby), the
                            DNs'; its promotion checked to have skipped the wait
  takeover(w, pool, to)     kill -9 of the primary (or a fault the caller made), an optional
                            inspection, promote, an optional fence by the worker first (and a
                            step after it: a DN restart), the new primary's converge (unclean
                            starts, dirty load, one lease and the margin), the DNs'; its
                            promotion checked to have waited (expect)
  cut(w, cn) / uncut        a CN left out of the lab: its responders stopped, no syncup, no
                            converge (live_cns() and sync_cns() leave it out)
  watch(w, cns, until)      the CN agents' fence watch (check()) every second until until()
  readd_out_legs(w, pool)   dnv_mirror_readd_leg of every out leg on the primary (actor
                            worker), waits for healthy and the resync's end; a converge re-adds
                            the out legs itself, so the legs found filling are waited for too
  add_standby, set_hosts, park, set_level   one record change and the converges (a level going
                            down: CNs, then DNs; up: DNs, then CNs, so that the DNs export the
                            legs before the CN attaches them)
"""

import errno
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import cn, dn, faults, flows, model, names, world
from . import status as lstatus
from . import hostcheck
from . import rpc as lrpc
import common  # noqa: E402  (mirror/test/harness)
from common import check, log  # noqa: E402

Result = flows.Result

# -- timers ---------------------------------------------------------------------------------------

IO_TIMEOUT_MS = 30000           # Linux nvme_core.io_timeout's default (assumed without the host)
GATE_HOLD_MAX_MS = 19000        # gate DESIGN 1 item 11
GATE_SUSPEND_MAX_MS = 20000     # gate DESIGN 5.1
GATE_AGE_CAP_MS = 20000         # gate DESIGN 5.4, fixed
LEASE_MARGIN_MIN_S = 0.5        # a margin for clock rate and delay (CONTRACTS 5 item 6)
LEASE_POLLS = 16                # the mirror's lease poller runs every lease / 16 (dnv_lease_poll)
DEADLINE_POLL_MS = 100          # the mirror's deadline poller (DNV_DEADLINE_POLL_US)
PROBE_SHARE = (11, 16)          # a hung probe of an idle leg ends within 11/16 of the lease
KATO_S = 5                      # the kernel host's keep-alive (unconfirmed: read on the lane)
SPDK_HOST_KATO_S = 10           # bdev_nvme's keep-alive in the host process
BRING_UP_S = 3.0                # a bring-up's own time on the lane (attach, starts, load)
PAUSE_GUARD_S = 1.0             # a host that should see no pause: its longest
WORKER_SUSPEND_MS = (10000, 8000)   # the failover cases' suspends (planned_handover c, host_cut)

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
        # no lease wait: the new primary's starts are clean (cn.py step 13)
        return {'at_target_s': D, 'pause_s': BRING_UP_S, 'guard_s': T,
                'bound': 'the drain of the IO at the base: the leg deadline; R bounds the RPC'}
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
                'bound': 'as a handover: the release drains'}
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


def lease_wait_problems(events, term, lease_ms, margin_s, sp=None, eps=0.002, complete=True):
    """In a new primary's timeline (events: its entries; of pool sp only, 16 hex digits, when
    given: a converge that promotes several pools interleaves their events), the first
    ana_optimized after the term event of term must come no earlier than the last confirmation of
    its last complete fence pass before it plus one lease and the margin. complete False: the leg
    operations' rule (a pass that confirmed the legs given to a start serves, a DN down or not),
    the last fence pass of any kind before it."""
    if sp is not None:
        events = [e for e in events if e.get('sp') == sp]
    evs = sorted(events, key=lambda e: e['mono'])
    start = next((i for i, e in enumerate(evs) if e['event'] == 'term'
                  and int(e.get('term', -1)) == int(term)), 0)
    ana = next((e for e in evs[start:] if e['event'] == 'ana_optimized'), None)
    if ana is None:
        return ['term %d: never went optimized' % term]
    fences = [e for e in evs[start:] if e['event'] == 'fence_confirmed'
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


def _term_events(events, term, sp=None):
    """The events of a new primary's timeline (of pool sp only, when given) from the term event
    of term on (all of them without one), by time."""
    if sp is not None:
        events = [e for e in events if e.get('sp') == sp]
    evs = sorted(events, key=lambda e: e['mono'])
    start = next((i for i, e in enumerate(evs) if e['event'] == 'term'
                  and int(e.get('term', -1)) == int(term)), 0)
    return evs[start:]


LEASE_STEP = ('lease_skipped', 'lease_waited')


def decision_pass(evs):
    """Step 13 of a term in a new primary's timeline (evs: _term_events, by time): (i, fence),
    i the index of its decision, the first lease_skipped or lease_waited before the first
    ana_optimized (without either the first ana_optimized, without that len(evs)), and fence
    the pass it was decided in, the last fence_confirmed before i (None: none). The agent
    decides per pass (cn.py step 13: a skip needs that pass to have confirmed every leg, a wait
    counts from that pass's latest confirmation), so a decision is judged by its own pass, not
    by an earlier pass of the term. A pass in which no leg confirmed emits no fence_confirmed
    (cn.py, the timeline) and decides nothing: a skip needs every leg confirmed, a wait a
    confirmation to count from. The last fence_confirmed before the decision, the last pass
    with at least one confirmation, is therefore the decision's own pass."""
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


def skip_expected(events, mirrors, term, sp=None):
    """Whether a promotion of term had to open without the lease wait (cn.py step 13, decision row
    139): (True, []) when every mirror of the pool, as the new primary itself reports them
    (mirrors: {name: dnv_mirror_get status or None}), runs under term with a clean start
    (cn.start_evidence) and the fence pass in which the new primary's agent decided (decision_pass
    over its timeline, events, of pool sp when given: the last fence_confirmed after the term event
    and before its lease_skipped or lease_waited, or before its first ana_optimized without either)
    confirmed every leg (all). An earlier complete pass of the term does not count: the agent
    decides by the pass it is in. Otherwise (False, why): the mirrors that are no evidence, or the
    pass (pass_problems)."""
    ok, why = cn.start_evidence(mirrors, term)
    _i, fence = decision_pass(_term_events(events, term, sp))
    why = why + pass_problems(fence)
    return not why, why


def lease_skip_problems(events, term, sp=None, eps=0.002):
    """A promotion that opened without the lease wait (cn.py step 13): in the new primary's
    timeline (of pool sp when given), between the term event of term and its first
    ana_optimized, a lease_skipped and no lease_waited; the fence pass the skip was decided in
    (decision_pass) confirmed every leg, and the ana_optimized comes no earlier than that
    pass's last confirmation (the wait's lower bound of one lease and the margin is gone, the
    fence's is not)."""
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
    """A promotion that skipped the lease wait, checked from outside the agent: the first RPC
    that set a listener of the pool optimized (optimized: its mono, None: none) started no
    earlier than the latest confirmation of the term the DNs' agents recorded (confirms: {DN
    port (str): mono})."""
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
    report (mirrors: {name: status or None}), not by the agent's bookkeeping (skip_expected):
    - every mirror started clean, and the fence pass the agent decided in confirmed every leg: the
      listener may go optimized without the lower bound of one lease and the margin, but after the
      last fence confirmation, in the agent's timeline (events) and by the DNs' own confirmations
      (confirms, optimized: lease_skip_problems, open_after_fence_problems);
    - otherwise the wait's rule holds with the pool's lease and the agent's margin
      (lease_wait_problems with complete, lease_wait_dn_problems), and a lease_skipped event is
      a problem that names the mirrors that are no evidence.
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
    """The lease wait checked from outside the agent. confirms: {DN port (str): mono} of the term's
    confirmations as the DNs' agents recorded them (confirms_by_port); optimized: the mono at which
    the first RPC record that set a listener of the pool optimized started (None: none). It must
    start no earlier than the latest confirmation plus one lease and the margin (a wait counted
    from an earlier confirmation, or from the agent's own wrong time, would open early)."""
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
    """The mono of the first nvmf_subsystem_listener_set_ana_state record (RpcLog records) that
    set a listener of one of the subsystems nqns optimized and was not refused, or None."""
    nqns = set(nqns)
    for rec in sorted(records, key=lambda x: x['mono']):
        prm = rec.get('params') or {}
        if (rec.get('method') == 'nvmf_subsystem_listener_set_ana_state'
                and prm.get('ana_state') == 'optimized' and prm.get('nqn') in nqns
                and not rec.get('error')):
            return rec['mono']
    return None


def pool_attaches(records, ctrlrs):
    """The bdev_nvme_attach_controller records of the leg controllers ctrlrs (names) only: the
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
    """Every bdev_nvme_attach_controller record (RpcLog records: params.trsvcid, mono at the
    call's start) must start at or after its DN's confirmation ({DN port (str): mono})."""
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
    """The pattern (match_sequence) of a teardown's write RPCs: a planned release (orderly:
    listener, gates, clean unload, concat, mirror stops, detaches) or the deposed teardown
    (freeze first, abandoned unload, mirror deletes). gate_steps: one gate's calls (default
    set_mode then suspend); detach_lo: fewer detaches allowed (controllers bdev_nvme deleted
    already); stripes: the pool's stripes (a volume over several slices), deleted after the
    gates and before the stores. An unload answered -EBUSY or -ENOMEM is sent again
    (cn.UNLOAD_TRIES calls per store at most; flows_m5.unload_retry_problems checks the
    answers)."""
    pat = []
    if not orderly:
        pat.append(('dnv_mirror_freeze', 1, max(1, freeze)))
    pat.append(('nvmf_subsystem_listener_set_ana_state', 0 if not orderly else ana_groups,
                ana_groups))
    one = gate_steps or [('dnv_gate_set_mode',) + tuple(set_mode), ('dnv_gate_suspend', 1, 1)]
    for _ in range(gates):
        pat.extend(one)
    if stripes:
        pat.append(('dnv_stripe_delete', stripes, stripes))
    pat += [('bdev_lvol_unload_lvstore', stores, stores * cn.UNLOAD_TRIES),
            ('dnv_concat_delete', concats, concats),
            ('dnv_mirror_stop' if orderly else 'dnv_mirror_delete', mirrors, mirrors),
            ('bdev_nvme_detach_controller', ctrlrs if detach_lo is None else detach_lo, ctrlrs)]
    return pat


def build_order_problems(events, sp, slices, stripes):
    """The order of a promotion's build of pool sp (16 hex digits) over several slices
    (stripe/design/DESIGN.md 13.4), from the agent's timeline events: every slice's store loaded
    (one store_loaded per slice), then the stripes (stripe_created; stripes: the names a gate of the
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


def held_fence(fn, dn_ids, reason='held'):
    """The CN agent's fence hook fn, refusing every fence of the DNs dn_ids (ids, or 16 hex
    digits as the agent passes them) with dn.FenceError(reason): a fence held at a DN (P-63).
    The hook it wraps is .inner."""
    held = {names.id_of(x) for x in dn_ids}

    def wrapped(dn_node, leg, term, new_host_nqn, old_host_nqn=None, **kw):
        key = getattr(dn_node, 'dn', dn_node)
        if names.id_of(key) in held:
            _c, sp, _ct = dn.pool_of_host(new_host_nqn)
            raise dn.FenceError('dn %s' % names.hex16(names.id_of(key)), sp, term, new_host_nqn,
                                reason, 'the fence is held by the test (P-63)')
        return fn(dn_node, leg, term, new_host_nqn, old_host_nqn, **kw)
    wrapped.inner = fn
    return wrapped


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
    """The timer rule (module docstring) over the World's options, the CN agent's margin and
    deadlines, the failover cases' own suspends and the kernel host's IO timeout (sysfs; 30 s
    assumed without a kernel host). Saved to flow.json (timers, host_params); TestFail before
    any process starts if a rule does not hold."""
    hp = hostcheck.host_params() if kh is not None else None
    io_ms = (hp or {}).get('io_timeout_ms') or IO_TIMEOUT_MS
    a = w.args
    t = timers_of(a.lease_ms, a.deadline_ms, a.hold_ms, cn.LEASE_MARGIN_S,
                  (cn.RELEASE_DEADLINE_MS, cn.RESTACK_DEADLINE_MS) + WORKER_SUSPEND_MS, io_ms)
    probs = timer_problems(t) + at_target_problems(t)
    budgets = {k: budget(k, t) for k in FAULT_KINDS}
    w.save_flow(timers=t, budgets=budgets,
                host_params=hp if hp is not None else {'io_timeout_ms': IO_TIMEOUT_MS,
                                                       'assumed': 'no kernel host'})
    check(not probs, 'timer rule: %s' % '; '.join(probs))
    return t


def start_world(w, kh=None):
    """The failover cases' start: the CNs' dup_host_policy, the timer rule, the processes, the
    policy read back from each CN. The timers."""
    pol = cn_policy(w)
    w.args.cn_restrict = pol == 'restrict'
    t = check_timers(w, kh)
    flows.start_world(w)
    got = {n: dup_host_policy(w, n) or 'allow' for n in w.cn_names()}
    want = 'restrict_per_listener' if pol == 'restrict' else 'allow'
    bad = {n: v for n, v in got.items() if v != want}
    check(not bad, 'CN dup_host_policy %s, want %s' % (bad, want))
    w.save_flow(cn_dup_host_policy=got)
    return t


# -- the lab's view of the CNs ---------------------------------------------------------------------

def _cut(w):
    s = getattr(w, 'cut_cns', None)
    if s is None:
        s = set()
        w.cut_cns = s
    return s


def live_cns(w):
    """The CNs that run and are not cut from the lab."""
    return [n for n in w.cn_names() if w.alive(n) and n not in _cut(w)]


def cut(w, name, pool=None):
    """CN name is cut from the lab: its bitmap responders (of pool, or all) stop and no syncup
    or converge reaches it until uncut(); its process runs on. The time (a "fault")."""
    a = cn.agent(w, name)
    a.stop_responders(None if pool is None else names.hex16(w.record.pool(pool).id))
    _cut(w).add(name)
    log('%s is cut from the lab (no syncup, no converge, no responder)', name)
    return faults.event(w, 'fault', kind='cut', node=name)


def uncut(w, name):
    _cut(w).discard(name)
    faults.event(w, 'uncut', node=name)


def sync_cns(w, what='CN converge', allow=None):
    """flows.sync_cns of the live CNs only."""
    return flows.sync_cns(w, live_cns(w), what=what, allow=allow)


def other_cn(w, pool):
    """The CN of the pool's first standby cntlr."""
    r = w.record
    st = r.standbys(pool)
    check(st, 'pool %s has no standby' % r.pool(pool).name)
    return r.cn(st[0].cn).name


def agent_writes(w, node, mark, actor=lrpc.AGENT):
    """The write RPC records of node since mark (by actor)."""
    return w.rpc_log(node).writes_since(mark, actor)


def confirms_by_port(w, pool):
    """{DN port (str): the confirmation time} of the pool's current term on each of its DNs."""
    r = w.record
    p = r.pool(pool)
    out = {}
    for d in r.dns_of(p):
        held = dn.agent(w, d.name).last_confirm.get(names.hex16(p.id))
        if held is not None and held[0] == p.term:
            out[str(d.port)] = held[1]
    return out


def mirror_statuses(w, pool, cn_name):
    """{mirror: its status as CN cn_name answers dnv_mirror_get (None: not there)} of every
    group of every slice of the pool: what the new primary itself reports, apart from its
    agent's bookkeeping (lease_problems)."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(cn_name)
    out = {}
    for _s, g in r.groups(p):
        m = flows.mirror_name(w, p, g, cn_name)
        out[m] = cl.get_mirror(m)
    return out


def promotion_checks(w, pool, new, n_timeline, mark, term, complete=True, expect=None):
    """The checks of a promotion of pool to CN new (timeline entries from n_timeline, RPC records
    from mark): the lease wait by lease_problems, which reads the pool's mirrors from the new
    primary itself (mirror_statuses): every one started clean and the fence pass the agent decided
    in confirmed every leg, the wait skipped (lease_skipped) and the listener optimized after that
    pass's last confirmation; otherwise the wait from the agent's timeline and from the DNs' own
    confirmations, one lease and the margin, and no lease_skipped. expect: 'skip' (a planned
    handover), 'wait' (a takeover, a deposed or forced promotion) or None (by the mirrors). Then the
    attaches of the pool's legs after their DN's confirmation; each filtered to the pool, so that a
    converge that promotes several pools is checked per pool. complete False: the agent's wait
    judged by the leg operations' rule (lease_wait_problems), for the leg-operation cases'
    promotions (a takeover by the same cntlr, possibly with a DN down; a forced start's fresh term).
    Over several slices the build's order too: every slice's store loaded, then the stripes of the
    pool's namespaces, then the gates attached (build_order_problems). The lease wait in seconds
    (gates attached to the end of step 13: lease_waited, or lease_skipped), or None."""
    a = cn.agent(w, new)
    r = w.record
    p = r.pool(pool)
    sp = names.hex16(p.id)
    tl = a.timeline[n_timeline:]
    recs = w.rpc_log(new).since(mark, lrpc.AGENT)
    confirms = confirms_by_port(w, p)
    nqns = [ss.nqn for ss in p.subsystems]
    probs = lease_problems(tl, mirror_statuses(w, p, new), term, p.lease_ms, a.lease_margin_s,
                           confirms, first_optimized(recs, nqns), sp=sp, complete=complete,
                           expect=expect)
    cid = r.cn(new).id
    ctrlrs = [names.leg_ctrlr(r.cluster, cid, p.id, lg.id) for _s, _g, lg in r.legs(p)]
    probs += attach_problems(pool_attaches(recs, ctrlrs), confirms)
    if len(p.slices) > 1:
        want = [names.stripe(r.cluster, cid, p.id, ns.td) for _ss, ns in r.namespaces(p)]
        probs += build_order_problems(tl, sp, len(p.slices), want)
    check(not probs, '%s, pool %s term %d: %s' % (new, p.name, term, '; '.join(probs)))
    lw = [e for e in tl if e['event'] in ('gates_attached', 'lease_waited', 'lease_skipped')
          and e.get('sp') == sp]
    if len(lw) >= 2 and lw[0]['event'] == 'gates_attached' and lw[-1]['event'] in (
            'lease_waited', 'lease_skipped'):
        return round(lw[-1]['mono'] - lw[0]['mono'], 3)
    return None


# -- failovers ------------------------------------------------------------------------------------

def handover(w, pool, to_cn=None, what='handover', after_release=None, allow=None):
    """A planned handover: the primary's release(), after_release() (a check right after it),
    promote to_cn (default the first standby), its converge (rows allow()ed: every mirror started
    clean, so no lease wait), the old primary's (now a standby), the DNs'; promotion_checks with
    expect 'skip'. On a release row that is not ok the worker does not undo it: it promotes anyway
    (the old node's converge tears down what is left by the deposed teardown) and then fails,
    naming the row. A Result: term, old, new, fault_mono, release (rows, seconds), timing,
    lease_wait_s, rpcs, marks, after_release."""
    r = w.record
    p = r.pool(pool)
    old = flows.prim_name(w, p)
    new = to_cn or other_cn(w, p)
    old_ct = r.primary(p)
    sp = names.hex16(p.id)
    m = flows.marks(w)
    na = len(cn.agent(w, new).timeline)
    nw = len(faults.timeline(w))
    t0 = faults.event(w, 'fault', kind='handover', node=old, pool=p.name)
    rel = cn.agent(w, old).release(sp, names.hex16(old_ct.id))
    t_rel = time.monotonic()
    rel_probs = flows.problem_rows(rel)
    after = after_release() if after_release is not None else None
    term = r.promote(p, new)
    faults.event(w, 'promote', term=term, node=new, pool=p.name)
    rows_new = cn.sync(w, new)
    rows_old = cn.sync(w, old) if old in live_cns(w) else None
    flows.sync_dns(w, what='DN converge (%s of %s, term %d)' % (what, p.name, term))
    check(not rel_probs, '%s: the release of %s failed (promoted anyway): %s'
          % (what, old, flows.rows_text(rel_probs)))
    flows.check_rows(rows_new, '%s: %s (%s, term %d)' % (what, new, 'primary', term), allow)
    if rows_old is not None:
        flows.check_rows(rows_old, '%s: %s (standby, term %d)' % (what, old, term))
    lease_wait_s = promotion_checks(w, p, new, na, m[new], term, expect='skip')
    tm = timing(merge_timelines(cn.agent(w, new).timeline[na:], faults.timeline(w)[nw:]), t0)
    settle_s = 0.0
    if old in live_cns(w):
        # the release suspends each gate of the old primary with the fail action and its
        # deadline, the gate's base closed; at the deadline the gate reads no_base, as a
        # standby's gates do. The new primary skips the lease wait, so the handover ends before
        # that deadline: its callers find the old primary settled once this wait ends.
        t1 = time.monotonic()
        limit_s = cn.agent(w, old).release_deadline_ms / 1000.0 + 2.0
        while released_gates(w, p, old) and time.monotonic() - t1 < limit_s:
            time.sleep(0.25)
        settle_s = round(time.monotonic() - t1, 3)
    res = Result(pool=p.name, term=term, old=old, new=new, fault_mono=t0,
                 release_s=round(t_rel - t0, 3), release_rows=len(rel), timing=tm,
                 total_s=tm['total_s'], lease_wait_s=lease_wait_s,
                 rpcs=flows.rpc_sequences(w, m), marks=m, after_release=after,
                 rows_new=flows.problem_rows(rows_new), settle_s=settle_s)
    log('%s of %s: %s -> %s, term %d, optimized after %s s (release %.1f s, lease wait %s s, '
        'old primary settled after %s s)', what, p.name, old, new, term, tm['total_s'],
        res.release_s, lease_wait_s, settle_s)
    return res


def released_gates(w, pool, cn_name):
    """The gates of pool on CN cn_name that are suspended with no base: a release's suspend (the
    fail action) that has not reached its deadline yet."""
    p = w.record.pool(pool)
    out = []
    for name, g in lstatus.gates(flows.clients(w)(cn_name)).items():
        b = names.parse_bdev(name)
        if b is None or b.cluster != w.c or not b.ids or b.ids[0] != p.id:
            continue
        if g.get('state') == 'suspended' and g.get('base') is None:
            out.append(name)
    return out


def takeover(w, pool, to_cn=None, kill=True, inspect_fn=None, fence_first=False,
             after_fence=None, allow=None, what='takeover', checks=True, expect='wait'):
    """A takeover: kill -9 of the primary (kill False: the caller made the fault and recorded it),
    inspect_fn() between the fault and the promotion (timed apart as inspect_s), promote to_cn, the
    worker's fence first if fence_first (then after_fence(fence result)), the new primary's
    converge (rows allow()ed), the DNs'; with checks, promotion_checks with expect (default 'wait':
    the old primary never stopped its mirrors in order, so the new primary's starts are unclean and
    it waits one lease; None judges by the mirrors). A Result: term, old, new, timing, total_s
    (without inspect_s), inspect, fence, rows, rpcs."""
    r = w.record
    p = r.pool(pool)
    old = flows.prim_name(w, p)
    new = to_cn or other_cn(w, p)
    m = flows.marks(w)
    na = len(cn.agent(w, new).timeline)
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
    term = r.promote(p, new)
    faults.event(w, 'promote', term=term, node=new, pool=p.name)
    fence = None
    if fence_first:
        faults.event(w, 'fence_begin', term=term)
        fence = dn.fence_pool(w, p)
        faults.event(w, 'fence_confirmed', last=fence.last_confirm)
        if after_fence is not None:
            after_fence(fence)
    rows = cn.sync(w, new)
    flows.check_rows(rows, '%s: %s (primary, term %d)' % (what, new, term), allow)
    flows.sync_dns(w, what='DN converge (%s of %s, term %d)' % (what, p.name, term))
    lease_wait_s = promotion_checks(w, p, new, na, m[new], term, expect=expect) if checks \
        else None
    tm = timing(merge_timelines(cn.agent(w, new).timeline[na:], faults.timeline(w)[nw:]), t0,
                inspect_s)
    res = Result(pool=p.name, term=term, old=old, new=new, fault_mono=t0, timing=tm,
                 total_s=tm['total_s'],
                 inspect=ins, inspect_s=round(inspect_s, 3), lease_wait_s=lease_wait_s,
                 fence=None if fence is None else {'fenced': fence.fenced,
                                                   'last_confirm': fence.last_confirm},
                 rows=flows.problem_rows(rows), rpcs=flows.rpc_sequences(w, m), marks=m)
    log('%s of %s: %s -> %s, term %d, optimized %s s after the fault (inspection %.1f s apart)',
        what, p.name, old, new, term, tm['total_s'], inspect_s)
    return res


def come_back(w, name, what='back as a standby'):
    """A killed CN started again and converged (its syncups make it a standby): its rows."""
    faults.restart(w, name)
    uncut(w, name)
    rows = cn.sync(w, name)
    flows.check_rows(rows, '%s: %s' % (name, what))
    return rows


def watch(w, names_, until, every=1.0, bound=120.0):
    """The fence watch: check() of each running CN agent of names_ every `every` seconds until
    until() is true (TestFail after bound). {cn: rows that were not ok}."""
    out = {}
    deadline = time.monotonic() + bound
    while True:
        for n in names_:
            if w.alive(n):
                probs = flows.problem_rows(cn.agent(w, n).check())
                if probs:
                    out.setdefault(n, []).extend(probs)
        if until():
            return out
        check(time.monotonic() < deadline, 'fence watch of %s: not done after %.0f s (%s)'
              % (names_, bound, {k: flows.rows_text(v)[:300] for k, v in out.items()}))
        time.sleep(every)


def no_stack(w, name, pool):
    """until() of watch: CN name holds no leg controller, mirror, concat or store of pool (a
    stripe writes nothing of its own: one a gate still held at the deposed teardown stays, its
    members closed, as the pool's old stack, which the CN's next converge as a standby or under a
    new term tears down before it builds anything)."""
    def fn():
        a = cn.agent(w, name)
        objs = a._pool_objects(names.hex16(w.record.pool(pool).id),
                               cn.Probe(flows.clients(w)(name)))
        return not any(objs[k] for k in ('ctrlrs', 'mirrors', 'concats', 'stores'))
    return fn


def gates_released(w, name, pool):
    """until() of watch: every gate of pool's namespaces on CN name is no_base. A deposed CN's
    teardown suspends each gate with the fail action and the release's deadline
    (cn.RELEASE_DEADLINE_MS) after its base is gone; the gate releases at that deadline, and
    only then is the teardown over (the pool-sound check wants no_base off the primary)."""
    def fn():
        r = w.record
        p = r.pool(pool)
        gs = lstatus.gates(flows.clients(w)(name))
        return all((gs.get(names.gate_of(r.cluster, r.cn(name).id, p.id, ss, ns)) or {})
                   .get('state') == 'no_base' for ss, ns in r.namespaces(p))
    return fn


def out_legs(w, pool, name=None, state='out'):
    """{mirror: [leg bdev in state out]} on the pool's primary (or CN name); state: another
    leg state ('filling': the legs the agent's converge re-adds)."""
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


def readd_out_legs(w, pool, timeout=flows.REGION_WAIT_S):
    """dnv_mirror_readd_leg {name, bdev} of every out leg of every mirror on the primary (actor
    worker; the agent's converge re-adds them too), then each leg healthy and the mirror's resync
    done (timeout REGION_WAIT_S: a full compare may run). {'out_legs', 'legs', 's'}."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    cl = flows.clients(w, lrpc.WORKER)(pc)
    t0 = time.monotonic()
    legs = out_legs(w, p)
    fill = out_legs(w, p, state='filling')      # re-added by the agent's converge already
    for m, bdevs in legs.items():
        for b in bdevs:
            try:
                cl.dnv_mirror_readd_leg(m, b)
            except lrpc.RpcError as e:
                # the agent's converge re-added it meanwhile (-EALREADY, -EBUSY)
                if not lrpc.is_errno(e, errno.EALREADY, errno.EBUSY):
                    raise
        for b in bdevs + fill.get(m, []):
            common.wait_leg_state(cl, m, b, ('healthy',), timeout, 'leg %s of %s back' % (b, m))
        if bdevs or fill.get(m):
            common.wait_resync_done(cl, m, timeout)
    n = sum(len(v) for v in legs.values())
    nf = sum(len(v) for v in fill.values())
    if n or nf:
        log('pool %s: %d out legs re-added on %s, %d found filling, in %.1f s', p.name, n, pc,
            nf, time.monotonic() - t0)
    return {'out_legs': n, 'legs': {k: v for k, v in legs.items() if v}, 'filling': nf,
            's': round(time.monotonic() - t0, 3)}


def wait_resync(w, pool, timeout=flows.REGION_WAIT_S):
    """Every mirror of the pool's primary with resync.active false; the seconds waited."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    t0 = time.monotonic()
    for _s, g in r.groups(p):
        common.wait_resync_done(cl, flows.mirror_name(w, p, g, pc), timeout)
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
