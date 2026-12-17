# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Clone and transfer (FEATURE_MAP R23, R24, R25): the worker's steps and the cases.

The world: the failover cases' start (fo.start_world: the timer rule, the CNs with
restrict_per_listener), and two pools: the source p1 and the destination p2 (each one cntlr per
CN unless the case says otherwise; the destination's primary on cn_b). The worker's steps:

  start_transfer(w, src, td, dst)
                                 R24: a transfer of volume td of src to the cntlrs of dst (the
                                 record's add_transfer: its own NQN, serial and namespace
                                 identity, the destination cntlrs' host NQNs), the CNs converged
  has_data(w, src, td, dst)      the source's has-data clusters (F4 on the source's primary, per
                                 slice; P-41: only for a volume whose namespaces are all parked,
                                 or that has none) mapped through both pools' stripe maps to
                                 {destination slice idx: [[start, count], ...]}
  start_clone(w, dst, name, ...) R23: the destination volume (the record's add_clone), the CNs
                                 converged: its lvols made as esnap clones of the source (or of
                                 member views over several slices), served at once once a
                                 namespace names it
  wait_detached(w, dst, td)      converge rounds until the destination's primary reports every
                                 slice's lvol detached (the agent's hydrator, its final check,
                                 the detach under the gates' suspend: clones.py)
  end_transfer(w, src, xfer)     R24's removal: the transfer's export goes (refused while a
                                 clone of it is not detached)

The cases (one slice but clone and clone_takeover, also at four):

  transfer        P-72: the source exported under the transfer's own NQN and identity, read-only
                  (a write fails), to the destination's host only (another host is refused);
                  a volume with no namespace as source; the export rebuilt on the new primary
                  after a planned handover of the source pool
  clone           P-73, P-78, P-47, P-41: served at once (the source's blocks read through the
                  clone before any hydrate); the fill in the background over the has-data
                  clusters only; host writes and a journaled load during it; a discard then a
                  write of a cluster not copied yet (the write is never undone); a discard alone
                  of such a cluster reads the source's bytes after the copy (the difference
                  (18)); after the detach the destination equals the source plus the writes,
                  holes read zeros and are not allocated; the command size limit through the
                  clone (kernel host)
  clone_takeover  P-74, spike check 3: the destination's primary killed in mid-clone; the
                  standby makes the source and the views before its stores load, the lvols are
                  not degraded, hydration goes on from the allocated map; the journaled load
                  loses nothing
  clone_source    P-75, P-76: (a) the source's export cut (its listener removed on the source's
                  primary) and given back: hydration waits and resumes, host reads of clusters
                  not copied are held and complete, no host error; (c) the source's path silent
                  (every packet of its listener dropped, DECISIONS row 73): the agent resets its
                  connections at the keep-alive timeout (source_reset), a hydrated cluster reads
                  at once, the others are held and complete once the drops end; (b) a planned
                  handover of the source pool in mid-clone: hydrate calls cross it and go on
                  through the new source primary
  clone_snapshot  P-71: a snapshot asked for on a hydrating volume waits (a pending row), and is
                  taken after the detach
  live_migration  P-77, P-43, P-49, P-51: the destination subsystem under the source's NQN,
                  serial and namespace identity, disjoint cntlid ranges (slot_base), parked until
                  the source is parked; the host's one head with a path into each pool; the
                  source parked, the destination unparked: the host's IO moves to it with no
                  host action and the journaled load loses nothing; the base under the host's
                  namespace swapped to another pool's volume
"""

import os
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, clones, cn, faults, flows, flows_m8, names, oracle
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
DISCARD_WRITE = (21, 34)                # P-78: discard, then write, before their copy
DISCARD_ONLY = (13,)                    # the difference (18): discarded before its copy
RACE = (1, 2, 5, 8, 60)                 # P-78 under a running hydration: discard, write, read
RACE_S = 10.0                           # at most this long (it ends when the clone is hydrated)
SLOW_BATCH, SLOW_PAUSE_S = 1, 0.3       # a hydration that lasts (clone_takeover, clone_source)
HANDOVER_PAUSE_S = 1.5                  # clone_source (b): its calls cross the handover
DETACH_WAIT_S = 300.0


def add_args(ap):
    """The clone and transfer cases' options."""
    g = ap.add_argument_group('lab M10')
    g.add_argument('--hydrate-batch', type=int, default=clones.HYDRATE_BATCH,
                   help='clusters per bdev_lvol_hydrate call (default %(default)s)')
    g.add_argument('--hydrate-pause-s', type=float, default=clones.HYDRATE_PAUSE_S,
                   help='pause between two hydrate calls (default %(default)s)')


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
    answer; at clones.SRC_KATO_S, not before, the destination's agent resets its connections to
    the source (event source_reset) and goes on calling; host reads of clusters not copied are
    held, none answered while the path is silent; the drops end: the destination's converge
    resumes the held reads, all good, and the hydration goes on."""
    w, r = c.w, c.r
    v_id = v.id
    dcn = c.prim(DST)
    a = cn.agent(w, dcn)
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
    n_ev = len(a.timeline)
    fw.drop_listener(pc.addr, pc.port)
    t_drop = time.monotonic()
    ids = {k: checker.io_async(hc, exp.spdk_bdev, 'read', k * CPB + PAT, 1) for k in left[-2:]}
    # P-75: a cluster hydrated already reads at once while the source is silent
    local = flows.HostIo(exp, sh=c.sh)
    t_l = time.monotonic()
    got_local = local.read(done[0] * CPB + PAT, 1)
    local_s = time.monotonic() - t_l
    try:
        common.wait_until(lambda: any(e['event'] == 'source_reset'
                                      for e in a.timeline[n_ev:]),
                          clones.SRC_KATO_S + 30.0, 0.5, '(c) the agent\'s reset of the silent '
                          'source')
        ev = next(e for e in a.timeline[n_ev:] if e['event'] == 'source_reset')
        after = ev['mono'] - t_drop
        time.sleep(2.0)
        early = {k: checker.describe_io(x_) for k, x_ in
                 ((k, checker.io_poll(hc, i)) for k, i in ids.items()) if x_ is not None}
        h1 = hydration(w, DST, v_id) or {}
    finally:
        fw.restore()
    t_back = time.monotonic()
    check(after >= clones.SRC_KATO_S - 0.5, '(c) the source reset %.1f s after the drops, '
          'before the keep-alive timeout (%.0f s)' % (after, clones.SRC_KATO_S))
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
    hold(w, DST)
    io = flows.HostIo(exp, sh=c.sh)
    for k in left[-2:]:
        check(flows.read_back(io, k * CPB + PAT, 1) == [seeds[k]], '(c) cluster %d' % k)
    return {'reset_after_s': round(after, 3), 'reads_after_back_s': round(reads_s, 3),
            'local_read_s': round(local_s, 3),
            'reset': ev.get('reset'), 'hydrator': h1,
            'reads': {k: checker.describe_io(x_) for k, x_ in res.items()}}


def tune(w, pool):
    """The hydration's batch and pause (the options) on every CN agent."""
    for n in w.cn_names():
        clones.configure(cn.agent(w, n), batch=getattr(w.args, 'hydrate_batch', None),
                         pause_s=getattr(w.args, 'hydrate_pause_s', None))


def hydration(w, pool, td):
    """The hydrator's status of clone td on pool's primary: {state, left, calls, errors,
    last_error}, or None (no hydrator there, or not this clone)."""
    p = w.record.pool(pool)
    sp = names.hex16(p.id)
    h = clones.state(cn.agent(w, flows.prim_name(w, p))).hydrators.get(sp)
    if h is None:
        return None
    with h.lock:
        x = h.status.get(names.hex16(td)) or h.status.get(td)
        return dict(x) if x is not None else None


def hold(w, pool, on=True):
    """Hold (on) or let go the hydration of pool's clones on every CN agent (a test's switch:
    clones.CloneState.paused)."""
    sp = names.hex16(w.record.pool(pool).id)
    for n in w.cn_names():
        st = clones.state(cn.agent(w, n))
        (st.paused.add if on else st.paused.discard)(sp)


# -- the worker's steps ----------------------------------------------------------------------------

def host_nqns(w, pool):
    r = w.record
    p = r.pool(pool)
    return [r.host_nqn(p, ct) for ct in p.cntlrs]


def start_transfer(w, src, td, dst, hosts=None):
    """R24: the transfer of volume td of pool src to pool dst's cntlrs; the CNs converged."""
    r = w.record
    x = r.add_transfer(src, td, hosts_of(w, dst) if hosts is None else hosts)
    flows.sync_cns(w, what='CN converge (transfer %s)' % x.nqn)
    return x


def hosts_of(w, dst):
    return host_nqns(w, dst)


def end_transfer(w, src, xfer):
    r = w.record
    r.remove_transfer(src, getattr(xfer, 'id', xfer))
    flows.sync_cns(w, what='CN converge (transfer removed)')


def has_data(w, src, td, dst):
    """({destination slice idx: [[start, count], ...]}, sorted source volume clusters) of the
    source volume td's clusters that hold data. P-41: refused (TestFail) while a namespace of
    td passes writes (not parked): the read must see the source's final state."""
    r = w.record
    p = r.pool(src)
    q = r.pool(dst)
    v = r.volume(p, td)
    open_ns = [n.idx for s, n in r.namespaces_of_volume(p, v.id)
               if s.transfer is None and not n.parked]
    check(not open_ns, 'P-41: F4 of %s refused: namespaces %s pass writes (park them, or '
          'transfer a snapshot volume)' % (v.name, open_ns))
    cl = flows.clients(w)(flows.prim_name(w, p))
    vcs = set()
    for x in p.slices:
        a = bitmap.allocated_clusters(cl, names.volume_alias(r.cluster, p.id, x.id, v.id))
        for start, n in a.ranges:
            vcs.update(flows.volume_cluster(p, x.idx, m) for m in range(start, start + n))
    per = flows.by_slice(q, vcs)
    return ({i: bitmap.ranges_from_clusters(sorted(s)) for i, s in per.items() if s},
            sorted(vcs))


def start_clone(w, dst, name, src, xfer, hd, export=True, parked=False, ss=None, identity=None,
          idx=None, allow=None):
    """R23: the destination volume of a clone (has-data hd, or None: not known yet), its lvols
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
    """Rows a converge has while a clone hydrates: the hydrator's pending row, a source path
    not reachable (a dead or not yet built export of a source cntlr)."""
    if row['status'] != 'pending':
        return False
    o = row['object']
    return o.startswith('clone ') or names.parse_dm(o.split()[0] if o else '') is not None and \
        names.parse_dm(o.split()[0]).kind == names.KIND_CLONE_SRC


def allow_held(row):
    """allow_clone(), and a gate still held after its converge's resume (its replayed reads
    failed again: the clone's source not back yet)."""
    return allow_clone(row) or (row['status'] == 'pending' and
                                row['text'].startswith('state held'))


def allow_p71(row):
    """allow_clone(), and the pending row of a snapshot whose origin hydrates still (P-71: its
    take waits for the detach)."""
    return allow_clone(row) or (row['status'] == 'pending' and
                                row['object'].startswith('snapshot ') and
                                'P-71' in row['text'])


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


def lvol_state(w, pool, td):
    """{slice idx: {'esnap', 'degraded', 'allocated': set of volume clusters, 'external'}} of
    volume td's lvols on pool's primary."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(flows.prim_name(w, p))
    out = {}
    for x in p.slices:
        lvs = names.slice_store(r.cluster, p.id, x.id)
        alias = names.volume_alias(r.cluster, p.id, x.id, td)
        lv = lstatus.lvols(cl, lvs).get(alias) or {}
        a = bitmap.allocated_clusters(cl, alias)
        first = cl.call('bdev_lvol_get_allocated_clusters', {'name': alias, 'max_ranges': 1})
        vcs = {flows.volume_cluster(p, x.idx, m) for s_, n in a.ranges
               for m in range(s_, s_ + n)}
        out[x.idx] = {'esnap': bool(lv.get('is_esnap_clone')),
                      'degraded': bool(lv.get('is_degraded')), 'allocated': vcs,
                      'external': (first or {}).get('external_snapshot')}
    return out


def hydrate_targets(w, pool, td, node, mark):
    """The volume clusters that node's agent asked bdev_lvol_hydrate for since mark, for
    volume td's lvols (the RPC log's records: alias, start_cluster, num_clusters)."""
    r = w.record
    p = r.pool(pool)
    by_alias = {names.volume_alias(r.cluster, p.id, x.id, td): x.idx for x in p.slices}
    out = set()
    for rec in w.writes_since(node, mark):
        if rec.get('method') != 'bdev_lvol_hydrate':
            continue
        q = rec.get('params') or {}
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
    """After the detach (P-73): no slice is an esnap clone or degraded, none names an external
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
    """P-72 (R24)."""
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
    v2 = flows.create_volume(w, p1, 'v2', VOL_MIB)          # no namespace (R24's other source)
    seeds2 = write_pattern(w, p1, v2.id, (0, 7, 33))
    # P-41: the read of the has-data clusters is refused while the origin's namespace passes
    # writes (the worker's rule: the read must see the source's final state)
    try:
        has_data(w, p1, v1.id, DST)
    except TestFail as e:
        out['p41_refused'] = str(e)
    else:
        raise TestFail('P-41: the has-data read of a volume whose namespace passes writes was '
                       'not refused')
    fo.park(w, SRC, ns1.id)
    out['origin'] = {'nqn': sub1.nqn, 'uuid': ns1.uuid}
    x1 = start_transfer(w, p1, v1.id, DST)
    x2 = start_transfer(w, p1, v2.id, DST)
    out['xfer'] = {'nqn': x1.nqn, 'serial': x1.serial, 'uuid': x1.namespaces[0].uuid}
    check(x1.nqn != sub1.nqn and x1.namespaces[0].uuid != ns1.uuid,
          'the transfer takes the origin\'s NQN or identity: %s' % out)
    has_data(w, p1, v1.id, DST)             # P-41: parked, the read is let through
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
    readiness signal without a listener is the term served: the agent's lease_waited event (the
    term file's served mark), held to the rule its ana_optimized is held to (one lease and the
    margin after the last complete fence pass, the agent's view and the DNs'); then a raw
    compare of every group's legs. The killed CN comes back as a standby."""
    w, r = c.w, c.r
    p = r.pool(pool)
    check(not [n for _s, n in r.namespaces(p)], 'pool %s serves a namespace' % p.name)
    old = c.prim(pool)
    new = fo.other_cn(w, p)
    na = len(cn.agent(w, new).timeline)
    to = fo.takeover(w, pool, checks=False)
    probs = served_problems(w, pool, new, na, to.term)
    check(not probs, 'plan 8.8: the takeover of %s (no namespace): %s' % (p.name,
                                                                         '; '.join(probs)))
    cmp_ = {names.hex16(g.id): oracle.compare_legs(w, pool, g, what='after the takeover')
            .get('seconds') for _s, g in r.groups(r.pool(pool))}
    fo.come_back(w, old)
    flows.assert_model(w, pool, 'after the takeover of a pool with no namespace')
    return {'old': old, 'new': new, 'term': to.term, 'compare_s': cmp_}


def served_problems(w, pool, new, n_timeline, term):
    """The promotion rule of failover.lease_wait_problems and lease_wait_dn_problems, with the
    agent's lease_waited event (the term served) as the readiness signal in place of the first
    listener set optimized."""
    a = cn.agent(w, new)
    r = w.record
    p = r.pool(pool)
    sp = names.hex16(p.id)
    tl = [e for e in a.timeline[n_timeline:] if e.get('sp') == sp]
    lw = next((e for e in tl if e['event'] == 'lease_waited' and int(e.get('term', -1)) == term),
              None)
    if lw is None:
        return ['term %d: never served (no lease_waited event)' % term]
    as_opt = [dict(e, event='ana_optimized') if e is lw else e for e in tl
              if e['event'] != 'ana_optimized']
    probs = fo.lease_wait_problems(as_opt, term, p.lease_ms, a.lease_margin_s, sp=sp)
    probs += fo.lease_wait_dn_problems(fo.confirms_by_port(w, p), lw['mono'], term, p.lease_ms,
                                       a.lease_margin_s)
    return probs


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
    """The destination's first cntlr's host NQN reads the transfer (the host process, a test
    controller) and gets the source's pattern; a write through it fails."""
    w, r = c.w, c.r
    p = r.pool(SRC)
    q = r.pool(DST)
    pc = r.cn(r.primary(p).cn)
    hn = r.host_nqn(q, q.cntlrs[0])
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
    """P-73, P-78, P-47, P-41 (R23)."""
    c = setup(w, kernel=True)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, vcs = has_data(w, p1, v1.id, DST)
    check(set(vcs) == set(HAS_DATA), 'F4 of the source: %s, want %s' % (vcs, sorted(HAS_DATA)))
    hold(w, DST)                                    # served before any hydrate
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    st0 = lvol_state(w, DST, v.id)
    check(all(s['esnap'] and not s['degraded'] for s in st0.values()),
          'the clone\'s lvols: %s' % st0)
    out['served_alloc'] = len(allocated(st0))
    check(not allocated(st0), 'clusters %s allocated before any hydrate' % sorted(allocated(st0)))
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
    # P-47 while the clone still reads from the source: the kernel host's 4 MiB commands, a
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
    for n_ in w.cn_names():         # a hydration that lasts through the race rounds
        clones.configure(cn.agent(w, n_), batch=SLOW_BATCH, pause_s=SLOW_PAUSE_S)
    hold(w, DST, False)
    # P-78 under a running hydration: discard, write and read back clusters that hold data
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
            check(io.discard(k * CPB, CPB)['ok'], 'P-78: discard of cluster %d' % k)
            res = io.write(k * CPB + PAT, 1)
            check(res['ok'], 'P-78: write after the discard of cluster %d: %s' % (k, res))
            got = io.read(k * CPB + PAT, 1)
            check(got == [res['seed']], 'P-78: cluster %d reads %s right after its write %d, '
                  'during the hydration' % (k, got, res['seed']))
            written[k] = res['seed']
        n += 1
    calls1 = (hydration(w, DST, v.id) or {}).get('calls', calls0)
    out['p78_race'] = {'rounds': n, 'hydrate_calls_during': calls1 - calls0,
                       'hydration': hydration(w, DST, v.id)}
    check(n >= 2 and calls1 > calls0, 'P-78: %d race rounds, %d hydrate calls during them: '
          'the rounds did not overlap the hydration' % (n, calls1 - calls0))
    det_s = wait_detached(w, DST, v.id)
    end_load(ld, 'clone')
    out['detach_s'] = det_s
    out['after'] = check_detached(c, DST, v.id, HAS_DATA, written, 'clone')
    out['compare'] = compare_dst_legs(w, 'clone after the detach')
    # the destination is the source plus the writes; P-78: a write after a discard stays
    for k, seed in sorted(seeds.items()):
        if LOAD_FIRST <= k < LOAD_FIRST + LOAD_CLUSTERS:
            continue
        want = written.get(k, seed)
        got = flows.read_back(io, k * CPB + PAT, 1)
        check(got == [want], 'cluster %d reads %s, want %d' % (k, got, want))
    for k, seed in sorted(written.items()):
        check(flows.read_back(io, k * CPB + PAT, 1) == [seed], 'host write of cluster %d lost'
              % k)
    # the difference (18): a discard of a cluster not copied yet is not remembered
    out['discard_only'] = {k: flows.read_back(io, k * CPB + PAT, 1) for k in DISCARD_ONLY}
    for k in DISCARD_ONLY:
        check(out['discard_only'][k] == [seeds[k]], 'cluster %d discarded before its copy reads '
              '%s, want the source\'s %d (the difference (18))' % (k, out['discard_only'][k],
                                                                   seeds[k]))
    check_holes(io, HOLES, 'clone')
    # P-47 after the detach too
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
    """P-74, spike check 3."""
    c = setup(w)
    r = c.r
    out = c.out
    for n in w.cn_names():          # a hydration that lasts past the kill
        clones.configure(cn.agent(w, n), batch=SLOW_BATCH, pause_s=SLOW_PAUSE_S)
    p1 = r.pool(SRC)
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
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
          'P-74)' % left)
    old = c.prim(DST)
    new = fo.other_cn(w, r.pool(DST))
    m_old, m_new = w.mark(old), w.mark(new)
    hold(w, DST)
    to = fo.takeover(w, DST, to_cn=new, allow=allow_clone)
    calls_old = [x for x in w.writes_since(old, m_old) if x.get('method') == 'bdev_lvol_hydrate']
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
    # P-74: the new primary goes on from the lvols' map: none of its hydrate calls covers a
    # cluster mapped at the kill, and it hydrated what was left
    targets = hydrate_targets(w, DST, v.id, new, m_new)
    again = sorted(targets & a_kill)
    out['p74'] = {'left_at_kill': left, 'new_call_clusters': len(targets),
                  'allocated_after_takeover': len(allocated(lvol_state(w, DST, v.id)) - a0)}
    check(not again, 'P-74: the new primary hydrated clusters %s again (mapped at the kill)'
          % again)
    check(targets, 'P-74: the new primary made no hydrate call (%d clusters were left)' % left)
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


def clone_source(w):
    """P-75 (a), the silent source of DECISIONS row 73 (c), P-76 (b)."""
    c = setup(w)
    r = c.r
    out = c.out
    for n in w.cn_names():
        clones.configure(cn.agent(w, n), batch=SLOW_BATCH, pause_s=SLOW_PAUSE_S)
    p1 = r.pool(SRC)
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, exp = start_clone(w, DST, 'c1', SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c.sh)
    hc = w.client('host', actor=lrpc.TEST)
    # (a) the source's export cut on its primary while the clone hydrates (P-75): the
    # hydrator's calls fail and it waits; host reads of clusters not copied fail up to the
    # destination's gate, which holds them; the export back (the source's converge), the
    # destination's converge resumes the held reads and the hydration goes on
    pc = r.cn(r.primary(r.pool(SRC)).cn)
    dcn = c.prim(DST)
    scl = flows.clients(w)(pc.name)
    scl.nvmf_subsystem_remove_listener(x.nqn, pc.addr, pc.port)
    t_cut = time.monotonic()
    a_cut = allocated(lvol_state(w, DST, v.id))
    h0 = hydration(w, DST, v.id) or {}
    hold(w, DST, False)
    ids = {k: checker.io_async(hc, exp.spdk_bdev, 'read', k * CPB + PAT, 1)
           for k in (0, 1, 2, 5)}
    time.sleep(4.0)
    h1 = hydration(w, DST, v.id) or {}
    a_mid = allocated(lvol_state(w, DST, v.id))
    early = {k: checker.describe_io(checker.io_poll(hc, i)) for k, i in ids.items()
             if checker.io_poll(hc, i) is not None}
    check(h1.get('errors', 0) > h0.get('errors', 0) and h1.get('state') == 'waiting',
          '(a) the hydrator during the cut: %s (before: %s), want failed calls, waiting'
          % (h1, h0))
    check(len(a_mid - a_cut) <= SLOW_BATCH, '(a) %d clusters hydrated during the cut (one call '
          'in flight at most)' % len(a_mid - a_cut))
    check(not early, '(a) reads answered during the cut: %s, want held' % early)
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
    out['cut'] = {'s': round(time.monotonic() - t_cut, 3),
                  'hydrator': {'before': h0, 'during': h1},
                  'hydrated_during': len(a_mid - a_cut),
                  'reads': {k: checker.describe_io(x_) for k, x_ in res.items()}}
    bad = {k: checker.describe_io(x_) for k, x_ in res.items() if not checker.status_ok(x_)}
    check(not bad, '(a) reads during the source\'s cut failed: %s' % bad)
    common.wait_until(lambda: (flows.sync_cns(w, allow=allow_clone) and False) or
                      (hydration(w, DST, v.id) or {}).get('calls', 0) > h1.get('calls', 0),
                      60.0, 0.5, '(a) the hydration going on after the cut')
    hold(w, DST)
    for k in (0, 1, 2, 5):
        check(flows.read_back(io, k * CPB + PAT, 1) == [seeds[k]], '(a) cluster %d' % k)
    out['silent'] = silent_source(c, v, exp, hc, seeds)
    # (b) a planned handover of the source pool in mid-clone (P-76): clusters are left to
    # hydrate at the handover, and the hydrator's calls go on through the new source primary
    left_b = sorted(set(HAS_DATA) - allocated(lvol_state(w, DST, v.id)))
    check(len(left_b) >= 2, '(b) set-up: %d has-data clusters left before the handover (want 2 '
          'or more)' % len(left_b))
    hb = hydration(w, DST, v.id) or {}
    for n in w.cn_names():          # slower still: calls cross the handover
        clones.configure(cn.agent(w, n), batch=SLOW_BATCH, pause_s=HANDOVER_PAUSE_S)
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
    c.save('clone_source')
    flows.finish(w, c.kh, c.sh)
    return out


def clone_snapshot(w):
    """P-71."""
    c = setup(w, host=False)
    r = c.r
    out = c.out
    p1 = r.pool(SRC)
    v1 = flows.create_volume(w, p1, 'v1', VOL_MIB)
    seeds = write_pattern(w, p1, v1.id, HAS_DATA)
    x = start_transfer(w, p1, v1.id, DST)
    hd, _vcs = has_data(w, p1, v1.id, DST)
    hold(w, DST)
    v, _exp = start_clone(w, DST, 'c1', SRC, x, hd, export=False)
    s1 = r.add_volume(DST, 's1', 0, snapshot_of=v.id)
    rows = cn.sync(w, c.prim(DST))
    mine = [x_ for x_ in rows if x_['object'].endswith(names.hex16(s1.id))]
    check(any(x_['status'] == 'pending' and 'hydrates still' in x_['text'] for x_ in mine),
          'P-71: the snapshot of a hydrating volume: %s' % mine)
    check(not any(r.volume(DST, s1.id).created.values()), 'P-71: the snapshot was taken')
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
    """P-77, P-43, P-49, P-51 (R25)."""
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
    # R25 step 1: the transfer of the origin (it still takes writes: F4 waits for its park)
    x = start_transfer(w, p1, v1.id, DST)
    ss1, ns1 = next((s, n) for s, n in r.namespaces_of_volume(p1, v1.id) if s.transfer is None)
    # step 2: the destination under the source's NQN, serial and identity, parked
    p2 = r.pool(DST)
    ss2 = r.add_subsystem(p2, same_as=(p1, ss1.id))
    v, _exp2 = start_clone(w, DST, 'v1', SRC, x, None, ss=ss2, identity=(ns1.uuid, ns1.nguid),
                    idx=ns1.idx, parked=True)
    out['identity'] = {'nqn': ss2.nqn, 'serial': ss2.serial, 'nsid': ns1.idx,
                       'cntlids': [names.cntlid_range(ct.slot) for ct in p1.cntlrs + p2.cntlrs]}
    # the host's paths into both pools: one head (kernel), one controller (host process)
    d2 = r.cn(p2.cntlrs[0].cn)
    c.sh.attach(exp1.sp, exp1.ss, exp1.nqn, [(d2.addr, d2.port)])
    c.kh.connect(exp1.nqn, d2.addr, d2.port)
    out['p77'] = check_one_head(c, exp1, p1, p2)
    # step 3: the source parked (its path inaccessible), F4 of it, the destination unparked
    # (the destination's clone is pending until it knows its has-data clusters: allow_clone)
    fo.park(w, SRC, ns1.id, allow=allow_clone)
    hd, _vcs = has_data(w, SRC, v1.id, DST)
    r.set_clone_has_data(DST, v.id, hd)
    fo.park(w, DST, r.namespaces_of_volume(DST, v.id)[0][1].id, False, allow=allow_clone)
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
    """P-77, P-43: the kernel host's one head over the NQN, a path into each pool, the same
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
        common.wait_until(all_paths, 15.0, 0.5, 'P-77: the head\'s paths into both pools')
    except TestFail:
        pass                        # the check below names what is missing
    idn = seen['idn']
    check(cn.same_hex(idn['uuid'], exp.uuid) and cn.same_hex(idn['nguid'], exp.nguid),
          'P-77: the head\'s identity %s/%s, want %s/%s' % (idn['uuid'], idn['nguid'],
                                                           exp.uuid, exp.nguid))
    got = {str(x['trsvcid']): x['cntlid'] for x in idn['paths']}
    check(sorted(got) == sorted(want), 'P-77: paths through %s, want %s' % (sorted(got),
                                                                           sorted(want)))
    for port, cid in got.items():
        lo, hi = want[port]
        check(isinstance(cid, int) and lo <= cid <= hi, 'P-43: path %s cntlid %s outside '
              '%d-%d' % (port, cid, lo, hi))
    rs = sorted(want.values())
    check(all(a[1] < b[0] for a, b in zip(rs, rs[1:])), 'P-43: cntlid ranges %s overlap' % rs)
    return {'paths': got, 'ranges': want}


M10_FLOWS = ('transfer', 'clone', 'clone_takeover', 'clone_source', 'clone_snapshot',
             'live_migration')
# the clone and transfer cases that run at one slice only (clone and clone_takeover run at four
# slices too)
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
