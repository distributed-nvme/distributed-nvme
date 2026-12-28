# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The one adapter between the kit and the lab's flows (failover, leg operations, snapshots,
slices, the hazard step), and the kit's compositions of them: each extended metric runs the
operation the lab's own cases run.

  capability  label      lab module: the functions the kit calls     the kit's use
  failover    M5         dnvlab.failover: cn_policy, check_timers,    the dnv stack's start; the
                         dup_host_policy, handover, takeover,         failover pause (x_failover);
                         legs_back, wait_resync, come_back,           resync (x_resync)
                         mirror_statuses, agent_timeline,
                         agent_rpc_records, fence_timeline
  legs        M6         dnvlab.legflows: fail_leg, readd,            degraded, rebuilding,
                         replace_leg, converge, fill_check,           replace_leg (dnv_base)
                         leg_model_problems
  snapshots   M7         dnvlab.flows_m7: create_snapshot,            the write rate after a
                         take_events (the CN agent's log)             snapshot (dnv_base,
                                                                      dnv_cluster4m)
  slices      M8         dnvlab.flows: create_pool with a "slices"    4 slices (dnv_slices4): the
                         parameter, store_states, volume_bdev         pool, the fill of every
                                                                      slice store, a volume's
                                                                      stripe (the no-gate export)
  hazard      F8         dnvlab.hazard: part_lease_ms, run_part      the stale read a deposed
                                                                      primary could give after a
                                                                      failover (x_stale_read)

(label: the name a missing capability's n/a text gives, "n/a: needs M5" for failover. The
hazard step, decision row 142, runs the lab's failover steps, so x_stale_read needs both
capabilities.)

The compositions (perf/README.md, "The extended metrics", says what each measures):

  start_world(w, kh)       the start of the lab's failover, leg-operation and snapshot cases
                           (failover.start_world: the CNs' dup_host_policy, cn_policy's,
                           restrict_per_listener by default; the timer rule, check_timers,
                           against the kernel host's IO timeout; the policy read back from every
                           CN), without the lab's host process (flows.start_world(host=False):
                           the kit never starts it)
  handover(w, pool)        failover.handover: the primary's term served, the standby promoted,
                           the old primary's release (HOLD), the worker's fence round, the new
                           primary's syncups (clean starts and load, no lease wait: the clean
                           starts are the evidence of the CN agent's serve step), the old
                           primary's FLIP, the DNs' (flows_m5.planned_handover); then the
                           case's checks, each
                           a problem of the row if it does not hold: a clean load (no_recovery:
                           no RECOVERY_LINE in the new primary's log since the flow's start, and
                           no line of the batched scan: batched_problems), the wait skipped
                           (lease_problems: lease_skipped after a fence pass that confirmed every
                           leg, no lease_waited, the listener optimized after the last fence
                           confirmation), and every mirror of the pool on the new primary
                           (failover.mirror_statuses) with clean_start true and the pool's lease
                           and leg deadline (mirror_problems). The timeline is the new primary's
                           agent's log (failover.agent_timeline) with the DN agents' fence
                           confirmations (failover.fence_timeline)
  takeover(w, pool)        failover.takeover (kill -9 of the primary's machine, the standby
                           promoted, the fence round: unclean starts, dirty load, one lease and
                           the margin), the new primary's mirrors read
                           (failover.mirror_statuses), then as flows_m5's takeover (a):
                           legs_back (the agent re-adds the out legs), wait_resync, the case's
                           checks (one dirty load
                           per slice store: RECOVERY_LINE once per slice in the new primary's
                           log, each load by the batched scan: batched_problems; nothing made
                           again: no MADE_AGAIN method in its agent's writes (its log) since the
                           takeover's mark; the wait kept: lease_problems, lease_waited and no
                           lease_skipped, the listener optimized no earlier than the pool's
                           lease and the agent's margin after the last fence confirmation; every
                           mirror with clean_start false and the pool's lease and leg deadline:
                           mirror_problems), come_back (the killed CN started again, a standby)
  degrade(w, pool, leg)    legflows.fail_leg(how 'rpc', hold True): the leg failed on the primary,
                           the leg held in the record (no syncup re-adds it while the kit
                           measures: the agent re-adds every out leg not held), polled until out
  undegrade(w, pool, leg)  legflows.readd: the hold released, converge rounds until the leg is
                           healthy and its catch-up over (within the kit's RESYNC_WAIT_S); then
                           op_problems of its fills
  replace(w, pool, leg, dn, rate, on_copy)
                           legflows.replace_leg: a joining leg on dn (its side prefilled as the
                           lab's are: a side over an earlier side's bytes can hold a valid
                           superblock, which the agent's replace wipes; the prefill keeps
                           the runs as measured), the rate if capped, converge rounds until it
                           is a healthy member and the old leg gone (within REPLACE_WAIT_S; the
                           agent gives the replace no deadline). on_copy() (the host's
                           load) at the lab's first poll that sees the new leg filling. The
                           copy's seconds: from the agent's dnv_mirror_replace_leg (its call's
                           record in its log) to the new leg healthy, as a MirrorWatch saw it
                           (mirrorwatch.py); then op_problems of its fill
  op_problems(w, pool, fills, what)
                           the checks the lab's leg-operation cases make after a leg operation
                           that the kit makes too (legflows.op_check's cheap part): each
                           fill through legflows.fill_check (the counts and the bytes of the fill,
                           the data bitmap given and not wanted; hole=False: the kit's volume is
                           not the leg-operation cases' hole layout), then one converge round
                           (legflows.converge: the agents' sweep of what the operation left, the
                           replaced leg's controller detached once the mirror has let it go, as
                           the leg-operation cases' phases converge before their op_check), the
                           record's legs against the mirrors (legflows.leg_model_problems) and
                           every node's status against the record (flows.model_problems); what
                           does not hold, as texts. Left out:
                           the raw compare of the legs and their superblocks (they need the pool
                           quiet and read every leg whole), the gates' counters
                           (perf/README.md, working choice 48)
  resync(w, pool)          the resync's takeover (kill -9 of CN A, CN B starts the mirrors
                           unclean): takeover() above, to the first standby (its
                           unclean starts, dirty load, token-0 resync; the re-adds and the
                           resync waited for, the checks, the killed CN back). The resync's
                           seconds: from the new primary's first dnv_mirror_start of the pool
                           (its agent's log) to every mirror in sync at the new term, as
                           a MirrorWatch on the new primary saw it (it can end inside the
                           takeover's own lease wait, where the flow cannot look)
  snapshot(w, pool, origin, name)
                           flows_m7.create_snapshot (the record's snapshot volume, the CNs'
                           converges until it is created: the agent's barrier, the gates
                           suspended, the per-slice snapshot and clone, resumed), and the take's
                           own figures from the agent's events (take_events over its log:
                           snapshot_made's drain, window, pause, snapshot and clone ms)
  create_pool_slices(w, pool, slices, **kw)
                           flows.create_pool(slices=N): N slices, each with its metadata group
                           and data group 0 of the kit's data size, the pool's stripe unit
                           dnv's FitStripe (sizes.fit_stripe: 1 MiB up to 4 slices); each volume
                           is then a thin lvol per slice under one dnv_stripe, the gate's base
  stripe_problem(unit, cluster)
                           the kit's own rule over several slices (pure): its first writes, one
                           4 KiB write per cluster of the volume, meet a slice cluster nobody
                           wrote only when the pool's stripe unit is a whole number of clusters
  slice_usage(w, pool)     flows.store_states: every slice store's clusters, summed
  volume_bdev(w, pool, volume)
                           flows.volume_bdev: the bdev that is the whole volume on the primary
                           (its stripe over several slices)
  stale_read_lease(part)   hazard.part_lease_ms: the lease the hazard case's part wants its
                           pool made with (15 s for parts 1 and 1n), or None (the default)
  stale_read(w, pool, part, kh, lba, connect_extra)
                           hazard.run_part: one part of the hazard case over pool (one thin
                           volume served as one namespace, block lba in a cluster nothing
                           wrote), with the kernel host kh: the reads through the old primary's
                           gate, the write through the new primary, the check, the part's
                           verdict, the old primary back as a standby; its record (the row's
                           problems: the part's), with the new primary's store loads since the
                           part's start (recovery_lines; loads: batched_loads; load_problems:
                           load_problems, as many dirty loads as stale_read_dirty wants, one
                           per slice store in parts 1, 1n and 3, none in part 2, and
                           batched_problems, each by the batched scan)

Each lab module is imported lazily, the first time a case asks. When the module or one of its
functions is missing the capability reads "n/a: needs M<k>": the case records its rows so and
still passes. When they are present the adapter checks, before any call, that every call it
makes binds to the function's signature (inspect.signature, CAPS); a function that does not fit
is an error ("misfit"), not an n/a, so a lab change that breaks a call fails loudly:
perf/tests/unit/test_extended.py checks every capability against the lab on the build host
(and that every call of _fn() below is CAPS's), and runs each composition against stand-ins.
Only this module imports those lab modules (the base modules flows, names and rpc it imports
as the stacks do).

The stock and kernel stacks need none of this: their snapshot, degraded and rebuild steps are
the kit's own (stacks/stock.py, stacks/kernel.py).
"""

import importlib
import importlib.util
import inspect
import os
import re
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import layout as playout
from . import matrix, mirrorwatch

# capability -> (the label of its n/a text, module, {function: (args, kwargs) of the call the
# kit makes, with placeholders for the binding check}); every _fn() call below is one of these
# (unit-tested)
_W, _KH, _POOL, _LEG = object(), object(), 'p1', object()


def _FN(*_a, **_k):
    return None


CAPS = {
    'failover': ('M5', 'dnvlab.failover', {
        'cn_policy': ((_W,), {}),
        'check_timers': ((_W, _KH), {}),
        'dup_host_policy': ((_W, 'cn_a'), {}),
        'handover': ((_W, _POOL), {}),
        'takeover': ((_W, _POOL), {}),
        'legs_back': ((_W, _POOL), {'timeout': 3600.0}),
        'wait_resync': ((_W, _POOL), {'timeout': 3600.0}),
        'come_back': ((_W, 'cn_a'), {}),
        'mirror_statuses': ((_W, _POOL, 'cn_b'), {}),
        'agent_timeline': ((_W, 'cn_b', 0), {}),
        'agent_rpc_records': ((_W, 'cn_b', 0), {}),
        'fence_timeline': ((_W, _POOL, 2), {})}),
    'legs': ('M6', 'dnvlab.legflows', {
        'fail_leg': ((_W, _POOL, _LEG, 'rpc'), {'hold': True}),
        'readd': ((_W, _POOL, [_LEG]), {'timeout': 3600.0}),
        'replace_leg': ((_W, _POOL, _LEG, 'dn3'), {'rate': None, 'during': _FN,
                                                   'timeout': 3600.0}),
        'converge': ((_W,), {'what': 'a converge'}),
        'fill_check': (({},), {'hole': False}),
        'leg_model_problems': ((_W, _POOL), {})}),
    'snapshots': ('M7', 'dnvlab.flows_m7', {
        'create_snapshot': ((_W, _POOL, 'v0', 'perfsnap1'), {}),
        'take_events': ((_W, 'cn_a', '0123456789abcdef', 0), {})}),
    'slices': ('M8', 'dnvlab.flows', {
        'create_pool': ((_W, _POOL), {'slices': 4, 'legs': 2, 'data_mib': 512,
                                      'dns': ['dn1', 'dn2'], 'cluster_size': 1 << 20,
                                      'md_inline': False}),
        'store_states': ((_W, _POOL), {}),
        'volume_bdev': ((_W, _POOL, 'v0'), {})}),
    'hazard': ('F8', 'dnvlab.hazard', {
        'part_lease_ms': (('1',), {}),
        'run_part': ((_W, _POOL, '1', _KH, 131072), {'connect_extra': []})}),
}
# the kit's extended metric -> the capability it needs on the dnv stack
METRIC_NEEDS = matrix.NEEDS

WATCH_RPC_S = 5.0               # a MirrorWatch's RPC timeout (its process may be down)
RESYNC_WAIT_S = 3600.0          # a takeover's re-adds and resync, a re-add's catch-up (the lab's
                                # 120 to 180 s are its small mirrors': a 64 GiB volume written all
                                # over may take longer)
REPLACE_DEADLINE_S = 0          # the CN agent's deadline of dnv_mirror_replace_leg: none
                                # (agent/cnagent/mirrors.go replaceDeadlineS), so the mirror never
                                # drops a new leg whose copy goes on
REPLACE_WAIT_S = 3600.0         # a replace: the kit's own bound, a resync's (the lab's bound of an
                                # unlimited copy, 180 s, is its small mirrors')
WATCH_SETTLE_S = 10.0           # the watch's wait to see what the flow saw at its end
FAILOVER_KEYS = ('old', 'new', 'term', 'total_s', 'timing', 'lease_wait_s', 'release_s',
                 'release_rows', 'fault_mono', 'inspect_s')
FILL_KEYS = ('mirror', 'new', 'mode', 'copied', 'compared', 'equalized', 'answers',
             'missed_pre', 'seconds', 'fill_seen_s', 'restarts', 'last', 'restart_fault')
TAKE_KEYS = ('gates', 'drain_ms', 'window_ms', 'pause_ms', 'snapshot_ms', 'clone_ms')
# the blobstore's line of a dirty load (the lab's inspect.RECOVERY_TEXT; a unit test pins it)
RECOVERY_LINE = 'Performing recovery on blobstore'
# the batched dirty scan (decision row 137: fork changes 61 and 62, upstream reviews 29524 and
# 29525), as the fork's lib/blob/blobstore.c logs it (a unit test pins each text there):
# RECOVERY_LINE's tail names the load's recovery_qd (lvol.c's SPDK_LVOL_BLOB_OPTS_RECOVERY_QD, 16,
# for every lvol store load; 0 or 1 is the serial scan); the batched path logs its start and its
# completion; a fall-back to the serial scan and a failed scan log their own lines. Four
# fall-backs, all before the start, log nothing, so the check (batched_problems) wants the start
# and the completion, not only no fall-back.
RECOVERY_QD = 16
LEASE_MARGIN_S = 3.0            # the margin the scripted worker gives a primary (pbconv.MARGIN_MS)
BATCH_START = 'Starting batched blobstore recovery'
BATCH_DONE = 'Batched blobstore recovery completed'
BATCH_FALLBACK = 'Falling back to serial blobstore recovery'
BATCH_FAILED = 'Batched blobstore recovery failed'
# what a takeover's new primary must not make again (flows_m5's takeover (a))
MADE_AGAIN = ('bdev_lvol_create', 'bdev_lvol_create_lvstore', 'dnv_mirror_create')
# the serve step's phases in the new primary's timeline (the CN agent's): the wait skipped on
# evidence (every mirror started clean) or kept; lease_problems' tolerance is the lab's checks'
# (2 ms)
LEASE_SKIPPED, LEASE_WAITED = 'lease_skipped', 'lease_waited'
LEASE_EPS_S = 0.002
# x_stale_read: the new primary's dirty loads per slice store, by part (stale_read_dirty). Each
# part's pool is a fresh one whose store the old primary made: spdk_bs_init writes the
# superblock not clean, and only an unload writes it clean (the flag's laziness, a clean
# superblock kept until the first metadata change, follows a clean load only, which this store
# never had). Parts 1 and 1n take the store over from a live, cut-off primary and part 3 from
# one whose mirrors stopped under it, never unloaded: each loads dirty. Part 2's release
# unloads it clean first.
STALE_READ_DIRTY = {'1': 1, '1n': 1, '2': 0, '3': 1}

_CACHE = {}


class Misfit(Exception):
    """A lab function of a capability exists but the kit's call does not bind to it."""


def _module(name):
    try:
        if importlib.util.find_spec(name) is None:
            return None
    except ModuleNotFoundError:
        return None
    return importlib.import_module(name)


def fit_problem(fn, args, kwargs):
    """'' if fn(*args, **kwargs) binds to fn's signature, else why not."""
    try:
        inspect.signature(fn).bind(*args, **kwargs)
    except TypeError as e:
        return str(e)
    except ValueError:
        return ''           # no signature to read (a builtin): trusted
    return ''


def status(cap):
    """(state, text) of a capability: ('ok', module name), ('na', 'n/a: needs M<k>'), or
    ('misfit', why)."""
    if cap in _CACHE:
        return _CACHE[cap]
    ms, modname, calls = CAPS[cap]
    mod = _module(modname)
    out = None
    if mod is None:
        out = ('na', 'n/a: needs %s' % ms)
    else:
        for fname, (args, kw) in calls.items():
            fn = getattr(mod, fname, None)
            if fn is None:
                out = ('na', 'n/a: needs %s' % ms)
                break
            if (cap == 'slices' and fname == 'create_pool'
                    and 'slices' not in inspect.signature(fn).parameters):
                out = ('na', 'n/a: needs %s' % ms)
                break
            why = fit_problem(fn, args, kw)
            if why:
                out = ('misfit', '%s.%s does not take the kit\'s call (%s): update '
                                 'perf/dnvperf/extended.py' % (modname, fname, why))
                break
    if out is None:
        out = ('ok', modname)
    _CACHE[cap] = out
    return out


def na(cap):
    """None when the capability is there, else its "n/a: needs M<k>" text; Misfit when the
    function is there but the kit's call does not fit."""
    state, text = status(cap)
    if state == 'misfit':
        raise Misfit(text)
    return None if state == 'ok' else text


def needs(metric, stack):
    """The "n/a: needs M<k>" of an extended metric on a stack, or None."""
    if stack != 'dnv' or metric not in METRIC_NEEDS:
        return None
    return na(METRIC_NEEDS[metric])


def all_status():
    """{capability: text} for perf.json."""
    return {c: status(c)[1] if status(c)[0] != 'ok' else 'ok (%s)' % CAPS[c][1] for c in CAPS}


def agent_reason(case):
    """Why the Go agents cannot run a dnv case's configuration (every row n/a), or None: the CN
    agent refuses a dnv_tgt without zero-on-allocate (the CN role's start-up config), and the
    agents' schema gives every slice its own metadata group (no metadata inline)."""
    if case.stack != 'dnv':
        return None
    off = []
    if case.cfg.get('zoa') is False:
        off.append('zero-on-allocate off (the CN agent refuses a dnv_tgt without it)')
    if case.cfg.get('md_inline'):
        off.append('metadata inline (every slice has its own metadata group)')
    if not off:
        return None
    return 'n/a: the Go agents run no dnv stack with %s' % ' and '.join(off)


def layout_reason(case, layout):
    """Why the layout, or the Go agents, cannot give a case what it needs (every row n/a), or
    None: a configuration the agents refuse (agent_reason); a failover (x_failover), the
    resync's takeover by CN B (x_resync) and the hazard case's failovers (x_stale_read) need a
    standby cntlr, so a second CN process. The per-metric needs of the standard cases (a second
    leg to fail, a DN outside the group for a replace) are the stack's (stacks/dnv.py: an n/a
    row)."""
    why = agent_reason(case)
    if why:
        return why
    if case.stack != 'dnv' or not {'failover', 'resync', 'stale_read'} & set(case.extended):
        return None
    cns = playout.names_of(layout, 'cn')
    if len(cns) < 2:
        what = ('a failover' if 'failover' in case.extended else
                'the resync\'s takeover' if 'resync' in case.extended else
                'the hazard case\'s failovers')
        return ('n/a: the layout has %d CN process (%s): %s needs a standby cntlr on a second '
                'CN' % (len(cns), ', '.join(cns) or 'none', what))
    return None


def _resolve(modname, fname):
    return getattr(importlib.import_module(modname), fname)


def _fn(cap, name):
    why = na(cap)
    if why:
        raise RuntimeError('%s: %s' % (cap, why))
    return _resolve(CAPS[cap][1], name)


def _timeline(w, name, mark):
    """The timeline events of CN process name's agent from its log mark on
    (failover.agent_timeline)."""
    return _fn('failover', 'agent_timeline')(w, name, mark)


def _rpc_records(w, name, mark):
    """The dnv_tgt calls of node name's agent from its log mark on, each with its start
    (failover.agent_rpc_records)."""
    return _fn('failover', 'agent_rpc_records')(w, name, mark)


def _watch_client(w, name):
    """A new RPC client of node name for a MirrorWatch's thread (reads not logged)."""
    return w.client(name, log_reads=False, timeout=WATCH_RPC_S)


# -- failover: the start, a planned handover, a takeover, a resync ---------------------------------

def start_world(w, kh=None, host=False):
    """The dnv stack's processes as the lab's failover, leg-operation and snapshot cases start
    them (the module's docstring); {'policy': {cn: dup_host_policy}, 'timers': the timer rule's
    values}."""
    from dnvlab import flows
    pol = _fn('failover', 'cn_policy')(w)
    w.args.cn_restrict = pol == 'restrict'
    timers = _fn('failover', 'check_timers')(w, kh)
    flows.start_world(w, host=host)
    want = 'restrict_per_listener' if pol == 'restrict' else 'allow'
    got = {}
    for n in w.cn_names():
        got[n] = _fn('failover', 'dup_host_policy')(w, n) or 'allow'
    bad = {n: v for n, v in got.items() if v != want}
    if bad:
        raise RuntimeError('CN dup_host_policy %s, want %s (failover.start_world\'s read-back)'
                           % (bad, want))
    w.save_flow(cn_dup_host_policy=got)
    return {'policy': got, 'timers': timers}


def failover_summary(kind, res, **more):
    """What samples.json keeps of a failover's Result (FAILOVER_KEYS present), and more."""
    out = {'kind': kind}
    out.update({k: res.get(k) for k in FAILOVER_KEYS if k in res})
    out.update(more)
    return out


def _log_path(w, name):
    """Process name's log file (the lab's inspect.log_path)."""
    return getattr(w.proc(name), 'log_path', None) or os.path.join(w.dir, '%s.log' % name)


def log_offsets(w):
    """{CN process: the size of its log now} (offsets for log_lines; 0 without a log)."""
    out = {}
    for n in w.cn_names():
        try:
            out[n] = os.path.getsize(_log_path(w, n))
        except OSError:
            out[n] = 0
    return out


def log_lines(w, name, offset):
    """The lines of process name's log after offset (the lab's inspect.log_since); None when
    the log cannot be read."""
    try:
        with open(_log_path(w, name), 'rb') as f:
            f.seek(offset)
            text = f.read().decode('utf-8', 'replace')
    except OSError:
        return None
    return text.splitlines()


def count_lines(lines, needle):
    """How many of lines hold needle (the lab's inspect.count_lines); None for None (a log that
    could not be read)."""
    if lines is None:
        return None
    return sum(1 for ln in lines if needle in ln)


def _loads_text(want):
    if want == 0:
        return 'none (a clean load)'
    if want == 1:
        return 'once (one dirty load)'
    return '%d times (one dirty load per slice)' % want


def load_problems(what, node, n, want):
    """The case's check of the new primary's store loads: RECOVERY_LINE n times in its log
    since the flow's start, want 0 (a clean load: flows_m5.no_recovery) or the pool's slice
    count (one dirty load per slice store: the takeover (a)'s check, "n == nsl").
    [] or the problem's text."""
    if n is None:
        return ['%s: %s\'s log could not be read (the check of its load: "%s" %s)'
                % (what, node, RECOVERY_LINE, 'never' if want == 0 else
                   'once' if want == 1 else '%d times' % want)]
    if n == want:
        return []
    return ['%s: %s logged "%s" %d times, want %s' % (what, node, RECOVERY_LINE, n,
                                                      _loads_text(want))]


def _field(line, key):
    """The whole number after "key=" in a log line, or None."""
    m = re.search(r'\b%s=(\d+)' % re.escape(key), line)
    return int(m.group(1)) if m else None


def batched_loads(lines):
    """The dirty loads in a process log's lines (pure; in order): one entry per RECOVERY_LINE,
    with the batched path's lines that follow it before the next one: recovery_qd (the
    recovery line's; None: a fork that does not log it), starts (BATCH_START lines), md_len and
    scan_qd (the first start's), done (BATCH_DONE lines after a start) and roots (the first
    one's). Lines before the first RECOVERY_LINE belong to no load (batched_problems names a
    batched one there)."""
    loads = []
    for ln in lines or ():
        if RECOVERY_LINE in ln:
            loads.append({'recovery_qd': _field(ln, 'recovery_qd'), 'starts': 0,
                          'md_len': None, 'scan_qd': None, 'done': 0, 'roots': None})
        elif not loads:
            continue
        elif BATCH_START in ln:
            x = loads[-1]
            x['starts'] += 1
            if x['starts'] == 1:
                x['md_len'], x['scan_qd'] = _field(ln, 'md_len'), _field(ln, 'scan_qd')
        elif BATCH_DONE in ln and loads[-1]['starts']:
            x = loads[-1]
            x['done'] += 1
            if x['done'] == 1:
                x['roots'] = _field(ln, 'roots')
    return loads


def _tail(line, needle):
    return line[line.index(needle):].strip()


def batched_problems(what, node, lines):
    """The check that every dirty load ran the batched scan (decision row 137: every run
    checks that the batched scan really ran) as the row's problems (pure). lines: process node's log
    lines since the flow's start, in order (None: the log could not be read). Each dirty load
    (a RECOVERY_LINE) shows recovery_qd=RECOVERY_QD and is followed, before the next one, by
    exactly one BATCH_START and then one BATCH_DONE; no BATCH_FALLBACK and no BATCH_FAILED
    anywhere, and no line of the batched path before the first RECOVERY_LINE. The check is
    positive (the module's RECOVERY_QD note): a load whose start or completion is missing did
    not run the batched scan to its end. How many dirty loads there must be is load_problems'
    (x_unclean: its row's). [] or the texts, each prefixed with what."""
    if lines is None:
        return ['%s: %s\'s log could not be read (the check that its dirty loads ran the '
                'batched scan)' % (what, node)]
    out = []
    first = next((i for i, ln in enumerate(lines) if RECOVERY_LINE in ln), len(lines))
    stray = [ln for ln in lines[:first] if BATCH_START in ln or BATCH_DONE in ln]
    if stray:
        out.append('%s: %s logged the batched scan with no "%s" line before it: %s'
                   % (what, node, RECOVERY_LINE, stray[0].strip()))
    loads = batched_loads(lines)
    for k, x in enumerate(loads, 1):
        pre = '%s: %s\'s dirty load %d' % (what, node, k)
        qd = x['recovery_qd']
        if qd is None:
            out.append('%s: its "%s" line names no recovery_qd (a fork without the batched '
                       'scan)' % (pre, RECOVERY_LINE))
        elif qd != RECOVERY_QD:
            out.append('%s: recovery_qd=%d, want %d (lvol.c\'s; %s)'
                       % (pre, qd, RECOVERY_QD, 'the serial scan' if qd <= 1
                          else 'another queue depth'))
        if x['starts'] == 0:
            out.append('%s: no "%s" line before %s: the batched scan did not run (the '
                       'serial scan, or a silent fall-back to it)'
                       % (pre, BATCH_START, 'the next dirty load' if k < len(loads)
                          else 'the log\'s end'))
            continue
        if x['starts'] > 1:
            out.append('%s: %d "%s" lines, want one' % (pre, x['starts'], BATCH_START))
        if x['done'] != 1:
            out.append('%s: %s "%s" lines after its start, want one%s'
                       % (pre, x['done'], BATCH_DONE, ' (the scan did not complete)'
                          if x['done'] == 0 else ''))
    for ln in lines:
        if BATCH_FALLBACK in ln:
            out.append('%s: %s fell back to the serial scan: %s'
                       % (what, node, _tail(ln, BATCH_FALLBACK)))
        if BATCH_FAILED in ln:
            out.append('%s: %s\'s batched scan failed (a failed load): %s'
                       % (what, node, _tail(ln, BATCH_FAILED)))
    return out


def mirror_problems(kind, mirrors, clean, lease_ms, deadline_ms):
    """The mirror part of a failover's checks (each mirror's clean start and the pool's timers) as
    the failover row's problems (pure). mirrors: {name: dnv_mirror_get status or None} of every
    group of every slice of the pool as the new primary itself reports them after the promotion
    (failover.mirror_statuses, which the lab's promotion checks read too). Each one is there,
    reports clean_start `clean` (a handover's starts are clean, the evidence its agent skipped the
    wait on; a takeover's are unclean: the killed primary stopped none in order) and runs with the
    pool's timers, lease.lease_ms lease_ms and deadline_ms deadline_ms (the record's, which the
    World gives a new pool: the lab's defaults, 4000 and 2000 ms by decision row 140; the agent
    passes them at each start). [] or the texts, each prefixed with kind."""
    if not mirrors:
        return ['%s: the new primary reports no mirror of the pool' % kind]
    out = []
    for name in sorted(mirrors):
        st = mirrors[name]
        pre = '%s: mirror %s' % (kind, name)
        if not st:
            out.append('%s: not on the new primary' % pre)
            continue
        if st.get('clean_start') is not clean:
            out.append('%s: clean_start %s, want %s (%s)'
                       % (pre, st.get('clean_start'), clean,
                          'a handover\'s starts are clean' if clean else
                          'a takeover\'s starts are unclean'))
        have = (st.get('lease') or {}).get('lease_ms')
        if have != lease_ms:
            out.append('%s: lease.lease_ms %s, want the pool\'s %s' % (pre, have, lease_ms))
        if st.get('deadline_ms') != deadline_ms:
            out.append('%s: deadline_ms %s, want the pool\'s %s'
                       % (pre, st.get('deadline_ms'), deadline_ms))
    return out


def mirror_summary(mirrors):
    """What a failover's row keeps of the new primary's mirrors: {name: {clean_start, lease_ms,
    deadline_ms}} (None: not there)."""
    return {n: None if not st else {'clean_start': st.get('clean_start'),
                                    'lease_ms': (st.get('lease') or {}).get('lease_ms'),
                                    'deadline_ms': st.get('deadline_ms')}
            for n, st in sorted((mirrors or {}).items())}


def md_pages_problems(what, stores, want, ratio):
    """The check of the slice stores' metadata size (decision row 138) as the row's problems (pure):
    stores, {store: total_md_pages as bdev_lvol_get_lvstores reports it (None: not listed)}, each
    the want pages the lab's sizes give the pool's slice at metadata ratio `ratio` (sizes.SliceSizes
    over the record's data size, data groups, cluster and region: its md_len; 2,044 at ratio 10 and
    25 and 6,140 at 100 for the small machine's 1 GiB data groups). [] or the texts, each prefixed
    with what."""
    if not stores:
        return ['%s: no store of the pool listed (its metadata pages unread)' % what]
    return ['%s: store %s reports %s metadata pages, want %d (sizes.SliceSizes at ratio %d)'
            % (what, name, have, want, ratio)
            for name, have in sorted(stores.items()) if have != want]


def lease_problems(kind, events, term, lease_ms, margin_s, eps=LEASE_EPS_S):
    """The lease-wait checks of a failover (decision row 139: skipped on a handover's evidence, kept
    on a takeover) as the failover row's own problems (pure). events: the new primary's timeline
    events (its agent's log) of the pool since the fault with the DNs' fence confirmations
    (fence_confirmed, as failover.fence_timeline gives them); from the term event of term on,
    with the fence confirmations of term before it (the scripted worker's fence round confirms a
    term on the DNs before the new primary takes it: the lab's failover._term_events). A
    handover's new primary opens without the lease wait, on the evidence of its mirrors' clean
    starts: lease_skipped and no lease_waited before the listener went optimized (ana_optimized),
    which comes no earlier than the last fence confirmation before it. A takeover's waits:
    lease_waited and no lease_skipped, and ana_optimized no earlier than one lease (lease_ms, the
    pool's) and the margin (margin_s, the worker's) after the last fence confirmation before it.
    Either kind: a lease_skipped is decided in the pass of the last fence_confirmed before it (the
    lab's failover.decision_pass), which must have confirmed every leg (all; decision row 139), an
    earlier complete pass of the term does not count. [] or the texts, each prefixed with the kind.
    (The lab's promotion checks hold the same, from the new primary's mirrors and the DNs'
    confirmations too, and stop the case when they fail.)"""
    evs = sorted(events, key=lambda e: e['mono'])
    start = next((i for i, e in enumerate(evs) if e.get('event') == 'term'
                  and e.get('term') == term), 0)
    pre = [e for e in evs[:start] if e.get('event') == 'fence_confirmed'
           and e.get('term') == term]
    evs = pre + evs[start:]
    ana = next((i for i, e in enumerate(evs) if e.get('event') == 'ana_optimized'), None)
    if ana is None:
        return ['%s: the new primary never set its listener optimized (no ana_optimized)'
                % kind]
    before = [e.get('event') for e in evs[:ana]]
    skipped, waited = LEASE_SKIPPED in before, LEASE_WAITED in before
    out = []
    if kind == 'handover':
        if waited or not skipped:
            out.append('handover: the lease wait was not skipped (%s): a mirror of the new '
                       'primary did not start clean, or a leg was not fenced'
                       % (LEASE_WAITED if waited else 'no %s' % LEASE_SKIPPED))
        floor_s = 0.0
    else:
        if skipped:
            out.append('%s: the lease wait was skipped (%s): a takeover\'s starts are unclean'
                       % (kind, LEASE_SKIPPED))
        if not waited:
            out.append('%s: no %s before the listener went optimized' % (kind, LEASE_WAITED))
        floor_s = lease_ms / 1000.0 + margin_s
    if skipped:
        i = before.index(LEASE_SKIPPED)
        own = [e for e in evs[:i] if e.get('event') == 'fence_confirmed']
        if not own or not own[-1].get('all'):
            out.append('%s: the lease wait was skipped %s' % (
                kind, 'after a fence pass that did not confirm every leg' if own else
                'before any fence pass'))
    fences = [e for e in evs[:ana] if e.get('event') == 'fence_confirmed'
              and e.get('last') is not None]
    if not fences:
        out.append('%s: no fence confirmation before the listener went optimized' % kind)
        return out
    gap = evs[ana]['mono'] - float(fences[-1]['last'])
    if gap + eps < floor_s:
        out.append('%s: the listener went optimized %.3f s %s the last fence confirmation, '
                   'want at least %.3f s after it%s'
                   % (kind, abs(gap), 'after' if gap >= 0 else 'before', floor_s,
                      ' (one lease and the margin)' if floor_s else ''))
    return out


def lease_phase(events, term=None):
    """'skipped' or 'waited': step 13's phase in a new primary's timeline entries of the pool
    (from the term event of term on, when given), or None (neither)."""
    evs = sorted(events, key=lambda e: e['mono'])
    if term is not None:
        start = next((i for i, e in enumerate(evs) if e.get('event') == 'term'
                      and e.get('term') == term), 0)
        evs = evs[start:]
    for e in evs:
        if e.get('event') == LEASE_SKIPPED:
            return 'skipped'
        if e.get('event') == LEASE_WAITED:
            return 'waited'
    return None


def _promotion(w, pool, res):
    """(the new primary's timeline events of the pool since the failover's fault (its agent's
    log from the failover's mark) with the DNs' fence confirmations of its term, the pool's
    lease in ms, the margin in s the scripted worker gives a primary) for lease_problems."""
    from dnvlab import names
    p = w.record.pool(pool)
    sp = names.hex16(p.id)
    new = res['new']
    t0 = res.get('fault_mono')
    mark = (res.get('marks') or {}).get(new, 0)
    events = [e for e in _timeline(w, new, mark) if e.get('sp') == sp
              and (t0 is None or e['mono'] >= t0)]
    events += list(_fn('failover', 'fence_timeline')(w, p, res.get('term')))
    margin = getattr(p, 'margin_ms', None)
    return events, p.lease_ms, (LEASE_MARGIN_S if margin is None else margin / 1000.0)


def new_mirrors(w, pool, cn_name):
    """{mirror: its dnv_mirror_get status or None} of every group of every slice of the pool as
    CN cn_name reports them (failover.mirror_statuses: what the lab's promotion checks read)."""
    return _fn('failover', 'mirror_statuses')(w, pool, cn_name)


def handover(w, pool):
    """A planned handover to the first standby (failover.handover), then the case's checks: a
    clean load (no RECOVERY_LINE, and no line of the batched scan: batched_problems), the lease
    wait skipped (lease_problems), every mirror of the pool on the new primary started clean
    with the pool's timers (mirror_problems); its summary: recovery_lines, loads
    (batched_loads), mirrors (mirror_summary), lease (lease_phase: 'skipped'), problems (the
    checks', for the row)."""
    offs = log_offsets(w)
    res = _fn('failover', 'handover')(w, pool)
    new = res['new']
    p = w.record.pool(pool)
    ms = new_mirrors(w, pool, new)
    lines = log_lines(w, new, offs.get(new, 0))
    n = count_lines(lines, RECOVERY_LINE)
    events, lease_ms, margin = _promotion(w, pool, res)
    probs = load_problems('handover', new, n, 0)
    probs += batched_problems('handover', new, lines)
    probs += lease_problems('handover', events, res.get('term'), lease_ms, margin)
    probs += mirror_problems('handover', ms, True, p.lease_ms, p.deadline_ms)
    return failover_summary('handover', res, recovery_lines=n, loads=batched_loads(lines),
                            mirrors=mirror_summary(ms),
                            lease=lease_phase(events, res.get('term')), problems=probs)


def takeover(w, pool):
    """A takeover of a killed primary by the first standby, then the new primary's mirrors read
    (new_mirrors), the out legs re-added, the resync waited for, the case's checks (one dirty
    load per slice, each by the batched scan: batched_problems; nothing made again; the lease
    wait kept: lease_problems; every mirror started unclean, with the pool's timers:
    mirror_problems) and the killed CN back as a standby (flows_m5's takeover (a)); its
    summary: recovery_lines, loads (batched_loads), mirrors (mirror_summary), made_again, lease
    (lease_phase: 'waited'), problems (the checks', for the row)."""
    p = w.record.pool(pool)
    slices = len(p.slices)
    offs = log_offsets(w)
    to = _fn('failover', 'takeover')(w, pool)
    new = to['new']
    ms = new_mirrors(w, pool, new)
    events, lease_ms, margin = _promotion(w, pool, to)
    readd = _fn('failover', 'legs_back')(w, pool, timeout=RESYNC_WAIT_S) or {}
    resync_s = _fn('failover', 'wait_resync')(w, pool, timeout=RESYNC_WAIT_S)
    lines = log_lines(w, new, offs.get(new, 0))
    n = count_lines(lines, RECOVERY_LINE)
    probs = load_problems('takeover', new, n, slices)
    probs += batched_problems('takeover', new, lines)
    made = [m for m in w.agent_writes_since(new, to['marks'][new]) if m in MADE_AGAIN]
    if made:
        probs.append('takeover: %s made again: %s' % (new, made))
    probs += lease_problems('takeover', events, to.get('term'), lease_ms, margin)
    probs += mirror_problems('takeover', ms, False, p.lease_ms, p.deadline_ms)
    t0 = time.monotonic()
    _fn('failover', 'come_back')(w, to['old'])
    return failover_summary('takeover', to, out_legs=readd.get('out_legs'),
                            filling=readd.get('filling'), resync_wait_s=resync_s,
                            come_back_s=round(time.monotonic() - t0, 3), recovery_lines=n,
                            loads=batched_loads(lines), mirrors=mirror_summary(ms),
                            made_again=made, lease=lease_phase(events, to.get('term')),
                            problems=probs)


def first_standby(w, pool):
    """The CN of the pool's first standby cntlr (failover.other_cn's choice: the CN a takeover
    promotes), or None."""
    r = w.record
    st = r.standbys(pool)
    return r.cn(st[0].cn).name if st else None


def resync(w, pool, poll_s=mirrorwatch.POLL_S):
    """The resync after a takeover by the first standby (the module's docstring). {seconds (the
    resync: from the new primary's first dnv_mirror_start to the last mirror in sync),
    from_kill_s, takeover_s (the takeover's total_s: the kill to ANA optimized), old, new,
    term, lease_wait_s, compared_regions, copied_regions, equalized_regions (summed over the
    mirrors, at their end), readds (the new primary's leg_readd events after the kill), mirrors
    {mirror: start, done, seconds, counters}, polls, problems (the takeover's checks, for the
    row), takeover (its whole summary: takeover())}."""
    from dnvlab import flows, names
    r = w.record
    p = r.pool(pool)
    sp = names.hex16(p.id)
    new = first_standby(w, p)
    if new is None:
        raise RuntimeError('resync: pool %s has no standby cntlr for the takeover' % p.name)
    mirrors = [flows.mirror_name(w, p, g, new) for _s, g in r.groups(p)]
    mark = w.agent_mark(new)
    watch = mirrorwatch.MirrorWatch(_watch_client(w, new), mirrors, poll_s).start()
    try:
        to = takeover(w, p)
        if to['new'] != new:
            raise RuntimeError('resync: the takeover promoted %s, the watch is on %s'
                               % (to['new'], new))
        term = to['term']
        watch.wait_for({m: mirrorwatch.in_sync(term) for m in mirrors}, WATCH_SETTLE_S)
    finally:
        samples = watch.stop()
    recs = _rpc_records(w, new, mark)
    steps = (to.get('timing') or {}).get('steps') or {}
    started = to['fault_mono'] + steps['mirrors_started'] if 'mirrors_started' in steps \
        else None
    per = {}
    for m in mirrors:
        s = _rpc_start(recs, 'dnv_mirror_start', m)
        if s is None:
            s = started
        d = mirrorwatch.first(samples, m, mirrorwatch.in_sync(term), to['fault_mono'])
        if s is None or d is None:
            raise RuntimeError('resync of %s after the takeover: %s (the watch: %d polls, %d '
                               'errors, last %s)' % (m, 'no dnv_mirror_start in %s\'s agent log'
                                                     % new if s is None else
                                                     'the watch never saw it in sync at term %d'
                                                     % term, watch.polls, watch.errors,
                                                     watch.last_error))
        per[m] = {'start': s, 'done': d[0], 'seconds': round(max(0.0, d[0] - s), 3),
                  'counters': d[2]}
    end = max(x['done'] for x in per.values())
    out = {'seconds': round(max(0.0, end - min(x['start'] for x in per.values())), 3),
           'from_kill_s': round(end - to['fault_mono'], 3), 'takeover_s': to.get('total_s'),
           'old': to.get('old'), 'new': new, 'term': term,
           'lease_wait_s': to.get('lease_wait_s'),
           'readds': sum(1 for e in _timeline(w, new, mark)
                         if e.get('event') == 'leg_readd' and e.get('sp') == sp
                         and e['mono'] >= to['fault_mono']),
           'mirrors': per, 'polls': watch.polls, 'problems': list(to.get('problems') or ()),
           'takeover': to}
    for k in mirrorwatch.COUNTERS:
        out[k] = sum(int(x['counters'].get(k) or 0) for x in per.values())
    return out


# -- leg operations: a leg failed and re-added, a leg replaced -------------------------------------

def degrade(w, pool, leg):
    """The leg failed by RPC and held (legflows.fail_leg): {how, out_s, reason, missed, leg}."""
    out = _fn('legs', 'fail_leg')(w, pool, leg, 'rpc', hold=True)
    return {k: out.get(k) for k in ('how', 'out_s', 'reason', 'missed', 'leg')}


def fill_summary(fr):
    return {k: fr.get(k) for k in FILL_KEYS if k in fr}


def undegrade(w, pool, leg):
    """The held leg released and re-added (legflows.readd): {fills: its fill per mirror
    (fill_summary), problems: op_problems of the fills}."""
    from dnvlab import names
    frs = _fn('legs', 'readd')(w, pool, [leg], timeout=RESYNC_WAIT_S)
    return {'fills': [fill_summary(fr) for fr in frs],
            'problems': op_problems(w, pool, frs, 're-add of leg %s' % names.hex16(leg.id))}


def op_problems(w, pool, fills, what):
    """The lab's checks after a leg operation that the kit makes too (the module's docstring):
    each FillResult of fills through legflows.fill_check (a TestFail is a problem, its text
    kept), then one converge round (legflows.converge; an error row is a problem), then
    legflows.leg_model_problems and flows.model_problems of the pool. The texts of what does not
    hold, each prefixed with what ([] = every check holds)."""
    from common import TestFail     # noqa: E402  (mirror/test/harness: the lab's check())
    from dnvlab import flows
    out = []
    for fr in fills:
        try:
            _fn('legs', 'fill_check')(fr, hole=False)
        except TestFail as e:
            out.append(str(e))
    try:
        _fn('legs', 'converge')(w, what='the converge round before the checks')
    except TestFail as e:
        out.append(str(e))
    out += list(_fn('legs', 'leg_model_problems')(w, pool))
    out += list(flows.model_problems(w, pool))
    return ['%s: %s' % (what, x) for x in out]


def _rpc_start(recs, method, name, **params):
    """The monotonic start of the last successful record of method on mirror name (whose
    params also hold params), or None."""
    t = None
    for x in recs:
        prm = x.get('params') or {}
        if (x.get('method') == method and prm.get('name') == name and not x.get('error')
                and all(prm.get(k) == v for k, v in params.items())):
            t = x.get('mono')
    return t


def replace(w, pool, leg, dn_name, rate=None, on_copy=None, poll_s=mirrorwatch.POLL_S):
    """Leg leg replaced by a new leg on DN dn_name (legflows.replace_leg; the module's
    docstring), rate in MiB/s (None: the pool's, unlimited). {seconds (the copy), end_mono,
    regions (copied), compared, mib, mib_s, mode, op_s (the whole operation: the new side, its
    prefill, the rounds), to, new_leg, load (on_copy's answer), load_after_s (from the copy's
    start to the load's), rate_cap_mib_s, fill, problems (op_problems of the fill)}."""
    from dnvlab import flows, names
    r = w.record
    p = r.pool(pool)
    g = r.group_of_leg(p, leg)
    pc = flows.prim_name(w, p)
    mname = flows.mirror_name(w, p, g, pc)
    mark = w.agent_mark(pc)
    seen = {}

    def during(_sts):
        # the lab's poll while the new leg fills: the host's load starts at the first one
        if 'load_mono' not in seen:
            seen['load_mono'] = time.monotonic()
            seen['load'] = on_copy() if on_copy is not None else None
    watch = mirrorwatch.MirrorWatch(_watch_client(w, pc), [mname], poll_s).start()
    t0 = time.monotonic()
    try:
        new, fr = _fn('legs', 'replace_leg')(w, p, leg, dn_name, rate=rate, during=during,
                                             timeout=REPLACE_WAIT_S)
        op_s = time.monotonic() - t0
        bdev = flows.leg_bdev_of(w, p, new, pc)
        watch.wait_for({mname: mirrorwatch.slot_done(bdev)}, WATCH_SETTLE_S)
    finally:
        samples = watch.stop()
    start = _rpc_start(_rpc_records(w, pc, mark), 'dnv_mirror_replace_leg', mname, new=bdev)
    end = mirrorwatch.first(samples, mname, mirrorwatch.slot_done(bdev), start)
    if start is None or end is None:
        raise RuntimeError('replace of leg %s by %s on %s: %s (the watch: %d polls, %d errors, '
                           'last %s)' % (names.hex16(leg.id), names.hex16(new.id), dn_name,
                                         'no dnv_mirror_replace_leg of %s in %s\'s agent log'
                                         % (mname, pc) if start is None else
                                         'the watch never saw the new leg healthy',
                                         watch.polls, watch.errors, watch.last_error))
    secs = max(0.0, end[0] - start)
    # the regions of the start the seconds are timed from (a fill started again: its last)
    regions = int(((fr.get('last') or {}).get('copied') if fr.get('restarts')
                   else fr.get('copied')) or 0)
    mib = regions * p.region_size / float(1 << 20)
    probs = op_problems(w, p, [fr], 'replace of leg %s by %s on %s' % (
        names.hex16(leg.id), names.hex16(new.id), dn_name))
    return {'seconds': round(secs, 3), 'end_mono': end[0], 'regions': regions,
            'compared': fr.get('compared'), 'mib': round(mib, 1),
            'mib_s': round(mib / secs, 1) if secs > 0 else None, 'mode': fr.get('mode'),
            'op_s': round(op_s, 3), 'to': dn_name, 'new_leg': names.hex16(new.id),
            'load': seen.get('load'),
            'load_after_s': round(seen['load_mono'] - start, 3) if 'load_mono' in seen
            else None, 'rate_cap_mib_s': rate, 'fill': fill_summary(fr), 'problems': probs}


# -- snapshots: a snapshot -------------------------------------------------------------------------

def snapshot(w, pool, origin, name):
    """Snapshot volume name of origin (flows_m7.create_snapshot) and the take's own figures:
    {volume, td, primary, seconds (the call), take (snapshot_made's TAKE_KEYS, None without
    one), events}."""
    from dnvlab import flows, names
    pc = flows.prim_name(w, pool)
    mark = w.agent_mark(pc)
    t0 = time.monotonic()
    v = _fn('snapshots', 'create_snapshot')(w, pool, origin, name)
    secs = time.monotonic() - t0
    td = names.hex16(v.id)
    evs = _fn('snapshots', 'take_events')(w, pc, td, mark)
    made = [e for e in evs if e.get('event') == 'snapshot_made']
    return {'volume': name, 'td': td, 'primary': pc, 'seconds': round(secs, 3),
            'take': {k: made[-1].get(k) for k in TAKE_KEYS} if made else None,
            'events': [e.get('event') for e in evs]}


# -- slices ----------------------------------------------------------------------------------------

def create_pool_slices(w, pool, slices, **kw):
    """Pool pool of `slices` slices (flows.create_pool with slices; kw: the kit's legs,
    data_mib per slice, dns, cluster_size, md_inline): its Result."""
    return _fn('slices', 'create_pool')(w, pool, slices=slices, **kw)


def stripe_problem(unit, cluster):
    """Why a pool of several slices whose stripe unit is `unit` bytes cannot give the kit's first
    writes with clusters of `cluster` bytes, or None. The first writes put one 4 KiB write at
    the start of each cluster of a region of the volume nobody wrote (workloads.py); the stripe
    maps volume unit k to slice k mod N at slice offset (k div N) x unit
    (stripe/design/DESIGN.md 2.2). With a unit that is a whole number of clusters each volume
    cluster is one whole cluster of one slice's lvol, so each write meets a slice cluster
    nobody wrote; with a smaller unit several of them land in one slice cluster (overwrites,
    counted as first writes). dnv_slices4: unit 1 MiB (dnv's FitStripe at 4 slices), cluster
    1 MiB."""
    if int(unit) > 0 and int(unit) % int(cluster) == 0:
        return None
    return ('the pool\'s stripe unit is %d bytes and its cluster %d: the first writes (one 4 KiB '
            'write per cluster of the volume) meet a slice cluster nobody wrote only when the '
            'unit is a whole number of clusters (perf/README.md, working choice 45)'
            % (int(unit), int(cluster)))


def slice_usage(w, pool):
    """{used, total, slices: [{used, total}]}: the clusters of every slice store
    (flows.store_states, in slice order; used = total - free), summed."""
    per = [{'used': int(s.total) - int(s.free), 'total': int(s.total)}
           for s in _fn('slices', 'store_states')(w, pool)]
    return {'used': sum(x['used'] for x in per), 'total': sum(x['total'] for x in per),
            'slices': per}


def volume_bdev(w, pool, volume):
    """The bdev that is the whole volume on the primary (flows.volume_bdev: the volume's
    dnv_stripe over several slices, its lvol at one)."""
    return _fn('slices', 'volume_bdev')(w, pool, volume)


# -- the hazard case (decision row 142) ------------------------------------------------------------

def stale_read_lease(part):
    """The lease (ms) the lab's hazard step wants part's pool made with (hazard.part_lease_ms:
    15 s for parts 1 and 1n, so that the old primary answers zeros long enough to make the
    negative run certain), or None (the World's default)."""
    return _fn('hazard', 'part_lease_ms')(part)


def stale_read_dirty(part, slices):
    """The dirty loads (RECOVERY_LINE) the new primary of part of the hazard case must log over
    a pool of `slices` slice stores (pure; STALE_READ_DIRTY): one per slice store in parts 1,
    1n and 3, none in part 2."""
    if part not in STALE_READ_DIRTY:
        raise ValueError('stale read: part %r (%s)' % (part, ', '.join(STALE_READ_DIRTY)))
    return STALE_READ_DIRTY[part] * int(slices)


def stale_read(w, pool, part, kh, lba, connect_extra=()):
    """One part of the hazard case over pool (hazard.run_part; the module's docstring): its
    record, whose problems are the part's, with "line", the part's line of out.log; and the
    kit's check of the new primary's store loads since the part's start (the batched-scan
    check): "recovery_lines" (count_lines of RECOVERY_LINE), "loads"
    (batched_loads) and "load_problems" (load_problems: as many dirty loads as
    stale_read_dirty wants, one per slice store in parts 1, 1n and 3, none in part 2; then
    batched_problems: each by the batched scan). The row's problems are both."""
    want = stale_read_dirty(part, len(w.record.pool(pool).slices))
    offs = log_offsets(w)
    rec = _fn('hazard', 'run_part')(w, pool, part, kh, lba, connect_extra=list(connect_extra))
    new = rec.get('new')
    lines = log_lines(w, new, offs.get(new, 0)) if new else None
    what = 'part %s' % part
    rec['recovery_lines'] = n = count_lines(lines, RECOVERY_LINE)
    rec['loads'] = batched_loads(lines)
    rec['load_problems'] = (load_problems(what, new, n, want)
                            + batched_problems(what, new, lines))
    return rec
