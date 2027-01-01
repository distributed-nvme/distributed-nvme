# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Clone and transfer: the worker's steps and the cases.

The world: the failover cases' start (fo.start_world: the timer rule, the CNs with
restrict_per_listener), and two pools: the source p1 and the destination p2 (each one cntlr per
CN unless the case says otherwise; the destination's primary on cn_b). The worker's steps:

  start_transfer(w, src, td, dst)
                                 a transfer of volume td of src to the cntlrs of dst (the
                                 record's add_transfer: its own NQN, serial and namespace
                                 identity, the destination cntlrs' clone-source host NQNs), the
                                 CNs converged; the volume is exported by a host-facing
                                 namespace (a transfer names its origin namespace:
                                 source_volume makes one, parked)
  has_data(w, src, td, dst)      the source's has-data clusters (only for a volume whose
                                 namespaces are all parked; once the source's primary reports
                                 them parked and drained, GetThinDeviceBm of every slice)
                                 mapped through both pools' stripe maps to {destination slice
                                 idx: [[start, count], ...]}
  start_clone(w, dst, name, ...) the destination volume (the record's add_clone; its
                                 has-data chunks pushed to the cntlrs, PushCloneBitmap), the CNs
                                 converged: its lvols made as esnap clones of the source (or of
                                 member views over several slices), served at once once a
                                 namespace names it; the scripted worker marks the clone parented
                                 once the primary reports every lvol an esnap clone of the source
                                 (CloneInfo.parented), and the agent detaches only such a clone
  wait_detached(w, dst, td)      converge rounds until the scripted worker reads the clone
                                 detached from the primary's reply (CloneInfo.detached: the
                                 agent's hydrator, its final check, the detach under the gates'
                                 suspend)
  end_transfer(w, src, xfer)     the removal: the transfer's export goes (refused while a
                                 clone of it is not detached, latched for deletion or not)
  tune, hold                     the hydration's batch and pause (the clones' HydrateConf in
                                 the SyncupCntlr); held: the slowest the protocol has (one
                                 cluster per call, 10 s apart)
  hydration(w, pool, td)         the clone's typed CloneInfo (hydrated, total, detached,
                                 degraded, parented) and the hydrate calls its agent logged

The cases (one slice but clone, clone_takeover and clone_force_delete, also at four):

  transfer        the source exported under the transfer's own NQN and identity, read-only
                  (a write fails), to the destination's host only (another host is refused);
                  a volume no host writes (exported by a parked namespace only) as source; a
                  takeover of a pool with no namespace judged by its term served; the export
                  rebuilt on the new primary after a planned handover of the source pool
  clone           served at once (the source's blocks read through the
                  clone while the hydration is held); the fill in the background over the has-data
                  clusters only; host writes and a journaled load during it; a discard then a
                  write of a cluster not copied yet (the write is never undone); a discard alone
                  of such a cluster reads the source's bytes after the copy; after the detach the destination equals the source plus the writes,
                  holes read zeros and are not allocated; the command size limit through the
                  clone (kernel host)
  clone_takeover  the destination's primary killed in mid-clone; the
                  standby makes the source and the views before its stores load, the lvols are
                  not degraded, hydration goes on from the allocated map; the journaled load
                  loses nothing
  clone_force_delete
                  (a) a clone latched for deletion (the record's latch_clone, dnv's DeleteClone
                  with force) a share into its copy under a journaled load, while a hydrate call
                  of its slowed source runs: the primary stops the copy after that call and, in
                  the same converge, detaches every slice under the gates' suspend, with no
                  final check, then drops the views and the source, and the record drops the
                  clone;
                  copied clusters read the source's data, the others zeros, unallocated; (b, c,
                  d) one takeover of the destination: the detached clone's lvols plain and its
                  content kept, with no source; a second clone latched while the primary is
                  killed before it converges: the new primary attaches its source before its
                  stores load and detaches it; a third clone dropped from the record (forget_clone)
                  and its transfer removed: its lvols open degraded, an error row
                  (RES_REASON_VOLUME_DEGRADED), the gate with no base, never attached, until the
                  volume's delete
  clone_source    (a) the source's export cut (its listener removed on the source's
                  primary) and given back: hydration waits and resumes, host reads of clusters
                  not copied are held and complete, no host error; (c) the source's path silent
                  (every packet of its listener dropped, DECISIONS row 73): the agent resets its
                  connections at the keep-alive timeout (source_reset), a hydrated cluster reads
                  at once, the others are held and complete once the drops end (the agent's
                  source_reset event in its log); (b) a planned
                  handover of the source pool in mid-clone: hydrate calls cross it and go on
                  through the new source primary; (e) a second clone of a source slowed by a
                  read limit, so that one hydrate call runs past its 10 s bound: the agent reads
                  the source's completed reads (source_slow), resets nothing, and the copy ends
  clone_snapshot  a snapshot asked for on a hydrating volume waits (a pending row), and is
                  taken after the detach
  live_migration  the destination subsystem under the source's NQN,
                  serial and namespace identity, disjoint cntlid ranges (slot_base); the source
                  parked, then the destination volume made (with its has-data clusters known:
                  a clone made earlier would copy clusters the host still writes), parked, the
                  host's paths into it, the destination unparked: the host's IO moves to it and
                  the journaled load loses nothing; the host's one head with a path into each
                  pool; the base under the host's namespace swapped to another pool's volume
"""

import datetime
import errno
import os
import re
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, faults, flows, flows_m8, goagents, names, oracle, pbconv, world
from . import failover as fo
from . import loads
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import TestFail, check, log  # noqa: E402

SRC, DST = 'p1', 'p2'
VOL_MIB = 64
BLOCK = 4096
CPB = sz.CLUSTER_SIZE // BLOCK          # blocks per cluster (256)
PAT = 7                                 # the block of a cluster the pattern writes
LOAD_FIRST, LOAD_CLUSTERS = 48, 8       # the journaled load's clusters (48 to 55)
HAS_DATA = (0, 1, 2, 3, 5, 8, 13, 21, 34, 50, 51, 52, 53, 60, 63)
HOLES = (4, 6, 7, 9, 11, 30, 62)        # never written: zeros and unallocated after the detach
HOST_WRITE = (3, 10)                    # host writes during the clone (3 has data, 10 a hole)
DISCARD_WRITE = (21, 34)                # discarded, then written, before their copy
DISCARD_ONLY = (13,)                    # discarded alone before its copy (not remembered)
RACE = (1, 2, 5, 8, 60)                 # under a running hydration: discard, write, read
RACE_S = 10.0                           # at most this long (it ends when the clone is hydrated)
SLOW_BATCH, SLOW_PAUSE_S = 1, 0.3       # a hydration that lasts
HANDOVER_PAUSE_S = 1.5                  # clone_source (b): its calls cross the handover
FORCE_PAUSE_S = 0.05                    # clone_force_delete (a): calls of its slowed source all
                                        # but back to back, so that one runs at the latch
DETACH_WAIT_S = 300.0
HYDRATE_BATCH = 4                       # the CN agent's default (common.DefaultHydrateBatch)
HYDRATE_PAUSE_S = 0.05                  # (common.DefaultHydratePauseMs)
HOLD_BATCH, HOLD_PAUSE_MS = 1, 10000    # a held hydration: the slowest HydrateConf
                                        # (common.MaxHydratePauseMs)
SRC_KATO_S = 10.0                       # a hydrate call's bound: a silent source's probe
BUSY_WAIT_S = 30.0                      # an lvol's reads refused while a hydrate call runs
TIMELINE = 'cn timeline'                # the CN agent's record of a timeline event
DETACH_DEADLINE_MS = 10000              # a detach's gate suspend (cloneDetachDeadlineMs)
SLOW_MIB_S = 1                          # clone_source (e), clone_force_delete (a): the source's
                                        # read limit (MiB/s): a cluster about a second
SLOW_CLUSTERS = tuple(range(24))        # (e): its source's written clusters, one run
SLOW_SOURCE_BATCH = 32                  # (e): clusters per call, a call of many seconds
DEGRADED = 'RES_REASON_VOLUME_DEGRADED'


def add_args(ap):
    """The clone and transfer cases' options."""
    g = ap.add_argument_group('lab M10')
    g.add_argument('--hydrate-batch', type=int, default=HYDRATE_BATCH,
                   help='clusters per bdev_lvol_hydrate call: the clones\' HydrateConf '
                        '(default %(default)s)')
    g.add_argument('--hydrate-pause-s', type=float, default=HYDRATE_PAUSE_S,
                   help='pause between two hydrate calls: the clones\' HydrateConf (default '
                        '%(default)s)')


class Case:
    """A case's World, record, hosts, timers, the two pools and its results."""

    def __init__(self, w, kh, t):
        self.w = w
        self.r = w.record
        self.kh = kh
        self.t = t
        self.sh = None
        self.out = {}

    def pool(self, name):
        return self.r.pool(name)

    def prim(self, name):
        return flows.prim_name(self.w, self.r.pool(name))

    def save(self, case):
        self.w.save_flow(**{case: self.out})


def setup(w, kernel=False, src_cns=None, dst_cns=None, dst_slot_base=0, host=True):
    """The failover cases' start (the timer rule, the CN policy, the processes), the source pool
    p1 and the destination pool p2 (cntlrs on src_cns and dst_cns, default every CN with the
    primary on cn_a for p1 and on cn_b for p2), the SPDK host process."""
    kh = flows.kernel_host(w) if kernel else None
    t = fo.start_world(w, kh)
    c = Case(w, kh, t)
    cns = w.cn_names()
    flows.create_pool(w, SRC, cns=src_cns or list(cns))
    flows.create_pool(w, DST, cns=dst_cns or list(reversed(cns)), slot_base=dst_slot_base)
    for name in (SRC, DST):
        tune(w, name)
    if host:
        c.sh = flows.spdk_host(w)
    return c


def silent_source(c, v, exp, hc, seeds):
    """clone_source (c), DECISIONS row 73: every packet of the source primary's listener dropped
    (no reset: a silent path) while the clone hydrates. The hydrate call in flight has no
    answer; at its bound (SRC_KATO_S), not before, the destination's agent resets its
    connections to the source (its timeline event source_reset) and goes on calling; host reads
    of clusters not copied are held, none answered while the path is silent; the drops end: the
    destination's converge resumes the held reads, all good, and the hydration goes on."""
    w, r = c.w, c.r
    v_id = v.id
    dcn = c.prim(DST)
    pc = r.cn(r.primary(r.pool(SRC)).cn)
    fw = faults.Firewall.for_world(w)
    hold(w, DST, False)
    h0 = hydration(w, DST, v_id) or {}
    common.wait_until(lambda: (hydration(w, DST, v_id) or {}).get('calls', 0) >
                      h0.get('calls', 0), 30.0, 0.2, '(c) the hydration running')
    have = allocated(lvol_state(w, DST, v_id))
    left = [k for k in HAS_DATA if k not in have and not LOAD_FIRST <= k < LOAD_FIRST +
            LOAD_CLUSTERS]
    check(len(left) >= 2, '(c) set-up: %d has-data clusters left to hydrate, want 2 or more'
          % len(left))
    done = [k for k in HAS_DATA if k in have]
    check(done, '(c) set-up: no has-data cluster hydrated yet')
    mark = w.agent_mark(dcn)
    fw.drop_listener(pc.addr, pc.port)
    t_drop = time.monotonic()
    w_drop = time.time()
    ids = {k: checker.io_async(hc, exp.spdk_bdev, 'read', k * CPB + PAT, 1) for k in left[-2:]}
    # a cluster hydrated already reads at once while the source is silent
    local = flows.HostIo(exp, sh=c.sh)
    t_l = time.monotonic()
    got_local = local.read(done[0] * CPB + PAT, 1)
    local_s = time.monotonic() - t_l
    try:
        common.wait_until(lambda: clone_events(w, dcn, mark, 'source_reset'),
                          SRC_KATO_S + 30.0, 0.5, '(c) the agent\'s reset of the silent '
                          'source')
        ev = clone_events(w, dcn, mark, 'source_reset')[0]
        t_ev = record_time(ev)
        after = (t_ev - w_drop) if t_ev is not None else time.monotonic() - t_drop
        time.sleep(2.0)
        early = {k: checker.describe_io(x_) for k, x_ in
                 ((k, checker.io_poll(hc, i)) for k, i in ids.items()) if x_ is not None}
        h1 = hydration(w, DST, v_id) or {}
    finally:
        fw.restore()
    t_back = time.monotonic()
    # held again before the source answers: the hydration goes on by one call, then the held
    # pause, so that clusters are left for (b)
    hold(w, DST)
    check(after >= SRC_KATO_S - 0.5, '(c) the source reset %.1f s after the drops, before the '
          'hydrate call\'s bound (%.0f s)' % (after, SRC_KATO_S))
    check(ev.get('reset') and not ev.get('failed'), '(c) the reset: %s' % ev)
    check(not early, '(c) reads answered while the source was silent: %s, want held' % early)
    check(got_local == [seeds[done[0]]] and local_s < 5.0, '(c) the hydrated cluster %d read %s '
          'in %.1f s while the source was silent, want %d at once' % (done[0], got_local, local_s,
                                                                       seeds[done[0]]))
    res = {}

    def reads_done():
        flows.sync_cns(w, [dcn], what='CN converge (the held reads)', allow=allow_held)
        for k, i in ids.items():
            if k not in res:
                x_ = checker.io_poll(hc, i)
                if x_ is not None:
                    res[k] = x_
        return len(res) == len(ids)
    common.wait_until(reads_done, 60.0, 0.5, '(c) the reads held while the source was silent')
    bad = {k: checker.describe_io(x_) for k, x_ in res.items() if not checker.status_ok(x_)}
    check(not bad, '(c) reads while the source was silent failed: %s' % bad)
    reads_s = time.monotonic() - t_back
    common.wait_until(lambda: (flows.sync_cns(w, allow=allow_clone) and False) or
                      (hydration(w, DST, v_id) or {}).get('calls', 0) > h1.get('calls', 0),
                      60.0, 0.5, '(c) the hydration going on after the drops')
    io = flows.HostIo(exp, sh=c.sh)
    for k in left[-2:]:
        check(flows.read_back(io, k * CPB + PAT, 1) == [seeds[k]], '(c) cluster %d' % k)
    return {'reset_after_s': round(after, 3), 'reads_after_back_s': round(reads_s, 3),
            'local_read_s': round(local_s, 3),
            'reset': ev.get('reset'), 'hydrator': h1,
            'reads': {k: checker.describe_io(x_) for k, x_ in res.items()}}


def slow_source(c):
    """clone_source (e): a source that answers slowly is not reset. A second source volume v2
    with SLOW_CLUSTERS written (one run of clusters), its transfer, and a read limit of
    SLOW_MIB_S on its bdev at the source pool's primary (bdev_set_qos_limit r_mbytes_per_sec, a
    stock RPC): a clone c2 of it, copied at SLOW_SOURCE_BATCH clusters per call, so that one
    hydrate call runs past its bound (SRC_KATO_S) while the source completes a read about every
    second. The destination's agent reads those reads (its timeline event source_slow), resets
    nothing (no source_reset), and the copy completes: the detach, every cluster allocated and
    reading the source's seed. The limit goes, then the transfer."""
    w, r = c.w, c.r
    p1 = r.pool(SRC)
    v2, seeds2, _ns2 = source_volume(w, p1, 'v2', SLOW_CLUSTERS)
    x2 = start_transfer(w, p1, v2.id, DST)
    hd2, _vcs = has_data(w, p1, v2.id, DST)
    source_read_limit(w, p1, v2, SLOW_MIB_S)
    dcn = c.prim(DST)
    try:
        hold(w, DST)
        tune(w, DST, SLOW_SOURCE_BATCH, SLOW_PAUSE_S)
        v, _exp = start_clone(w, DST, 'c2', SRC, x2, hd2, export=False)
        mark = w.agent_mark(dcn)
        hold(w, DST, False)
        det_s = wait_detached(w, DST, v.id)
        slow = clone_events(w, dcn, mark, 'source_slow')
        reset = clone_events(w, dcn, mark, 'source_reset')
        calls, errs = hydrate_calls(w, DST, v.id, dcn, mark)
    finally:
        source_read_limit(w, p1, v2, 0)
    check(slow, '(e) no source_slow event: no hydrate call of c2 ran past its %.0f s bound '
          '(%d calls answered, %d not)' % (SRC_KATO_S, calls, errs))
    check(not reset, '(e) the slow source was reset: %s' % reset[:2])
    check_detached(c, DST, v.id, SLOW_CLUSTERS, {}, '(e)')
    for k, seed in sorted(seeds2.items()):
        check(read_cn(w, DST, v.id, k) == seed, '(e) cluster %d of c2' % k)
    end_transfer(w, SRC, x2)
    return {'detach_s': det_s, 'source_slow': len(slow), 'calls': calls, 'call_errors': errs,
            'limit_mib_s': SLOW_MIB_S}


def source_read_limit(w, pool, v, mib_s):
    """A read limit of mib_s MiB/s on source volume v's bdev at pool's primary
    (bdev_set_qos_limit r_mbytes_per_sec, a stock RPC; 0 removes it): every read of a clone's
    from that source, a hydrate call's or a host's, is slowed there (at SLOW_MIB_S a cluster
    takes about a second)."""
    pc = flows.prim_name(w, pool)
    flows.clients(w)(pc).call('bdev_set_qos_limit', {
        'name': flows.volume_bdev(w, pool, v, pc), 'r_mbytes_per_sec': mib_s})


def wait_hydrate_call(w, pool, td, what, timeout=30.0):
    """Until a read of the allocated clusters of one of volume td's lvols on pool's primary
    answers -EBUSY: a hydrate call of the agent's hydrator runs on that lvol now (the fork
    refuses the read while it runs, busy_retry). Another error ends the wait."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(flows.prim_name(w, p))
    al = sorted(clone_aliases(w, p, td))

    def busy():
        for a in al:
            try:
                cl.call('bdev_lvol_get_allocated_clusters', {'name': a, 'max_ranges': 1})
            except lrpc.RpcError as e:
                if e.code == -errno.EBUSY:
                    return a
                raise TestFail('%s: the allocated clusters of %s: %s' % (what, a, e)) from None
        return None
    return common.wait_until(busy, timeout, 0.01, '%s: a hydrate call of %s running'
                             % (what, names.hex16(td)))


def _hydrate(w):
    """The case's hydration knobs: {'conf': {sp: (batch, pause_ms)}, 'held': {sp}}."""
    st = getattr(w, '_m10_hydrate', None)
    if st is None:
        st = {'conf': {}, 'held': set()}
        w._m10_hydrate = st
    return st


def _send_hydrate(w, pool):
    """One pass of the syncups of pool's CNs (no row judged): the HydrateConf reaches the
    hydrators."""
    r = w.record
    p = r.pool(pool)
    if any(v.clone for v in p.volumes):
        goagents.sync_cns(w, [r.cn(ct.cn).name for ct in p.cntlrs], passes=1)


def tune(w, pool, batch=None, pause_s=None):
    """The hydration of pool's clones (batch and pause, default the options): the HydrateConf
    of every clone in its SyncupCntlr (the relay's set_hydrate), sent unless held."""
    st = _hydrate(w)
    b = batch if batch is not None else (getattr(w.args, 'hydrate_batch', None) or HYDRATE_BATCH)
    ps = pause_s if pause_s is not None else getattr(w.args, 'hydrate_pause_s', None)
    ps = HYDRATE_PAUSE_S if ps is None else ps
    sp = w.record.pool(pool).id
    st['conf'][sp] = (int(b), int(round(float(ps) * 1000)))
    if sp not in st['held']:
        goagents.relay_of(w).set_hydrate(sp, None, *st['conf'][sp])
        _send_hydrate(w, pool)


def hold(w, pool, on=True):
    """Hold (on) or let go the hydration of pool's clones: held, the HydrateConf is the slowest
    the protocol has (one cluster per call, 10 s apart: HOLD_BATCH, HOLD_PAUSE_MS), so that the
    hydrator copies one cluster at most per 10 s; let go, tune's. The agent's hydrator takes a
    new conf at its next call, after the pause it sleeps: a let-go hydration runs again within
    HOLD_PAUSE_MS."""
    st = _hydrate(w)
    sp = w.record.pool(pool).id
    rl = goagents.relay_of(w)
    if on:
        st['held'].add(sp)
        rl.set_hydrate(sp, None, HOLD_BATCH, HOLD_PAUSE_MS)
    else:
        st['held'].discard(sp)
        rl.set_hydrate(sp, None, *st['conf'].get(sp, (HYDRATE_BATCH,
                                                      int(HYDRATE_PAUSE_S * 1000))))
    _send_hydrate(w, pool)


def clone_aliases(w, pool, td):
    """{lvol alias: slice idx} of volume td's lvols in pool."""
    r = w.record
    p = r.pool(pool)
    return {names.volume_alias(r.cluster, p.id, x.id, names.id_of(td)): x.idx for x in p.slices}


def hydrate_calls(w, pool, td, node=None, since=0):
    """The bdev_lvol_hydrate calls of volume td's lvols that node's agent (default pool's
    primary's) logged from mark since on: (answered, failed)."""
    node = node or flows.prim_name(w, pool)
    al = clone_aliases(w, pool, td)
    ok = bad = 0
    for x in flows.agent_rpcs(w, node, since):
        if x.get('method') == 'bdev_lvol_hydrate' and flows.rpc_params(x).get('name') in al:
            if x.get('error'):
                bad += 1
            else:
                ok += 1
    return ok, bad


def hydration(w, pool, td):
    """Clone td's hydration on pool's primary: its typed CloneInfo of a fresh read (hydrated,
    total, detached, degraded, parented; state 'hydrated' once every has-data cluster is copied,
    else 'copying') and the hydrate calls its agent logged (calls answered, errors); None while
    the primary reports no such clone."""
    r = w.record
    p = r.pool(pool)
    info = flows.fresh_info(w, p)
    tid = names.id_of(td)
    if tid not in info.clone_id_to_clone_info:
        return None
    ci = info.clone_id_to_clone_info[tid]
    calls, errs = hydrate_calls(w, p, tid)
    return {'hydrated': int(ci.hydrated), 'total': int(ci.total), 'detached': ci.detached,
            'degraded': ci.degraded, 'parented': ci.parented, 'calls': calls, 'errors': errs,
            'state': 'hydrated' if ci.total and ci.hydrated >= ci.total else 'copying'}


def clone_events(w, node, since=0, event=None):
    """The hydrators' timeline records (source_reset, source_slow) of node's agent from mark
    since on (of event only, if given)."""
    return [x for x in w.agent_records(node, since) if x.get('msg') == TIMELINE
            and x.get('clone_id') is not None and (event is None or x.get('event') == event)]


def record_time(rec):
    """The wall time (seconds) of an agent's log record (its "time": RFC 3339, nanoseconds
    cut to microseconds), or None."""
    t = rec.get('time')
    if not isinstance(t, str):
        return None
    m = re.match(r'^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$', t)
    if m is None:
        return None
    frac = (m.group(2) or '.0')[:7]
    tz = '+00:00' if m.group(3) == 'Z' else m.group(3)
    try:
        return datetime.datetime.fromisoformat(m.group(1) + frac + tz).timestamp()
    except ValueError:
        return None


# -- the worker's steps ----------------------------------------------------------------------------

def host_nqns(w, pool):
    """The host NQNs by which pool's cntlrs read the transfers their clones copy from (kind 7,
    pbconv.clone_src_host_nqn: one per cntlr, no term)."""
    r = w.record
    p = r.pool(pool)
    return [pbconv.clone_src_host_nqn(r.cluster, p.id, ct.id) for ct in p.cntlrs]


def start_transfer(w, src, td, dst, hosts=None, allow=None):
    """The transfer of volume td of pool src to pool dst's cntlrs (the record's hosts: their
    clone-source host NQNs, which the SyncupCntlr also derives once a clone of dst names the
    transfer); the CNs converged (allow: the rows they may leave not ok). The volume must be
    exported by a host-facing namespace (a transfer names its origin namespace), parked if it
    must stay quiet."""
    r = w.record
    x = r.add_transfer(src, td, hosts_of(w, dst) if hosts is None else hosts)
    flows.sync_cns(w, what='CN converge (transfer %s)' % x.nqn, allow=allow)
    return x


def hosts_of(w, dst):
    return host_nqns(w, dst)


def end_transfer(w, src, xfer, allow=None):
    """The transfer's export removed (the record refuses while a clone of it is not detached),
    the CNs converged (allow: the rows they may leave not ok)."""
    r = w.record
    r.remove_transfer(src, getattr(xfer, 'id', xfer))
    flows.sync_cns(w, what='CN converge (transfer removed)', allow=allow)


def source_volume(w, pool, name, clusters, ss=None):
    """A source volume of a transfer: made, one block of each volume cluster in clusters written
    on the primary (write_pattern), then exported by a parked namespace (a transfer names its
    origin namespace; parked, it takes no write, so its has-data clusters are final). (volume,
    {cluster: seed}, namespace)."""
    r = w.record
    p = r.pool(pool)
    v = flows.create_volume(w, p, name, VOL_MIB)
    seeds = write_pattern(w, p, v.id, clusters)
    sub = r.subsystem(p, getattr(ss, 'id', ss)) if ss is not None else (
        next((x for x in p.subsystems if x.transfer is None), None)
        or flows.create_subsystem(w, p, None))
    ns = r.add_namespace(p, sub.id, v.id, parked=True)
    flows.sync_cns(w, what='CN converge (namespace of %s, parked)' % name)
    return v, seeds, ns


def wait_drained(w, pool, td, timeout=60.0):
    """The source primary reports every host-facing namespace of volume td parked and drained
    (CntlrInfo.ns_id_to_gate_info[ns].parked_drained: no write in flight); the namespaces."""
    r = w.record
    p = r.pool(pool)
    nss = [n.id for s, n in r.namespaces_of_volume(p, names.id_of(td)) if s.transfer is None]

    def drained(info):
        return all(n in info.ns_id_to_gate_info and info.ns_id_to_gate_info[n].parked_drained
                   for n in nss)
    if nss:
        try:
            goagents.wait_cntlr(w, p, r.primary(p), drained, timeout,
                                what='namespaces %s parked and drained' % nss)
        except TimeoutError as e:
            raise TestFail(str(e)) from None
    return nss


def has_data(w, src, td, dst):
    """({destination slice idx: [[start, count], ...]}, sorted source volume clusters) of the
    source volume td's clusters that hold data. Refused (TestFail) while a namespace of
    td passes writes (not parked): the read must see the source's final state; then, once the
    source's primary reports every namespace of td parked and drained (wait_drained), the
    has-data bitmaps of every slice (GetThinDeviceBm, goagents.thin_device_bitmaps), mapped
    through both pools' stripe maps."""
    r = w.record
    p = r.pool(src)
    q = r.pool(dst)
    v = r.volume(p, td)
    open_ns = [n.idx for s, n in r.namespaces_of_volume(p, v.id)
               if s.transfer is None and not n.parked]
    check(not open_ns, 'the has-data read of %s refused: namespaces %s pass writes (park '
          'them, or transfer a snapshot volume)' % (v.name, open_ns))
    wait_drained(w, p, v.id)
    per_slice = v.size // len(p.slices) // p.cluster_size
    vcs = set()
    for idx, bm in sorted(goagents.thin_device_bitmaps(w, p, v.id).items()):
        vcs.update(flows.volume_cluster(p, idx, m) for m in pbconv.bitmap_clusters(bm)
                   if m < per_slice)
    per = flows.by_slice(q, vcs)
    return ({i: bitmap.ranges_from_clusters(sorted(s)) for i, s in per.items() if s},
            sorted(vcs))


def start_clone(w, dst, name, src, xfer, hd, export=True, parked=False, ss=None, identity=None,
          idx=None, allow=None):
    """The destination volume of a clone (has-data hd, or None: not known yet), its lvols
    made as esnap clones by the converge; with export, a namespace of it in dst's subsystem
    (ss, default the pool's; identity and idx: a migration's). (volume, exp or None)."""
    r = w.record
    v = r.add_clone(dst, name, src, getattr(xfer, 'id', xfer), hd)
    flows.sync_cns(w, what='CN converge (clone %s)' % name, allow=allow or allow_clone)
    v = r.volume(dst, v.id)
    check(all(v.created.values()), 'clone %s not made in every slice: %s' % (name, v.created))
    exp = None
    if export:
        p = r.pool(dst)
        sub = r.subsystem(p, getattr(ss, 'id', ss)) if ss is not None else (
            r.subsystem(p) if [s for s in p.subsystems if s.transfer is None]
            else r.add_subsystem(p, hosts=list(flows.LAB_HOSTS)))
        ns = r.add_namespace(p, sub.id, v.id, idx=idx, identity=identity, parked=parked)
        flows.sync_cns(w, what='CN converge (namespace of clone %s)' % name,
                       allow=allow or allow_clone)
        exp = flows.exp_of(w, p, ns)
    return v, exp


def allow_clone(row):
    """Rows a converge has while a clone hydrates: its source controller's row not ok (a dead or
    not yet built export of a source cntlr), the leftover the sweep names while a hydrated clone
    waits for its detach (reply code 4)."""
    if row['status'] == 'ok':
        return False
    return row.get('field') == 'clone_id_to_source' or (
        row.get('field') == 'agent_reply' and row.get('code') == goagents.CODE_LEFTOVER)


def allow_held(row):
    """allow_clone(), and a gate's row not ok while it holds the reads of a clone whose source
    is not back yet."""
    return allow_clone(row) or (row['status'] == 'pending'
                                and row.get('field') in ('ns_id_to_gate', 'ns_id_to_namespace'))


def allow_p71(row):
    """allow_clone(), and the pending rows of a snapshot whose origin hydrates still (its
    take waits for the detach)."""
    return allow_clone(row) or (row['status'] == 'pending' and
                                str(row.get('field', '')).startswith('td_id_to_volume') and
                                'hydrates still' in (row.get('text') or ''))


def wait_detached(w, dst, td, timeout=DETACH_WAIT_S, during=None, allow=allow_clone):
    """Converge rounds until volume td of dst is reported detached; during() each round;
    allow: the pending rows a round may have (allow_clone(), or allow_p71())."""
    r = w.record
    t0 = time.monotonic()

    def done():
        flows.sync_cns(w, what='CN converge (hydrating)', allow=allow)
        if during is not None:
            during()
        return not r.is_clone_destination(dst, td)
    common.wait_until(done, timeout, 1.0, 'clone %s of %s to be detached' % (td, dst))
    s = round(time.monotonic() - t0, 3)
    log('clone %s of %s detached after %.1f s', td, dst, s)
    return s


def write_pattern(w, pool, td, clusters):
    """One block (PAT) of each volume cluster in clusters, written on pool's primary through
    the volume's bdev (lvol or stripe); {cluster: seed}."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    bdev = flows.volume_bdev(w, p, r.volume(p, td))
    out = {}
    for k in clusters:
        seed = checker.SEEDS.one()
        checker.write_blocks(cl, bdev, k * CPB + PAT, 1, seed)
        out[k] = seed
    flows.close_bdev(cl, bdev)
    return out


def read_cn(w, pool, td, k):
    """The seed of block PAT of volume cluster k read on pool's primary (0: zeros)."""
    r = w.record
    p = r.pool(pool)
    pc = flows.prim_name(w, p)
    cl = flows.clients(w)(pc)
    bdev = flows.volume_bdev(w, p, r.volume(p, td))
    try:
        return checker.read_blocks(cl, bdev, k * CPB + PAT, 1)[0][1]
    finally:
        flows.close_bdev(cl, bdev)


def busy_retry(fn, what, timeout=BUSY_WAIT_S):
    """fn() again while it answers -EBUSY: the fork refuses an lvol's allocated clusters while
    an action runs on it (vbdev_lvol_get_allocated_clusters), which a hydrate call of the
    agent's hydrator is; a call is bounded (a failing source fails it within its fast_io_fail
    time, a silent one at the hydrator's call bound and reset). The last error after timeout."""
    deadline = time.monotonic() + timeout
    while True:
        try:
            return fn()
        except lrpc.RpcError as e:
            if e.code != -errno.EBUSY or time.monotonic() >= deadline:
                raise
            log('%s: busy (a hydrate call in flight), again', what)
        time.sleep(0.05)


def lvol_state(w, pool, td):
    """{slice idx: {'esnap', 'degraded', 'allocated': set of volume clusters, 'external'}} of
    volume td's lvols on pool's primary (each lvol's reads again while a hydrate call of the
    agent's makes them busy: busy_retry)."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(flows.prim_name(w, p))
    out = {}
    for x in p.slices:
        lvs = names.slice_store(r.cluster, p.id, x.id)
        alias = names.volume_alias(r.cluster, p.id, x.id, td)
        lv = lstatus.lvols(cl, lvs).get(alias) or {}
        a, first = busy_retry(lambda: (
            bitmap.allocated_clusters(cl, alias),
            cl.call('bdev_lvol_get_allocated_clusters', {'name': alias, 'max_ranges': 1})),
            'allocated clusters of %s' % alias)
        vcs = {flows.volume_cluster(p, x.idx, m) for s_, n in a.ranges
               for m in range(s_, s_ + n)}
        out[x.idx] = {'esnap': bool(lv.get('is_esnap_clone')),
                      'degraded': bool(lv.get('is_degraded')), 'allocated': vcs,
                      'external': (first or {}).get('external_snapshot')}
    return out


def hydrate_targets(w, pool, td, node, mark):
    """The volume clusters that node's agent asked bdev_lvol_hydrate for since mark (its log's
    "tgt rpc" records: alias, start_cluster, num_clusters), for volume td's lvols."""
    r = w.record
    p = r.pool(pool)
    by_alias = {names.volume_alias(r.cluster, p.id, x.id, td): x.idx for x in p.slices}
    out = set()
    for rec in flows.agent_rpcs(w, node, mark):
        if rec.get('method') != 'bdev_lvol_hydrate':
            continue
        q = flows.rpc_params(rec)
        i = by_alias.get(q.get('name'))
        if i is None:
            continue
        a, n = int(q.get('start_cluster', 0)), int(q.get('num_clusters', 0))
        out.update(flows.volume_cluster(p, i, m) for m in range(a, a + n))
    return out


def compare_dst_legs(w, what):
    """The raw compare of every group's legs of the destination pool (the lab's oracle):
    {group: seconds}."""
    r = w.record
    return {names.hex16(g.id): oracle.compare_legs(w, DST, g, what=what).get('seconds')
            for _s, g in r.groups(r.pool(DST))}


def allocated(state_):
    return set().union(*[x['allocated'] for x in state_.values()]) if state_ else set()


def check_served(c, io, src_seeds, what):
    """Every pattern block of src_seeds read through io (a HostIo of the clone) has the
    source's seed."""
    for k, seed in sorted(src_seeds.items()):
        got = flows.read_back(io, k * CPB + PAT, 1)
        check(got == [seed], '%s: cluster %d reads %s, want the source\'s %d'
              % (what, k, got, seed))


def check_detached(c, dst, td, want_data, written, what):
    """After the detach: no slice is an esnap clone or degraded, none names an external
    snapshot; every cluster in want_data is allocated; nothing outside want_data | written |
    the load's region is."""
    st = lvol_state(c.w, dst, td)
    for i, x in sorted(st.items()):
        check(not x['esnap'] and not x['degraded'] and not x['external'],
              '%s: slice %d after the detach: esnap %s, degraded %s, external %s'
              % (what, i, x['esnap'], x['degraded'], x['external']))
    alloc = allocated(st)
    miss = sorted(set(want_data) - alloc)
    check(not miss, '%s: has-data clusters %s not allocated after the detach' % (what, miss))
    load = set(range(LOAD_FIRST, LOAD_FIRST + LOAD_CLUSTERS))
    extra = sorted(alloc - set(want_data) - set(written) - load)
    check(not extra, '%s: clusters %s allocated that neither the source nor a write holds'
          % (what, extra))
    return {'allocated': len(alloc), 'want': len(set(want_data))}


def check_holes(io, holes, what):
    for k in holes:
        z = io.zeros(k * CPB, CPB)
        check(z is None, '%s: hole cluster %d reads data at block %s' % (what, k, z))


def _calls(recs, method):
    """[(position, params, error)] of the "tgt rpc" records of method in recs."""
    return [(i, flows.rpc_params(x), x.get('error')) for i, x in enumerate(recs)
            if x.get('msg') == world.MSG_TGT_RPC and x.get('method') == method]


def _detached_event(recs, td):
    """The position and record of the agent's timeline event clone_detached of volume td in
    recs, or (None, None)."""
    for i, x in enumerate(recs):
        if x.get('msg') == TIMELINE and x.get('event') == 'clone_detached' and \
                x.get('td') == names.hex16(td):
            return i, x
    return None, None


def detach_problems(w, pool, td, node, since=0, forced=None):
    """What node's agent log from mark since on does not show of clone volume td's detach: the
    agent holds a clone detached only once a bdev_lvol_detach_parent_bdev of every slice's lvol
    answered with no error in its process (with the source as parent, or a confirming call with
    none), so each such answer comes before its timeline event clone_detached of the volume
    (forced: the event's flag, when given), whose report the record reads. [] when it shows
    them."""
    al = clone_aliases(w, pool, td)
    recs = w.agent_records(node, since)
    ev, rec = _detached_event(recs, td)
    if ev is None:
        return ['%s: no clone_detached event of volume %s' % (node, names.hex16(td))]
    out = []
    if forced is not None and bool(rec.get('forced')) != forced:
        out.append('%s: clone_detached of %s with forced %s, want %s'
                   % (node, names.hex16(td), rec.get('forced'), forced))
    done = {q.get('name') for i, q, err in _calls(recs, 'bdev_lvol_detach_parent_bdev')
            if i < ev and not err}
    for a in sorted(set(al) - done):
        out.append('%s: no bdev_lvol_detach_parent_bdev of %s answered before the volume\'s '
                   'clone_detached' % (node, a))
    return out


def forced_detach_problems(w, pool, td, exp, node, since=0):
    """What node's agent log from mark since on does not show of the forced detach of clone
    volume td (a clone latched for deletion; exp: its namespace's exp_of, or None): its gate on
    node suspended (deadline DETACH_DEADLINE_MS, action resume) before the first detach and
    resumed after the last; no bdev_lvol_hydrate of its lvols from that suspend (or the first
    detach) on: the hydrator is stopped, after its call in flight, before the detach; no
    timeline event source_reset of the clone (the forced pass resets the source when a read of
    the lvols answers busy: a hydrate call still runs, of a hydrator not stopped); exactly one
    detach per slice's lvol, each naming its source as parent and answered, before the event
    clone_detached with forced; then the member views deleted (several slices) and the source's
    controller detached. A hydrator not stopped shows only while a call of it runs at the pass
    (clone_force_delete (a) latches during one, over a slowed source). [] when it shows
    them."""
    r = w.record
    p = r.pool(pool)
    cn = r.cn(node).id
    al = clone_aliases(w, p, td)
    recs = w.agent_records(node, since)
    out = list(detach_problems(w, p, td, node, since, forced=True))
    resets = [x for x in recs if x.get('msg') == TIMELINE and x.get('event') == 'source_reset'
              and x.get('clone_id') == names.hex16(td)]
    if resets:
        out.append('%s: source_reset of clone %s during the forced detach: %s' % (
            node, names.hex16(td), [{k: x.get(k) for k in ('why', 'cause', 'alias', 'reset')
                                     if x.get(k)} for x in resets[:2]]))
    det = [(i, q) for i, q, err in _calls(recs, 'bdev_lvol_detach_parent_bdev')
           if q.get('name') in al]
    for a in sorted(al):
        mine = [q for _i, q in det if q.get('name') == a]
        if len(mine) != 1 or not mine[0].get('parent'):
            out.append('%s: the detaches of %s: %s, want one naming its source as parent'
                       % (node, a, mine))
    if not det:
        return out
    first, last = det[0][0], det[-1][0]
    begin = first
    if exp is not None:
        gate = names.ns_gate(r.cluster, cn, p.id, exp.ns)
        sus = [(i, q) for i, q, err in _calls(recs, 'dnv_gate_suspend')
               if q.get('name') == gate and not err]
        ours = [i for i, q in sus if i < first and q.get('action') == 'resume' and
                int(q.get('deadline_ms', 0)) == DETACH_DEADLINE_MS]
        if not ours:
            out.append('%s: no suspend of gate %s (deadline %d ms, action resume) before the '
                       'detach: %s' % (node, gate, DETACH_DEADLINE_MS, sus))
        else:
            begin = ours[-1]
        if not any(i > last for i, q, err in _calls(recs, 'dnv_gate_resume')
                   if q.get('name') == gate and not err):
            out.append('%s: no resume of gate %s after the detach' % (node, gate))
    hyd = sorted({q.get('name') for i, q, _e in _calls(recs, 'bdev_lvol_hydrate')
                  if i > begin and q.get('name') in al})
    if hyd:
        out.append('%s: bdev_lvol_hydrate of %s during the forced detach' % (node, hyd))
    if len(p.slices) > 1:
        gone = {q.get('name') for i, q, err in _calls(recs, 'dnv_stripe_view_delete')
                if i > last and not err}
        for x in p.slices:
            view = names.clone_view(r.cluster, cn, p.id, td, x.idx)
            if view not in gone:
                out.append('%s: member view %s not deleted after the detach' % (node, view))
    ctrlr = names.clone_src_ctrlr(r.cluster, cn, p.id, td)
    if not any(i > last and q.get('name') == ctrlr and not err
               for i, q, err in _calls(recs, 'bdev_nvme_detach_controller')):
        out.append('%s: the source\'s controller %s not detached after the detach'
                   % (node, ctrlr))
    return out


def clone_objects(w, node, pool, td):
    """The source controller and, over several slices, the member views of clone volume td of
    pool that CN node lists."""
    r = w.record
    p = r.pool(pool)
    cn = r.cn(node).id
    cl = flows.clients(w)(node)
    ctrlr = names.clone_src_ctrlr(r.cluster, cn, p.id, td)
    out = [ctrlr] if ctrlr in lstatus.nvme_controllers(cl) else []
    if len(p.slices) > 1:
        bd = lstatus.bdevs(cl)
        out += [n for n in (names.clone_view(r.cluster, cn, p.id, td, x.idx) for x in p.slices)
                if n in bd]
    return out


def wait_clone_gone(w, node, pool, td, what, allow=None, timeout=60.0):
    """Converge rounds until CN node lists neither the source controller nor a member view of
    clone volume td: the detach drops them (the next converge's sweep, when one is still held
    after its pass)."""
    def gone():
        flows.sync_cns(w, what='CN converge (%s)' % what, allow=allow or allow_clone)
        return not clone_objects(w, node, pool, td)
    common.wait_until(gone, timeout, 1.0, '%s: the source and views of %s gone from %s'
                      % (what, names.hex16(td), node))


def source_ctrlrs(w, node, pool):
    """The clone-source controllers (kind c7) of pool that CN node lists."""
    r = w.record
    p = r.pool(pool)
    out = []
    for n in lstatus.nvme_controllers(flows.clients(w)(node)):
        b = names.parse_dm(n)
        if b is not None and b.kind == names.KIND_CLONE_SRC and b.ids and b.ids[0] == p.id:
            out.append(n)
    return sorted(out)


def wait_parented(w, pool, td, what, timeout=60.0):
    """Converge rounds until the record holds clone volume td parented: the scripted worker
    writes it from the primary's CloneInfo.parented once every slice's lvol is an esnap clone of
    the source (a set-up check: the agent detaches no clone whose request lacks it)."""
    r = w.record

    def done():
        flows.sync_cns(w, what='CN converge (%s)' % what, allow=allow_clone)
        return bool(r.volume(pool, td).clone.get('parented'))
    common.wait_until(done, timeout, 1.0, '%s: the record\'s clone %s parented'
                      % (what, names.hex16(td)))


def allow_degraded(w, pool, td):
    """allow_clone(), and the rows of volume td while its lvols opened without their source and
    no clone of the request names it: its lvols' error rows (RES_REASON_VOLUME_DEGRADED), the
    pending rows of its lvols and of its namespaces and their gates (no base), and, over
    several slices, its stripe's row, which reads missing ("no stripe"): the volume gets no
    base, so the node lists no stripe of it (cnagent.md CN14)."""
    r = w.record
    p = r.pool(pool)
    nss = {n.id for _s, n in r.namespaces_of_volume(p, td)}
    sp = names.hex16(p.id)

    def allow(row):
        if allow_clone(row):
            return True
        f, ids = str(row.get('field', '')), row.get('ids') or ()
        if sp not in str(row.get('object', '')) or not ids:
            return False            # another pool's row, whose ids may be the same numbers
        if f.startswith('td_id_to_volume') and ids[0] == td:
            if f == 'td_id_to_volume.stripe_info' and row['status'] == 'missing':
                return True
            return row['status'] == 'pending' or (row['status'] == 'error' and
                                                  row.get('reason') == DEGRADED)
        return f in ('ns_id_to_gate', 'ns_id_to_namespace') and ids[0] in nss and \
            row['status'] == 'pending'
    return allow


def volume_rows(rows, pool, td, field):
    """The rows of field (td_id_to_volume.slice_id_to_lvol, ns_id_to_gate, ...) whose first id
    is td, of pool (its id in the row's object)."""
    sp = names.hex16(pool.id)
    return [x for x in rows if x.get('field') == field and (x.get('ids') or (None,))[0] == td
            and sp in str(x.get('object', ''))]


def lvol_rows_by_slice(rows):
    """{slice id: (status, reason, text)} of lvol rows (field
    td_id_to_volume.slice_id_to_lvol): what a converge and a read of the same lvols compare."""
    return {x['ids'][1]: (x['status'], x.get('reason'), x.get('text')) for x in rows}


def spdk_load(w, exp, name):
    """A journaled load of the host process on the load's clusters of exp's namespace."""
    ld = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name=name,
                                  offset=LOAD_FIRST * CPB, num=LOAD_CLUSTERS * CPB)
    ld.start()
    return ld


def end_load(ld, what):
    """The load stopped, clean (no failed IO, no violation), its journal verified."""
    ld.stop()
    ld.assert_clean()
    res = ld.verify()
    log('%s: load %s verified: %s', what, ld.name, {k: res.get(k) for k in
                                                    ('blocks', 'violations', 'checked')
                                                    if k in (res or {})})
    return res


# -- the cases ---------------------------------------------------------------------------------------

def transfer(w):
    """The transfer case (lab/README.md, `lab.transfer`)."""
    c = setup(w)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    # the origin, written on the CN, then a namespace of it served to the hosts, then parked
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
    sub1 = next((s_ for s_ in p1.subsystems if s_.transfer is None), None) or \
        flows.create_subsystem(w, p1, None)
    ns1 = flows.create_namespace(w, p1, sub1, v1)
    # the other source: a volume no host writes, exported by a parked namespace only (a
    # transfer names its origin namespace)
    v2, seeds2, _ns2 = source_volume(w, p1, 'v2', (0, 7, 33), ss=sub1)
    # the read of the has-data clusters is refused while the origin's namespace passes
    # writes (the worker's rule: the read must see the source's final state)
    try:
        has_data(w, p1, v1.id, DST)
    except TestFail as e:
        out['p41_refused'] = str(e)
    else:
        raise TestFail('the has-data read of a volume whose namespace passes writes was '
                       'not refused')
    fo.park(w, SRC, ns1.id)
    out['origin'] = {'nqn': sub1.nqn, 'uuid': ns1.uuid}
    x1 = start_transfer(w, p1, v1.id, DST)
    x2 = start_transfer(w, p1, v2.id, DST)
    out['xfer'] = {'nqn': x1.nqn, 'serial': x1.serial, 'uuid': x1.namespaces[0].uuid}
    check(x1.nqn != sub1.nqn and x1.namespaces[0].uuid != ns1.uuid,
          'the transfer takes the origin\'s NQN or identity: %s' % out)
    has_data(w, p1, v1.id, DST)             # parked: the read is let through
    for x, td, sd in ((x1, v1.id, seeds), (x2, v2.id, seeds2)):
        _check_export(c, x, td)
        _read_through(c, x, sd, 'transfer %s' % x.nqn)
    # a host not listed is refused
    p_ = r.pool(SRC)
    pc = r.cn(r.primary(p_).cn)
    cl = flows.clients(w)('host')
    try:
        cl.bdev_nvme_attach_controller(flows.PROBE_CTRLR, pc.addr, pc.port, x1.nqn,
                                       hostnqn=names.SPDK_HOST_NQN)
    except lrpc.RpcError as e:
        out['refused'] = lrpc.err_text(e)
    else:
        cl.bdev_nvme_detach_controller(flows.PROBE_CTRLR)
        raise TestFail('the transfer admitted a host it does not list (%s)' % names.SPDK_HOST_NQN)
    # a takeover of a pool that serves no namespace (the destination: this case serves none on
    # it), judged without a listener: the agent's served mark, and a raw compare of its legs
    out['no_namespace'] = takeover_unserved(c, DST)
    # a failover of the source pool: the export is rebuilt on the new primary
    ho = fo.handover(w, SRC)
    out['handover'] = {'term': ho.term, 'new': ho.new, 'total_s': ho.total_s}
    for x, td, sd in ((x1, v1.id, seeds), (x2, v2.id, seeds2)):
        _check_export(c, x, td)
        _read_through(c, x, sd, 'transfer %s after the handover' % x.nqn)
    end_transfer(w, SRC, x1)
    end_transfer(w, SRC, x2)
    for n in w.cn_names():
        subs = lstatus.subsystems(flows.clients(w)(n))
        check(x1.nqn not in subs and x2.nqn not in subs, '%s: a transfer\'s subsystem is left'
              % n)
    flows.assert_model(w, SRC, 'after the transfers')
    c.save('transfer')
    flows.finish(w, c.kh, c.sh)
    return out


def takeover_unserved(c, pool):
    """A takeover of a pool with no namespace (kill -9 of its primary), which
    failover.promotion_checks cannot judge (they wait for a listener to go optimized). The
    readiness signal without a listener is the term served (CntlrInfo.term_served), held to the
    rule its optimized listener is held to (served_problems); then a raw compare of every
    group's legs. The killed CN comes back as a standby."""
    w, r = c.w, c.r
    p = r.pool(pool)
    check(not [n for _s, n in r.namespaces(p)], 'pool %s serves a namespace' % p.name)
    old = c.prim(pool)
    new = fo.other_cn(w, p)
    mark = w.agent_mark(new)
    nw = len(faults.timeline(w))
    to = fo.takeover(w, pool, checks=False)
    promote = next((e for e in faults.timeline(w)[nw:] if e['event'] == 'promote'
                    and int(e.get('term', -1)) == to.term), None)
    probs = served_problems(w, pool, new, mark, to.term, promote)
    check(not probs, 'the takeover of %s (no namespace): %s' % (p.name, '; '.join(probs)))
    cmp_ = {names.hex16(g.id): oracle.compare_legs(w, pool, g, what='after the takeover')
            .get('seconds') for _s, g in r.groups(r.pool(pool))}
    fo.come_back(w, old)
    flows.assert_model(w, pool, 'after the takeover of a pool with no namespace')
    return {'old': old, 'new': new, 'term': to.term, 'compare_s': cmp_}


def served_problems(w, pool, new, mark, term, promote):
    """The promotion rule without a listener: the new primary new reports term served at term
    (a fresh read of its typed CntlrInfo); it skipped no lease wait (no lease_skipped event of
    the pool at the term in its log since mark: the old primary never stopped its mirrors in
    order, so the starts are unclean); and its term file's served mark (the file's write time
    in its local store) comes at least one lease after the promotion (promote: the worker's
    timeline event; the wait counts from the agent's receipt of the confirmations, which is
    after it; one machine, one clock)."""
    r = w.record
    p = r.pool(pool)
    sp = names.hex16(p.id)
    out = []
    info = flows.fresh_info(w, p, r.cntlr(p, new))
    if info.term_served != term:
        out.append('term %d: %s reports term %d served' % (term, new, info.term_served))
    skipped = [e for e in w.agent_records(new, mark) if e.get('msg') == TIMELINE
               and e.get('event') == 'lease_skipped' and e.get('sp_id') == sp
               and int(e.get('term', -1)) == term]
    if skipped:
        out.append('term %d: the lease wait was skipped: %s' % (term, skipped[0]))
    ct = r.cntlr(p, new)
    path = os.path.join(w.agent_store_dir(new), 'term-%s-%s-%s-%s' % (
        names.hex16(r.cluster), names.hex16(ct.cn), sp, names.hex16(ct.id)))
    if promote is None:
        out.append('term %d: no promote event in the worker\'s timeline' % term)
    elif not os.path.exists(path):
        out.append('term %d: no term file %s' % (term, path))
    else:
        waited = os.path.getmtime(path) - float(promote['t'])
        if waited < p.lease_ms / 1000.0:
            out.append('term %d: served %.3f s after the promotion, less than one lease (%d ms)'
                       % (term, waited, p.lease_ms))
    return out


def _check_export(c, x, td):
    """On every cntlr of the source: the transfer's subsystem (its NQN, serial, model, hosts =
    the destination's), its namespace (nsid 1, the transfer's identity, not the origin's), its
    gate (fail_writes; read-only on the primary's base; no base on a standby)."""
    w, r = c.w, c.r
    p = r.pool(SRC)
    probs = flows.model_problems(w, p)
    check(not probs, 'transfer %s: %s' % (x.nqn, '; '.join(probs[:6])))
    origin = [n.uuid for s, n in r.namespaces_of_volume(p, td) if s.transfer is None]
    check(x.namespaces[0].uuid not in origin, 'the transfer shares the origin\'s identity')


def _read_through(c, x, seeds, what):
    """The destination's first cntlr's clone-source host NQN reads the transfer (the host
    process, a test controller) and gets the source's pattern; a write through it fails."""
    w, r = c.w, c.r
    p = r.pool(SRC)
    q = r.pool(DST)
    pc = r.cn(r.primary(p).cn)
    hn = pbconv.clone_src_host_nqn(r.cluster, q.id, q.cntlrs[0].id)
    cl = flows.clients(w)('host')
    ctrl = 'labxfer'
    cl.bdev_nvme_attach_controller(ctrl, pc.addr, pc.port, x.nqn, hostnqn=hn)
    bdev = ctrl + 'n1'
    try:
        for k, seed in sorted(seeds.items()):
            got = checker.read_blocks(cl, bdev, k * CPB + PAT, 1)[0][1]
            check(got == seed, '%s: cluster %d reads %s, want %d' % (what, k, got, seed))
        res = checker.io(cl, bdev, 'write', 5 * CPB, 1, checker.SEEDS.one())
        check(not checker.status_ok(res), '%s: a write through the transfer succeeded' % what)
    finally:
        flows.close_bdev(cl, bdev)
        cl.bdev_nvme_detach_controller(ctrl)
        time.sleep(0.5)                 # the host process asserts on a stop 250 ms after


def clone(w):
    """The clone case (lab/README.md, `lab.clone`)."""
    c = setup(w, kernel=True)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    v1, seeds, _ns1 = source_volume(w, p1, 'v1', HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, vcs = has_data(w, p1, v1.id, DST)
    check(set(vcs) == set(HAS_DATA), 'F4 of the source: %s, want %s' % (vcs, sorted(HAS_DATA)))
    hold(w, DST)            # served while the hydration is held (one cluster per 10 s at most)
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    st0 = lvol_state(w, DST, v.id)
    check(all(s['esnap'] and not s['degraded'] for s in st0.values()),
          'the clone\'s lvols: %s' % st0)
    out['served_alloc'] = len(allocated(st0))
    check(allocated(st0) <= set(HAS_DATA) and len(allocated(st0)) <= HOLD_BATCH * 2,
          'clusters %s allocated while the hydration is held (at most a held call\'s or two, of '
          'has-data clusters)' % sorted(allocated(st0)))
    check_served(c, io, {k: s for k, s in seeds.items() if not LOAD_FIRST <= k <
                         LOAD_FIRST + LOAD_CLUSTERS}, 'served at once')
    # writes, discards and a load during the copy (the hydration held, so none is copied yet)
    written = {}
    for k in HOST_WRITE:
        res = io.write(k * CPB + PAT, 1)
        check(res['ok'], 'host write of cluster %d: %s' % (k, res))
        written[k] = res['seed']
    for k in DISCARD_WRITE:
        check(io.discard(k * CPB, CPB)['ok'], 'discard of cluster %d' % k)
        res = io.write(k * CPB + PAT, 1)
        check(res['ok'], 'write after the discard of cluster %d: %s' % (k, res))
        written[k] = res['seed']
    for k in DISCARD_ONLY:
        check(io.discard(k * CPB, CPB)['ok'], 'discard of cluster %d' % k)
    # the command size limit while the clone still reads from the source: the kernel host's 4 MiB commands, a
    # write into holes and a read across clusters only the source holds
    flows.connect_kernel(w, c.kh, exp)
    flows._check_identity(w, r.pool(DST), c.kh, exp)
    kio = flows.HostIo(exp, kh=c.kh)
    big = kio.write(40 * CPB, 1024)
    check(big['ok'], 'a 4 MiB write through the kernel host: %s' % big)
    check(flows.read_back(kio, 40 * CPB, 1024) == [big['seed']] * 1024,
          'a 4 MiB read through the kernel host')
    written.update({k: big['seed'] for k in range(40, 44)})     # every block carries its seed
    span = flows.read_back(kio, 0, 4 * CPB)
    for k in (0, 1, 2, 3):
        want = written.get(k, seeds[k])
        check(span[k * CPB + PAT] == want, 'a 4 MiB read through the kernel host from the '
              'source: cluster %d reads %s, want %d' % (k, span[k * CPB + PAT], want))
    ld = spdk_load(w, exp, 'clone')
    tune(w, DST, SLOW_BATCH, SLOW_PAUSE_S)      # a hydration that lasts through the race rounds
    hold(w, DST, False)
    # under a running hydration: discard, write and read back clusters that hold data
    # while the hydrator copies them; the host always reads its write, never the source's.
    # Evidence of the overlap: the hydrator's calls made during the rounds
    t_end = time.monotonic() + RACE_S
    n = 0
    calls0 = (hydration(w, DST, v.id) or {}).get('calls', 0)
    while time.monotonic() < t_end:
        hs = hydration(w, DST, v.id) or {}
        if n and hs.get('state') == 'hydrated':
            break
        for k in RACE:
            check(io.discard(k * CPB, CPB)['ok'], 'discard of cluster %d' % k)
            res = io.write(k * CPB + PAT, 1)
            check(res['ok'], 'write after the discard of cluster %d: %s' % (k, res))
            got = io.read(k * CPB + PAT, 1)
            check(got == [res['seed']], 'cluster %d reads %s right after its write %d, '
                  'during the hydration' % (k, got, res['seed']))
            written[k] = res['seed']
        n += 1
    calls1 = (hydration(w, DST, v.id) or {}).get('calls', calls0)
    out['p78_race'] = {'rounds': n, 'hydrate_calls_during': calls1 - calls0,
                       'hydration': hydration(w, DST, v.id)}
    check(n >= 2 and calls1 > calls0, '%d race rounds, %d hydrate calls during them: '
          'the rounds did not overlap the hydration' % (n, calls1 - calls0))
    det_s = wait_detached(w, DST, v.id)
    end_load(ld, 'clone')
    out['detach_s'] = det_s
    out['after'] = check_detached(c, DST, v.id, HAS_DATA, written, 'clone')
    out['compare'] = compare_dst_legs(w, 'clone after the detach')
    # the destination is the source plus the writes; a write after a discard stays
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        want = written.get(k, seed)
        got = flows.read_back(io, k * CPB + PAT, 1)
        check(got == [want], 'cluster %d reads %s, want %d' % (k, got, want))
    for k, seed in sorted(written.items()):
        check(flows.read_back(io, k * CPB + PAT, 1) == [seed], 'host write of cluster %d lost'
              % k)
    # a discard of a cluster not copied yet is not remembered (decision row 25, item (18))
    out['discard_only'] = {k: flows.read_back(io, k * CPB + PAT, 1) for k in DISCARD_ONLY}
    for k in DISCARD_ONLY:
        check(out['discard_only'][k] == [seeds[k]], 'cluster %d discarded before its copy reads '
              '%s, want the source\'s %d (a discard before the copy is not remembered)' % (k, out['discard_only'][k],
                                                                   seeds[k]))
    check_holes(io, HOLES, 'clone')
    # the command size limit after the detach too
    check(flows.read_back(kio, 40 * CPB, 1024) == [big['seed']] * 1024,
          'a 4 MiB read through the kernel host after the detach')
    # the source goes after the detach; the destination does not notice
    end_transfer(w, SRC, x)
    check(flows.read_back(io, 0 * CPB + PAT, 1) == [seeds[0]], 'the clone after the source '
          'went')
    flows.assert_model(w, DST, 'after the clone')
    c.save('clone')
    flows.finish(w, c.kh, c.sh)
    return out


def clone_takeover(w):
    """The clone_takeover case (lab/README.md, `lab.clone_takeover`; decision row 24's third
    check)."""
    c = setup(w)
    r = c.r
    out = c.out
    tune(w, DST, SLOW_BATCH, SLOW_PAUSE_S)      # a hydration that lasts past the kill
    p1 = r.pool(SRC)
    v1, seeds, _ns1 = source_volume(w, p1, 'v1', HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    ld = spdk_load(w, exp, 'takeover')
    # about a quarter hydrated (clusters the load does not write), then the destination's
    # primary killed
    copied = set(HAS_DATA) - set(range(LOAD_FIRST, LOAD_FIRST + LOAD_CLUSTERS))
    quarter = max(1, len(copied) // 4)

    def some():
        flows.sync_cns(w, what='CN converge (hydrating)', allow=allow_clone)
        return len(allocated(lvol_state(w, DST, v.id)) & copied) >= quarter
    hold(w, DST, False)
    common.wait_until(some, 120.0, 0.2, 'a quarter of the clone hydrated')
    # the load stops right before the kill: its journal holds what the old primary
    # acknowledged, which the new one must still read after its hydration and detach (the
    # SPDK host's IO failures at its ANA transition timeout during the takeover are the failover
    # cases' matter). The hydration goes on up to the kill (a call may be in flight when the
    # primary dies); the hold set with the kill only keeps the new primary's hydrator waiting
    # for the checks below
    ld.stop()
    ld.assert_clean()
    a_kill = allocated(lvol_state(w, DST, v.id))
    left = len(set(HAS_DATA) - a_kill)
    check(left >= 2, 'set-up: %d has-data clusters left at the kill (want 2 or more to show '
          'the resume from the map)' % left)
    old = c.prim(DST)
    new = fo.other_cn(w, r.pool(DST))
    m_old, m_new = w.agent_mark(old), w.agent_mark(new)
    hold(w, DST)
    to = fo.takeover(w, DST, to_cn=new, allow=allow_clone)
    calls_old = [x for x in flows.agent_rpcs(w, old, m_old)
                 if x.get('method') == 'bdev_lvol_hydrate']
    out['takeover'] = {'old': old, 'new': to.new, 'term': to.term, 'total_s': to.total_s,
                       'left_at_kill': left, 'old_calls_after_mark': len(calls_old),
                       'old_call_cut': any(x.get('error') for x in calls_old)}
    st = lvol_state(w, DST, v.id)
    check(all(s['esnap'] and not s['degraded'] for s in st.values()),
          'after the takeover the clone\'s lvols are %s (spike check 3: not degraded)' % st)
    a0 = allocated(st)
    hold(w, DST, False)
    out['detach_s'] = wait_detached(w, DST, v.id)
    out['verify'] = ld.verify()
    # the killed CN back as a standby (as the failover cases' takeovers do), after the detach:
    # it has no source to build
    fo.come_back(w, old)
    # the new primary goes on from the lvols' map: none of its hydrate calls covers a
    # cluster mapped at the kill, and it hydrated what was left
    targets = hydrate_targets(w, DST, v.id, new, m_new)
    again = sorted(targets & a_kill)
    out['p74'] = {'left_at_kill': left, 'new_call_clusters': len(targets),
                  'allocated_after_takeover': len(allocated(lvol_state(w, DST, v.id)) - a0)}
    check(not again, 'the new primary hydrated clusters %s again (mapped at the kill)'
          % again)
    check(targets, 'the new primary made no hydrate call (%d clusters were left)' % left)
    check_detached(c, DST, v.id, HAS_DATA, {}, 'clone_takeover')
    out['compare'] = compare_dst_legs(w, 'clone_takeover after the detach')
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        check(flows.read_back(io, k * CPB + PAT, 1) == [seed], 'cluster %d after the takeover'
              % k)
    end_transfer(w, SRC, x)
    c.save('clone_takeover')
    flows.finish(w, c.kh, c.sh)
    return out


def check_force_deleted(c, io, td, seeds, what):
    """After a forced detach of clone volume td: no slice an esnap clone, degraded or naming an
    external snapshot; of the has-data clusters outside the load's region, the allocated ones
    read the source's seed and the others zeros, unallocated (some of each); the holes zeros,
    unallocated; nothing allocated beyond the has-data clusters and the load's region.
    {'copied': [...], 'zeros': [...]}."""
    st = lvol_state(c.w, DST, td)
    for i, x in sorted(st.items()):
        check(not x['esnap'] and not x['degraded'] and not x['external'],
              '%s: slice %d after the forced detach: esnap %s, degraded %s, external %s'
              % (what, i, x['esnap'], x['degraded'], x['external']))
    alloc = allocated(st)
    load = set(range(LOAD_FIRST, LOAD_FIRST + LOAD_CLUSTERS))
    want = sorted(set(HAS_DATA) - load)
    copied = [k for k in want if k in alloc]
    zeros = [k for k in want if k not in alloc]
    check(copied and zeros, '%s: has-data clusters copied %s, not copied %s: want some of each'
          % (what, copied, zeros))
    for k in copied:
        got = flows.read_back(io, k * CPB + PAT, 1)
        check(got == [seeds[k]], '%s: copied cluster %d reads %s, want the source\'s %d'
              % (what, k, got, seeds[k]))
    for k in zeros + list(HOLES):
        z = io.zeros(k * CPB, CPB)
        check(z is None, '%s: cluster %d, never copied, reads data at block %s' % (what, k, z))
    check(not set(HOLES) & alloc, '%s: holes %s allocated' % (what, sorted(set(HOLES) & alloc)))
    extra = sorted(alloc - set(HAS_DATA) - load)
    check(not extra, '%s: clusters %s allocated that neither the source nor the load holds'
          % (what, extra))
    return {'copied': copied, 'zeros': zeros}


def clone_force_delete(w):
    """The clone_force_delete case (lab/README.md, `lab.clone_force_delete`): a clone deleted
    with force is detached from its source, without the final check, before the record drops
    it (a); then one takeover of the destination shows the detached clone kept (b), a clone
    latched while the primary dies detached by the new one (c), and a volume left an esnap
    clone of a source no request names refused as degraded until its delete (d)."""
    c = setup(w)
    r = c.r
    out = c.out
    tune(w, DST, SLOW_BATCH, FORCE_PAUSE_S)
    p1 = r.pool(SRC)
    v1, seeds, _ns1 = source_volume(w, p1, 'v1', HAS_DATA)
    load = set(range(LOAD_FIRST, LOAD_FIRST + LOAD_CLUSTERS))
    want = set(HAS_DATA) - load
    # (a) a slow copy under a journaled load, a share copied, then the latch while a hydrate
    # call runs
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    st0 = lvol_state(w, DST, v.id)
    check(all(s['esnap'] and not s['degraded'] for s in st0.values()),
          '(a) set-up: the clone\'s lvols: %s' % st0)
    wait_parented(w, DST, v.id, '(a) set-up')
    ld = spdk_load(w, exp, 'force_delete')
    # the load's writes allocate its clusters before the source slows: its IO then stays on the
    # destination, and the source's reads are the hydrator's alone
    common.wait_until(lambda: load <= allocated(lvol_state(w, DST, v.id)), 30.0, 0.2,
                      '(a) set-up: the load\'s clusters allocated')
    quarter = max(1, len(want) // 4)
    dcn = c.prim(DST)
    # the source slowed: each hydrate call (one cluster) takes about a second, the pause
    # between two is FORCE_PAUSE_S, so that a call nearly always runs
    source_read_limit(w, p1, v1, SLOW_MIB_S)
    try:
        hold(w, DST, False)
        mk0 = w.agent_mark(dcn)

        def some():
            # two calls since the let-go: the hydrator reads its pause as a round starts, so the
            # round of the second ran at FORCE_PAUSE_S, and so do the rounds after it
            flows.sync_cns(w, what='CN converge (hydrating)', allow=allow_clone)
            return sum(hydrate_calls(w, DST, v.id, dcn, mk0)) >= 2 and \
                len(allocated(lvol_state(w, DST, v.id)) & want) >= quarter
        common.wait_until(some, 120.0, 0.2, '(a) a quarter of the clone hydrated, the copy '
                          'running')
        left = sorted(want - allocated(lvol_state(w, DST, v.id)))
        # the call running at the latch, and the next one when the forced pass is slower than a
        # call, copy two of them after this read: a third stays not copied
        check(len(left) >= 3, '(a) set-up: %d has-data clusters left at the latch, want 3 or '
              'more (the call running at the latch, and the next one if the forced pass is '
              'slower than a call, copy two of them)' % len(left))
        # the latch while a hydrate call runs, its lvol read busy: the forced pass stops the
        # hydrator and the stop waits for that call (logged before the suspend), so the final
        # check's reads answer and the pass detaches every slice in its one converge. A pass
        # that left the hydrator running reads that lvol busy, resets the source (source_reset)
        # and detaches nothing; one whose read came after the call nearly always meets the next
        # call (it starts within FORCE_PAUSE_S) at its suspend or its detach; a pass that ends
        # inside that pause is not caught
        busy = wait_hydrate_call(w, DST, v.id, '(a) the latch')
        mk = w.agent_mark(dcn)
        r.latch_clone(DST, v.id)
        t0 = time.monotonic()
        goagents.push_cntlr(w, DST, r.primary(r.pool(DST)))    # the forced pass
        forced_s = time.monotonic() - t0
        probs = detach_problems(w, DST, v.id, dcn, mk, forced=True)
        probs += ['%s: source_reset %s' % (dcn, {k: x_.get(k) for k in ('why', 'cause', 'alias')
                                                 if x_.get(k)})
                  for x_ in clone_events(w, dcn, mk, 'source_reset')[:2]]
        check(not probs, '(a) the forced pass on %s, latched while a hydrate call of %s ran: %s'
              % (dcn, busy, '; '.join(probs)))
        t1 = time.monotonic()
        flows.sync_cns(w, what='CN converge (c1 deleted with force)', allow=allow_clone,
                       until=lambda: not r.is_clone_destination(DST, v.id))
    finally:
        source_read_limit(w, p1, v1, 0)
    out['a'] = {'left_at_latch': len(left), 'limit_mib_s': SLOW_MIB_S,
                'forced_pass_s': round(forced_s, 3),
                'detach_s': round(forced_s + time.monotonic() - t1, 3)}
    # the copies of c2 and c3 held: c2 still copies at its latch, c3 never detaches
    hold(w, DST)
    wait_clone_gone(w, dcn, DST, v.id, '(a) c1 detached')
    probs = forced_detach_problems(w, DST, v.id, exp, dcn, mk)
    check(not probs, '(a) the forced detach on %s: %s' % (dcn, '; '.join(probs)))
    rows, _n = goagents.push_cntlr(w, DST, r.primary(r.pool(DST)))
    flows.check_rows(rows, '(a) %s after the forced detach' % dcn)
    check(rows.codes == [goagents.CODE_OK], '(a) %s reply codes %s after the forced detach, '
          'want 0' % (dcn, rows.codes))
    req = pbconv.syncup_cntlr(r, r.pool(DST), r.primary(r.pool(DST)))
    check(v.id not in [x_.clone_id for x_ in req.clone_list], '(a) the request still carries '
          'c1 after its detach')
    out['a']['load'] = end_load(ld, 'clone_force_delete (a)')
    out['a'].update(check_force_deleted(c, io, v.id, seeds, '(a)'))
    out['a']['compare'] = compare_dst_legs(w, 'clone_force_delete after the forced detach')
    # (b)'s set-up: the detached clone's transfer goes
    end_transfer(w, SRC, x)
    # (d)'s set-up: a third clone c3 of a transfer x3, dropped from the record with no detach
    # (no path of dnv's leads there), x3 removed: c3's lvols stay esnap clones on the primary,
    # over a source no request names, whose controller the sweep keeps (reply code 4)
    x3 = start_transfer(w, p1, v1.id, DST)
    hd3, _vcs = has_data(w, p1, v1.id, DST)
    v3, exp3 = start_clone(w, DST, 'c3', SRC, x3, hd3)
    st3 = lvol_state(w, DST, v3.id)
    check(all(s['esnap'] and not s['degraded'] for s in st3.values()),
          '(d) set-up: c3\'s lvols: %s' % st3)
    r.forget_clone(DST, v3.id)
    flows.sync_cns(w, what='CN converge (c3 dropped from the record)', allow=allow_clone)
    end_transfer(w, SRC, x3, allow=allow_clone)
    st3 = lvol_state(w, DST, v3.id)
    check(all(s['esnap'] and not s['degraded'] for s in st3.values()),
          '(d) set-up: c3\'s lvols with its transfer gone: %s, want esnap clones still' % st3)
    # (c)'s set-up: a second clone c2 of a transfer x2, its copy held, latched in the record
    # with no converge before the kill
    x2 = start_transfer(w, p1, v1.id, DST, allow=allow_clone)
    hd2, _vcs = has_data(w, p1, v1.id, DST)
    v2, _exp2 = start_clone(w, DST, 'c2', SRC, x2, hd2)
    wait_parented(w, DST, v2.id, '(c) set-up')
    h2 = hydration(w, DST, v2.id) or {}
    check(h2.get('state') == 'copying' and not h2.get('detached'),
          '(c) set-up: c2 before its latch: %s, want copying' % h2)
    r.latch_clone(DST, v2.id)
    # one takeover: kill -9 of the destination's primary before it converges the latch
    allow_d = allow_degraded(w, DST, v3.id)
    old = dcn
    new = fo.other_cn(w, r.pool(DST))
    to = fo.takeover(w, DST, to_cn=new, allow=allow_d, checks=False)
    mnew = to.marks[new]
    q = r.pool(DST)
    cid = r.cn(new).id
    out['takeover'] = {'old': old, 'new': to.new, 'term': to.term, 'total_s': to.total_s}
    # (c) the new primary attaches c2's source before its stores load, then detaches c2
    out['c'] = {'detach_s': wait_detached(w, DST, v2.id, allow=allow_d)}
    recs = w.agent_records(new, mnew)
    probs = detach_problems(w, q, v2.id, new, mnew, forced=True)
    src2 = names.clone_src_ctrlr(r.cluster, cid, q.id, v2.id)
    att = [i for i, p_, err in _calls(recs, 'bdev_nvme_attach_controller')
           if p_.get('name') == src2 and not err]
    lds = [i for i, p_, _e in _calls(recs, 'bdev_lvol_load_lvstore')
           if names.hex16(q.id) in str(p_.get('bdev_name', ''))]
    if not att or not lds or att[0] > lds[0]:
        probs.append('%s: c2\'s source attached at %s, the first store load at %s: want the '
                     'attach first' % (new, att[:1], lds[:1]))
    check(not probs, '(c) %s' % '; '.join(probs))
    st2 = lvol_state(w, DST, v2.id)
    check(all(not s['esnap'] and not s['degraded'] and not s['external'] for s in st2.values()),
          '(c) c2\'s lvols after its forced detach: %s' % st2)
    wait_clone_gone(w, new, DST, v2.id, '(c) c2 detached', allow=allow_d)
    # (b) the clone detached in (a): its lvols plain on the new primary, no source attached,
    # the same content
    src1 = names.clone_src_ctrlr(r.cluster, cid, q.id, v.id)
    check(not [i for i, p_, _e in _calls(recs, 'bdev_nvme_attach_controller')
               if p_.get('name') == src1], '(b) the new primary attached c1\'s source')
    st1 = lvol_state(w, DST, v.id)
    check(all(not s['esnap'] and not s['degraded'] and not s['external'] for s in st1.values()),
          '(b) c1\'s lvols on the new primary: %s' % st1)
    for k in out['a']['copied']:
        check(flows.read_back(io, k * CPB + PAT, 1) == [seeds[k]], '(b) copied cluster %d on '
              'the new primary' % k)
    for k in out['a']['zeros']:
        z = io.zeros(k * CPB, CPB)
        check(z is None, '(b) cluster %d, never copied, reads data at block %s on the new '
              'primary' % (k, z))
    out['b'] = {'verify': ld.verify()}
    # (d) c3's lvols opened without their source: an error row (RES_REASON_VOLUME_DEGRADED),
    # the gate with no base, no attach of it over three converges, a read writes the same
    ns3 = exp3.ns
    gate3 = names.ns_gate(r.cluster, cid, q.id, ns3)
    ct = r.cntlr(q, new)
    seen = []
    for i in range(3):
        rows, _n = goagents.push_cntlr(w, q, ct)
        lv = volume_rows(rows, q, v3.id, 'td_id_to_volume.slice_id_to_lvol')
        gr = volume_rows(rows, q, ns3, 'ns_id_to_gate')
        check(len(lv) == len(q.slices) and all(x_['status'] == 'error' and
                                                x_.get('reason') == DEGRADED for x_ in lv),
              '(d) converge %d: c3\'s lvol rows %s, want an error with %s in each slice'
              % (i + 1, flows.rows_text(lv) or lv, DEGRADED))
        check(gr and all(x_['status'] == 'pending' and 'no base' in (x_.get('text') or '')
                         for x_ in gr),
              '(d) converge %d: c3\'s gate rows %s, want pending with no base'
              % (i + 1, flows.rows_text(gr) or gr))
        seen.append(lvol_rows_by_slice(lv))
    rd = goagents.info_rows(flows.fresh_info(w, q))
    lv = volume_rows(rd, q, v3.id, 'td_id_to_volume.slice_id_to_lvol')
    got = lvol_rows_by_slice(lv)
    check(len(lv) == len(q.slices) and all(x_['status'] == 'error' and
                                            x_.get('reason') == DEGRADED for x_ in lv)
          and got == seen[-1],
          '(d) a read: c3\'s lvol rows %s, want the last converge\'s %s' % (got, seen[-1]))
    att3 = [i for i, p_, _e in _calls(w.agent_records(new, mnew), 'dnv_gate_attach')
            if p_.get('name') == gate3]
    check(not att3, '(d) %d dnv_gate_attach of %s since the takeover, want none' % (len(att3),
                                                                                gate3))
    out['d'] = {'rows': [t for _sid, (_st, _rs, t) in sorted(seen[-1].items())], 'gate': gate3}
    # the old primary back as a standby; c3's namespace and volume deleted: nothing of it left
    fo.come_back(w, old)
    r.remove_namespace(q, ns3)
    r.remove_volume(q, v3.id)
    flows.sync_cns(w, what='CN converge (c3\'s namespace and volume deleted)')
    for n in (new, old):
        cl = flows.clients(w)(n)
        for x_ in q.slices:
            a = names.volume_alias(r.cluster, q.id, x_.id, v3.id)
            check(a not in lstatus.lvols(cl, names.slice_store(r.cluster, q.id, x_.id)),
                  '(d) %s: c3\'s lvol %s left after its volume\'s delete' % (n, a))
        check(not source_ctrlrs(w, n, q), '(d) %s: clone-source controllers %s left'
              % (n, source_ctrlrs(w, n, q)))
    end_transfer(w, SRC, x2)
    flows.assert_model(w, DST, 'after clone_force_delete')
    c.save('clone_force_delete')
    flows.finish(w, c.kh, c.sh)
    return out


def clone_source(w):
    """The clone_source case (lab/README.md, `lab.clone_source`): the source cut (a), silent
    (c, DECISIONS row 73), handed over (b), and slow (e: slow_source)."""
    c = setup(w)
    r = c.r
    out = c.out
    tune(w, DST, SLOW_BATCH, SLOW_PAUSE_S)
    p1 = r.pool(SRC)
    v1, seeds, _ns1 = source_volume(w, p1, 'v1', HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    hc = w.client('host', actor=lrpc.TEST)
    # (a) the source's export cut on its primary while the clone hydrates: the
    # hydrator's calls fail and it waits; host reads of clusters not copied fail up to the
    # destination's gate, which holds them; the export back (the source's converge), the
    # destination's converge resumes the held reads and the hydration goes on. The hydration
    # is let go first and seen running at its slow pace: a held hydrator sleeps up to the held
    # pause (HOLD_PAUSE_MS) between calls, and a new HydrateConf takes effect at its next call.
    # The reads are of clusters the lvols do not map at the cut (the held calls copied the
    # first has-data clusters), the last ones: a call in flight at the cut copies the first
    pc = r.cn(r.primary(r.pool(SRC)).cn)
    dcn = c.prim(DST)
    scl = flows.clients(w)(pc.name)
    hr = hydration(w, DST, v.id) or {}
    hold(w, DST, False)
    common.wait_until(lambda: (hydration(w, DST, v.id) or {}).get('calls', 0) >
                      hr.get('calls', 0), HOLD_PAUSE_MS / 1000.0 + 20.0, 0.2,
                      '(a) the hydration running')
    scl.nvmf_subsystem_remove_listener(x.nqn, pc.addr, pc.port)
    t_cut = time.monotonic()
    a_cut = allocated(lvol_state(w, DST, v.id))
    h0 = hydration(w, DST, v.id) or {}
    cut_reads = [k for k in HAS_DATA if k not in a_cut and
                 not LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS][-4:]
    check(len(cut_reads) == 4, '(a) set-up: has-data clusters %s not mapped at the cut, want 4'
          % cut_reads)
    ids = {k: checker.io_async(hc, exp.spdk_bdev, 'read', k * CPB + PAT, 1)
           for k in cut_reads}
    time.sleep(4.0)
    h1 = hydration(w, DST, v.id) or {}
    a_mid = allocated(lvol_state(w, DST, v.id))
    polled = {k: checker.io_poll(hc, i) for k, i in ids.items()}    # a result reads once
    early = {k: checker.describe_io(x_) for k, x_ in polled.items() if x_ is not None}
    check(h1.get('errors', 0) > h0.get('errors', 0) and h1.get('state') != 'hydrated',
          '(a) the hydrator during the cut: %s (before: %s), want failed calls, not hydrated'
          % (h1, h0))
    check(len(a_mid - a_cut) <= SLOW_BATCH, '(a) %d clusters hydrated during the cut (one call '
          'in flight at most)' % len(a_mid - a_cut))
    check(not early, '(a) reads answered during the cut: %s, want held' % early)
    # held again before the listener is back: the hydration goes on by one call, then the
    # held pause, so that clusters are left for (c) and (b)
    hold(w, DST)
    flows.sync_cns(w, [pc.name], what='CN converge (the transfer\'s listener back)',
                   allow=allow_clone)
    res = {}

    def reads_done():
        flows.sync_cns(w, [dcn], what='CN converge (the held reads)', allow=allow_held)
        for k, i in ids.items():
            if k not in res:
                x_ = checker.io_poll(hc, i)
                if x_ is not None:
                    res[k] = x_
        return len(res) == len(ids)
    common.wait_until(reads_done, 30.0, 0.5, '(a) the reads held during the cut')
    out['cut'] = {'s': round(time.monotonic() - t_cut, 3), 'clusters': cut_reads,
                  'hydrator': {'before': h0, 'during': h1},
                  'hydrated_during': len(a_mid - a_cut),
                  'reads': {k: checker.describe_io(x_) for k, x_ in res.items()}}
    bad = {k: checker.describe_io(x_) for k, x_ in res.items() if not checker.status_ok(x_)}
    check(not bad, '(a) reads during the source\'s cut failed: %s' % bad)
    common.wait_until(lambda: (flows.sync_cns(w, allow=allow_clone) and False) or
                      (hydration(w, DST, v.id) or {}).get('calls', 0) > h1.get('calls', 0),
                      60.0, 0.5, '(a) the hydration going on after the cut')
    for k in cut_reads:
        check(flows.read_back(io, k * CPB + PAT, 1) == [seeds[k]], '(a) cluster %d' % k)
    out['silent'] = silent_source(c, v, exp, hc, seeds)
    # (b) a planned handover of the source pool in mid-clone: clusters are left to
    # hydrate at the handover, and the hydrator's calls go on through the new source primary
    left_b = sorted(set(HAS_DATA) - allocated(lvol_state(w, DST, v.id)))
    check(len(left_b) >= 2, '(b) set-up: %d has-data clusters left before the handover (want 2 '
          'or more)' % len(left_b))
    hb = hydration(w, DST, v.id) or {}
    tune(w, DST, SLOW_BATCH, HANDOVER_PAUSE_S)  # slower still: calls cross the handover
    hold(w, DST, False)
    common.wait_until(lambda: (hydration(w, DST, v.id) or {}).get('calls', 0) >
                      hb.get('calls', 0), 30.0, 0.2, '(b) the hydration running')
    ho = fo.handover(w, SRC, allow=allow_clone)
    left_h = sorted(set(HAS_DATA) - allocated(lvol_state(w, DST, v.id)))
    hh = hydration(w, DST, v.id) or {}
    check(left_h, '(b) set-up: the clone was hydrated before the handover ended (nothing '
          'crossed it)')
    out['handover'] = {'new': ho.new, 'term': ho.term, 'total_s': ho.total_s,
                       'left_before': len(left_b), 'left_after': len(left_h)}
    common.wait_until(lambda: (flows.sync_cns(w, allow=allow_clone) and False) or
                      len(set(HAS_DATA) - allocated(lvol_state(w, DST, v.id))) <
                      len(left_h), 60.0, 0.5, '(b) a cluster hydrated through the new source '
                      'primary')
    out['handover']['calls_after'] = (hydration(w, DST, v.id) or {}).get('calls', 0) - \
        hh.get('calls', 0)
    out['detach_s'] = wait_detached(w, DST, v.id)
    check_detached(c, DST, v.id, HAS_DATA, {}, 'clone_source')
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        check(flows.read_back(io, k * CPB + PAT, 1) == [seed], '(b) cluster %d' % k)
    hc.close()
    end_transfer(w, SRC, x)
    out['slow'] = slow_source(c)
    c.save('clone_source')
    flows.finish(w, c.kh, c.sh)
    return out


def clone_snapshot(w):
    """The clone_snapshot case (lab/README.md, `lab.clone_snapshot`)."""
    c = setup(w, host=False)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    v1, seeds, _ns1 = source_volume(w, p1, 'v1', HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, _exp = start_clone(w, DST, 'c1', SRC, x, hd, export=False)
    s1 = r.add_volume(DST, 's1', 0, snapshot_of=v.id)
    rows = goagents.sync_cn(w, c.prim(DST))
    mine = [x_ for x_ in rows if x_['object'].endswith(names.hex16(s1.id))]
    check(any(x_['status'] == 'pending' and 'hydrates still' in x_['text'] for x_ in mine),
          'the snapshot of a hydrating volume: %s' % mine)
    check(not any(r.volume(DST, s1.id).created.values()), 'the snapshot was taken')
    out['pending'] = [x_['text'] for x_ in mine]
    hold(w, DST, False)
    out['detach_s'] = wait_detached(w, DST, v.id, allow=allow_p71)
    common.wait_until(lambda: (flows.sync_cns(w, allow=allow_p71) and False) or
                      all(r.volume(DST, s1.id).created.values()), 60.0, 1.0,
                      'the snapshot taken after the detach')
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        check(read_cn(w, DST, s1.id, k) == seed, 'the snapshot\'s cluster %d' % k)
    end_transfer(w, SRC, x)
    c.save('clone_snapshot')
    flows.finish(w, c.kh, c.sh)
    return out


def live_migration(w):
    """The live_migration case (lab/README.md, `lab.live_migration`)."""
    cns = w.cn_names()
    c = setup(w, kernel=True, src_cns=[cns[0]], dst_cns=[cns[1]], dst_slot_base=1)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    # the pattern first, through the volume's bdev, then the namespace (its gate claims the bdev)
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
    sub1 = next((s_ for s_ in p1.subsystems if s_.transfer is None), None) or \
        flows.create_subsystem(w, p1, None)
    exp1 = flows.exp_of(w, p1, flows.create_namespace(w, p1, sub1, v1))
    flows.attach_spdk(w, c.sh, exp1)
    flows.connect_kernel(w, c.kh, exp1)
    ld = spdk_load(w, exp1, 'migrate')
    # step 1: the transfer of the origin (it still takes writes: F4 waits for its park)
    x = start_transfer(w, p1, v1.id, DST)
    ss1, ns1 = next((s, n) for s, n in r.namespaces_of_volume(p1, v1.id) if s.transfer is None)
    # step 2: the destination subsystem under the source's NQN and serial
    p2 = r.pool(DST)
    ss2 = r.add_subsystem(p2, same_as=(p1, ss1.id))
    flows.sync_cns(w, what='CN converge (the destination subsystem %s)' % ss2.nqn)
    # step 3: the source parked (its path inaccessible), F4 of it once drained, then the
    # destination volume under the source's namespace identity, parked, made with its has-data
    # clusters known (a clone with none copies every cluster at once, so it is made only once
    # the source takes no write); the host's paths into it; the destination unparked. The
    # hydration is held while the clone is made, as in every other clone case: the converge
    # that first carries the clone starts its hydrator before the has-data chunks can be pushed
    # (PushCloneBitmap names a clone the held request carries), and a hydrator with no chunk
    # copies every cluster, holes included
    fo.park(w, SRC, ns1.id, allow=allow_clone)
    hd, _vcs = has_data(w, SRC, v1.id, DST)
    hold(w, DST)
    v, _exp2 = start_clone(w, DST, 'v1', SRC, x, hd, ss=ss2, identity=(ns1.uuid, ns1.nguid),
                           idx=ns1.idx, parked=True)
    hold(w, DST, False)
    out['identity'] = {'nqn': ss2.nqn, 'serial': ss2.serial, 'nsid': ns1.idx,
                       'cntlids': [names.cntlid_range(ct.slot) for ct in p1.cntlrs + p2.cntlrs]}
    # the host's paths into both pools: one head (kernel), one controller (host process)
    d2 = r.cn(p2.cntlrs[0].cn)
    c.sh.attach(exp1.sp, exp1.ss, exp1.nqn, [(d2.addr, d2.port)])
    c.kh.connect(exp1.nqn, d2.addr, d2.port)
    fo.park(w, DST, r.namespaces_of_volume(DST, v.id)[0][1].id, False, allow=allow_clone)
    out['p77'] = check_one_head(c, exp1, p1, p2)
    ios0 = ld.ios()
    out['detach_s'] = wait_detached(w, DST, v.id)
    common.wait_until(lambda: ld.ios() > ios0 + 100, 30.0, 0.5,
                      'host IO through the destination after the unpark')
    out['ios_after_unpark'] = ld.ios() - ios0
    end_load(ld, 'migrate')
    check_detached(c, DST, v.id, HAS_DATA, {}, 'live_migration')
    # the host's one head (the same NQN: one controller, its paths into both pools), now served
    # through the destination's path only (the source's is parked)
    io = flows.HostIo(exp1, sh=c.sh)
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        check(flows.read_back(io, k * CPB + PAT, 1) == [seed], 'cluster %d after the migration'
              % k)
    end_transfer(w, SRC, x)
    c.save('live_migration')
    flows.finish(w, c.kh, c.sh)
    return out


def check_one_head(c, exp, p1, p2):
    """The kernel host's one head over the NQN, a path into each pool, the same
    nsid, uuid and nguid on both; each path's cntlid in its pool's cntlr's range, the ranges
    disjoint."""
    r = c.r
    want = {}
    for p in (p1, p2):
        for ct in p.cntlrs:
            want[str(r.cn(ct.cn).port)] = names.cntlid_range(ct.slot)
    seen = {}

    def all_paths():
        # the kernel adds a new controller's path to the head after its namespace scan, which
        # runs after the connect returns
        seen['idn'] = c.kh.identity(exp.nqn, exp.nsid)
        return sorted(str(x['trsvcid']) for x in seen['idn']['paths']) == sorted(want)
    try:
        common.wait_until(all_paths, 15.0, 0.5, 'the head\'s paths into both pools')
    except TestFail:
        pass                        # the check below names what is missing
    idn = seen['idn']
    check(flows.same_hex(idn['uuid'], exp.uuid) and flows.same_hex(idn['nguid'], exp.nguid),
          'the head\'s identity %s/%s, want %s/%s' % (idn['uuid'], idn['nguid'],
                                                           exp.uuid, exp.nguid))
    got = {str(x['trsvcid']): x['cntlid'] for x in idn['paths']}
    check(sorted(got) == sorted(want), 'paths through %s, want %s' % (sorted(got),
                                                                           sorted(want)))
    for port, cid in got.items():
        lo, hi = want[port]
        check(isinstance(cid, int) and lo <= cid <= hi, 'path %s cntlid %s outside '
              '%d-%d' % (port, cid, lo, hi))
    rs = sorted(want.values())
    check(all(a[1] < b[0] for a, b in zip(rs, rs[1:])), 'cntlid ranges %s overlap' % rs)
    return {'paths': got, 'ranges': want}


M10_FLOWS = ('transfer', 'clone', 'clone_takeover', 'clone_force_delete', 'clone_source',
             'clone_snapshot', 'live_migration')
# the clone and transfer cases that run at one slice only (clone, clone_takeover and
# clone_force_delete run at four slices too)
M10_ONE_SLICE = ('transfer', 'clone_source', 'clone_snapshot', 'live_migration')
# the suite's order: flows_m8.LAB_FLOWS (every case before these), then M10_FLOWS
# (lab/tests/run_lab.py, scripts/vm-run.sh LANE_CASES[lab]); the one-slice cases: the leg
# operations (flows_m8.ONE_SLICE_FLOWS) and M10_ONE_SLICE (LAB_ONE_SLICE)
LAB_FLOWS = flows_m8.LAB_FLOWS + M10_FLOWS
ONE_SLICE_FLOWS = flows_m8.ONE_SLICE_FLOWS + M10_ONE_SLICE


def sliced_flows():
    """The cases a lab run at several slices runs: every case but ONE_SLICE_FLOWS, in the
    suite's order."""
    return tuple(n for n in LAB_FLOWS if n not in ONE_SLICE_FLOWS)
