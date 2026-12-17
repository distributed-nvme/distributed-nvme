# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The worker's flows: every procedure of the lab as a function, and this module's flows
(M4_FLOWS) with their checks (lab/tests/run_lab.py runs each as the lane case lab.<flow>).

The worker owns the control-plane record (model.Record). It allocates objects there, hands each
node its syncups and runs that node's converge (dn.sync, cn.sync: push, converge, apply the
reports, again while the reports change the record), checks the rows, and then checks what the
nodes hold. Data-plane RPCs go through the agents. The flows call a node directly only as test
tools, through clients of actor "test" (checks, host IO, raw reads, the breaks of the status
flow) or "worker", so that a node's RPC log (<case>/rpc-<node>.jsonl) tells them from the
agents' calls. The agent adds and re-adds legs (legs.py); data_bitmap's leg add is the
agent's (flows_m6.data_bitmap_add_leg).

Building blocks (each syncs the nodes it changes and fails on a row that is not ok):

  start_world(w)                       the DNs, the CNs (with their agents), the host process
  restart_cn, restart_dn               kill -9 a node's process and start it again
  create_pool(w, name, prefill=...)    record -> DN sides (prefill writes a pattern into them
                                       before they are provisioned) -> exports -> CN primary
                                       (fence, legs, mirrors, concat, store, one lease, ANA)
                                       and standby
  delete_pool(w, pool)                 namespaces, volumes, subsystems, then the pool: the CNs
                                       tear down at once, the DNs drop the sides
  create_subsystem, create_volume, create_namespace, export_volume, exp_of
  delete_namespace, delete_volume, delete_subsystem, unexport_all
  grow_slice(w, pool)                  a data group: sides, legs, mirror, concat append, store
                                       grown; waits for the store's new data clusters
  add_leg_side(w, pool, group, dn)     a new leg's side on dn, exported, attached by the primary
  kernel_host, spdk_host, connect_kernel, attach_spdk, hosts_off
  HostIo                               single journaled IOs through the kernel host or the host
                                       process, and reads that decode dnvtest's pattern
  fill_sides                           dnvtest's pattern written into sides before provisioning
  plant_stale_superblocks              another array's valid superblock at each side's head
  model_problems(w, pool)              every module's status on every node against the record
  finish(w, kh, sh)                    the end every case shares (below)

The flows (M4_FLOWS; Rnn: the feature map's rows; P-nn: the parity checks each makes):

  dn_role              R1 R3: a disk of 512-byte blocks (without the disk option blk4k; and
                       the option over a disk of 4096) refused before anything is made; with
                       the primary's process down, a DN killed (kill -9) and started again with
                       its node files, then with them lost: the same side lvols from its store,
                       only the stored term's host admitted; a higher term reaching the DNs
                       before the primary's fence (depose; the primary, started again, resumes
                       the fence); the DN sweep's grace and what it leaves (P-01, P-02, P-80's
                       DN part)
  pool_create_delete   R1 R2 R3 R4 R6 R11 R12: sides, exports, fence host, mirrors, concat,
                       store; fresh superblocks over stale side content and another array's
                       superblock at a higher term; a foreign host refused; delete gives every
                       DN cluster back (P-01, P-03, P-04, P-07, P-30, P-31)
  volume_create_delete R13 R16 R18: subsystem, thin volume, gates, namespaces on both cntlrs; a
                       new volume reads zeros; an lvol with data is never adopted; a new ss id
                       under the same NQN; delete gives the clusters back (P-28, P-31, P-32,
                       P-50)
  host_io              R4 R6 R13 R16 R34: identity and paths at the kernel host; isolation of
                       never-written clusters and a raw read of every leg on its DN; journaled
                       loads through both hosts; Write Zeroes passed as a command (P-29, P-36,
                       P-42 to P-44, P-47, P-48)
  growth               R19: a data mirror appended and the store grown under a journaled load;
                       new clusters land on the new mirror (P-38)
  data_bitmap          R27 R6: the used and allocated clusters exact; token 0 after a mirror
                       start marks exactly the regions with used clusters; a mirror's request is
                       answered with its token; a new leg gets only those regions; the takeover
                       makes nothing again (P-40, P-32)
  discard              R34: discards free whole clusters (the used and allocated clusters and
                       the store's free count), fstrim, a deleted volume gives its clusters back
                       (P-33, P-34, P-31)
  no_space             R21: a full slice answers Capacity Exceeded at once, nothing held; a
                       growth lets writes succeed (P-37)
  status               R35: every status RPC read and consistent with the record; the "pool
                       sound" predicate names each break (a parked gate, a failed leg, a full
                       store, a listener's ANA state, a stray host on a leg) and the converge
                       or a re-add repairs it (P-79)
  converge_idempotent  R36: a second converge on every node, a converge of syncups with new
                       revisions and nothing changed, and the converge of new agents over the
                       same files issue read methods only, under a host load; lower revisions
                       and terms are refused and change nothing (P-66)
  auto_grow            R19: the worker's auto-grow reaction (grow_reaction) under journaled
                       loads through the kernel host: the primary's free clusters and
                       metadata pages polled; one data group per crossing of the 50 % mark,
                       two crossings, then a third refused at the pool's limit with no RPC;
                       the metadata warning past its mark (P-38, P-39)
  converge_sweep       R36: two leg exports left half made, finished by the DN converge; the
                       CN's sweep of hand-made orphans past the grace, foreign and undecodable
                       objects left; a gate suspended by hand resumed; a slice left half torn
                       down (gate suspended, store unloaded, concat deleted, mirror stopped)
                       rebuilt and its gate resumed; a data mirror stopped under its live
                       concat re-stacked in place under held IO; every lab agent stopped for
                       --stop-s under the hosts' writers, then new agents read only (P-65,
                       P-66, P-80, P-81)

Every flow ends the same way (finish): the "pool sound" predicate on every pool, the hosts off,
a delete of everything it made, and no object of the case left on any node with every DN store
all free (P-31). Measurements and the agents' RPC sequences go to <case>/flow.json.

Several slices (stripe/design/DESIGN.md 13.4). With --slices N (FLOW_SLICES: 1, 2 or 4)
every pool has N slices: each volume is a thin lvol per slice under one dnv_stripe (unit 1 MiB,
the cluster size, up to 4 slices), the gate's base. The flows run unchanged at one slice; over
several they predict which slice and which member cluster a volume block lands on only by the
stripe's map (stripes.py; locate_cluster, slice_clusters below), and check each slice's store,
lvol and mirrors as they check the one slice's: the model (model_problems) adds the stripe of
every volume made in every slice, online with the record's members, unit and size, and the
primary's gates on it.
"""

import contextlib
import json
import os
import re
import time
import uuid

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, cn, dn, model, names, node, world
from . import host as lhost
from . import stripes as lstripes
from . import loads
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
import sbdecode  # noqa: E402
from common import TestFail, check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
RAW_MAX = sbdecode.MAX_RAW_BLOCKS       # dnvtest_read_raw: blocks per call

DEFAULT_POOL = 'p1'
LAB_HOSTS = (names.KERNEL_HOST_NQN, names.SPDK_HOST_NQN)
STRAY_HOST = names.LAB_NQN_PREFIX + ':host.stray'      # the status flow's break on a DN
PROBE_CTRLR = 'labprobe'                # the host process's controller of a refused connect

NO_QUEUE_MS = 5000          # a no-space answer slower than this was held (the hold is 10 s)
REGION_WAIT_S = 120.0       # a leg add, a re-add or a resync to end
HOST_WAIT_S = 60.0          # a host path to come back (a reconnect)
SIDE_CONTROL_BLOCKS = 16    # pool_create_delete: blocks at a data side's end kept as a control
STALE_TERM = 1000           # pool_create_delete: another array's superblock on the sides, at a
STALE_LEASE_GROUP = 'dnvlab-stale'      # term above the pool's (P-03)
ISOLATION_CLUSTERS = 16     # host_io: never-written clusters written once each
ISOLATION_BLOCK = 5         # the block written in each of them
PREFILL_CLUSTERS = 32       # host_io: clusters of each data side prefilled with its DN's pattern
# the slice counts the flows run at. Their volume sizes are whole multiples of 4 MiB, and
# their predictions over several slices take the stripe unit as the cluster (1 MiB, which
# main's FitStripe keeps up to 4 slices): 3 slices would refuse those sizes, more than 4 a
# smaller unit
FLOW_SLICES = (1, 2, 4)


# -- results and pure helpers ------------------------------------------------------------------

class Result(dict):
    """A flow's measurements and the objects it made: a dict whose keys read as attributes."""

    def __getattr__(self, key):
        try:
            return self[key]
        except KeyError:
            raise AttributeError(key) from None


def rows_text(rows):
    """'<object> <status>: <text>' of each row that is not ok."""
    return '; '.join('%s %s: %s' % (r['object'], r['status'], r['text']) for r in rows)


def problem_rows(rows, allow=None):
    """The rows that are not ok and that allow(row) (if given) does not accept."""
    return [r for r in rows if r['status'] != 'ok' and not (allow is not None and allow(r))]


_TOKEN0_RE = re.compile(r'^token 0: (\d+) of (\d+) regions$')


def token0_counts(rows):
    """{mirror: (regions given, region count)} of the token-0 bitmaps a CN converge gave (its
    rows "<mirror> bitmap": "token 0: <n> of <count> regions")."""
    out = {}
    for r in rows:
        obj = r.get('object') or ''
        if r.get('status') != 'ok' or not obj.endswith(' bitmap'):
            continue
        m = _TOKEN0_RE.match(r.get('text') or '')
        if m:
            out[obj[:-len(' bitmap')]] = (int(m.group(1)), int(m.group(2)))
    return out


def new_answers(requests, since):
    """The data-bitmap requests a Responder answered from index since on (its requests list)
    with a token none of the earlier ones had (a request's token is never 0)."""
    old = {q.get('token') for q in requests[:since]}
    return [q for q in requests[since:] if q.get('token') and q.get('token') not in old]


def new_clusters(before, after):
    """The clusters in ranges `after` that are not in ranges `before`, sorted."""
    return sorted(bitmap.clusters_of(after) - bitmap.clusters_of(before))


def member_of(layout, cluster, cluster_size=sz.CLUSTER_SIZE):
    """The concat member (bitmap.Member) that holds store cluster `cluster`, or None."""
    b = cluster * cluster_size
    for m in layout:
        if m.offset <= b < m.offset + m.size:
            return m
    return None


def leg_lba(cluster, block, member, data_offset, cluster_size=sz.CLUSTER_SIZE,
            block_size=BLOCK):
    """The leg LBA of block `block` of store cluster `cluster`, in the mirror that is concat
    member `member` (its data at leg byte data_offset)."""
    off = sz.leg_offset_of_cluster(cluster, member.offset, member.size, data_offset,
                                   cluster_size)
    return (off + block * block_size) // block_size


def check_unit(p):
    """The pool's stripe unit as the flows' predictions take it over several slices: the
    cluster size (ValueError otherwise; at one slice there is no stripe)."""
    if len(p.slices) > 1 and p.stripe_unit != p.cluster_size:
        raise ValueError('pool %s: stripe unit %d, the flows predict with a unit of one cluster '
                         '(%d)' % (p.name, p.stripe_unit, p.cluster_size))


def locate_cluster(p, vc):
    """(slice index, member cluster) of volume cluster vc of a volume of pool p: (0, vc) at one
    slice; over N slices the stripe's map (stripe/design/DESIGN.md 2.2, stripes.locate) of the
    cluster's first byte, the unit being one cluster (check_unit)."""
    n = len(p.slices)
    if n == 1:
        return 0, vc
    check_unit(p)
    i, off = lstripes.locate(vc * p.cluster_size, n, p.stripe_unit)
    return i, off // p.cluster_size


def volume_cluster(p, slc, m):
    """The volume cluster that is member cluster m of slice index slc (locate_cluster's
    inverse)."""
    n = len(p.slices)
    if n == 1:
        return m
    check_unit(p)
    return lstripes.stripe_block(slc, m * p.cluster_size, n, p.stripe_unit) // p.cluster_size


def by_slice(p, vcs):
    """{slice index: set of member clusters} of the volume clusters vcs (every slice listed)."""
    out = {i: set() for i in range(len(p.slices))}
    for vc in vcs:
        i, m = locate_cluster(p, vc)
        out[i].add(m)
    return out


def slice_clusters(p, slc, count, first=0):
    """The volume clusters of member clusters first .. first + count - 1 of slice index slc, in
    order (one block into each fills that slice only)."""
    return [volume_cluster(p, slc, m) for m in range(first, first + count)]


def discard_frees(p, offset, length):
    """{slice index: set of member clusters} a discard of the volume bytes [offset, offset +
    length) frees in the slices' lvols, every slice listed: the whole clusters of each slice's
    share (stripe/design/DESIGN.md 2.3, 2.4; at one slice the whole clusters of the range)."""
    n = len(p.slices)
    if n > 1:
        check_unit(p)
    got = lstripes.freed_clusters(offset, length, n, p.stripe_unit if n > 1 else p.cluster_size,
                                  p.cluster_size)
    return {i: set(got.get(i, ())) for i in range(n)}


def spread_step(n):
    """host_io's isolation writes: the step between their volume clusters (4 at one slice;
    over n slices n - 1, prime to n, so that consecutive writes go to every slice in turn)."""
    return 4 if n == 1 else max(1, n - 1)


def counter_delta(before, after, key, names_=None):
    """The rise of counter key summed over the mirrors of names_ (default all) between two
    io_counters()['mirrors'] readings."""
    keys = names_ if names_ is not None else after.keys()
    return sum(int((after.get(n) or {}).get(key) or 0) - int((before.get(n) or {}).get(key) or 0)
               for n in keys)


def named(problems, *needles):
    """True if one problem text holds every needle."""
    return any(all(x in p for x in needles) for p in problems)


_OBJ_KEYS = ('name', 'nqn', 'lvs_name', 'bdev_name', 'lvol_name', 'snapshot_name',
             'lease_group')


def rpc_line(rec):
    """One RPC record as 'method object' (and the error code or refusal)."""
    p = rec.get('params') if isinstance(rec.get('params'), dict) else {}
    obj = next((str(p[k]) for k in _OBJ_KEYS if p.get(k)), '')
    s = rec['method'] + (' ' + obj if obj else '')
    if rec.get('refused'):
        s += ' -> refused'
    elif rec.get('error'):
        s += ' -> error %s' % (rec['error'] or {}).get('code')
    return s


# -- clients, marks, rows ------------------------------------------------------------------------

class Clients:
    """Clients of the World's nodes for the worker's checks and test tools (actor test unless
    given), one per node, closed at w.close(); reset(name) after the node's process restarted
    (the old connection is dead)."""

    def __init__(self, w, actor=lrpc.TEST):
        self.w = w
        self.actor = actor
        self._c = {}
        w.on_close(self.close, 'flow clients (%s): close' % actor)

    def __call__(self, name):
        c = self._c.get(name)
        if c is None:
            c = self.w.client(name, actor=self.actor)
            self._c[name] = c
        return c

    def reset(self, name=None):
        for n in ([name] if name else list(self._c)):
            c = self._c.pop(n, None)
            if c is not None:
                c.close()

    def close(self):
        self.reset()


def clients(w, actor=lrpc.TEST):
    """The World's Clients of an actor (made on first use)."""
    reg = getattr(w, '_flow_clients', None)
    if reg is None:
        reg = {}
        w._flow_clients = reg
    if actor not in reg:
        reg[actor] = Clients(w, actor)
    return reg[actor]


def all_nodes(w):
    return list(w.dn_names()) + list(w.cn_names())


def marks(w, nodes=None):
    """{node: position of its RPC log}."""
    return {n: w.mark(n) for n in (nodes or all_nodes(w))}


def rpc_sequences(w, since, actors=(lrpc.AGENT, lrpc.WORKER)):
    """{node: ['method object', ...]} of the calls that are not reads made by actors since the
    marks (the feature map's RPC sequences)."""
    out = {}
    for n, m in since.items():
        recs = [x for x in w.rpc_log(n).writes_since(m) if x.get('actor') in actors]
        if recs:
            out[n] = [rpc_line(x) for x in recs]
    return out


def check_rows(rows, what, allow=None):
    """TestFail naming every row that is not ok (except those allow(row) accepts)."""
    probs = problem_rows(rows, allow)
    check(not probs, '%s: %s' % (what, rows_text(probs)))
    return rows


def sync_dns(w, names_=None, provision=True, what='DN converge', allow=None):
    """dn.sync of the DNs (every running one by default); every row must be ok."""
    out = dn.sync_all(w, names_, provision=provision)
    for n, rows in out.items():
        check_rows(rows, '%s: %s' % (n, what), allow)
    return out


def sync_cns(w, names_=None, what='CN converge', allow=None):
    """cn.sync of the CNs (primaries first); every row must be ok."""
    out = cn.sync_all(w, names_)
    for n, rows in out.items():
        check_rows(rows, '%s: %s' % (n, what), allow)
    return out


def converge_cn(w, name):
    """One push and one converge pass of a CN agent; its rows (not checked)."""
    cn.push(w, name)
    return cn.agent(w, name).converge()


def converge_dn(w, name):
    """One push and one converge pass of a DN agent, its reports applied; its rows."""
    dn.push(w, name)
    rows = dn.agent(w, name).converge()
    dn.apply_reports(w.record, rows.reports, provision=True)
    return rows


# -- the world ----------------------------------------------------------------------------------

def start_world(w, dns=None, cns=None, host=True):
    """Start the DNs, then the CNs (each with its agent and its start-up checks), then the host
    process."""
    check(int(w.args.slices) in FLOW_SLICES, 'the flows run %s slices per pool (--slices %s): '
          'their volume sizes are whole multiples of 4 MiB and their predictions take the '
          'stripe unit as one cluster (FLOW_SLICES)' % (' or '.join(map(str, FLOW_SLICES)),
                                                       w.args.slices))
    t0 = time.monotonic()
    for n in (w.dn_names() if dns is None else dns):
        dn.start(w, n)
    for n in (w.cn_names() if cns is None else cns):
        cn.start(w, n)
    if host:
        w.start(world.HOST)
    w.save_flow(start_s=round(time.monotonic() - t0, 3), cluster=names.hex16(w.c))


def restart_cn(w, name):
    """kill -9 CN process name and start it again (its agent keeps its files)."""
    w.kill(name)
    return start_cn_again(w, name)


def start_cn_again(w, name):
    """Start CN process name again after the case killed it (its agent keeps its files); the
    seconds the start took. No kill: a planned kill of a process that is down fails the case
    (spdk_proc.SpdkProc.kill)."""
    for actor in (lrpc.TEST, lrpc.WORKER):
        clients(w, actor).reset(name)
    t0 = time.monotonic()
    cn.start(w, name)
    return time.monotonic() - t0


def restart_dn(w, name, lose_files=False):
    """kill -9 DN process name (a crash, a power loss) and start it again, with a new agent
    over its node files (lose_files: deleted first, a DN whose local store was lost). The agent
    has not converged yet. Returns the seconds the start took."""
    w.kill(name)
    for actor in (lrpc.TEST, lrpc.WORKER):
        clients(w, actor).reset(name)
    if lose_files:
        w.lose_node_files(name)
    t0 = time.monotonic()
    dn.start(w, name)
    dn.new_agent(w, name)
    return time.monotonic() - t0


# -- pools --------------------------------------------------------------------------------------

def prim_name(w, pool):
    """The CN process name of the pool's primary cntlr."""
    r = w.record
    ct = r.primary(pool)
    check(ct is not None, 'pool %s has no primary' % r.pool(pool).name)
    return r.cn(ct.cn).name


def standby_names(w, pool):
    r = w.record
    return [r.cn(ct.cn).name for ct in r.standbys(pool)]


def store_name(w, pool, slc=0):
    """The store of the pool's slice of index slc (slice 0 by default)."""
    r = w.record
    p = r.pool(pool)
    return names.slice_store(r.cluster, p.id, p.slices[slc].id)


def store_names(w, pool):
    """Every slice's store, in slice order."""
    return [store_name(w, pool, i) for i in range(len(w.record.pool(pool).slices))]


def concat_name(w, pool, cn_name=None, slc=0):
    r = w.record
    p = r.pool(pool)
    cnid = r.cn(cn_name or prim_name(w, p)).id
    return names.slice_concat(r.cluster, cnid, p.id, p.slices[slc].id)


def volume_aliases(w, pool, volume):
    """The volume's lvol in every slice (store/c3-{td}), in slice order."""
    r = w.record
    p = r.pool(pool)
    v = r.volume(p, getattr(volume, 'id', volume))
    return [names.volume_alias(r.cluster, p.id, x.id, v.id) for x in p.slices]


def stripe_name(w, pool, volume, cn_name=None):
    """The volume's dnv_stripe on CN cn_name (default the primary); None at one slice."""
    r = w.record
    p = r.pool(pool)
    if len(p.slices) == 1:
        return None
    v = r.volume(p, getattr(volume, 'id', volume))
    return names.stripe(r.cluster, r.cn(cn_name or prim_name(w, p)).id, p.id, v.id)


def volume_bdev(w, pool, volume, cn_name=None):
    """The bdev that is the whole volume on CN cn_name (default the primary): its lvol at one
    slice, its stripe over several (what a gate attaches, and what a test reads or writes on
    the CN when no gate holds it)."""
    return stripe_name(w, pool, volume, cn_name) or volume_aliases(w, pool, volume)[0]


def mirror_name(w, pool, group, cn_name=None):
    r = w.record
    p = r.pool(pool)
    cnid = r.cn(cn_name or prim_name(w, p)).id
    return names.group_mirror(r.cluster, cnid, p.id, r.group(p, getattr(group, 'id', group)).id)


def leg_bdev_of(w, pool, leg, cn_name=None):
    r = w.record
    p = r.pool(pool)
    cnid = r.cn(cn_name or prim_name(w, p)).id
    return names.leg_bdev(r.cluster, cnid, p.id, getattr(leg, 'id', leg))


def side_of(w, pool, leg):
    """(DN name, side alias) of a leg."""
    r = w.record
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    return r.dn(lg.side.dn).name, names.side_alias(r.cluster, lg.side.dn, p.id, lg.side.id)


def store_states(w, pool):
    """store_state() of every slice, in slice order."""
    return [store_state(w, pool, i) for i in range(len(w.record.pool(pool).slices))]


def store_state(w, pool, slc=0):
    """A slice store's counts (slice 0 by default): bdev_lvol_get_lvstores (free, total) and the
    used clusters and their ranges (bitmap.used_clusters)."""
    cl = clients(w)(prim_name(w, pool))
    lvs = store_name(w, pool, slc)
    st = cl.get_lvstore(lvs)
    check(st is not None, 'store %s is not listed' % lvs)
    used = bitmap.used_clusters(cl, lvs)
    return Result(free=int(st['free_clusters']), total=int(st['total_data_clusters']),
                  used=used.used_clusters, ranges=used.ranges, md_pages=st.get('used_md_pages'))


def create_pool(w, name=DEFAULT_POOL, legs=None, data_mib=None, dns=None, max_data_groups=None,
                prefill=None, cns=None, slices=None, cluster_size=None, md_inline=False,
                ratio=None, slot_base=0):
    """A pool of `slices` slices (default --slices), each with its metadata group and data
    group 0 (legs on the first `legs` DNs of dns), a cntlr on each CN of cns (default every
    CN), the first primary at term 1.
    The DNs make the sides, report them, and
    export them once provisioned (prefill(w, pool) runs between, its result in .seeds); then
    the primary builds the stack and waits one lease, and the standby its host side. Returns a
    Result: pool, sp, term, primary, dns, seeds, timings, the agents' RPC sequences.
    cluster_size: the slice store's cluster (default 1 MiB; the perf kit's 4 MiB case);
    md_inline: no metadata group, data group 0 holds the metadata (the perf kit's case);
    ratio: the slice stores' metadata ratio (default --md-ratio; a case whose sizes rest on
    another, the leg-operation cases').
    slot_base: the first cntlid slot (a live migration's destination)."""
    a = w.args
    r = w.record
    p = r.create_pool(name, list(cns or w.cn_names()), dns=dns, legs=legs or a.legs,
                      data_size=(data_mib or a.data_mib) * MiB,
                      max_data_groups=max_data_groups or a.max_data_groups,
                      ratio=ratio or a.md_ratio,
                      slices=int(slices or a.slices), lease_ms=a.lease_ms,
                      deadline_ms=a.deadline_ms, hold_ms=a.hold_ms,
                      cluster_size=cluster_size or sz.CLUSTER_SIZE, md_inline=md_inline,
                      slot_base=slot_base)
    log('pool %s: sp %s, %s, legs on %s', name, names.hex16(p.id), r.sizes(p),
        [d.name for d in r.dns_of(p)])
    m = marks(w)
    t0 = time.monotonic()
    seeds = None
    if prefill is not None:
        sync_dns(w, provision=False, what='DN converge (pool %s, sides not provisioned)' % name)
        seeds = prefill(w, p)
        r.provision_all(p)
    sync_dns(w, what='DN converge (pool %s)' % name)
    t1 = time.monotonic()
    sync_cns(w, what='CN converge (pool %s)' % name)
    t2 = time.monotonic()
    p = r.pool(name)
    for s in p.slices:
        check(all(g.created for g in s.groups()) and s.store_created,
              'pool %s slice %d: not every object reported made: groups %s, store %s'
              % (name, s.idx, [(names.hex16(g.id), g.created) for g in s.groups()],
                 s.store_created))
    pc = prim_name(w, p)
    res = Result(pool=p.name, sp=p.id, term=p.term, primary=pc,
                 dns=[d.name for d in r.dns_of(p)], seeds=seeds, dn_s=round(t1 - t0, 3),
                 cn_s=round(t2 - t1, 3), rpcs=rpc_sequences(w, m),
                 timeline=[e for e in cn.agent(w, pc).timeline if e['sp'] == names.hex16(p.id)])
    log('pool %s made: DNs %.1f s, CNs %.1f s (one lease included)', name, res.dn_s, res.cn_s)
    return res


def delete_pool(w, pool):
    """Delete the pool's namespaces, volumes and subsystems, then the pool: the CNs drop its
    cntlrs and tear it down at once (gates, lvols, stores abandoned, concats, mirrors deleted,
    legs detached, subsystems), then the DNs drop its sides (exports, lvols). The hosts must be
    off it already."""
    r = w.record
    p = r.pool(pool)
    name = p.name
    if p.subsystems or p.volumes:
        unexport_all(w, p)
    dns_ = [d.name for d in r.dns_of(p)]
    m = marks(w)
    t0 = time.monotonic()
    r.delete_pool(p)
    sync_cns(w, what='CN converge (pool %s deleted)' % name)
    t1 = time.monotonic()
    sync_dns(w, dns_, what='DN converge (pool %s deleted)' % name)
    return Result(pool=name, cn_s=round(t1 - t0, 3), dn_s=round(time.monotonic() - t1, 3),
                  rpcs=rpc_sequences(w, m))


# -- subsystems, volumes, namespaces -------------------------------------------------------------

def create_subsystem(w, pool, hosts=None, nqn=None):
    """A host-facing subsystem on every cntlr (hosts: the lane's two hosts by default)."""
    r = w.record
    p = r.pool(pool)
    ss = r.add_subsystem(p, nqn=nqn, hosts=list(LAB_HOSTS if hosts is None else hosts))
    sync_cns(w, what='CN converge (subsystem %s)' % ss.nqn)
    return ss


def create_volume(w, pool, name, size_mib, sync=True):
    """A thin volume (its lvol made by the primary unless sync is False)."""
    r = w.record
    p = r.pool(pool)
    v = r.add_volume(p, name, size_mib * MiB)
    if sync:
        sync_cns(w, what='CN converge (volume %s)' % name)
        v = r.volume(p, name)
        check(all(v.created.values()), 'volume %s not reported made in every slice: %s'
              % (name, v.created))
    return v


def create_namespace(w, pool, ss, volume):
    """A namespace of volume in subsystem ss on every cntlr (gate, namespace, ANA)."""
    r = w.record
    p = r.pool(pool)
    ns = r.add_namespace(p, getattr(ss, 'id', ss), r.volume(p, getattr(volume, 'id', volume)).id)
    sync_cns(w, what='CN converge (namespace %d)' % ns.idx)
    return ns


def exp_of(w, pool, ns):
    """What a host and a check need of a namespace (a Result): pool, sp, ss, nqn, serial, ns,
    nsid, td, volume, size, blocks, alias (slice 0's lvol), aliases (every slice's), uuid,
    nguid, gates {cn: gate}, stripes {cn: stripe} (over several slices; empty at one),
    spdk_bdev."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    nid = getattr(ns, 'id', ns)
    ss, n = next((s, x) for s, x in r.namespaces(p) if x.id == nid)
    v = r.volume(p, n.td)
    aliases = [names.volume_alias(c, p.id, x.id, v.id) for x in p.slices]
    return Result(pool=p.name, sp=p.id, ss=ss.id, nqn=ss.nqn, serial=ss.serial, ns=n.id,
                  nsid=n.idx,
                  td=v.id, volume=v.name, size=v.size, blocks=v.size // BLOCK,
                  alias=aliases[0], aliases=aliases, uuid=n.uuid,
                  nguid=n.nguid,
                  gates={r.cn(ct.cn).name: names.ns_gate(c, ct.cn, p.id, n.id) for ct in p.cntlrs},
                  stripes=({r.cn(ct.cn).name: names.stripe(c, ct.cn, p.id, v.id)
                            for ct in p.cntlrs} if len(p.slices) > 1 else {}),
                  spdk_bdev=names.spdk_host_bdev(p.id, ss.id, n.idx))


def export_volume(w, pool, name, size_mib, ss=None, hosts=None):
    """A volume served as a namespace: the pool's subsystem (made if it has none), the volume,
    the namespace. Its exp_of()."""
    r = w.record
    p = r.pool(pool)
    hf = [s for s in p.subsystems if s.transfer is None]     # not a transfer's export
    if ss is not None:
        sub = r.subsystem(p, getattr(ss, 'id', ss))
    elif hf:
        sub = hf[0]
    else:
        sub = create_subsystem(w, p, hosts)
    v = create_volume(w, p, name, size_mib)
    ns = create_namespace(w, p, sub, v)
    return exp_of(w, p, ns)


def delete_namespace(w, pool, ns):
    r = w.record
    p = r.pool(pool)
    r.remove_namespace(p, getattr(ns, 'id', ns))
    sync_cns(w, what='CN converge (namespace deleted)')


def delete_volume(w, pool, volume):
    r = w.record
    p = r.pool(pool)
    r.remove_volume(p, getattr(volume, 'id', volume))
    sync_cns(w, what='CN converge (volume deleted)')


def delete_subsystem(w, pool, ss):
    r = w.record
    p = r.pool(pool)
    r.remove_subsystem(p, getattr(ss, 'id', ss))
    sync_cns(w, what='CN converge (subsystem deleted)')


def unexport_all(w, pool):
    """Every namespace, then every volume, then every subsystem of the pool (each step one
    record change and one converge of every CN)."""
    r = w.record
    p = r.pool(pool)
    nss = [n for _, n in r.namespaces(p)]
    if nss:
        for n in nss:
            r.remove_namespace(p, n.id)
        sync_cns(w, what='CN converge (namespaces of %s deleted)' % p.name)
    if p.volumes:
        for v in list(p.volumes):
            r.remove_volume(p, v.id)
        sync_cns(w, what='CN converge (volumes of %s deleted)' % p.name)
    if p.subsystems:
        for s in list(p.subsystems):
            r.remove_subsystem(p, s.id)
        sync_cns(w, what='CN converge (subsystems of %s deleted)' % p.name)


# -- growth and legs ------------------------------------------------------------------------------

def grow_slice(w, pool, timeout=120.0, slc=0):
    """Append a data group to the pool's slice of index slc (slice 0 by default): sides on the
    DNs (provisioned, exported), then the primary attaches the legs, creates the mirror,
    reports it, appends it to the concat and grows the store; wait until the store lists the
    new data clusters. A Result: group, mirror, slice, total_data_clusters, timings, RPC
    sequences."""
    r = w.record
    p = r.pool(pool)
    s = p.slices[slc]
    n0 = len(s.data_groups)
    sizes = r.sizes(p)
    m = marks(w)
    t0 = time.monotonic()
    g = r.add_data_group(p, s.id)
    sync_dns(w, what='DN converge (growth of %s)' % p.name)
    t1 = time.monotonic()
    pc = prim_name(w, p)
    sync_cns(w, what='CN converge (growth of %s)' % p.name)
    want = sizes.total_data_clusters(n0 + 1)
    st = cn.agent(w, pc).wait_store(p.id, s.id, want, timeout)
    t2 = time.monotonic()
    got = int((st or {}).get('total_data_clusters') or 0)
    check(got == want, 'store %s: total_data_clusters %s after the growth, want %d'
          % (store_name(w, p, slc), got, want))
    check(r.group(p, g.id).created, 'the new group %s was not reported made' % names.hex16(g.id))
    res = Result(group=g.id, mirror=mirror_name(w, p, g, pc), slice=slc, data_groups=n0 + 1,
                 total_data_clusters=got, dn_s=round(t1 - t0, 3), cn_s=round(t2 - t1, 3),
                 rpcs=rpc_sequences(w, m))
    log('pool %s slice %d grown to %d data groups (%d data clusters) in %.1f s', p.name, slc,
        n0 + 1, got, t2 - t0)
    return res


def add_leg_side(w, pool, group, dn_name, prefill=None):
    """A new leg of group on DN dn_name: the record's leg (role joining), its side made on the
    DN (prefill(w, pool, leg) writes into it before it is provisioned), its export, and its
    controller on the primary. This function does not add it to the mirror (the primary's
    agent does, legs.py); the primary's rows may say the mirror runs without it, which is
    accepted. Returns (leg, prefill's result)."""
    r = w.record
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    lg = r.add_leg(p, g.id, dn_name)
    sync_dns(w, [dn_name], provision=False, what='DN converge (new leg, not provisioned)')
    seed = prefill(w, p, lg) if prefill is not None else None
    r.set_provisioned(p, lg.id)
    sync_dns(w, [dn_name], what='DN converge (new leg)')
    mname = mirror_name(w, p, g)
    sync_cns(w, what='CN converge (new leg)',
             allow=lambda row: (row['object'] == mname and row['status'] == 'pending'
                                and 'running without' in row['text']))
    return lg, seed


# -- hosts ----------------------------------------------------------------------------------------

def kernel_host(w):
    """The lane's kernel NVMe/TCP host (disconnects at w.close()), or None with
    --no-kernel-host."""
    if w.args.no_kernel_host:
        log('--no-kernel-host: the kernel host is left out; the host process does its part')
        return None
    w.require_test_vm()
    kh = lhost.KernelHost.for_world(w)
    kh.require_multipath()
    left = kh.clear_leftovers()
    if left:
        w.save_flow(kernel_leftovers=left)
    return kh


def spdk_host(w):
    """The host process as a host (detaches at w.close())."""
    return lhost.SpdkHost.for_world(w)


def ana_want(w, pool):
    """{CN port: the ANA state a host must see through it}: optimized at the primary,
    inaccessible at the standbys."""
    r = w.record
    p = r.pool(pool)
    return {r.cn(ct.cn).port: ('optimized' if ct.role == model.PRIMARY else 'inaccessible')
            for ct in p.cntlrs}


def connect_kernel(w, kh, exp, timeout=30.0):
    """The kernel host on exp's subsystem through every cntlr (the primary first): one head
    with a path per cntlr, the ANA states of the roles. The head device."""
    r = w.record
    p = r.pool(exp.pool)
    kh.connect_pool(r, p, ss=exp.ss)
    h = kh.wait_head(exp.nqn, exp.nsid, timeout, size=exp.size, paths=len(p.cntlrs))
    kh.wait_ana(exp.nqn, exp.nsid, ana_want(w, p), timeout)
    return h['dev']


def attach_spdk(w, sh, exp, timeout=30.0):
    """The host process on exp's subsystem through every cntlr (one controller h{sp}{ss}, a
    path per cntlr); its namespace bdev."""
    r = w.record
    sh.attach_pool(r, r.pool(exp.pool), ss=exp.ss)
    sh.wait_bdev(exp.sp, exp.ss, exp.nsid, timeout, num_blocks=exp.blocks)
    return exp.spdk_bdev


def hosts_off(kh=None, sh=None):
    """Detach the host process and disconnect the kernel host (before their subsystems go)."""
    probs = []
    if sh is not None:
        probs += sh.close()
    if kh is not None:
        probs += kh.close()
    check(not probs, 'hosts off: %s' % '; '.join(probs))


class HostIo:
    """Single IOs on one namespace through a host: the kernel host's head (kh, O_DIRECT) or the
    host process's bdev (sh, dnvtest_io), journaled into journal (a path) if given, in
    dnvtest's format, so that a verify knows what the range must hold. Writes carry dnvtest's
    pattern stamped with the namespace LBA; reads decode it (a seed, 0 for zeros, -1 for
    anything else)."""

    def __init__(self, exp, kh=None, sh=None, journal=None):
        check(kh is not None or sh is not None, 'HostIo needs a host')
        self.exp = exp
        self.kh = kh
        self.sh = None if kh is not None else sh
        self.journal = journal
        self.via = 'kernel' if kh is not None else 'spdk'
        self.dev = kh.device(exp.nqn, exp.nsid) if kh is not None else None
        self.bdev = exp.spdk_bdev

    def __repr__(self):
        return 'HostIo(%s %s)' % (self.via, self.dev or self.bdev)

    def _journal(self):
        return loads.Journal(self.journal, append=True) if self.journal else None

    def write(self, lba, count=1, seed=None):
        """A pattern write: the result with ok, seed, no_space, errno (kernel) or nvme_sct and
        nvme_sc (host process), ms."""
        if self.kh is not None:
            return loads.journaled_write(self.dev, lba, count, self.journal, seed)
        check(count <= checker.MAX_IO_BLOCKS, 'one dnvtest_io writes at most %d blocks'
              % checker.MAX_IO_BLOCKS)
        seed = seed or checker.SEEDS.one()
        j = self._journal()
        t0 = time.monotonic()
        try:
            if j is not None:
                j.write(loads.io_line('I', lba, count, seed))
            res = checker.io(self.sh.client, self.bdev, 'write', lba, count, seed)
            ok = checker.status_ok(res)
            if j is not None:
                j.write(loads.io_line('W' if ok else 'F', lba, count, seed))
        finally:
            if j is not None:
                j.close()
        res.update(ok=ok, seed=seed, lba=lba, count=count, no_space=lhost.capacity_exceeded(res),
                   ms=round((time.monotonic() - t0) * 1000.0, 3), host='spdk')
        return res

    def discard(self, lba, count, zeroout=False):
        """A discard (zeroout: Write Zeroes) of count blocks: blkdiscard at the kernel host,
        dnvtest_io unmap or write_zeroes at the host process. The result with ok."""
        if self.kh is not None:
            return loads.journaled_discard(self.dev, lba, count, self.journal, zeroout,
                                           log_file=self.kh.log_file)
        seed = checker.SEEDS.one()
        wk = loads.WK_ZERO if zeroout else loads.WK_UNMAP
        op = 'write_zeroes' if zeroout else 'unmap'
        j = self._journal()
        ok, done, last = True, 0, None
        t0 = time.monotonic()
        try:
            if j is not None:
                j.write(loads.io_line('I', lba, count, seed, wk))
            while done < count:
                n = min(checker.MAX_IO_BLOCKS, count - done)
                last = checker.io(self.sh.client, self.bdev, op, lba + done, n)
                if not checker.status_ok(last):
                    ok = False
                    break
                done += n
            if j is not None:
                j.write(loads.io_line(('Z' if zeroout else 'U') if ok else 'F', lba, count, seed))
        finally:
            if j is not None:
                j.close()
        return {'ok': ok, 'via': op, 'seed': seed, 'lba': lba, 'count': count,
                'error': None if ok else checker.describe_io(last or {}),
                'ms': round((time.monotonic() - t0) * 1000.0, 3)}

    def read_bytes(self, lba, count):
        """The raw bytes of [lba, lba + count) through the kernel head (O_DIRECT)."""
        check(self.kh is not None, 'raw reads go through the kernel host')
        fd = lhost.open_dev(self.dev, write=False, direct=True)
        buf = lhost.AlignedBuffer(count * BLOCK)
        try:
            return lhost.pread_exact(fd, buf, lba * BLOCK, count * BLOCK)
        finally:
            os.close(fd)
            buf.close()

    def read(self, lba, count):
        """The decoded blocks of [lba, lba + count)."""
        if self.kh is not None:
            out = []
            for off in range(0, count, 256):
                n = min(256, count - off)
                out.extend(loads.decode_blocks(self.read_bytes(lba + off, n), lba + off))
            return out
        return checker.seeds_of(checker.read_blocks(self.sh.client, self.bdev, lba, count))

    def zeros(self, lba, count, chunk=1024):
        """The first block of [lba, lba + count) that does not read zeros, or None."""
        for off in range(0, count, chunk):
            n = min(chunk, count - off)
            if self.kh is not None:
                data = self.read_bytes(lba + off, n)
                if data.count(0) != len(data):
                    for i in range(n):
                        if data[i * BLOCK:(i + 1) * BLOCK] != loads.ZERO_BLOCK:
                            return lba + off + i
            else:
                vals = self.read(lba + off, n)
                for i, v in enumerate(vals):
                    if v != 0:
                        return lba + off + i
        return None


def read_back(io, lba, count=1, timeout=HOST_WAIT_S):
    """io.read(lba, count) once it answers (a host whose path is coming back: a read that fails
    or times out is tried again until timeout)."""
    def attempt():
        try:
            return io.read(lba, count)
        except (TestFail, OSError, lrpc.RpcError) as e:
            log('read of %d blocks at %d through %r: %s (tried again)', count, lba, io,
                lrpc.err_text(e))
            return None
    return common.wait_until(attempt, timeout, 0.5, 'a read of %d blocks at %d through %r'
                             % (count, lba, io))


def host_ios(w, exp, kh=None, sh=None, journal=None):
    """A HostIo on exp through the kernel host if there is one, else the host process (the
    host is connected or attached first)."""
    if kh is not None:
        connect_kernel(w, kh, exp)
        return HostIo(exp, kh=kh, journal=journal)
    attach_spdk(w, sh, exp)
    return HostIo(exp, sh=sh, journal=journal)


# -- raw side reads and fills (test tools on the DNs) ---------------------------------------------

def close_bdev(cl, bdev):
    """Close dnvtest's cached descriptor of bdev (none is fine)."""
    try:
        cl.call('dnvtest_close', {'bdev': bdev})
    except lrpc.RpcError as e:
        log('dnvtest_close %s: %s', bdev, lrpc.err_text(e))


def read_side(cl, alias, lba, count):
    """Raw bytes of count blocks of a DN side at side LBA lba (dnvtest_read_raw, read-only)."""
    out = []
    done = 0
    while done < count:
        n = min(RAW_MAX, count - done)
        out.append(sbdecode.read_raw(cl, alias, lba + done, n))
        done += n
    return b''.join(out)


def fill_sides(w, pool, plan, legs=None):
    """Write dnvtest's pattern into sides on their DNs before they are provisioned (a test
    tool: a side's old content, which no host may ever read). plan(group, leg) -> [(side LBA,
    blocks)], stamped with the side's own LBAs; legs: the leg ids to fill (default every leg of
    the pool). One seed per DN: {dn name: seed}."""
    r = w.record
    p = r.pool(pool)
    tc = clients(w)
    seeds = {}
    for _s, g, lg in r.legs(p):
        if legs is not None and lg.id not in legs:
            continue
        d = r.dn(lg.side.dn)
        seed = seeds.setdefault(d.name, checker.SEEDS.one())
        alias = names.side_alias(r.cluster, d.id, p.id, lg.side.id)
        cl = tc(d.name)
        n = 0
        for lba, count in plan(g, lg):
            checker.write_blocks(cl, alias, lba, count, seed)
            n += count
        close_bdev(cl, alias)
        if n:
            log('%s: side %s filled with seed %d (%d blocks)', d.name, alias, seed, n)
    return seeds


def plant_stale_superblocks(w, pool, term=STALE_TERM, legs=None):
    """P-03: a valid superblock of another array, at a term above the pool's, at the head of
    every side of the pool before it is provisioned (after fill_sides: the pattern stays
    everywhere else). A test tool (actor test) on the side's DN: a dnv_mirror over the side
    alone, made with wipe (generation 1 in slot B) and stopped in order (generation 2 in slot
    A), then gone. A create without wipe refuses such a leg, and a start would take it by term
    and generation. legs: the leg ids whose sides get it (default every leg;
    flows_m6.data_leg_replace (e) plants it on one replacement side, which the agent's replace
    with wipe overwrites). {side alias: {"dn", "array", "term", "slots"}} (the slots that hold
    it)."""
    r = w.record
    p = r.pool(pool)
    tc = clients(w)
    out = {}
    for _s, g, lg in r.legs(p):
        if legs is not None and lg.id not in legs:
            continue
        dname, alias = side_of(w, p, lg)
        cl = tc(dname)
        close_bdev(cl, alias)
        mname = 'dnvlab-stale-%s' % names.hex16(lg.side.id)
        array = str(uuid.uuid4())
        cl.dnv_mirror_create(mname, [alias], p.region_size, term, STALE_LEASE_GROUP,
                             uuid=array, size=g.data_size, wipe=True)
        cl.dnv_mirror_stop(mname)
        common.wait_until(lambda: cl.get_mirror(mname) is None, 30.0, 0.1,
                          'the stale mirror %s on %s to go' % (mname, dname))
        raw = read_side(cl, alias, 0, 2)
        close_bdev(cl, alias)
        slots = []
        for i in range(2):
            res = sbdecode.decode_slot(raw[i * BLOCK:(i + 1) * BLOCK])
            if res.valid and cn.same_hex(res.sb.array_uuid, array) and res.sb.term == term:
                slots.append('AB'[i])
        check(slots, '%s side %s: no superblock of array %s (term %d) after its mirror\'s stop'
              % (dname, alias, array, term))
        out[alias] = {'dn': dname, 'array': array, 'term': term, 'slots': slots}
    log('stale superblocks (term %d) planted on %d sides of pool %s', term, len(out), p.name)
    return out


def head_and_tail_plan(g, lg):
    """pool_create_delete's fill: every side's first 16 blocks (the superblock slots and what
    follows), and the last SIDE_CONTROL_BLOCKS of each data side (never allocated: a control)."""
    out = [(0, RAW_MAX)]
    if g.kind == model.DATA:
        out.append((lg.side.size // BLOCK - SIDE_CONTROL_BLOCKS, SIDE_CONTROL_BLOCKS))
    return out


def data_head_plan(n_clusters):
    """host_io's fill: the first n_clusters clusters of each data side's data area."""
    def plan(g, lg):
        if g.kind != model.DATA:
            return []
        off = sz.mirror_data_offset(sz.mirror_region_count(g.data_size)) // BLOCK
        return [(off, n_clusters * sz.CLUSTER_SIZE // BLOCK)]
    return plan


# -- status against the record -------------------------------------------------------------------

def _cmp(out, pre, what, have, want, ok=None):
    if ok is None:
        ok = have == want
    if not ok:
        out.append('%s: %s %r, want %r' % (pre, what, have, want))


def _cn_problems(w, p, ct):
    r = w.record
    c = r.cluster
    sp = p.id
    cnode = r.cn(ct.cn)
    cl = clients(w)(cnode.name)
    primary = ct.role == model.PRIMARY
    pre = '%s (%s)' % (cnode.name, ct.role)
    sizes = r.sizes(p)
    lease = names.lease_group(c, sp)
    out = []
    ms = lstatus.mirrors(cl)
    cs = lstatus.concats(cl)
    sts = lstatus.lvstores(cl)
    gs = lstatus.gates(cl)
    subs = lstatus.subsystems(cl)
    ctrls = lstatus.nvme_controllers(cl)
    bdevs = lstatus.bdevs(cl)

    want = {'mirrors': {}, 'concats': {}, 'stores': {}, 'ctrlrs': {}, 'gates': {}}
    if primary:
        for s in p.slices:
            want['concats'][names.slice_concat(c, cnode.id, sp, s.id)] = s
            want['stores'][names.slice_store(c, sp, s.id)] = s
            for g in s.groups():
                want['mirrors'][names.group_mirror(c, cnode.id, sp, g.id)] = g
                for lg in g.legs:
                    want['ctrlrs'][names.leg_ctrlr(c, cnode.id, sp, lg.id)] = lg
    for ss, ns in r.namespaces(p):
        want['gates'][names.gate_of(c, cnode.id, sp, ss, ns)] = (ss, ns)
    # a clone not detached has its source's controller and, over several slices, its
    # member views on the primary (a transfer's gate is among the gates above)
    want['views'] = {}
    if primary:
        for v in p.volumes:
            if r.is_clone_destination(p, v.id):
                want['ctrlrs'][names.clone_src_ctrlr(c, cnode.id, sp, v.id)] = v
                if len(p.slices) > 1:
                    for i in range(len(p.slices)):
                        want['views'][names.clone_view(c, cnode.id, sp, v.id, i)] = v
    # a stripe per volume made in every slice, on the primary over several slices; the
    # bdev listing names them (none at one slice, and dnv_stripe_get is read only over several)
    want['stripes'] = {}
    if primary and len(p.slices) > 1:
        for v in p.volumes:
            if model.Record.volume_created(v):
                want['stripes'][names.stripe(c, cnode.id, sp, v.id)] = v
    sps = lstatus.stripes(cl) if len(p.slices) > 1 else {}
    for kind, objs in (('mirrors', ms), ('concats', cs), ('stores', sts), ('ctrlrs', ctrls),
                       ('gates', gs), ('stripes', bdevs), ('views', bdevs)):
        have = {n for n in objs if cn.owner_of(c, cnode.id, kind, n) == sp}
        for n in sorted(set(want[kind]) - have):
            out.append('%s: %s %s missing' % (pre, kind[:-1], n))
        for n in sorted(have - set(want[kind])):
            out.append('%s: %s %s is not in the record' % (pre, kind[:-1], n))

    for mname, g in sorted(want['mirrors'].items()):
        st = ms.get(mname)
        if st is None:
            continue
        mp = '%s: mirror %s' % (pre, mname)
        lease_st = st.get('lease') or {}
        _cmp(out, mp, 'uuid', st.get('uuid'), g.uuid, cn.same_hex(st.get('uuid'), g.uuid))
        _cmp(out, mp, 'state', st.get('state'), 'running')
        _cmp(out, mp, 'term', st.get('term'), p.term)
        _cmp(out, mp, 'region_size', st.get('region_size'), p.region_size)
        _cmp(out, mp, 'size', st.get('size'), g.data_size)
        _cmp(out, mp, 'block_size', st.get('block_size'), BLOCK)
        _cmp(out, mp, 'data_offset', st.get('data_offset'),
             sz.mirror_data_offset(sz.mirror_region_count(g.data_size, p.region_size)))
        _cmp(out, mp, 'legs', sorted(lg.get('bdev') for lg in st.get('legs') or ()
                                     if lg.get('bdev')),
             sorted(names.leg_bdev(c, cnode.id, sp, lg.id) for lg in model.member_legs(g)))
        _cmp(out, mp, 'lease.group', lease_st.get('group'), lease)
        _cmp(out, mp, 'lease.term', lease_st.get('term'), p.term)
        _cmp(out, mp, 'lease.lease_ms', lease_st.get('lease_ms'), p.lease_ms)
        _cmp(out, mp, 'deadline_ms', st.get('deadline_ms'), p.deadline_ms)

    for cname, s in sorted(want['concats'].items()):
        st = cs.get(cname)
        if st is None:
            continue
        cp = '%s: concat %s' % (pre, cname)
        lay = bitmap.concat_layout(st)
        _cmp(out, cp, 'state', st.get('state'), 'online')
        _cmp(out, cp, 'members', [x.bdev for x in lay],
             [names.group_mirror(c, cnode.id, sp, g.id) for g in s.groups()])
        _cmp(out, cp, 'offsets', [(x.offset, x.size) for x in lay],
             [tuple(x) for x in sizes.member_offsets(len(s.data_groups))])
        _cmp(out, cp, 'size', st.get('size'), sizes.store_size(len(s.data_groups)))

    for lvs, s in sorted(want['stores'].items()):
        st = sts.get(lvs)
        if st is None:
            continue
        sp_ = '%s: store %s' % (pre, lvs)
        _cmp(out, sp_, 'base_bdev', st.get('base_bdev'), names.slice_concat(c, cnode.id, sp, s.id))
        _cmp(out, sp_, 'md_size', st.get('md_size'), p.md_size)
        _cmp(out, sp_, 'cluster_size', st.get('cluster_size'), p.cluster_size)
        _cmp(out, sp_, 'total_data_clusters', st.get('total_data_clusters'),
             sizes.total_data_clusters(len(s.data_groups)))
        _cmp(out, sp_, 'total_md_pages', st.get('total_md_pages'), sizes.md_len)
        _cmp(out, sp_, 'max_growable_size', st.get('max_growable_size'),
             '>= %d' % p.max_growable_size,
             int(st.get('max_growable_size') or 0) >= p.max_growable_size)
        lvols = lstatus.lvols(cl, lvs)
        want_lv = {names.volume_alias(c, sp, s.id, v.id): v for v in p.volumes}
        have_lv = {a for a in lvols
                   if (names.parse_alias(a) is not None
                       and names.parse_alias(a).lvol.kind == names.LVOL_VOLUME)}
        for a in sorted(set(want_lv) - have_lv):
            out.append('%s: lvol %s missing' % (sp_, a))
        for a in sorted(have_lv - set(want_lv)):
            out.append('%s: lvol %s is not in the record' % (sp_, a))
        used = 0
        for a, v in sorted(want_lv.items()):
            lv = lvols.get(a)
            if lv is None:
                continue
            used += int(lv.get('num_allocated_clusters') or 0)
            _cmp(out, '%s lvol %s' % (sp_, a), 'is_thin_provisioned',
                 lv.get('is_thin_provisioned'), True)
            b = bdevs.get(lv.get('uuid')) or {}
            _cmp(out, '%s lvol %s' % (sp_, a), 'size',
                 int(b.get('num_blocks') or 0) * int(b.get('block_size') or 0),
                 v.size // len(p.slices))
        free = int(st.get('free_clusters') or 0)
        total = int(st.get('total_data_clusters') or 0)
        _cmp(out, sp_, 'clusters used by lvols', used, '<= %d (total - free)' % (total - free),
             used <= total - free)

    for sname, v in sorted(want['stripes'].items()):
        if sname not in bdevs:
            continue
        members = [names.volume_alias(c, sp, x.id, v.id) for x in p.slices]
        for x in lstatus.stripe_problems(sps.get(sname), members, p.stripe_unit, v.size):
            out.append('%s: stripe %s: %s' % (pre, sname, x))

    for gname, (ss, ns) in sorted(want['gates'].items()):
        st = gs.get(gname)
        if st is None:
            continue
        gp = '%s: gate %s' % (pre, gname)
        v = r.volume(p, ns.td)
        transfer = ss.transfer is not None      # read-only, fail_writes
        guuid = names.xfer_gate_uuid(c, sp, ss.id) if transfer else ns.uuid
        _cmp(out, gp, 'uuid', st.get('uuid'), guuid, cn.same_hex(st.get('uuid'), guuid))
        _cmp(out, gp, 'num_blocks', st.get('num_blocks'), v.size // BLOCK)
        _cmp(out, gp, 'block_size', st.get('block_size'), BLOCK)
        base = st.get('base')
        base_name = base.get('name') if isinstance(base, dict) else base
        if primary:
            lease_st = st.get('lease') or {}
            _cmp(out, gp, 'state', st.get('state'), 'active')
            if len(p.slices) > 1:
                sname = names.stripe(c, cnode.id, sp, v.id)
                _cmp(out, gp, 'base', base_name, sname, cn.base_matches(base, sname, None))
            else:
                _cmp(out, gp, 'base', base_name, names.volume_alias(c, sp, p.slices[0].id,
                                                                    v.id),
                     cn.base_matches(base, names.volume_alias(c, sp, p.slices[0].id, v.id),
                                     None))
            _cmp(out, gp, 'mode', (st.get('mode') or {}).get('mode'),
                 'fail_all' if ns.parked else 'fail_writes' if transfer
                 else (cn.gate_mode_of(p.level) or 'pass'))
            if transfer:
                _cmp(out, gp, 'base read_only', (base or {}).get('read_only')
                     if isinstance(base, dict) else None, True)
            _cmp(out, gp, 'lease', (lease_st.get('group'), lease_st.get('term'),
                                    lease_st.get('lost')), (lease, p.term, False))
        else:
            _cmp(out, gp, 'state', st.get('state'), 'no_base')

    lo, hi = names.cntlid_range(ct.slot)
    for ss in p.subsystems:
        sub = subs.get(ss.nqn)
        sp_ = '%s: subsystem %s' % (pre, ss.nqn)
        if sub is None:
            out.append('%s missing' % sp_)
            continue
        _cmp(out, sp_, 'serial_number', sub.get('serial_number'), ss.serial)
        _cmp(out, sp_, 'model_number', sub.get('model_number'), names.MODEL)
        _cmp(out, sp_, 'cntlid', (sub.get('min_cntlid'), sub.get('max_cntlid')), (lo, hi))
        _cmp(out, sp_, 'allow_any_host', sub.get('allow_any_host'), False)
        _cmp(out, sp_, 'hosts', sorted(lstatus.hosts_of(sub)), sorted(ss.hosts))
        nss = {x.get('nsid'): x for x in sub.get('namespaces') or ()}
        _cmp(out, sp_, 'nsids', sorted(nss), sorted(n.idx for n in ss.namespaces))
        for n in ss.namespaces:
            x = nss.get(n.idx)
            if x is None:
                continue
            np_ = '%s nsid %d' % (sp_, n.idx)
            _cmp(out, np_, 'bdev_name', x.get('bdev_name'), names.gate_of(c, cnode.id, sp, ss, n))
            _cmp(out, np_, 'uuid', x.get('uuid'), n.uuid, cn.same_hex(x.get('uuid'), n.uuid))
            _cmp(out, np_, 'nguid', x.get('nguid'), n.nguid,
                 x.get('nguid') is None or cn.same_hex(x.get('nguid'), n.nguid))
            _cmp(out, np_, 'anagrpid', x.get('anagrpid'), n.idx, x.get('anagrpid') in (None, n.idx))
        states = lstatus.ana_states(lstatus.listeners(cl, ss.nqn), cnode.addr, cnode.port)
        if states is None:
            out.append('%s: no listener at %s:%s' % (sp_, cnode.addr, cnode.port))
        else:
            for n in ss.namespaces:
                _cmp(out, sp_, 'ANA group %d' % n.idx, states.get(n.idx),
                     'optimized' if primary and not n.parked else 'inaccessible')

    host_nqn = r.host_nqn(p, ct)
    for cname, lg in sorted(want['ctrlrs'].items()):
        e = ctrls.get(cname)
        if e is None:
            continue
        if not isinstance(lg, model.Leg):
            # a clone's source: the transfer's NQN, this cntlr's host NQN
            kp = '%s: clone source %s' % (pre, cname)
            for x in e.get('ctrlrs') or ():
                trid = x.get('trid') or {}
                _cmp(out, kp, 'subnqn', trid.get('subnqn'), lg.clone['nqn'])
                _cmp(out, kp, 'host', (x.get('host') or {}).get('nqn'), host_nqn,
                     (x.get('host') or {}).get('nqn') in (None, host_nqn))
            continue
        d = r.dn(lg.side.dn)
        kp = '%s: leg controller %s' % (pre, cname)
        for x in e.get('ctrlrs') or ():
            trid = x.get('trid') or {}
            _cmp(out, kp, 'subnqn', trid.get('subnqn'), names.leg_nqn(c, sp, lg.id))
            _cmp(out, kp, 'address', (trid.get('traddr'), str(trid.get('trsvcid'))),
                 (d.addr, str(d.port)))
            _cmp(out, kp, 'host', (x.get('host') or {}).get('nqn'), host_nqn,
                 (x.get('host') or {}).get('nqn') in (None, host_nqn))
        if names.leg_bdev(c, cnode.id, sp, lg.id) not in bdevs:
            out.append('%s: no bdev %s' % (kp, names.leg_bdev(c, cnode.id, sp, lg.id)))
    return out


def _dn_problems(w, p, d):
    r = w.record
    c = r.cluster
    cl = clients(w)(d.name)
    pre = d.name
    out = []
    own = names.dn_store(c, d.id)
    sts = lstatus.lvstores(cl)
    st = sts.get(own)
    if st is None:
        return ['%s: store %s missing' % (pre, own)]
    for n in sorted(sts):
        if n != own:
            out.append('%s: another lvol store %s on the DN' % (pre, n))
    lvols = lstatus.lvols(cl, own)
    bdevs = lstatus.bdevs(cl)
    subs = lstatus.subsystems(cl)
    host = r.fence_host(p)
    for _s, g, lg in r.legs(p):
        if lg.side.dn != d.id:
            continue
        alias = names.side_alias(c, d.id, p.id, lg.side.id)
        lv = lvols.get(alias)
        if lv is None:
            out.append('%s: side %s missing' % (pre, alias))
        else:
            for x in dn.side_problems(lv, bdevs.get(lv.get('uuid')), lg.side.size):
                out.append('%s: side %s: %s' % (pre, alias, x))
        nqn = names.leg_nqn(c, p.id, lg.id)
        sub = subs.get(nqn)
        if not lg.side.provisioned:
            if sub is not None:
                out.append('%s: %s exported before it was provisioned' % (pre, nqn))
            continue
        if sub is None:
            out.append('%s: export %s missing' % (pre, nqn))
            continue
        u, ng = names.dn_ns_identity(c, p.id, lg.id)
        ns_bdevs = (lv.get('uuid'), alias) if lv else ()
        wrap = getattr(w.agents.get(d.name), 'export_bdev', {}).get(alias)
        if wrap:
            ns_bdevs = (wrap,)          # the DN exports a test wrapper over the side
        for x in dn.export_problems(sub, lg.id, ns_bdevs, u, ng):
            out.append('%s: export %s: %s' % (pre, nqn, x))
        _cmp(out, '%s: export %s' % (pre, nqn), 'namespaces',
             len(sub.get('namespaces') or ()), 1)
        _cmp(out, '%s: export %s' % (pre, nqn), 'hosts', dn.hosts_of(sub),
             [host] if host else [])
        if not dn.has_listener(sub, d.addr, d.port):
            out.append('%s: export %s has no listener at %s:%s' % (pre, nqn, d.addr, d.port))
    used = sum(lg.side.size // sz.CLUSTER_SIZE for _p, _s, _g, lg in r.sides_on(d))
    total = int(st.get('total_data_clusters') or 0)
    _cmp(out, '%s: store %s' % (pre, own), 'free_clusters', st.get('free_clusters'),
         total - used)
    return out


def model_problems(w, pool):
    """Every module's status on every node of the pool, read and compared with the record:
    on each cntlr's CN the mirrors, concats, stores and their lvols, stripes (one per
    volume over several slices, on the primary, online with the record's members, unit and
    size), gates (on the primary their base the volume's lvol, or its stripe), subsystems,
    namespaces, listeners and leg controllers the role and level ask for, with their names,
    identities, sizes, terms, leases and states, and nothing else of the pool; on each DN the
    side lvols (thick, sized), exports (identity, one namespace, the fence host only, the
    listener) and the store's free clusters (total - the sides). [] = they agree."""
    r = w.record
    p = r.pool(pool)
    out = []
    for ct in p.cntlrs:
        out.extend(_cn_problems(w, p, ct))
    for d in r.dns_of(p):
        out.extend(_dn_problems(w, p, d))
    return out


def assert_model(w, pool, what=''):
    probs = model_problems(w, pool)
    check(not probs, 'status disagrees with the record%s: %s'
          % ((' (' + what + ')') if what else '', '; '.join(probs[:20])))


def status_snapshot(w):
    """Every status read of every node (evidence for the feature map's Confirm fields)."""
    tc = clients(w)
    out = {}
    for n in all_nodes(w):
        if not w.alive(n):
            continue
        cl = tc(n)
        stores = lstatus.lvstores(cl)
        subs = lstatus.subsystems(cl)
        d = {'bdev_get_bdevs': list(lstatus.bdevs(cl).values()),
             'bdev_lvol_get_lvstores': list(stores.values()),
             'nvmf_get_subsystems': list(subs.values()),
             'bdev_lvol_get_lvols': {lvs: list(lstatus.lvols(cl, lvs).values())
                                     for lvs in stores},
             'nvmf_subsystem_get_listeners': {nqn: lstatus.listeners(cl, nqn) for nqn in subs},
             'nvmf_subsystem_get_controllers': {nqn: lstatus.controllers(cl, nqn)
                                                for nqn in subs}}
        if w.role(n) == 'cn':
            d['dnv_mirror_get'] = list(lstatus.mirrors(cl).values())
            d['dnv_concat_get'] = list(lstatus.concats(cl).values())
            d['dnv_gate_get'] = list(lstatus.gates(cl).values())
            d['bdev_nvme_get_controllers'] = list(lstatus.nvme_controllers(cl).values())
        out[n] = d
    return out


# -- the end of every case ------------------------------------------------------------------------

def finish(w, kh=None, sh=None):
    """The end every case shares: every pool sound, the hosts off, every namespace, volume,
    subsystem and pool deleted, and nothing of the case left on any node, every DN store all
    free."""
    r = w.record
    for p in list(r.pools):
        lstatus.assert_pool_sound(w, p)
        assert_model(w, p, 'at the end')
    hosts_off(kh, sh)
    deletes = {}
    for p in list(r.pools):
        name = p.name
        deletes[name] = delete_pool(w, p)
    lstatus.assert_nothing_left(w)
    w.save_flow(deletes={k: {'cn_s': v.cn_s, 'dn_s': v.dn_s, 'rpcs': v.rpcs}
                         for k, v in deletes.items()})
    return deletes


@contextlib.contextmanager
def all_reads_only(w, nodes=None):
    """Every agent client of nodes (all by default) refuses any method that is not a read."""
    with contextlib.ExitStack() as es:
        for n in (nodes or all_nodes(w)):
            es.enter_context(w.rpc(n).reads_only())
        yield


# -- flow: the DN role ----------------------------------------------------------------------------

PROBE_DN = 0x512            # dn_role: the id of a DN no record names (the 512-byte disk, P-02)
PROBE_DN_NAME = 'dn512'
PROBE_DISK_BYTES = 64 * MiB
PROBE_HEAD_BYTES = 64 * 1024
SWEEP_GRACE_S = 3.0         # dn_role: the DN sweep's grace while its orphans are checked
ORPHAN_SP = 0xfffe          # dn_role's sweep: a pool, a leg and a side no record names
ORPHAN_LEG = 0xfffd
ORPHAN_SIDE = 0xfffc
FOREIGN_SUB = names.LAB_NQN_PREFIX + ':foreign.sweep'
UNDECODED_SUB = names.NQN_PREFIX + ':5:zz'          # in dnv's namespace, decodes to nothing
FOREIGN_LVOL = 'labforeign'


def side_uuids(w, dname):
    """{side lvol name: UUID} of the side lvols in DN dname's store."""
    store = dn.agent(w, dname).store_name
    return {lv['name']: lv['uuid'] for lv in lstatus.lvols(clients(w)(dname), store).values()
            if dn.side_key(lv.get('name')) is not None}


def legs_on(w, pool, dname):
    """The pool's legs whose side is on DN dname."""
    r = w.record
    d = r.dn(dname)
    return [lg for _, _, lg in r.legs(r.pool(pool)) if lg.side.dn == d.id]


def attach_refused(w, dname, nqn, hostnqn):
    """A connect from the host process to leg export nqn on DN dname with host NQN hostnqn
    must be refused and leave no controller of that host on the DN. The refusal's text."""
    d = w.record.dn(dname)
    cl = clients(w)(world.HOST)
    try:
        cl.bdev_nvme_attach_controller(PROBE_CTRLR, d.addr, d.port, nqn, hostnqn=hostnqn)
    except lrpc.RpcError as e:
        text = lrpc.err_text(e)
    else:
        try:
            cl.bdev_nvme_detach_controller(PROBE_CTRLR)
        finally:
            raise TestFail('%s admitted host %s on leg export %s' % (dname, hostnqn, nqn))
    left = [x for x in lstatus.controllers(clients(w)(dname), nqn)
            if x.get('hostnqn') == hostnqn]
    check(not left, '%s: controllers of the refused host %s left on %s: %s'
          % (dname, hostnqn, nqn, left))
    return text


def _check_disk_refusals(w, dname):
    """P-02: a disk of 512-byte blocks is refused before anything is made on it. A DN agent no
    record names (id PROBE_DN, its files in nodes/dn512) on DN process dname: (a) its SyncupDn
    says 512-byte blocks without the disk option blk4k: an error row naming the disk, its file
    and size, no bdev made, no store; (b) an AIO bdev of the disk's name made by hand at
    512-byte blocks (the SyncupDn says 4096): an error row naming it, no store; (c) the SyncupDn
    says 4096-byte blocks under the option blk4k (a drive with a 4096-byte format is the owner's
    to decide): an error row naming the disk, its file and size, no bdev and no adapter made, no
    store; and the file's first bytes as before."""
    r = w.record
    c = r.cluster
    path = w.ensure_image(PROBE_DN_NAME, PROBE_DISK_BYTES)
    head = os.urandom(PROBE_HEAD_BYTES)
    with open(path, 'r+b') as f:
        f.write(head)
        f.flush()
        os.fsync(f.fileno())
    disk = names.disk_bdev(c, PROBE_DN)
    adapter = names.disk_adapter(c, PROBE_DN)
    own = names.dn_store(c, PROBE_DN)
    store = node.DnStore(w.node_dir(PROBE_DN_NAME), c, PROBE_DN, PROBE_DN_NAME)
    tc = clients(w)(dname)
    acl = w.client(dname, actor=lrpc.AGENT)
    base = r.syncup_dn(dname)
    out = {}
    try:
        a = dn.DnAgent(PROBE_DN_NAME, acl, store, grace_s=w.args.grace_s)
        for rev, (case, bs, by_hand, blk4k, needle) in enumerate((
                ('syncup_512', 512, False, False, '512-byte blocks'),
                ('bdev_512', 4096, True, False, '512-byte blocks'),
                ('blk4k_4096', 4096, False, True, '4096-byte blocks')), 1):
            if by_hand:
                tc.bdev_aio_create(disk, path, block_size=512)
            d = {'path': path, 'size': PROBE_DISK_BYTES, 'block_size': bs, 'fallocate': True}
            if blk4k:
                d['blk4k'] = True
            a.syncup(dn=dict(base, dn=names.hex16(PROBE_DN), name=PROBE_DN_NAME, revision=rev,
                             formatted=False, disk=d), sides=[])
            m = w.mark(dname)
            rows = a.converge()
            probs = rows.problems()
            check(len(probs) == 1 and probs[0]['status'] == 'error'
                  and probs[0]['object'] == disk and needle in probs[0]['text']
                  and path in probs[0]['text'] and str(PROBE_DISK_BYTES) in probs[0]['text'],
                  '%s (%s): want one error row naming disk %s (%s), its file and size: %s'
                  % (PROBE_DN_NAME, case, disk, needle, rows_text(rows) or 'every row ok'))
            writes = [rpc_line(x) for x in w.writes_since(dname, m)]
            check(not writes, '%s (%s): the refusal wrote: %s' % (PROBE_DN_NAME, case, writes))
            stores = lstatus.lvstores(tc)
            check(own not in stores and not [n for n, st in stores.items()
                                             if st.get('base_bdev') == disk],
                  '%s (%s): a store on the refused disk: %s' % (PROBE_DN_NAME, case,
                                                               sorted(stores)))
            b = tc.get_bdev(disk)
            if by_hand:
                check(b is not None and b.get('block_size') == 512, '%s (%s): the disk bdev '
                      'made by hand is %s' % (PROBE_DN_NAME, case, b))
                tc.bdev_aio_delete(disk)
            else:
                check(b is None, '%s (%s): the agent made bdev %s' % (PROBE_DN_NAME, case, disk))
            check(tc.get_bdev(adapter) is None, '%s (%s): the agent made the adapter %s'
                  % (PROBE_DN_NAME, case, adapter))
            out[case] = probs[0]['text']
    finally:
        acl.close()
        if tc.get_bdev(disk) is not None:
            tc.bdev_aio_delete(disk)
    with open(path, 'rb') as f:
        check(f.read(PROBE_HEAD_BYTES) == head, 'the 512-byte disk %s: its first %d bytes '
              'changed' % (path, PROBE_HEAD_BYTES))
    log('%s: 512-byte disks without the option blk4k, and the option over 4096-byte blocks, '
        'refused, nothing made: %s', PROBE_DN_NAME, out)
    return out


def _check_dn_admits(w, pool, dname, refused=()):
    """G1: DN dname holds the pool's fence record (its term and primary host, confirmed), every
    leg subsystem of the pool on it admits only that host, and a connect with each host NQN of
    refused is refused. {"hosts": {nqn: hosts}, "refused": {host: text}}."""
    r = w.record
    p = r.pool(pool)
    host = r.fence_host(p)
    rec = dn.agent(w, dname).store.fence(p.id)
    check(rec == {'term': p.term, 'host': host, 'confirmed': True},
          '%s: fence record %s, want term %d, host %s, confirmed' % (dname, rec, p.term, host))
    subs = lstatus.subsystems(clients(w)(dname))
    hosts = {}
    for lg in legs_on(w, p, dname):
        nqn = names.leg_nqn(r.cluster, p.id, lg.id)
        probs = lstatus.dn_host_problems(subs.get(nqn), host)
        check(not probs, '%s: leg %s: %s' % (dname, names.hex16(lg.id), '; '.join(probs)))
        hosts[nqn] = lstatus.hosts_of(subs[nqn])
    check(hosts, '%s holds no leg of pool %s' % (dname, p.name))
    nqn0 = sorted(hosts)[0]
    return {'hosts': hosts, 'refused': {h: attach_refused(w, dname, nqn0, h) for h in refused}}


def _check_no_controllers(w, pool, dname):
    """No controller on any leg subsystem of the pool on DN dname (the primary's process is
    down: nothing old may be left there)."""
    r = w.record
    p = r.pool(pool)
    dcl = clients(w)(dname)
    left = {}
    for lg in legs_on(w, p, dname):
        nqn = names.leg_nqn(r.cluster, p.id, lg.id)
        cs = lstatus.controllers(dcl, nqn)
        if cs:
            left[nqn] = ['%s/%s' % (x.get('hostnqn'), x.get('cntlid')) for x in cs]
    check(not left, '%s: controllers listed with the primary down: %s' % (dname, left))


def _restart_and_check(w, pool, dname, uuids, lose_files, refused=()):
    """P-01's restart part and G1 across a restart, with the primary's process down: kill -9
    DN dname and start it again (with its node files, or with them lost); its converge (from
    the files alone, or, with them lost, only once the worker's syncups come again) brings
    back the same side lvols from the store (no store or lvol made again), admits only the
    stored term's host (others refused) and lists no controller."""
    r = w.record
    p = r.pool(pool)
    m = w.mark(dname)
    out = {'start_s': round(restart_dn(w, dname, lose_files=lose_files), 3)}
    a = dn.agent(w, dname)
    what = '%s: converge after a restart%s' % (dname, ' with its files lost' if lose_files
                                               else '')
    if lose_files:
        rows = a.converge()
        check(rows.summary() == {'missing': 1}, '%s, before any syncup: %s'
              % (what, rows_text(rows) or 'every row ok'))
        writes = [rpc_line(x) for x in w.writes_since(dname, m)]
        check(not writes, '%s, before any syncup, wrote: %s' % (what, writes))
        rows = dn.sync(w, dname)
    else:
        rows = a.converge()
    check_rows(rows, what)
    made = [rpc_line(x) for x in w.writes_since(dname, m)
            if x['method'] in ('bdev_lvol_create', 'bdev_lvol_create_lvstore')]
    check(not made, '%s made again: %s' % (what, made))
    after = side_uuids(w, dname)
    check(after == uuids, '%s: side lvols %s, before the restart %s' % (what, after, uuids))
    out['admits'] = _check_dn_admits(w, p, dname, refused)
    _check_no_controllers(w, p, dname)
    sync_dns(w, what='DN converge after the restart of %s' % dname)
    out['rpcs'] = rpc_sequences(w, {dname: m})
    return out


def _depose_then_resume(w, pool):
    """With the primary's process down: the DNs learn a higher term (the same cntlr
    promoted again; its host NQN is the same in every term) before the primary's fence call.
    Each DN's converge deposes the pool: the record {term, host, confirmed: false} first, every
    host removed, nobody admitted (a connect with that very host NQN is refused). The primary's
    process starts again; its converge's fence resumes the unconfirmed term on every DN (waits
    for the controllers listed then, admits its host), then it attaches, starts the mirrors
    (unclean: token 0 and a resync), loads the store and waits one lease."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    host = r.fence_host(p)
    dns_ = [d.name for d in r.dns_of(p)]
    m = marks(w)
    t0 = time.monotonic()
    t = r.promote(p, pc)
    check(r.fence_host(p) == host, 'a cntlr promoted again got another host NQN')
    sync_dns(w, dns_, what='DN converge (term %d before its fence)' % t)
    deposed = {}
    for dname in dns_:
        rec = dn.agent(w, dname).store.fence(p.id)
        check(rec == {'term': t, 'host': host, 'confirmed': False},
              '%s: fence record %s after the converge of term %d' % (dname, rec, t))
        subs = lstatus.subsystems(clients(w)(dname))
        listed = {nqn: lstatus.hosts_of(subs.get(nqn) or {}) for nqn in
                  (names.leg_nqn(r.cluster, p.id, lg.id) for lg in legs_on(w, p, dname))}
        check(not any(listed.values()), '%s admits %s while term %d is unconfirmed'
              % (dname, listed, t))
        deposed[dname] = sorted(listed)
    refusal = attach_refused(w, dns_[0], deposed[dns_[0]][0], host)
    check(not w.alive(pc), 'set-up: %s runs; the deposition is made with it down' % pc)
    start_s = start_cn_again(w, pc)
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: CN converge (term %d)' % (pc, t))
    sync_cns(w, what='CN converge (term %d)' % t)
    cl = clients(w)(pc)
    for _s, g in r.groups(p):
        common.wait_resync_done(cl, mirror_name(w, p, g, pc), REGION_WAIT_S)  # unclean start
    for dname in dns_:
        rec = dn.agent(w, dname).store.fence(p.id)
        check(rec == {'term': t, 'host': host, 'confirmed': True},
              '%s: fence record %s after the primary\'s fence of term %d' % (dname, rec, t))
    sync_dns(w, dns_, what='DN converge (term %d confirmed)' % t)
    lstatus.assert_pool_sound(w, p)
    return {'term': t, 'deposed': deposed, 'refused': refusal, 'cn_start_s': round(start_s, 3),
            'given': token0_counts(rows), 'rpcs': rpc_sequences(w, m),
            'timeline': [e for e in cn.agent(w, pc).timeline
                         if e['sp'] == names.hex16(p.id) and e['mono'] >= t0]}


def _check_dn_sweep(w, dname, grace_s=SWEEP_GRACE_S):
    """P-80, the DN's part: objects made by hand on DN dname: a leg subsystem of this cluster
    and a side lvol that no side file names (dnv orphans), a subsystem with a foreign NQN, a
    leg subsystem of another cluster, an NQN in dnv's namespace that decodes to nothing, and
    an lvol with a foreign name in the DN's store. A converge leaves the orphans until they
    were first seen more than the grace ago, then deletes them; the others are never touched
    (deleted by hand at the end). The agent's grace is grace_s for the check."""
    r = w.record
    c = r.cluster
    a = dn.agent(w, dname)
    tc = clients(w)(dname)
    own = a.store_name
    orphan_nqn = names.leg_nqn(c, ORPHAN_SP, ORPHAN_LEG)
    orphan_alias = '%s/%s' % (own, names.side_lvol(ORPHAN_SP, ORPHAN_SIDE))
    foreign_alias = '%s/%s' % (own, FOREIGN_LVOL)
    foreign_subs = [FOREIGN_SUB, names.leg_nqn(c ^ 1, ORPHAN_SP, ORPHAN_LEG), UNDECODED_SUB]
    for nqn in [orphan_nqn] + foreign_subs:
        tc.nvmf_create_subsystem(nqn, serial_number='labsweep', allow_any_host=False)
    tc.bdev_lvol_create(names.side_lvol(ORPHAN_SP, ORPHAN_SIDE), 1, lvs_name=own,
                        thin_provision=False)
    tc.bdev_lvol_create(FOREIGN_LVOL, 1, lvs_name=own, thin_provision=False)
    old = a.grace_s
    a.grace_s = grace_s
    out = {'grace_s': grace_s}
    try:
        rows = a.converge()
        pend = sorted(x['object'] for x in rows.problems() if x['status'] == 'pending')
        check(pend == sorted([orphan_nqn, orphan_alias])
              and len(rows.problems()) == len(pend), '%s: the first sweep, want the two '
              'orphans pending: %s' % (dname, rows_text(rows) or 'every row ok'))
        subs = lstatus.subsystems(tc)
        lvs = lstatus.lvols(tc, own)
        check(orphan_nqn in subs and orphan_alias in lvs, '%s: an orphan went before the grace'
              % dname)
        out['first'] = pend
        time.sleep(grace_s + 0.5)
        rows = a.converge()
        check_rows(rows, '%s: the sweep past the grace' % dname)
        subs = lstatus.subsystems(tc)
        lvs = lstatus.lvols(tc, own)
        check(orphan_nqn not in subs and orphan_alias not in lvs, '%s: the orphans outlived '
              'the grace: %s' % (dname, [x for x in (orphan_nqn, orphan_alias)
                                         if x in subs or x in lvs]))
        kept = [n for n in foreign_subs if n in subs] + ([foreign_alias] if foreign_alias in lvs
                                                         else [])
        check(len(kept) == len(foreign_subs) + 1, '%s: the sweep removed objects it cannot '
              'attribute: kept only %s' % (dname, kept))
        out['swept'] = [orphan_nqn, orphan_alias]
        out['kept'] = kept
    finally:
        a.grace_s = old
        subs = lstatus.subsystems(tc)
        for nqn in [orphan_nqn] + foreign_subs:
            if nqn in subs:
                tc.nvmf_delete_subsystem(nqn)
        lvs = lstatus.lvols(tc, own)
        for alias in (orphan_alias, foreign_alias):
            if alias in lvs:
                tc.bdev_lvol_delete(alias)
    return out


def dn_role(w, name=DEFAULT_POOL):
    """The DN role (R1, R3; P-01, P-02, the fence across a DN restart and the depose, P-80's DN
    part): a disk of 512-byte blocks without the disk option blk4k, and the option over a disk
    of 4096-byte blocks, refused before anything is made (_check_disk_refusals); with the
    primary's process down, a DN killed and started again with its node files, and again with
    them lost: the same sides from its store, only the stored term's host admitted, no
    controller left; a higher term reaching the DNs before the primary's fence (depose; the
    primary started again resumes the fence and builds its stack under the new term); the DN
    sweep's grace and what it leaves. The World's DN disks may be of either kind the lane makes:
    images of 4096-byte blocks, or images of 512 under the option blk4k (the blk4k suite's
    lab_dn_role)."""
    start_world(w)
    r = w.record
    out = Result()
    out['disk_refusals'] = _check_disk_refusals(w, w.dn_names()[-1])
    create_pool(w, name)
    p = r.pool(name)
    lstatus.assert_pool_sound(w, p)
    pc = prim_name(w, p)
    dname = r.dns_of(p)[-1].name
    uuids = side_uuids(w, dname)
    check(uuids, '%s holds no side of pool %s' % (dname, name))
    others = [r.host_nqn(p, ct) for ct in r.standbys(p)]
    # The primary's process goes first: a live mirror reads an idle leg every quarter lease
    # and excludes one that stays silent (mirror DESIGN 11.1), and a leg's re-add is not this
    # flow's (the leg-operation cases'). So no mirror runs while a DN is down or deposed; the
    # primary comes back at the new term.
    w.kill(pc)
    cn.agent(w, pc).stop_responders()
    for actor in (lrpc.TEST, lrpc.WORKER):
        clients(w, actor).reset(pc)
    out['restart'] = _restart_and_check(w, p, dname, uuids, False,
                                        refused=others + [names.SPDK_HOST_NQN])
    out['files_lost'] = _restart_and_check(w, p, dname, uuids, True, refused=others)
    out['depose'] = _depose_then_resume(w, p)
    out['sweep'] = _check_dn_sweep(w, r.dns_of(p)[0].name)
    w.save_flow(dn_role=out)
    finish(w)
    return out


# -- flow: pool create and delete -----------------------------------------------------------------

def _check_fresh_sides(w, pool, seeds, stale=None):
    """P-03 / R2: over sides that held their DN's pattern and another array's superblock at a
    higher term (stale: plant_stale_superblocks), each leg's superblock slots hold only this
    array's superblock (or zeros), at the pool's term; a data side's last blocks, never
    allocated, still hold the pattern (the positive control)."""
    r = w.record
    p = r.pool(pool)
    tc = clients(w)
    out = []
    for _s, g, lg in r.legs(p):
        dname, alias = side_of(w, p, lg)
        cl = tc(dname)
        raw = read_side(cl, alias, 0, 2)
        slots = [raw[:BLOCK], raw[BLOCK:]]
        sbs = []
        for i, b in enumerate(slots):
            res = sbdecode.decode_slot(b)
            if res.valid:
                sbs.append(res.sb)
                check(cn.same_hex(res.sb.array_uuid, g.uuid),
                      '%s side %s slot %s: array %s, want %s' % (dname, alias, 'AB'[i],
                                                                 res.sb.array_uuid, g.uuid))
                check(res.sb.term == p.term, '%s side %s slot %s: term %d, want %d'
                      % (dname, alias, 'AB'[i], res.sb.term, p.term))
            else:
                check(b == loads.ZERO_BLOCK, '%s side %s slot %s holds neither a superblock '
                      'of this array nor zeros (%s; pattern decode %d)'
                      % (dname, alias, 'AB'[i], res.reason, loads.pattern_decode(b, i)))
        check(sbs, '%s side %s: no valid superblock slot' % (dname, alias))
        ctrl = None
        if g.kind == model.DATA:
            first = lg.side.size // BLOCK - SIDE_CONTROL_BLOCKS
            tail = read_side(cl, alias, first, SIDE_CONTROL_BLOCKS)
            vals = loads.decode_blocks(tail, first)
            check(all(v == seeds[dname] for v in vals),
                  '%s side %s: its last %d blocks lost the fill (seed %d): %s'
                  % (dname, alias, SIDE_CONTROL_BLOCKS, seeds[dname], sorted(set(vals))))
            ctrl = SIDE_CONTROL_BLOCKS
        close_bdev(cl, alias)
        st = (stale or {}).get(alias)
        out.append({'dn': dname, 'side': alias, 'kind': g.kind,
                    'generations': [sb.generation for sb in sbs], 'control_blocks': ctrl,
                    'stale': None if st is None else dict(st)})
    if stale is not None:
        check(set(stale) == {x['side'] for x in out}, 'stale superblocks planted on %s, the '
              'pool\'s sides are %s' % (sorted(stale), sorted(x['side'] for x in out)))
    return out


def _check_foreign_host_refused(w, pool, kh=None):
    """P-04 / P-45: a connect to a leg export with a host NQN other than the primary cntlr's is
    refused, from the host process (its own NQN) and from the kernel host, and leaves no
    controller on the DN."""
    r = w.record
    p = r.pool(pool)
    _s, _g, lg = r.legs(p)[0]
    d = r.dn(lg.side.dn)
    nqn = names.leg_nqn(r.cluster, p.id, lg.id)
    cl = clients(w)(world.HOST)
    out = {'dn': d.name, 'nqn': nqn}
    try:
        cl.bdev_nvme_attach_controller(PROBE_CTRLR, d.addr, d.port, nqn,
                                       hostnqn=names.SPDK_HOST_NQN)
    except lrpc.RpcError as e:
        out['spdk'] = lrpc.err_text(e)
    else:
        try:
            cl.bdev_nvme_detach_controller(PROBE_CTRLR)
        finally:
            raise TestFail('%s admitted host %s on leg export %s' % (d.name, names.SPDK_HOST_NQN,
                                                                     nqn))
    foreign = [names.SPDK_HOST_NQN]
    if kh is not None:
        res = kh.connect(nqn, d.addr, d.port, expect_fail=True)
        out['kernel'] = res.text()
        foreign.append(kh.nqn)
        if nqn in kh.connected:
            kh.connected.remove(nqn)        # nothing to disconnect at the end
    ctrls = dn.agent(w, d.name).controllers(nqn)
    left = [x for x in ctrls if x.get('hostnqn') in foreign]
    check(not left, '%s: controllers of foreign hosts left on %s: %s' % (d.name, nqn, left))
    log('%s: connects of %s to %s refused: %s', d.name, foreign, nqn, out)
    return out


def _check_standby_bare(w, pool):
    """Nothing of the pool's stack on a standby (no leg controller, mirror, concat, store),
    and no DN admits its cntlr's host."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    out = {}
    for ct in r.standbys(p):
        cnode = r.cn(ct.cn)
        cl = clients(w)(cnode.name)
        objs = []
        for kind, src in (('ctrlrs', lstatus.nvme_controllers(cl)),
                          ('mirrors', lstatus.mirrors(cl)), ('concats', lstatus.concats(cl)),
                          ('stores', lstatus.lvstores(cl))):
            objs += [n for n in src if cn.owner_of(c, cnode.id, kind, n) == p.id]
        check(not objs, '%s (standby) holds stack objects of pool %s: %s' % (cnode.name, p.name,
                                                                            objs))
        host = r.host_nqn(p, ct)
        for d in r.dns_of(p):
            for nqn, sub in dn.agent(w, d.name).leg_subsystems(p.id).items():
                check(host not in dn.hosts_of(sub), '%s admits the standby\'s host %s on %s'
                      % (d.name, host, nqn))
        out[cnode.name] = 'bare'
    return out


def pool_create_delete(w, name=DEFAULT_POOL):
    """A pool made over sides that held a stale pattern and another array's superblock at a
    higher term, checked on every node, then deleted: nothing is left and every DN cluster is
    free again (R1, R2, R3, R4, R6, R11, R12; P-01, P-03, P-04, P-07, P-30, P-31)."""
    start_world(w)
    r = w.record
    stale = {}

    def prefill(w_, p_):
        seeds = fill_sides(w_, p_, head_and_tail_plan)
        stale.update(plant_stale_superblocks(w_, p_))
        return seeds
    res = create_pool(w, name, prefill=prefill)
    p = r.pool(name)
    assert_model(w, p, 'pool created')
    lstatus.assert_pool_sound(w, p)
    kh = kernel_host(w)
    res['fresh_sides'] = _check_fresh_sides(w, p, res.seeds, stale)
    res['foreign_host'] = _check_foreign_host_refused(w, p, kh)
    res['standbys'] = _check_standby_bare(w, p)
    res['store'] = dict(store_state(w, p), ranges=None)
    res['dn_free'] = {d.name: (dn.agent(w, d.name).lvstore() or {}).get('free_clusters')
                      for d in r.dns_of(p)}
    w.dump('status-pool-created.json', status_snapshot(w))
    w.save_flow(pool_create={k: res[k] for k in ('sp', 'term', 'dn_s', 'cn_s', 'rpcs',
                                                 'timeline', 'fresh_sides', 'foreign_host',
                                                 'store', 'dn_free')})
    finish(w, kh)
    return res


# -- flow: volume create and delete ---------------------------------------------------------------

def _check_not_adopted(w, pool, size_mib=16):
    """P-32: a volume whose record says "not made" while an lvol of its name holds data is
    refused by name and nothing is written to it; once the lvol is deleted by hand, the next
    converge makes the volume."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    v = create_volume(w, p, 'p32', size_mib, sync=False)
    slc = p.slices[0]
    lvs = store_name(w, p)
    others = store_names(w, p)[1:]          # the volume's other slices build (P-32)
    alias = names.volume_alias(r.cluster, p.id, slc.id, v.id)
    lname = names.volume_lvol(v.id)
    cl.bdev_lvol_create(lname, size_mib // len(p.slices), lvs_name=lvs, thin_provision=True)
    seed = checker.SEEDS.one()
    checker.write_blocks(cl, alias, 0, 1, seed)
    close_bdev(cl, alias)
    m = w.mark(pc)
    rows = converge_cn(w, pc)
    refused = [x for x in rows.of(alias) if x['status'] == 'error' and 'not adopted' in x['text']]
    check(refused, '%s: an lvol %s holding data was not refused: rows %s'
          % (pc, alias, rows_text(rows.of(alias)) or 'none'))
    touched = [rpc_line(x) for x in w.rpc_log(pc).writes_since(m, lrpc.AGENT)
               if lname in json.dumps(x.get('params'))
               and not any(o in json.dumps(x.get('params')) for o in others)]
    check(not touched, '%s: the converge touched the refused lvol: %s' % (pc, touched))
    sname = stripe_name(w, p, v, pc)
    if sname is not None:
        check(cl.get_bdev(sname) is None, '%s: stripe %s made over a refused lvol' % (pc, sname))
    lv = lstatus.lvols(cl, lvs).get(alias)
    check(lv is not None and int(lv.get('num_allocated_clusters') or 0) >= 1,
          'the refused lvol %s lost its data: %s' % (alias, lv))
    check(not r.volume(p, v.id).created.get(names.hex16(slc.id)),
          'volume p32 is recorded as made')
    cl.bdev_lvol_delete(alias)
    sync_cns(w, what='CN converge (P-32: the lvol deleted by hand)')
    v = r.volume(p, v.id)
    check(all(v.created.values()), 'volume p32 not made after the hand delete: %s' % v.created)
    lv = lstatus.lvols(cl, lvs).get(alias)
    check(lv is not None and lv.get('is_thin_provisioned')
          and int(lv.get('num_allocated_clusters') or 0) == 0,
          'volume p32 was not made empty and thin: %s' % lv)
    aliases = volume_aliases(w, p, v)
    delete_volume(w, p, v.id)
    for i, lvs_i in enumerate(store_names(w, p)):
        check(aliases[i] not in lstatus.lvols(cl, lvs_i), 'volume p32 left %s' % aliases[i])
    if sname is not None:
        check(cl.get_bdev(sname) is None, 'volume p32 left its stripe %s' % sname)
    return {'alias': alias, 'refused': refused[0]['text']}


def _check_renewed_subsystem(w, pool, exp, io, kh, wr):
    """P-50: the same NQN under a new ss id and serial: every cntlr deletes and makes the
    subsystem again, its gates untouched; the host reconnects and reads its block."""
    r = w.record
    p = r.pool(pool)
    old = exp.serial
    m = marks(w, list(w.cn_names()))
    s = r.renew_subsystem(p, exp.ss)
    sync_cns(w, what='CN converge (P-50: new ss id under the same NQN)')
    calls = {}
    for ct in p.cntlrs:
        name = r.cn(ct.cn).name
        sub = clients(w)(name).get_subsystem(exp.nqn)
        check(sub is not None and sub.get('serial_number') == s.serial,
              '%s: subsystem %s serial %s, want %s' % (name, exp.nqn, (sub or {}).get(
                  'serial_number'), s.serial))
        meth = w.rpc_log(name).methods_since(m[name], lrpc.AGENT, writes_only=True)
        calls[name] = meth
        check('nvmf_delete_subsystem' in meth and 'nvmf_create_subsystem' in meth,
              '%s: the subsystem was not made again: %s' % (name, meth))
        gate_calls = [x for x in meth if x in ('dnv_gate_create', 'dnv_gate_delete',
                                               'dnv_gate_suspend', 'dnv_gate_attach')]
        check(not gate_calls, '%s: the gates were touched: %s' % (name, gate_calls))
    if kh is not None:
        kh.wait_ana(exp.nqn, exp.nsid, ana_want(w, p), HOST_WAIT_S)
    got = read_back(io, wr['lba'], 1)
    check(got == [wr['seed']], 'block %d reads %s through the new subsystem, want %d'
          % (wr['lba'], got, wr['seed']))
    return {'old_serial': old, 'new_serial': s.serial, 'calls': calls}


def volume_create_delete(w, name=DEFAULT_POOL, size_mib=64):
    """A subsystem, a thin volume and its namespace on both cntlrs, served to a host; a new
    volume reads zeros whole; an lvol holding data is never adopted; a new ss id under the
    same NQN; then the namespace, volume and subsystem deleted: the store gets its clusters
    back (R13, R16, R18; P-28, P-31, P-32, P-50). Over several slices the volume reads
    zeros through its stripe, the hand-made lvol is in slice 0 (the other slices build, no
    stripe is made over it), and every slice's store gets its clusters back."""
    start_world(w)
    r = w.record
    create_pool(w, name)
    p = r.pool(name)
    st0 = store_states(w, p)
    ss = create_subsystem(w, p)
    assert_model(w, p, 'subsystem created')
    v = create_volume(w, p, 'v1', size_mib)
    assert_model(w, p, 'volume created')
    ns = create_namespace(w, p, ss, v)
    exp = exp_of(w, p, ns)
    assert_model(w, p, 'namespace created')
    lstatus.assert_pool_sound(w, p)
    kh = kernel_host(w)
    sh = None if kh is not None else spdk_host(w)
    io = host_ios(w, exp, kh, sh, os.path.join(w.dir, 'volume.journal'))
    t0 = time.monotonic()
    nz = io.zeros(0, exp.blocks)
    check(nz is None, 'the new volume does not read zeros at block %s' % nz)
    zeros_s = round(time.monotonic() - t0, 3)
    wr = io.write(7, 1)
    check(wr['ok'], 'a write through the %s host failed: %s' % (io.via, wr))
    check(io.read(7, 1) == [wr['seed']], 'block 7 does not read back its write')
    p32 = _check_not_adopted(w, p)
    p50 = _check_renewed_subsystem(w, p, exp, io, kh, wr)
    exp = exp_of(w, p, ns)
    delete_namespace(w, p, ns.id)
    if kh is not None:
        kh.wait_no_head(exp.nqn, exp.nsid)
    else:
        common.wait_until(lambda: sh.client.get_bdev(io.bdev) is None, 30, 0.2,
                          'bdev %s to go from the host process' % io.bdev)
    delete_volume(w, p, v.id)
    st1 = store_states(w, p)
    for i, (a0, a1) in enumerate(zip(st0, st1)):
        check(a1.free == a0.free and a1.used == a0.used,
              'store%s after the volume delete: free %d used %d, before the volume free %d '
              'used %d' % ('' if len(st0) == 1 else ' of slice %d' % i, a1.free, a1.used,
                           a0.free, a0.used))
    hosts_off(kh, sh)
    delete_subsystem(w, p, exp.ss)
    assert_model(w, p, 'subsystem deleted')
    w.save_flow(volume={'size_mib': size_mib, 'zeros_s': zeros_s, 'host': io.via,
                        'p32': p32, 'p50': p50, 'slices': len(p.slices),
                        'store_before': st0[0].free if len(st0) == 1 else [x.free for x in st0],
                        'store_after': st1[0].free if len(st1) == 1 else [x.free for x in st1]})
    finish(w)
    return Result(p32=p32, p50=p50, zeros_s=zeros_s)


# -- flow: host IO --------------------------------------------------------------------------------

def _check_identity(w, pool, kh, exp):
    """P-42, P-43, P-47, P-48: one head with a path per cntlr; the namespace's uuid and nguid;
    each path's serial, model, cntlid in its cntlr's range, ANA state and group; no volatile
    write cache; IO sizes within 4 MiB."""
    r = w.record
    p = r.pool(pool)
    idn = kh.identity(exp.nqn, exp.nsid)
    check(cn.same_hex(idn['uuid'], exp.uuid), 'head uuid %s, want %s' % (idn['uuid'], exp.uuid))
    check(cn.same_hex(idn['nguid'], exp.nguid), 'head nguid %s, want %s' % (idn['nguid'],
                                                                           exp.nguid))
    check(idn['size_bytes'] == exp.size, 'head size %s, want %d' % (idn['size_bytes'], exp.size))
    by_port = {r.cn(ct.cn).port: ct for ct in p.cntlrs}
    check(sorted(x['trsvcid'] for x in idn['paths']) == sorted(by_port),
          'paths through ports %s, want %s' % ([x['trsvcid'] for x in idn['paths']],
                                               sorted(by_port)))
    want_ana = ana_want(w, p)
    for x in idn['paths']:
        ct = by_port[x['trsvcid']]
        lo, hi = names.cntlid_range(ct.slot)
        what = 'path %s (port %s)' % (x['name'], x['trsvcid'])
        check((x['serial'] or '').strip() == exp.serial, '%s: serial %r, want %s'
              % (what, x['serial'], exp.serial))
        check((x['model'] or '').strip() == names.MODEL, '%s: model %r' % (what, x['model']))
        check(isinstance(x['cntlid'], int) and lo <= x['cntlid'] <= hi,
              '%s: cntlid %s outside %d-%d' % (what, x['cntlid'], lo, hi))
        check(lhost.norm_ana(x['ana_state']) == want_ana[x['trsvcid']],
              '%s: ANA %s, want %s' % (what, x['ana_state'], want_ana[x['trsvcid']]))
        check(x['ana_grpid'] in (None, exp.nsid), '%s: ANA group %s, want %d'
              % (what, x['ana_grpid'], exp.nsid))
    for q, what in [(idn['queue'], 'head')] + [(x['queue'], 'path %s' % x['name'])
                                               for x in idn['paths']]:
        check(q.get('write_cache') in (None, 'write through'),
              '%s: write_cache %r, want "write through"' % (what, q.get('write_cache')))
    hq = idn['queue']
    check(int(hq.get('max_sectors_kb') or 0) * 1024 <= lhost.MAX_CMD_BYTES,
          'head max_sectors_kb %s above 4 MiB' % hq.get('max_sectors_kb'))
    check(int(hq.get('optimal_io_size') or 0) <= lhost.MAX_CMD_BYTES,
          'head optimal_io_size %s above 4 MiB' % hq.get('optimal_io_size'))
    return idn


def _cluster_places(w, pool, clusters, slc=0):
    """{store cluster: (mirror, leg LBA of its first block, [(DN, side alias)])} of clusters of
    the store of slice index slc, from the primary's concat layout of that slice and mirror
    status and the record's legs."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    pc = prim_name(w, p)
    cnid = r.cn(pc).id
    cl = clients(w)(pc)
    s = p.slices[slc]
    cst = cl.get_concat(concat_name(w, p, pc, slc))
    check(cst is not None, 'no concat %s' % concat_name(w, p, pc, slc))
    lay = bitmap.concat_layout(cst)
    ms = lstatus.mirrors(cl)
    groups = {names.group_mirror(c, cnid, p.id, g.id): g for g in s.groups()}
    out = {}
    for k in clusters:
        mem = member_of(lay, k, p.cluster_size)
        check(mem is not None, 'store cluster %d is in no concat member' % k)
        g = groups[mem.bdev]
        lba = leg_lba(k, 0, mem, int(ms[mem.bdev]['data_offset']), p.cluster_size, BLOCK)
        out[k] = (mem.bdev, lba, [side_of(w, p, lg) for lg in g.legs])
    return out


def _check_isolation(w, pool, exp, io, seeds):
    """P-29: a write into each of ISOLATION_CLUSTERS never-written volume clusters allocates one
    store cluster (the store's used clusters before and after); the cluster reads zeros and the
    write through the host, and the same on every leg by a raw read of its DN side at the
    cluster's leg offset (concat member, mirror data offset); a prefilled cluster the store
    never allocated still holds its DN's pattern on every leg. Over several slices
    (stripe/design/DESIGN.md 13.4) the writes go to every slice in turn, and each allocates its
    one store cluster in the slice the stripe's map gives (the used clusters of every slice's
    store before and after: the others change not), whose concat and mirror place it on the
    legs; the control is checked per slice."""
    r = w.record
    p = r.pool(pool)
    tc = clients(w)
    pc = prim_name(w, p)
    nsl = len(p.slices)
    lvss = store_names(w, p)
    cpb = p.cluster_size // BLOCK
    first_vc = exp.blocks // cpb * 2 // 3
    vcs = [first_vc + spread_step(nsl) * i for i in range(ISOLATION_CLUSTERS)]
    check(vcs[-1] < exp.blocks // cpb, 'volume too small for the isolation check')
    before = [bitmap.used_clusters(tc(pc), lvs).ranges for lvs in lvss]
    writes = []
    for vc in vcs:
        lba = vc * cpb + ISOLATION_BLOCK
        slc, _m = locate_cluster(p, vc)
        res = io.write(lba, 1)
        check(res['ok'], 'isolation write at %d failed: %s' % (lba, res))
        after = [bitmap.used_clusters(tc(pc), lvs).ranges for lvs in lvss]
        new = [new_clusters(b, a) for b, a in zip(before, after)]
        if nsl == 1:
            check(len(new[0]) == 1, 'a write into volume cluster %d allocated store clusters '
                  '%s, want one' % (vc, new[0]))
        else:
            want = [1 if i == slc else 0 for i in range(nsl)]
            check([len(x) for x in new] == want, 'a write into volume cluster %d (slice %d by '
                  'the stripe\'s map) allocated store clusters %s by slice, want one in slice '
                  '%d' % (vc, slc, new, slc))
        writes.append({'vol_cluster': vc, 'lba': lba, 'seed': res['seed'], 'cluster': new[slc][0],
                       'slice': slc})
        before = after
    places = {}
    for i in range(nsl):
        places[i] = _cluster_places(w, p, [x['cluster'] for x in writes if x['slice'] == i], i)
    touched = set()
    for x in writes:
        vals = io.read(x['vol_cluster'] * cpb, cpb)
        want = [0] * cpb
        want[ISOLATION_BLOCK] = x['seed']
        bad = [i for i in range(cpb) if vals[i] != want[i]]
        check(not bad, 'volume cluster %d through the host: blocks %s differ (got %s)'
              % (x['vol_cluster'], bad[:8], [vals[i] for i in bad[:8]]))
        mname, lba0, legs = places[x['slice']][x['cluster']]
        x['mirror'], x['leg_lba'] = mname, lba0
        for dname, alias in legs:
            raw = read_side(tc(dname), alias, lba0, RAW_MAX)
            touched.add((dname, alias))
            for i in range(RAW_MAX):
                b = raw[i * BLOCK:(i + 1) * BLOCK]
                if i == ISOLATION_BLOCK:
                    v = loads.pattern_decode(b, x['lba'])
                    check(v == x['seed'], '%s side %s leg LBA %d: decodes %d, want the write\'s '
                          'seed %d' % (dname, alias, lba0 + i, v, x['seed']))
                else:
                    check(b == loads.ZERO_BLOCK, '%s side %s leg LBA %d (store cluster %d): not '
                          'zero (decode %d)' % (dname, alias, lba0 + i, x['cluster'],
                                                loads.pattern_decode(b, lba0 + i)))
    # the positive control: the last prefilled cluster of d0 the store has not allocated (of
    # every slice's d0 over several)
    md_clusters = p.md_size // p.cluster_size
    ctrls = []
    for i, lvs in enumerate(lvss):
        used = bitmap.clusters_of(bitmap.used_clusters(tc(pc), lvs).ranges)
        ctrl = [k for k in range(md_clusters, md_clusters + PREFILL_CLUSTERS) if k not in used]
        check(ctrl, 'every prefilled cluster was allocated%s: no control left'
              % ('' if nsl == 1 else ' in slice %d' % i))
        k = ctrl[-1]
        mname, lba0, legs = _cluster_places(w, p, [k], i)[k]
        for dname, alias in legs:
            raw = read_side(tc(dname), alias, lba0, 1)
            touched.add((dname, alias))
            v = loads.pattern_decode(raw, lba0)
            check(v == seeds[dname], '%s side %s: never-allocated store cluster %d decodes %d, '
                  'want the DN\'s fill seed %d' % (dname, alias, k, v, seeds[dname]))
        ctrls.append(k)
    for dname, alias in sorted(touched):
        close_bdev(tc(dname), alias)
    if nsl == 1:
        return {'writes': writes, 'control_cluster': ctrls[0]}
    return {'writes': writes, 'control_clusters': ctrls}


def host_io(w, name=DEFAULT_POOL, size_mib=192):
    """Host IO through the full stack: the kernel host's identity and paths; isolation of
    never-written clusters with a raw read of every leg on its DN; a journaled load through the
    kernel host and one through the host process, both verified; a 4 MiB O_DIRECT write and
    read; Write Zeroes passed down as a command (R4, R6, R13, R16, R34; P-29, P-36, P-42 to
    P-44, P-47, P-48)."""
    start_world(w)
    r = w.record
    res = create_pool(w, name, prefill=lambda w_, p: fill_sides(
        w_, p, data_head_plan(PREFILL_CLUSTERS)))
    p = r.pool(name)
    pc = prim_name(w, p)
    exp = export_volume(w, p, 'v1', size_mib)
    kh = kernel_host(w)
    sh = spdk_host(w)
    attach_spdk(w, sh, exp)
    out = Result(seeds=res.seeds, host='kernel' if kh is not None else 'spdk')
    if kh is not None:
        connect_kernel(w, kh, exp)
        out['identity'] = _check_identity(w, p, kh, exp)
    io = HostIo(exp, kh=kh, sh=sh, journal=os.path.join(w.dir, 'single.journal'))
    out['isolation'] = _check_isolation(w, p, exp, io, res.seeds)

    # one 4 MiB command each way (P-47)
    big_lba = 32 * MiB // BLOCK + 1024
    wr = io.write(big_lba, 1024)
    check(wr['ok'], '4 MiB write failed: %s' % wr)
    vals = io.read(big_lba, 1024)
    check(all(v == wr['seed'] for v in vals), '4 MiB read back: %s' % sorted(set(vals))[:8])
    out['big_io_ms'] = wr.get('ms')

    # journaled loads: the kernel host on [0, 32 MiB), the host process on [64, 128 MiB)
    kload = None
    if kh is not None:
        kload = loads.KernelLoad.for_world(w, kh, exp.nqn, exp.nsid, name='kload', offset=0,
                                           num=32 * MiB // BLOCK, assume_zero=True)
    sload = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='sload',
                                     offset=64 * MiB // BLOCK, num=64 * MiB // BLOCK,
                                     assume_zero=True)
    if kload is not None:
        kload.start()
    sload.start()
    loads.wait_progress(sload, 100)
    if kload is not None:
        loads.wait_progress(kload, 100)
    time.sleep(max(0.0, float(w.args.load_seconds)))
    sst = sload.stop()
    sload.assert_clean()
    out['sload'] = {k: sst.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms')}
    if kload is not None:
        kst = kload.stop()
        kload.assert_clean()
        out['kload'] = {k: kst.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms',
                                               'max_write_ms')}
    sload.verify(record=True)
    if kload is not None:
        kload.verify(record=False)
        vc = w.client(world.HOST, actor=lrpc.TEST, timeout=loads.SPDK_VERIFY_TIMEOUT)
        try:
            kload.verify_spdk(vc, exp.spdk_bdev)
        finally:
            vc.close()

    # Write Zeroes (P-36): a 4 MiB range of the loaded area, zeroed by the host
    agent = cn.agent(w, pc)
    data_m = [mirror_name(w, p, g, pc) for x in p.slices for g in x.data_groups]
    wz_lba, wz_n = (4 * MiB // BLOCK, 4 * MiB // BLOCK)
    zio = HostIo(exp, kh=kh, sh=sh, journal=(kload.journal if kload is not None
                                             else sload.journal))
    c0 = agent.io_counters(p.id)['mirrors']
    zr = zio.discard(wz_lba if kload is not None else 64 * MiB // BLOCK + wz_lba, wz_n,
                     zeroout=True)
    check(zr['ok'], 'Write Zeroes failed: %s' % zr)
    c1 = agent.io_counters(p.id)['mirrors']
    wz = counter_delta(c0, c1, 'write_zeroes', data_m)
    wr_ = counter_delta(c0, c1, 'writes', data_m)
    zq = (out.get('identity') or {}).get('queue', {}).get('write_zeroes_max_bytes')
    check(wz > 0, 'Write Zeroes did not reach the data mirrors as a command (write_zeroes +%d, '
          'writes +%d; the head\'s write_zeroes_max_bytes %s)' % (wz, wr_, zq))
    check(wr_ == 0, 'Write Zeroes became %d writes at the data mirrors' % wr_)
    nz = zio.zeros(zr['lba'], wz_n)
    check(nz is None, 'the zeroed range reads non-zero at block %s' % nz)
    if kload is not None:
        kload.verify(record=False)
    else:
        sload.verify(record=True)
    out['write_zeroes'] = {'mirror_write_zeroes': wz, 'mirror_writes': wr_,
                           'write_zeroes_max_bytes': zq, 'via': zr.get('via')}
    out['counters'] = agent.io_counters(p.id)
    w.save_flow(host_io={k: v for k, v in out.items() if k != 'identity'},
                identity=out.get('identity'))
    finish(w, kh, sh)
    return out


# -- flow: growth ---------------------------------------------------------------------------------

def growth(w, name=DEFAULT_POOL):
    """Growth under a journaled load: the slice's data mirror is filled, a load in the host
    process runs on its clusters, a data mirror is appended and the store grown; a second load
    (through the kernel host) then allocates clusters only the new mirror can hold, which gets
    the writes without a first sync (R19; P-38). Over several slices (stripe/design/DESIGN.md
    13.4) slice 0 is the one filled (one block into each volume cluster the stripe's
    map puts on it) and grown, the loads run over every slice, the new clusters of slice 0 land
    on its new mirror, and the other slices do not change (their concat, store size and data
    groups as before)."""
    start_world(w)
    r = w.record
    create_pool(w, name)
    p = r.pool(name)
    nsl = len(p.slices)
    pc = prim_name(w, p)
    agent = cn.agent(w, pc)
    cpb = p.cluster_size // BLOCK
    d_clusters = p.data_size // p.cluster_size
    exp = export_volume(w, p, 'v1', 2 * nsl * p.data_size // MiB)
    kh = kernel_host(w)
    sh = spdk_host(w)
    attach_spdk(w, sh, exp)
    if kh is not None:
        connect_kernel(w, kh, exp)
    io = HostIo(exp, sh=sh)
    st0 = store_state(w, p)
    others0 = other_slices(w, p, 0)
    t0 = time.monotonic()
    for vc in slice_clusters(p, 0, st0.free):
        res = io.write(vc * cpb, 1)
        check(res['ok'], 'filling write at volume cluster %d failed: %s' % (vc, res))
    st1 = store_state(w, p)
    check(st1.free == 0, 'store still has %d free clusters after the fill' % st1.free)
    fill_s = round(time.monotonic() - t0, 3)
    # load A over [0, 64 clusters) of every slice: slice 0's are the fill's, allocated
    a_num = min(64, st0.free) * cpb * nsl
    load_a = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='grow_a', offset=0,
                                      num=a_num)
    load_a.start()
    loads.wait_progress(load_a, 100)
    g = grow_slice(w, p)
    loads.wait_progress(load_a, 100)
    new_m = g.mirror
    c0 = agent.io_counters(p.id)['mirrors']
    # load B from member cluster d_clusters of every slice, past slice 0's fill
    b_off = d_clusters * cpb * nsl
    b_num = min(64, d_clusters) * cpb * nsl
    if kh is not None:
        load_b = loads.KernelLoad.for_world(w, kh, exp.nqn, exp.nsid, name='grow_b',
                                            offset=b_off, num=b_num, assume_zero=True)
    else:
        load_b = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='grow_b',
                                          offset=b_off, num=b_num, assume_zero=True)
    load_b.start()
    loads.wait_progress(load_b, 100)
    time.sleep(max(0.0, float(w.args.load_seconds)))
    sa = load_a.stop()
    sb = load_b.stop()
    load_a.assert_clean()
    load_b.assert_clean()
    load_a.verify(record=True)
    if kh is not None:
        load_b.verify(record=False)
    else:
        load_b.verify(record=True)
    c1 = agent.io_counters(p.id)['mirrors']
    st = clients(w)(pc).get_mirror(new_m)
    check(st is not None, 'no mirror %s' % new_m)
    check(not (st.get('resync') or {}).get('active'), 'the new mirror resyncs: %s'
          % st.get('resync'))
    check(int((st.get('counters') or {}).get('copied_regions') or 0) == 0,
          'the new mirror copied regions: %s' % (st.get('counters') or {}).get('copied_regions'))
    new_writes = counter_delta(c0, c1, 'writes', [new_m])
    check(new_writes > 0, 'load B wrote nothing to the new mirror %s' % new_m)
    st2 = store_state(w, p)
    lay = bitmap.concat_layout(clients(w)(pc).get_concat(concat_name(w, p, pc)))
    newm = next(x for x in lay if x.bdev == new_m)
    on_new = bitmap.member_regions(st2.ranges, newm.offset, newm.size, p.cluster_size,
                                   p.region_size)
    check(on_new, 'F3 lists no used cluster in the new mirror\'s range')
    others1 = other_slices(w, p, 0)
    check(others1 == others0, 'the growth of slice 0 changed the other slices: %s, before %s'
          % (others1, others0))
    out = Result(fill_s=fill_s, growth={k: g[k] for k in ('mirror', 'total_data_clusters', 'dn_s',
                                                          'cn_s', 'rpcs')},
                 load_a={k: sa.get(k) for k in ('ios', 'writes', 'max_pause_ms')},
                 load_b={k: sb.get(k) for k in ('ios', 'writes', 'max_pause_ms')},
                 load_b_host='kernel' if kh is not None else 'spdk',
                 new_mirror_writes=new_writes, new_mirror_regions=len(on_new),
                 store={'free': st2.free, 'total': st2.total, 'used': st2.used})
    if nsl > 1:
        out['other_slices'] = others1
    w.save_flow(growth=out)
    finish(w, kh, sh)
    return out


def other_slices(w, pool, slc):
    """{slice index: (data groups, concat members, store total_data_clusters)} of the pool's
    slices other than slc on the primary (empty at one slice): what a growth of slc leaves."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    out = {}
    for i, x in enumerate(p.slices):
        if i == slc:
            continue
        lay = bitmap.concat_layout(cl.get_concat(concat_name(w, p, pc, i)))
        st = cl.get_lvstore(store_name(w, p, i)) or {}
        out[i] = (len(x.data_groups), [(m.bdev, m.offset, m.size) for m in lay],
                  int(st.get('total_data_clusters') or 0))
    return out


# -- flow: data bitmaps ---------------------------------------------------------------------------

def _check_exact(w, pool, written, slc=0):
    """(a) The store's used clusters (F3 in the checks' texts) = the metadata clusters + every
    lvol's allocated clusters; each volume's allocated clusters (F4) = its written clusters;
    the regions of the data mirror holding a used cluster, by the lab's map and by brute
    force, agree. written: {alias: set of the lvol's clusters} (the volume's clusters at one
    slice); slc: the slice index whose store, lvols and concat are checked (each slice in
    turn, its sets predicted by the stripe's map)."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    lvs = store_name(w, p, slc)
    f3 = bitmap.used_clusters(cl, lvs)
    lvols = lstatus.lvols(cl, lvs)
    md_clusters = p.md_size // p.cluster_size
    alloc = sum(int(lv.get('num_allocated_clusters') or 0) for lv in lvols.values())
    check(f3.used_clusters == md_clusters + alloc,
          'F3 used_clusters %d, want %d metadata + %d allocated' % (f3.used_clusters, md_clusters,
                                                                   alloc))
    check(bitmap.cluster_count(f3.ranges) == f3.used_clusters,
          'F3 ranges count %d clusters, used_clusters says %d'
          % (bitmap.cluster_count(f3.ranges), f3.used_clusters))
    check(set(range(md_clusters)) <= bitmap.clusters_of(f3.ranges),
          'F3 does not list every metadata cluster')
    f4 = {}
    for alias, vcs in written.items():
        a = bitmap.allocated_clusters(cl, alias)
        check(bitmap.clusters_of(a.ranges) == set(vcs),
              'F4 of %s lists %s, written %s' % (alias, sorted(bitmap.clusters_of(a.ranges)),
                                                 sorted(vcs)))
        f4[alias] = a.ranges
    lay = bitmap.concat_layout(cl.get_concat(concat_name(w, p, pc, slc)))
    regions = {}
    for mem in lay[1:]:
        fast = bitmap.member_regions(f3.ranges, mem.offset, mem.size, p.cluster_size,
                                     p.region_size)
        slow = bitmap.member_regions_brute(f3.ranges, mem.offset, mem.size, p.cluster_size,
                                           p.region_size)
        check(fast == slow, '%s: regions %s by the map, %s by brute force' % (mem.bdev,
                                                                           sorted(fast),
                                                                           sorted(slow)))
        regions[mem.bdev] = fast
    data_clusters = bitmap.clusters_of(f3.ranges) - set(range(md_clusters))
    check(len(data_clusters) == alloc, 'F3 lists %d data clusters, the lvols %d'
          % (len(data_clusters), alloc))
    check(any(regions.values()), 'no data region holds a used cluster')
    return f3, regions, f4


def _prefill_leg(w, pool, leg):
    """The new leg's side: dnvtest's pattern in the first 16 blocks of every region of the data
    area, and in the superblock slots; its seed."""
    r = w.record
    p = r.pool(pool)
    g = next(g for _s, g, x in r.legs(p) if x.id == leg.id)
    off = sz.mirror_data_offset(sz.mirror_region_count(g.data_size, p.region_size)) // BLOCK
    rb = p.region_size // BLOCK

    def plan(_g, _lg):
        return [(0, 2)] + [(off + k * rb, RAW_MAX)
                           for k in range(g.data_size // p.region_size)]
    return fill_sides(w, p, plan, legs={leg.id})


def data_bitmap(w, name=DEFAULT_POOL):
    """Data bitmaps (step 6 of a slice's bring-up): the used and allocated clusters exact for a
    known set of written clusters; after a mirror start (a kill -9 of the primary's process and its
    takeover under a new term) the token-0 bitmap of each mirror marks exactly the regions with
    used clusters; a new leg's request is answered with the mirror's token, the copy takes
    exactly those regions, and a region outside them keeps the new side's old content; the
    takeover opens the made objects and makes none again (R6, R27; P-40, P-32). Over several
    slices each slice's store, lvols and mirrors are checked in turn, against the sets the
    stripe's map predicts for that slice, and every slice's mirrors get their token 0. In part
    (c) the agent adds the leg (role joining), and the legs are compared byte-exact
    (oracle.compare_legs) over the bitmap's regions and the used clusters, with a control
    region (checker.assert_legs_equal decodes dnvtest patterns, which lvol data is not)."""
    start_world(w)
    r = w.record
    dns_ = list(w.dn_names())
    check(len(dns_) >= 3, 'data_bitmap needs three DNs')
    create_pool(w, name, legs=2, dns=dns_[:2])
    p = r.pool(name)
    pc = prim_name(w, p)
    cpb = p.cluster_size // BLOCK
    e1 = export_volume(w, p, 'v1', 64)
    e2 = export_volume(w, p, 'v2', 64)
    kh = kernel_host(w)
    sh = None if kh is not None else spdk_host(w)
    io1 = host_ios(w, e1, kh, sh)
    io2 = host_ios(w, e2, kh, sh)
    written = {e1.alias: {0, 3, 17, 40, 41, 63}, e2.alias: {1, 2, 30}}
    blocks = {}
    for e, io in ((e1, io1), (e2, io2)):
        for vc in sorted(written[e.alias]):
            res = io.write(vc * cpb + 9, 1)
            check(res['ok'], 'write into %s cluster %d failed: %s' % (e.volume, vc, res))
            blocks[(e.alias, vc)] = res['seed']
    if len(p.slices) == 1:
        f3, regions, f4 = _check_exact(w, p, written)
        out = Result(f3={'used': f3.used_clusters, 'ranges': f3.ranges, 'pages': f3.pages},
                     regions={k: sorted(v) for k, v in regions.items()},
                     f4={k: v for k, v in f4.items()})
    else:
        # per slice, the lvols' clusters the stripe's map gives (stripe DESIGN 13.4)
        regions, per = {}, []
        for i in range(len(p.slices)):
            wi = {e.aliases[i]: by_slice(p, written[e.alias])[i] for e in (e1, e2)}
            f3, reg, f4 = _check_exact(w, p, wi, i)
            regions.update(reg)
            per.append({'f3': {'used': f3.used_clusters, 'ranges': f3.ranges,
                               'pages': f3.pages},
                        'regions': {k: sorted(v) for k, v in reg.items()},
                        'f4': {k: v for k, v in f4.items()},
                        'written': {k: sorted(v) for k, v in wi.items()}})
        out = Result(slices=per)

    # (b) token 0 after a mirror start: the primary's process killed, restarted, promoted
    m = marks(w)
    t_kill = time.monotonic()
    restart_s = restart_cn(w, pc)
    term = r.promote(p, pc)
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: CN converge after the restart (term %d)' % (pc, term))
    sync_cns(w, what='CN converge after the restart')
    sync_dns(w, what='DN converge after the restart')
    given = token0_counts(rows)
    cl = clients(w)(pc)
    ms = lstatus.mirrors(cl)
    want_given = {mirror_name(w, p, x.md_group, pc): sz.mirror_region_count(p.md_size,
                                                                           p.region_size)
                  for x in p.slices}
    want_given.update({b: len(v) for b, v in regions.items()})
    check(set(given) == set(want_given), 'token-0 bitmaps given to %s, want %s'
          % (sorted(given), sorted(want_given)))
    for mname, n in want_given.items():
        check(given[mname][0] == n, '%s: token 0 marked %d regions, want %d (the regions with '
              'used clusters)' % (mname, given[mname][0], n))
        st = ms.get(mname) or {}
        db = st.get('data_bitmap') or {}
        check(db.get('given'), '%s: data_bitmap.given %s after token 0' % (mname, db))
        rs = st.get('resync') or {}
        check(not rs.get('active') or int(rs.get('unverified') or 0) <= n,
              '%s: resync unverified %s above the %d regions given' % (mname,
                                                                     rs.get('unverified'), n))
    for mname in want_given:
        common.wait_resync_done(cl, mname, REGION_WAIT_S)
    for (alias, vc), seed in sorted(blocks.items()):
        got = read_back(io1 if alias == e1.alias else io2, vc * cpb + 9, 1)
        check(got == [seed], '%s cluster %d reads %s after the restart, want %d'
              % (alias, vc, got, seed))
    # P-32: volumes recorded as made are opened by the load, never made again
    made_again = [rpc_line(x) for x in w.rpc_log(pc).writes_since(m[pc], lrpc.AGENT)
                  if x['method'] in ('bdev_lvol_create', 'bdev_lvol_create_lvstore',
                                     'dnv_mirror_create')]
    check(not made_again, '%s: the takeover made objects again: %s' % (pc, made_again))
    out['restart'] = {'term': term, 'restart_s': round(restart_s, 3),
                      'takeover_s': round(time.monotonic() - t_kill, 3), 'given': given,
                      'timeline': [e for e in cn.agent(w, pc).timeline
                                   if e['sp'] == names.hex16(p.id) and e['mono'] >= t_kill],
                      'rpcs': rpc_sequences(w, m)}

    # (c) a request: a third leg on the last DN, added to the data mirror by the agent and
    # compared byte-exact (flows_m6.data_bitmap_add_leg)
    from . import flows_m6
    g0 = p.slices[0].data_groups[0]
    out['add_leg'] = flows_m6.data_bitmap_add_leg(w, p, g0, dns_[2])
    out['host'] = io1.via
    w.save_flow(data_bitmap=out)
    finish(w, kh, sh)
    return out


# -- flow: discard --------------------------------------------------------------------------------

def _lvol_clusters(cl, alias):
    return bitmap.clusters_of(bitmap.allocated_clusters(cl, alias).ranges)


def _volume_clusters(w, pool, volume):
    """The allocated clusters of the volume's lvol in each slice, in slice order."""
    cl = clients(w)(prim_name(w, pool))
    return [_lvol_clusters(cl, a) for a in volume_aliases(w, pool, volume)]


def _check_fstrim(w, pool, kh, size_mib=128, file_mib=16):
    """P-34: mkfs.ext4 on a fresh volume, a file written and removed, fstrim: the volume's
    allocated clusters (summed over its slices' lvols) drop by about the file's whole
    clusters."""
    r = w.record
    p = r.pool(pool)
    exp = export_volume(w, p, 'fs', size_mib)

    def alloc():
        return sum(len(x) for x in _volume_clusters(w, p, exp.td))
    dev = connect_kernel(w, kh, exp)
    lhost.mkfs_ext4(dev, log_file=kh.log_file)
    a0 = alloc()
    mnt = os.path.join(w.dir, 'mnt-fs')
    lhost.mount(dev, mnt, log_file=kh.log_file)
    state = {'mounted': True}

    def umount():
        if state['mounted']:
            lhost.umount(mnt, log_file=kh.log_file, check=False)
            state['mounted'] = False
    w.on_close(umount, 'umount %s' % mnt)
    try:
        path = os.path.join(mnt, 'data.bin')
        chunk = os.urandom(MiB)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
        try:
            for _ in range(file_mib):
                os.write(fd, chunk)
            os.fsync(fd)
        finally:
            os.close(fd)
        os.sync()
        a1 = alloc()
        os.remove(path)
        os.sync()
        trimmed = lhost.fstrim(mnt, log_file=kh.log_file)
        a2 = alloc()
    finally:
        umount()
    check(a1 - a0 >= file_mib, 'a %d MiB file allocated only %d clusters' % (file_mib, a1 - a0))
    check(a1 - a2 >= file_mib - 2, 'fstrim freed %d clusters of a %d MiB file' % (a1 - a2,
                                                                                 file_mib))
    return exp, {'after_mkfs': a0, 'with_file': a1, 'after_fstrim': a2, 'trimmed': trimmed}


def discard_plan(n):
    """discard's writes and discards over n slices (unit and cluster 1 MiB): (written volume
    clusters, [(what, offset, length) in bytes]). One slice: 8 fresh clusters, an aligned
    4 MiB, a 512 KiB inside a cluster. Several (P-34, stripe/design/DESIGN.md 13.4): four
    clusters in every slice, then an aligned discard of n x 1 MiB (one cluster per slice), one
    unit short of a row (n - 1 MiB: every slice but the last), an aligned 1 MiB (one cluster on
    one slice), a 512 KiB inside a cluster (nothing)."""
    if n == 1:
        return list(range(8)), [('aligned 4 MiB', 0, 4 * MiB),
                                ('512 KiB', 4 * MiB + 256 * 1024, 512 * 1024)]
    return list(range(4 * n)), [('aligned %d x 1 MiB' % n, 0, n * MiB),
                                ('one unit short', n * MiB, (n - 1) * MiB),
                                ('aligned 1 MiB', 2 * n * MiB, MiB),
                                ('512 KiB', 3 * n * MiB + 256 * 1024, 512 * 1024)]


def discard_expect(p, written, discards):
    """[(what, {slice index: set of member clusters freed}, {slice index: allocated clusters
    left})] of discard_plan's discards in turn, by the stripe's map (discard_frees)."""
    have = by_slice(p, written)
    out = []
    for what, off, length in discards:
        freed = {i: discard_frees(p, off, length)[i] & have[i] for i in have}
        have = {i: have[i] - freed[i] for i in have}
        out.append((what, freed, {i: set(v) for i, v in have.items()}))
    return out


def discard(w, name=DEFAULT_POOL, size_mib=128):
    """Host discards free whole clusters: 8 fresh clusters written, an aligned 4 MiB discard
    frees 4 (the used and allocated clusters and the store's free count), a 512 KiB one none;
    the journal verifies; mkfs.ext4, a file, fstrim; a deleted volume holding 64 MiB gives its
    clusters back. The unmap counters of mirrors, concat and legs are recorded (R34; P-31, P-33,
    P-34). Over several slices (P-34) the writes put four clusters in every slice and the
    discards are discard_plan's: each frees what the stripe's map gives in each slice (the used
    and allocated clusters and the free count of every slice's store)."""
    start_world(w)
    r = w.record
    create_pool(w, name)
    p = r.pool(name)
    nsl = len(p.slices)
    pc = prim_name(w, p)
    agent = cn.agent(w, pc)
    cpb = p.cluster_size // BLOCK
    kh = kernel_host(w)
    sh = None if kh is not None else spdk_host(w)
    exp = export_volume(w, p, 'v1', size_mib)
    journal = os.path.join(w.dir, 'discard.journal')
    io = host_ios(w, exp, kh, sh, journal)
    written, plan = discard_plan(nsl)
    steps = discard_expect(p, written, plan)
    base = store_states(w, p)
    seeds = {}
    for k in written:
        res = io.write(k * cpb, 1)
        check(res['ok'], 'write into cluster %d failed: %s' % (k, res))
        seeds[k] = res['seed']
    per = by_slice(p, written)

    def sl(i):
        return '' if nsl == 1 else ' (slice %d)' % i
    s1 = store_states(w, p)
    for i in range(nsl):
        n = len(per[i])
        check(s1[i].used == base[i].used + n and s1[i].free == base[i].free - n,
              '%d fresh clusters%s: F3 used %d -> %d, free %d -> %d'
              % (n, sl(i), base[i].used, s1[i].used, base[i].free, s1[i].free))
    f4 = _volume_clusters(w, p, exp.td)
    for i in range(nsl):
        check(f4[i] == per[i], 'F4 of v1%s: %s, want %s' % (sl(i), sorted(f4[i]),
                                                          sorted(per[i])))
    k0 = agent.io_counters(p.id)
    states = [s1]
    results = []
    for (what, off, length), (_w, freed, left) in zip(plan, steps):
        d = io.discard(off // BLOCK, length // BLOCK)
        check(d['ok'], 'the %s discard failed: %s' % (what, d))
        before, now = states[-1], store_states(w, p)
        f4 = _volume_clusters(w, p, exp.td)
        for i in range(nsl):
            n = len(freed[i])
            check(now[i].used == before[i].used - n and now[i].free == before[i].free + n,
                  'a %s discard%s: F3 used %d -> %d, free %d -> %d (want %d clusters freed)'
                  % (what, sl(i), before[i].used, now[i].used, before[i].free, now[i].free, n))
            check(f4[i] == left[i], 'F4 of v1 after the %s discard%s: %s, want %s'
                  % (what, sl(i), sorted(f4[i]), sorted(left[i])))
        states.append(now)
        results.append(d)
    k1 = agent.io_counters(p.id)
    if kh is not None:
        vres = loads.verify_device(io.dev, 0, len(written) * cpb, journal)
    else:
        vc = w.client(world.HOST, actor=lrpc.TEST, timeout=loads.SPDK_VERIFY_TIMEOUT)
        try:
            vres = loads.verify_spdk(vc, io.bdev, 0, len(written) * cpb, journal)
        finally:
            vc.close()
    loads.assert_verify_clean(vres)

    def used_free(st):
        if nsl == 1:
            return {'used': st[0].used, 'free': st[0].free}
        return {'used': [x.used for x in st], 'free': [x.free for x in st]}
    if nsl == 1:
        out = Result(host=io.via, base=used_free(base), after_write=used_free(s1),
                     after_4mib=used_free(states[1]), after_512kib=used_free(states[2]),
                     discards=[{k: d.get(k) for k in ('via', 'ok', 'ms')} for d in results],
                     unmap_counters={'before': k0, 'after': k1})
    else:
        out = Result(host=io.via, base=used_free(base), after_write=used_free(s1),
                     discards=[dict({k: d.get(k) for k in ('via', 'ok', 'ms')}, what=x[0],
                                    offset=x[1], length=x[2], after=used_free(st),
                                    freed={i: sorted(v) for i, v in e[1].items()})
                               for d, x, e, st in zip(results, plan, steps, states[1:])],
                     unmap_counters={'before': k0, 'after': k1})
    fs_exp = None
    if kh is not None:
        fs_exp, out['fstrim'] = _check_fstrim(w, p, kh)
    # a volume holding 64 MiB deleted: the stores back to their counts before it
    before = store_states(w, p)
    e64 = export_volume(w, p, 'v64', 64)
    io64 = host_ios(w, e64, kh, sh)
    for k in range(64):
        res = io64.write(k * cpb, 1)
        check(res['ok'], 'write into v64 cluster %d failed: %s' % (k, res))
    mid = store_states(w, p)
    per64 = by_slice(p, range(64))
    for i in range(nsl):
        check(mid[i].used == before[i].used + len(per64[i]), 'v64 holds %d clusters%s, want %d'
              % (mid[i].used - before[i].used, sl(i), len(per64[i])))
    delete_namespace(w, p, e64.ns)
    if kh is not None:
        kh.wait_no_head(e64.nqn, e64.nsid)
    delete_volume(w, p, e64.td)
    end = store_states(w, p)
    for i in range(nsl):
        check(end[i].used == before[i].used and end[i].free == before[i].free,
              'after the v64 delete%s: used %d free %d, before it used %d free %d'
              % (sl(i), end[i].used, end[i].free, before[i].used, before[i].free))
    if nsl == 1:
        out['volume_delete'] = {'before': before[0].used, 'with_v64': mid[0].used,
                                'after': end[0].used}
    else:
        out['volume_delete'] = {'before': [x.used for x in before],
                                'with_v64': [x.used for x in mid],
                                'after': [x.used for x in end]}
    if fs_exp is not None:
        out['fs_volume'] = fs_exp.alias
    out['dn_side_iostat'] = _side_iostats(w, p)
    w.save_flow(discard=out)
    finish(w, kh, sh)
    return out


def _side_iostats(w, pool):
    """bdev_get_iostat of every side on its DN (unmaps recorded, not asserted)."""
    r = w.record
    p = r.pool(pool)
    out = {}
    for _s, _g, lg in r.legs(p):
        dname, alias = side_of(w, p, lg)
        try:
            st = clients(w)(dname).bdev_get_iostat(alias)
        except lrpc.RpcError as e:
            out[alias] = lrpc.err_text(e)
            continue
        b = ((st or {}).get('bdevs') or [{}])[0] if isinstance(st, dict) else (st or [{}])[0]
        out[alias] = {k: b.get(k) for k in ('num_write_ops', 'num_unmap_ops', 'bytes_unmapped',
                                            'num_write_zeroes_ops') if k in b}
    return out


# -- flow: no space -------------------------------------------------------------------------------

def no_space(w, name=DEFAULT_POOL, data_mib=64):
    """A full slice: a write into a new cluster answers Capacity Exceeded at once through the
    host process (nvme_sct 0, nvme_sc 0x81) and ENOSPC at the kernel host, the gate holds
    nothing, an overwrite still succeeds, the kernel log shows no path error; after a growth
    the same writes succeed (R21, R19; P-37). Over several slices (stripe/design/DESIGN.md
    13.4) every slice is filled (one block into each volume cluster the stripe's map puts on
    it), a write into a new cluster of each slice answers 0/0x81 (the kernel host's ENOSPC on
    each too), and after a growth of every slice the writes succeed."""
    start_world(w)
    r = w.record
    create_pool(w, name, data_mib=data_mib)
    p = r.pool(name)
    nsl = len(p.slices)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    cpb = p.cluster_size // BLOCK
    exp = export_volume(w, p, 'v1', 4 * data_mib * nsl)
    kh = kernel_host(w)
    sh = spdk_host(w)
    attach_spdk(w, sh, exp)
    if kh is not None:
        connect_kernel(w, kh, exp)
    sio = HostIo(exp, sh=sh)
    st0 = store_states(w, p)
    for i in range(nsl):
        for vc in slice_clusters(p, i, st0[i].free):
            res = sio.write(vc * cpb, 1)
            check(res['ok'], 'filling write at volume cluster %d failed: %s' % (vc, res))
    full = store_states(w, p)
    for i in range(nsl):
        check(full[i].free == 0, 'store%s has %d free clusters after the fill'
              % ('' if nsl == 1 else ' of slice %d' % i, full[i].free))
    gname = exp.gates[pc]
    g0 = cl.get_gate(gname)
    det = loads.NoSpaceDetector(kernel_host=kh, spdk_host=sh,
                                journal=os.path.join(w.dir, 'nospace.journal'))
    det.mark('no space: %s full' % ', '.join(store_names(w, p)))
    # per slice: its first new member cluster (the SPDK host's probe) and the next (the
    # kernel host's)
    new_vcs = [volume_cluster(p, i, st0[i].free) for i in range(nsl)]
    k_vcs = [volume_cluster(p, i, st0[i].free + 1) for i in range(nsl)]
    sp_res = []
    for i, vc in enumerate(new_vcs):
        x = det.spdk_write(exp.spdk_bdev, vc * cpb)
        check(x['no_space'], 'a write into a new cluster of a full slice%s: %s, want Capacity '
              'Exceeded (0/0x81)' % ('' if nsl == 1 else ' (%d)' % i, checker.describe_io(x)))
        check(x['ms'] < NO_QUEUE_MS, 'the Capacity Exceeded answer took %.0f ms: it was held'
              % x['ms'])
        sp_res.append(x)
    g1 = cl.get_gate(gname)
    check(g1.get('state') == 'active' and not g1.get('hold'),
          'gate %s after Capacity Exceeded: state %s, hold %s' % (gname, g1.get('state'),
                                                                 g1.get('hold')))
    holds0 = int((g0.get('counters') or {}).get('holds') or 0)
    holds1 = int((g1.get('counters') or {}).get('holds') or 0)
    check(holds1 == holds0, 'gate %s holds %d -> %d' % (gname, holds0, holds1))
    over = det.spdk_write(exp.spdk_bdev, 0)
    check(over['ok'], 'an overwrite of an allocated cluster failed: %s'
          % checker.describe_io(over))
    if kh is not None:
        for i, vc in enumerate(k_vcs):
            kres = det.kernel_write(kh.device(exp.nqn, exp.nsid), vc * cpb)
            check(kres['no_space'], 'the kernel host\'s write into a new cluster%s: %s, want '
                  'ENOSPC' % ('' if nsl == 1 else ' of slice %d' % i, kres.get('error')))
    report = det.assert_no_space()
    n = len(det.probes)
    grown = [grow_slice(w, p, slc=i) for i in range(nsl)]
    for vc in new_vcs:
        ok1 = det.spdk_write(exp.spdk_bdev, vc * cpb)
        check(ok1['ok'], 'after the growth a write into a new cluster failed: %s'
              % checker.describe_io(ok1))
    if kh is not None:
        for vc in k_vcs:
            det.kernel_write(kh.device(exp.nqn, exp.nsid), vc * cpb)
    det.assert_writes_ok(since=n)
    out = Result(filled=st0[0].free if nsl == 1 else [x.free for x in st0],
                 full_free=full[0].free if nsl == 1 else [x.free for x in full],
                 capacity_exceeded={'spdk': ({k: sp_res[0].get(k) for k in ('nvme_sct',
                                                                           'nvme_sc', 'ms')}
                                             if nsl == 1 else
                                             [{k: x.get(k) for k in ('nvme_sct', 'nvme_sc',
                                                                     'ms')} for x in sp_res]),
                                    'kernel': [{k: x.get(k) for k in ('errno', 'error', 'ms')}
                                               for x in det.probes if x.get('host') == 'kernel'
                                               and x.get('no_space')]},
                 kernel_no_space_lines=report.get('kernel_no_space'),
                 gate={'state': g1.get('state'), 'hold': g1.get('hold'), 'holds': holds1},
                 growth=({k: grown[0][k] for k in ('mirror', 'total_data_clusters', 'cn_s')}
                         if nsl == 1 else
                         [{k: g[k] for k in ('slice', 'mirror', 'total_data_clusters', 'cn_s')}
                          for g in grown]))
    w.save_flow(no_space=out)
    finish(w, kh, sh)
    return out


# -- flow: status ---------------------------------------------------------------------------------

def _break_and_repair(w, pool, what, needles, breaker, repair, also=()):
    """Break one thing, check that the "pool sound" predicate names it (every needle in one
    problem, and so for each needle tuple of also), repair, check that the pool is sound
    again."""
    breaker()
    probs = lstatus.pool_sound(w, pool)
    for nd in (tuple(needles),) + tuple(tuple(x) for x in also):
        check(named(probs, *nd), 'pool sound after "%s": %s does not name %s'
              % (what, probs or 'no problem', nd))
    t0 = time.monotonic()
    repair()
    common.wait_until(lambda: not lstatus.pool_sound(w, pool), 60, 0.5,
                      'pool sound again after repairing "%s"' % what)
    out = {'named': [x for x in probs if all(n in x for n in needles)][:2],
           'problems': len(probs), 'repair_s': round(time.monotonic() - t0, 3)}
    if also:
        out['also_named'] = [next(x for x in probs if all(n in x for n in nd)) for nd in also]
    return out


def missing_stripe(w, pool, exp, cl, repair):
    """A pool of several slices: the primary's stripe of exp's volume gone under its gate,
    by hand as the agent's own teardown order leaves it (the gate suspended with the fail
    action, which closes its base, then dnv_stripe_delete): the "pool sound" predicate names the
    stripe missing and the gate's base not the stripe; repair() (the converge) makes the stripe
    again and resumes the gate on it. cl: the primary's client. _break_and_repair's result."""
    p = w.record.pool(pool)
    pc = prim_name(w, p)
    gname, sname = exp.gates[pc], exp.stripes[pc]

    def breaker():
        cl.dnv_gate_suspend(gname, HAND_SUSPEND_MS, 'fail', nvme_sct=cn.ANA_SCT,
                            nvme_sc=cn.ANA_SC)
        cl.dnv_stripe_delete(sname)
    return _break_and_repair(
        w, p, 'missing stripe', (pc, 'stripe of volume %s' % exp.volume, 'missing'), breaker,
        repair, also=[(pc, 'gate of namespace %d' % exp.nsid, 'want the stripe %s' % sname)])


def status(w, name=DEFAULT_POOL):
    """Every module's status RPC read on every node and consistent with the record (mirrors,
    concat, store, lvols, gates, subsystems, namespaces, listeners, leg controllers, DN sides
    and exports); the "pool sound" predicate names each break and the converge (or a re-add)
    repairs it: a parked gate, a listener's ANA state, a stray host on a leg export, a failed
    leg, a full store (R35; P-79). Over several slices the model holds the stripes too,
    the full store is slice 0's, filled through the volume's stripe, and a sixth break is the
    volume's stripe gone under its suspended gate (missing_stripe)."""
    start_world(w)
    r = w.record
    create_pool(w, name)
    p = r.pool(name)
    pc = prim_name(w, p)
    exp = export_volume(w, p, 'v1', 64)
    assert_model(w, p, 'pool exported')
    lstatus.assert_pool_sound(w, p)
    kh = kernel_host(w)
    if kh is not None:
        connect_kernel(w, kh, exp)
    snap = status_snapshot(w)
    w.dump('status-all.json', snap)
    tc = clients(w)
    cl = tc(pc)
    out = Result(read={n: sorted(d) for n, d in snap.items()})
    gname = exp.gates[pc]
    nqn = exp.nqn
    cnode = r.cn(pc)
    out['parked_gate'] = _break_and_repair(
        w, p, 'parked gate', (pc, 'gate of namespace %d' % exp.nsid, 'fail_all'),
        lambda: cl.dnv_gate_set_mode(gname, 'fail_all', nvme_sct=3, nvme_sc=2),
        lambda: sync_cns(w, what='CN converge (gate repair)'))

    def listener_break():
        cl.nvmf_subsystem_listener_set_ana_state(nqn, cnode.addr, cnode.port, 'inaccessible',
                                                 anagrpid=exp.nsid)
        if kh is not None:
            kh.wait_ana(exp.nqn, exp.nsid, {cnode.port: 'inaccessible'}, HOST_WAIT_S)
    out['listener'] = _break_and_repair(
        w, p, 'listener inaccessible', (pc, 'listener of %s' % nqn, 'inaccessible'),
        listener_break, lambda: sync_cns(w, what='CN converge (listener repair)'))
    if kh is not None:
        out['listener']['host_ana'] = kh.wait_ana(exp.nqn, exp.nsid, ana_want(w, p),
                                                  HOST_WAIT_S)
    _s, _g, lg = r.legs(p)[0]
    d = r.dn(lg.side.dn)
    leg_nqn = names.leg_nqn(r.cluster, p.id, lg.id)
    out['stray_host'] = _break_and_repair(
        w, p, 'stray host', (d.name, names.hex16(lg.id), STRAY_HOST),
        lambda: tc(d.name).nvmf_subsystem_add_host(leg_nqn, STRAY_HOST),
        lambda: sync_dns(w, [d.name], what='DN converge (stray host repair)'))
    g0 = p.slices[0].data_groups[0]
    d0 = mirror_name(w, p, g0, pc)
    leg0 = leg_bdev_of(w, p, g0.legs[0], pc)

    def readd():
        common.wait_leg_state(cl, d0, leg0, ('out',), 30, 'leg %s out' % leg0)
        tc(pc).dnv_mirror_readd_leg(d0, leg0)
        common.wait_leg_state(cl, d0, leg0, ('healthy',), REGION_WAIT_S, 'leg %s back' % leg0)
        common.wait_resync_done(cl, d0, REGION_WAIT_S)
    out['failed_leg'] = _break_and_repair(
        w, p, 'failed leg', (pc, 'mirror %s' % names.hex16(g0.id), leg0),
        lambda: tc(pc).dnv_mirror_fail_leg(d0, leg0), readd)
    fill = create_volume(w, p, 'fill', len(p.slices) * p.data_size // MiB)
    # its lvol at one slice, its stripe over several (no gate holds it); slice 0's store filled
    alias = volume_bdev(w, p, fill, pc)
    cpb = p.cluster_size // BLOCK

    def fill_store():
        free = store_state(w, p).free
        for k in slice_clusters(p, 0, free):
            checker.write_blocks(cl, alias, k * cpb, 1, checker.SEEDS.one())
        close_bdev(cl, alias)
    out['full_store'] = _break_and_repair(
        w, p, 'full store', (pc, 'store of slice 0', 'no free cluster'), fill_store,
        lambda: delete_volume(w, p, fill.id))
    if len(p.slices) > 1:
        out['missing_stripe'] = missing_stripe(
            w, p, exp, cl, lambda: sync_cns(w, what='CN converge (stripe repair)'))
    assert_model(w, p, 'after the repairs')
    w.save_flow(status=out)
    finish(w, kh)
    return out


# -- flow: idempotent converge --------------------------------------------------------------------

def _idle_pass(w, what):
    """One converge of every node with all agent clients read-only; every row ok and nothing
    but reads in any node's RPC log. {node: reads issued}."""
    m = marks(w)
    rows = {}
    with all_reads_only(w):
        for n in w.dn_names():
            rows[n] = converge_dn(w, n)
        for n in w.cn_names():
            rows[n] = converge_cn(w, n)
    for n, rs in rows.items():
        check_rows(rs, '%s: %s' % (n, what))
    for n in all_nodes(w):
        writes = w.rpc_log(n).writes_since(m[n])
        check(not writes, '%s: %s issued %s' % (n, what, [rpc_line(x) for x in writes]))
    return {n: len(w.rpc_log(n).since(m[n], lrpc.AGENT)) for n in all_nodes(w)}


def _check_refusals(w, pool):
    """Lower revisions (DN and CN) and a lower term (CN) are refused and change nothing."""
    r = w.record
    p = r.pool(pool)
    out = {}
    d = r.dns_of(p)[0]
    a = dn.agent(w, d.name)
    held = {fn: a.store.read(fn) for fn in a.store.files()}
    sides = [dict(s, revision=int(s['revision']) - 1) for s in r.syncup_sides(d)]
    try:
        a.syncup(dn=r.syncup_dn(d), sides=sides)
    except node.Refused as e:
        out['dn_lower_revision'] = str(e)
    else:
        raise TestFail('%s accepted side syncups of a lower revision' % d.name)
    check({fn: a.store.read(fn) for fn in a.store.files()} == held,
          '%s: a refused syncup changed its files' % d.name)
    for ct in p.cntlrs:
        name = r.cn(ct.cn).name
        ag = cn.agent(w, name)
        before = ag.store.get_cntlr(names.hex16(p.id), names.hex16(ct.id))
        s = r.syncup_cntlr(p, ct)
        for key, bad in (('lower_revision', dict(s, revision=int(s['revision']) - 1)),
                         ('lower_term', dict(s, term=int(s['term']) - 1,
                                             revision=int(s['revision']) + 1))):
            try:
                ag.apply_cntlr(bad)
            except node.Refused as e:
                out['%s_%s' % (name, key)] = str(e)
            else:
                raise TestFail('%s accepted a SyncupCntlr with a %s' % (name,
                                                                       key.replace('_', ' ')))
            check(ag.store.get_cntlr(names.hex16(p.id), names.hex16(ct.id)) == before,
                  '%s: a refused SyncupCntlr changed its file' % name)
    return out


def converge_idempotent(w, name=DEFAULT_POOL):
    """A converge with nothing to do issues read methods only, on every node: a second pass
    with the same syncups, a pass with new revisions and nothing changed, and a pass of new
    agents over the same node files, all while the host process runs a journaled load; lower
    revisions and a lower term are refused and change nothing (R36; P-66)."""
    start_world(w)
    r = w.record
    create_pool(w, name)
    p = r.pool(name)
    exp = export_volume(w, p, 'v1', 64)
    kh = kernel_host(w)
    sh = spdk_host(w)
    attach_spdk(w, sh, exp)
    if kh is not None:
        connect_kernel(w, kh, exp)
    half = exp.blocks // 2
    load = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='idle', offset=0, num=half,
                                    assume_zero=True)
    kload = None
    if kh is not None:
        kload = loads.KernelLoad.for_world(w, kh, exp.nqn, exp.nsid, name='kidle', offset=half,
                                           num=half, assume_zero=True)
    load.start()
    if kload is not None:
        kload.start()
        loads.wait_progress(kload, 100)
    loads.wait_progress(load, 100)
    out = Result()
    out['same_syncups'] = _idle_pass(w, 'a second converge')
    for d in w.dn_names():
        r.touch_dn(d)
    for c in w.cn_names():
        r.touch_cn(c)
    r.touch(p)
    out['new_revisions'] = _idle_pass(w, 'a converge of new revisions with nothing changed')
    for d in w.dn_names():
        dn.new_agent(w, d)
    for c in w.cn_names():
        cn.new_agent(w, c)
    out['new_agents'] = _idle_pass(w, 'the converge of new agents over the same files')
    out['refusals'] = _check_refusals(w, p)
    out['after_refusals'] = _idle_pass(w, 'a converge after the refused syncups')
    loads.wait_progress(load, 100)
    st = load.stop()
    load.assert_clean()
    load.verify(record=True)
    out['load'] = {k: st.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms')}
    if kload is not None:
        kst = kload.stop()
        kload.assert_clean()
        kload.verify(record=False)
        out['kload'] = {k: kst.get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms')}
    w.save_flow(converge_idempotent=out)
    finish(w, kh, sh)
    return out


# -- flow: the auto-grow reaction -----------------------------------------------------------------

AUTO_GROW_DATA_MIB = 64     # auto_grow: small data groups, so that a load crosses the mark fast
AUTO_GROW_GROUPS = 3        # auto_grow: the pool's limit of data groups (two growths, then it)
# auto_grow's phases: the end of each load's range, in eighths of a data group's clusters. Phase
# 1 crosses 50 % of one group (32 of 64), phase 2 of two (64 of 128), phase 3 of three (96 of 192,
# the limit); each range stays below the store's size before its growth (48 < 64, 88 < 128,
# 120 < 192), so no write ever meets a full store, and below the mark after it (48 < 64,
# 88 < 96).
AUTO_GROW_ENDS = (6, 11, 15)
GROW_POLL_S = 0.5           # the worker's reaction passes, as often
GROW_SETTLE_S = 3.0         # after a phase's growth (or refusal): passes that must change nothing
GROW_PHASE_S = 90.0         # a phase's bound


def growth_actions(wanted, groups, limits):
    """The worker's auto-grow decisions for the (sp, slice) pairs past the mark (wanted, in
    order; ints): at most one growth per pool per pass (main's reactions), none for a slice
    at its pool's limit of data groups (the limit the pool's metadata was sized for, R19).
    groups: {(sp, slice): data groups}; limits: {sp: max data groups}. Returns (grow,
    at_limit), lists of (sp, slice)."""
    grow, at_limit, pools = [], [], set()
    for key in wanted:
        sp = key[0]
        if groups.get(key, 0) >= limits.get(sp, 0):
            if key not in at_limit:
                at_limit.append(key)
            continue
        if sp in pools:
            continue
        pools.add(sp)
        grow.append(key)
    return grow, at_limit


def grow_reaction(w, mark_pct=cn.GROW_MARK_PCT, md_mark_pct=cn.MD_GROW_MARK_PCT):
    """One pass of the worker's auto-grow reaction (main's react, auto-grow): every primary
    CN's store usage (cn.CnAgent.growth_wanted: bdev_lvol_get_lvstores' free clusters and
    metadata pages, reads only); a slice past the mark gets one data group (grow_slice), at
    most one per pool per pass, none past the pool's limit (a pending row says so, and no RPC
    is sent); a store past the metadata mark gets a warning row (P-39: the metadata does not
    grow). Returns (grown: [grow_slice Result], rows)."""
    r = w.record
    rows = node.Rows()
    wanted = []
    prims = []
    for p in r.pools:
        pc = prim_name(w, p)
        if pc not in prims:
            prims.append(pc)
    for pc in prims:
        want, warn = cn.agent(w, pc).growth_wanted(mark_pct, md_mark_pct)
        rows.extend(warn)
        for sp, slc in want:
            key = (names.id_of(sp), names.id_of(slc))
            if key not in wanted:
                wanted.append(key)
    groups = {(p.id, x.id): len(x.data_groups) for p in r.pools for x in p.slices}
    limits = {p.id: p.max_data_groups for p in r.pools}
    grow, at_limit = growth_actions(wanted, groups, limits)
    for sp, slc in at_limit:
        p = r.pool(sp)
        rows.pending(names.slice_store(r.cluster, sp, slc),
                     'past the growth mark at %d of %d data groups, the pool\'s limit: not grown'
                     % (groups[(sp, slc)], p.max_data_groups))
    grown = []
    for sp, slc in grow:
        # the slice that crossed the mark, by its index in the pool (grow_slice's slc)
        p = r.pool(sp)
        grown.append(grow_slice(w, p, slc=[x.id for x in p.slices].index(slc)))
    return grown, rows


def _usage(w, pool, slc=None):
    """The primary's store_usage() row of the pool's (one) slice; with slc, of the slice of that
    index (over several slices)."""
    p = w.record.pool(pool)
    rows = cn.agent(w, prim_name(w, p)).store_usage(names.hex16(p.id))
    if slc is None:
        check(len(rows) == 1, 'pool %s: store usage %s, want one store' % (p.name, rows))
        return rows[0]
    check(len(rows) == len(p.slices), 'pool %s: store usage %s, want %d stores'
          % (p.name, rows, len(p.slices)))
    want = names.hex16(p.slices[slc].id)
    row = [x for x in rows if names.hex16(names.id_of(x['slice'])) == want]
    check(len(row) == 1, 'pool %s: no store usage of slice %d: %s' % (p.name, slc, rows))
    return row[0]


def _check_new_member(w, pool, g, before, slc=0):
    """R19's confirmation of one growth: the concat's last member is the new mirror, present,
    at the old size; the store's data clusters up by exactly the member's clusters; the new
    mirror running, never resynced, no region copied, no data bitmap wanted. slc: the grown
    slice's index."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    lay = bitmap.concat_layout(cl.get_concat(concat_name(w, p, pc, slc)))
    last = lay[-1]
    check(last.bdev == g.mirror and last.state == 'present',
          'the concat\'s last member is %s (%s), want the new mirror %s present'
          % (last.bdev, last.state, g.mirror))
    check(last.offset == before['concat_size'], 'the new member at offset %d, want the old '
          'size %d' % (last.offset, before['concat_size']))
    st = cl.get_lvstore(store_name(w, p, slc))
    grew = int(st['total_data_clusters']) - before['total']
    check(grew * p.cluster_size == last.size, 'total_data_clusters up by %d, the member holds '
          '%d clusters' % (grew, last.size // p.cluster_size))
    m = cl.get_mirror(g.mirror)
    check(m is not None and m.get('state') == 'running', 'the new mirror %s: %s'
          % (g.mirror, (m or {}).get('state')))
    check(not (m.get('resync') or {}).get('active'), 'the new mirror resyncs: %s'
          % m.get('resync'))
    check(int((m.get('counters') or {}).get('copied_regions') or 0) == 0,
          'the new mirror copied regions')
    check(not (m.get('data_bitmap') or {}).get('wanted'), 'the new mirror wants a data bitmap')
    return {'member_offset': last.offset, 'member_size': last.size, 'total': int(
        st['total_data_clusters'])}


def _grow_phase(w, pool, load, want_growths, target_used, refused=False):
    """Reaction passes while load runs, until the store's used data clusters reach
    target_used (the load's whole range) and GROW_SETTLE_S of passes have changed nothing:
    exactly want_growths growths (each checked, _check_new_member) and, with refused, the
    pending row of a slice at its limit with no RPC sent to any node by those passes. Over N
    slices the load spreads over every slice: each slice must reach target_used, the
    growths are want_growths per slice (the reaction grows one slice of a pool per pass, so a
    phase takes N passes), and with refused every slice gets its pending row."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    nsl = len(p.slices)
    t0 = time.monotonic()
    deadline = t0 + GROW_PHASE_S * nsl         # one growth per pass: N passes over N slices
    growths = []
    refusals = []
    refused_at = set()
    last_change = t0
    crossed = {}
    md = None
    passes = 0
    ios0 = load.ios()

    def usage():
        if nsl == 1:
            return {0: _usage(w, p)}
        return {i: _usage(w, p, i) for i in range(nsl)}
    while True:
        us = usage()
        md = {k: us[0][k] for k in ('used_md_pages', 'total_md_pages')}
        before = {i: {'total': u['total_data_clusters'],
                      'concat_size': int((cl.get_concat(concat_name(w, p, pc, i)) or {})
                                         .get('size') or 0)} for i, u in us.items()}
        for i, u in us.items():
            if i not in crossed and u['used_pct'] >= cn.GROW_MARK_PCT:
                crossed[i] = {'used': u['used_clusters'], 'total': u['total_data_clusters'],
                              's': round(time.monotonic() - t0, 3)}
        m = marks(w)
        grown, rows = grow_reaction(w)
        passes += 1
        warn = [x for x in rows if 'metadata pages' in x['text']]
        check(not warn, 'a metadata warning below the metadata mark: %s' % rows_text(warn))
        limit = [x for x in rows if 'the pool\'s limit' in x['text']]
        if limit:
            sent = rpc_sequences(w, m)
            check(not sent, 'a reaction at the pool\'s limit sent RPCs: %s' % sent)
            for x in limit:
                if x['object'] in refused_at:
                    continue
                refused_at.add(x['object'])
                u = next((u for i, u in us.items() if store_name(w, p, i) == x['object']),
                         us[0])
                refusals.append({'text': x['text'], 'used': u['used_clusters'],
                                 'total': u['total_data_clusters'],
                                 's': round(time.monotonic() - t0, 3)})
                last_change = time.monotonic()
        for g in grown:
            i = g.slice
            growths.append(dict(_check_new_member(w, p, g, before[i], i), mirror=g.mirror,
                                used_at=us[i]['used_clusters'],
                                of=us[i]['total_data_clusters'], dn_s=g.dn_s, cn_s=g.cn_s,
                                s=round(time.monotonic() - t0, 3)))
            if nsl > 1:
                growths[-1]['slice'] = i
            last_change = time.monotonic()
        us = usage()
        settled = time.monotonic() - last_change >= GROW_SETTLE_S
        done = growths or refusals or not want_growths
        if nsl > 1:
            # every slice's growth (one per pass) and refusal seen before the phase ends
            done = len(growths) >= want_growths * nsl and \
                len(refusals) >= (nsl if refused else 0)
        if all(u['used_clusters'] >= target_used for u in us.values()) and settled and done:
            break
        check(time.monotonic() < deadline, 'phase: used %s of %s clusters (want %d), %d '
              'growth(s) after %.0f s' % (
                  [u['used_clusters'] for u in us.values()],
                  [u['total_data_clusters'] for u in us.values()], target_used, len(growths),
                  GROW_PHASE_S * nsl))
        time.sleep(GROW_POLL_S)
    check(len(growths) == want_growths * nsl, '%d growth(s) in the phase, want %d: %s'
          % (len(growths), want_growths * nsl, growths))
    if nsl > 1:
        per = sorted(x['slice'] for x in growths)
        check(per == sorted(list(range(nsl)) * want_growths), 'growths by slice %s, want %d '
              'of each slice' % (per, want_growths))
    check(len(refusals) == (nsl if refused else 0), 'the limit\'s refusal: %s, want %s'
          % (refusals, ('one' if nsl == 1 else 'one per slice') if refused else 'none'))
    ios = load.ios() - ios0
    check(ios > 0, 'load %s made no IO during the phase' % load.name)
    u = us[0]
    out = {'crossed': crossed.get(0) if nsl == 1 else crossed, 'load_ios': ios,
           'growths': growths, 'refused': refusals, 'passes': passes,
           'end_used': u['used_clusters'] if nsl == 1 else [x['used_clusters']
                                                           for x in us.values()],
           'end_total': u['total_data_clusters'] if nsl == 1 else [x['total_data_clusters']
                                                                  for x in us.values()],
           'md_pages': md}
    return out


def auto_grow(w, name=DEFAULT_POOL, data_mib=AUTO_GROW_DATA_MIB):
    """The auto-grow reaction under journaled loads through the kernel host (R19; P-38, P-39):
    the worker polls the primary's store (free clusters and metadata pages) and, when a
    slice's used data clusters pass the mark (50 %), grows it by itself by exactly one data
    group (new sides, legs, mirror, dnv_concat_append, bdev_lvol_grow_lvstore). Three loads,
    one after the other on fresh ranges of one volume, each kept running: the first crosses
    the mark of one group, the second of two, the third of three, the pool's limit, where the
    reaction refuses with a row and sends nothing. No write fails, no load stops, the kernel
    log shows no path or I/O error line; the metadata warning fires only past its mark. Over N
    slices the volume and its ranges are N times as large, so that each load's range is
    the same member clusters of every slice: each phase grows every slice once (one per pass),
    and the last is refused for each."""
    start_world(w)
    r = w.record
    create_pool(w, name, data_mib=data_mib, max_data_groups=AUTO_GROW_GROUPS)
    p = r.pool(name)
    nsl = len(p.slices)
    cpb = p.cluster_size // BLOCK
    d = p.data_size // p.cluster_size
    ends = [d * e // 8 for e in AUTO_GROW_ENDS]
    exp = export_volume(w, p, 'v1', AUTO_GROW_GROUPS * data_mib * nsl)
    kh = kernel_host(w)
    sh = None
    if kh is not None:
        connect_kernel(w, kh, exp)
        kmark = kh.klog.mark('auto_grow: loads start')
    else:
        sh = spdk_host(w)
        attach_spdk(w, sh, exp)
    out = Result(host='kernel' if kh is not None else 'spdk', data_clusters=d, ends=ends,
                 phases=[])
    lds = []
    lo = 0
    for k, hi in enumerate(ends):
        name_k = 'grow%d' % (k + 1)
        if kh is not None:
            ld = loads.KernelLoad.for_world(w, kh, exp.nqn, exp.nsid, name=name_k,
                                            offset=lo * cpb * nsl, num=(hi - lo) * cpb * nsl,
                                            assume_zero=True)
        else:
            ld = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name=name_k,
                                          offset=lo * cpb * nsl, num=(hi - lo) * cpb * nsl,
                                          assume_zero=True)
        ld.start()
        lds.append(ld)
        loads.wait_progress(ld, 50)
        last = k == len(ends) - 1
        ph = _grow_phase(w, p, ld, 0 if last else 1, hi, refused=last)
        ph['load'] = name_k
        ph['range_clusters'] = [lo, hi]
        out['phases'].append(ph)
        log('auto_grow phase %d: %s', k + 1, {x: ph[x] for x in ('crossed', 'growths',
                                                                 'refused', 'end_used',
                                                                 'end_total')})
        lo = hi
    p = r.pool(name)
    for x in p.slices:
        check(len(x.data_groups) == AUTO_GROW_GROUPS,
              '%d data groups at the end%s, want %d' % (len(x.data_groups),
                                                        '' if nsl == 1 else
                                                        ' in slice %d' % x.idx,
                                                        AUTO_GROW_GROUPS))
    # P-39: the metadata warning fires only past its mark; with the mark at the store's own
    # use the reaction warns, and still grows nothing
    us = [_usage(w, p)] if nsl == 1 else [_usage(w, p, i) for i in range(nsl)]
    u = us[0]
    check(u['total_md_pages'] and u['used_md_pages'], 'the store reports no metadata pages: %s'
          % u)
    m = marks(w)
    grown, rows = grow_reaction(w, mark_pct=101.0,
                                md_mark_pct=min(x['md_used_pct'] for x in us))
    warn = [x for x in rows if 'metadata pages' in x['text']]
    want_warn = sorted(x['store'] for x in us if x['md_used_pct'] >= min(
        y['md_used_pct'] for y in us))
    check(not grown and sorted(x['object'] for x in warn) == want_warn
          and len(warn) >= 1 and (nsl > 1 or warn[0]['object'] == store_name(w, p)),
          'the metadata warning at the store\'s own use: grown %s, rows %s'
          % ([g.mirror for g in grown], rows_text(rows) or 'none'))
    check(not rpc_sequences(w, m), 'the metadata warning sent RPCs')
    out['md_warning'] = {'used_md_pages': u['used_md_pages'],
                         'total_md_pages': u['total_md_pages'], 'text': warn[0]['text']}
    stats = {}
    for ld in lds:
        stats[ld.name] = ld.stop()
        ld.assert_clean()
    for ld in lds:
        if kh is not None:
            ld.verify(record=False)
        else:
            ld.verify(record=True)
    if kh is not None:
        errs = lhost.kernel_errors(kh.klog.findings(kmark))
        check(not errs, 'the kernel log shows path or I/O errors: %s' % ' | '.join(errs[:8]))
    out['loads'] = {n: {k: (st or {}).get(k) for k in ('ios', 'writes', 'max_pause_ms',
                                                       'nospc_failures')}
                    for n, st in stats.items()}
    out['store'] = dict(store_state(w, p), ranges=None)
    w.save_flow(auto_grow=out)
    finish(w, kh, sh)
    return out


# -- flow: the CN's sweep, half-done steps, the lab stopped ---------------------------------------

SWEEP_ORPHAN_NS = 0xfffb    # converge_sweep: a namespace id no record names (an orphan gate)
SWEEP_ORPHAN_TD = 0xfffa    # a volume id no record names (an orphan thin lvol)
SWEEP_ORPHAN_SS = 0xfff9    # the serial of an orphan host-facing subsystem (model dnv)
SWEEP_ORPHAN_NQN = names.LAB_NQN_PREFIX + ':orphan.sweep'
SWEEP_ODD_NQN = names.LAB_NQN_PREFIX + ':odd.sweep'      # model dnv, a serial that is no id
SWEEP_FOREIGN_BDEV = 'labforeign'
SWEEP_GATE_BLOCKS = 256
HAND_SUSPEND_MS = 20000     # a suspend left by hand: the longest a gate's suspend may last
SWEEP_LOAD_QD = 2           # converge_sweep's host-process load (a long run, a short journal)
SWEEP_KLOAD_THREADS = 2
STOP_SAMPLE_S = 10.0        # while the lab is stopped: how often the loads are looked at


def _half_done_exports(w, pool):
    """P-81's DN part, as create_pool's prefill (sides made, not yet provisioned): the export
    of the first leg on the pool's first DN cut after nvmf_create_subsystem, and of the first
    leg on its second DN after nvmf_subsystem_add_ns, as a DN agent that died between its calls
    leaves them (test tools, the agent's own identities). {nqn: {dn, made, left}}."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    tc = clients(w)
    out = {}
    lo, hi = dn.LEG_CNTLID
    steps = (['nvmf_create_subsystem'], ['nvmf_create_subsystem', 'nvmf_subsystem_add_ns'])
    for d, made in zip(r.dns_of(p), steps):
        lg = legs_on(w, p, d.name)[0]
        nqn = names.leg_nqn(c, p.id, lg.id)
        alias = names.side_alias(c, d.id, p.id, lg.side.id)
        cl = tc(d.name)
        cl.nvmf_create_subsystem(nqn, serial_number=names.serial(lg.id),
                                 model_number=names.MODEL, allow_any_host=False,
                                 min_cntlid=lo, max_cntlid=hi,
                                 max_namespaces=dn.LEG_MAX_NAMESPACES)
        if 'nvmf_subsystem_add_ns' in made:
            u, g = names.dn_ns_identity(c, p.id, lg.id)
            cl.nvmf_subsystem_add_ns(nqn, alias, nsid=dn.LEG_NSID, uuid=u, nguid=g)
        left = [x for x in ('nvmf_create_subsystem', 'nvmf_subsystem_add_ns',
                            'nvmf_subsystem_add_listener', 'nvmf_subsystem_add_host')
                if x not in made]
        out[nqn] = {'dn': d.name, 'made': list(made), 'left': left}
    log('half-done exports left by hand: %s', {k: v['made'] for k, v in out.items()})
    return out


def _check_half_done_exports(w, pool, half, res):
    """The DN converge that provisioned the sides finished each half-done export with exactly
    the calls it lacked (nothing made again), and the export is the agent's own (model)."""
    out = {}
    for nqn, h in sorted(half.items()):
        seq = [x.split(' ', 1)[0] for x in (res.rpcs.get(h['dn']) or [])
               if x.split(' ')[1:2] == [nqn]]
        check(seq == h['left'], '%s: the converge sent %s for the half-done export %s, want %s'
              % (h['dn'], seq, nqn, h['left']))
        out[nqn] = dict(h, sent=seq)
    assert_model(w, pool, 'half-done exports finished')
    return out


def _check_cn_sweep(w, pool, grace_s=SWEEP_GRACE_S):
    """P-80, the CN's part, on the primary: made by hand, dnv orphans that no syncup names (a
    gate of an unknown namespace, a thin lvol c3-{td} of an unknown volume in the served
    store, a host-facing subsystem of model dnv with a 16-hex-digit serial), and objects it
    cannot attribute (a malloc bdev, a subsystem of another model, one of model dnv whose
    serial is not an id, another cluster's gate, a gate whose dnv name does not decode, a
    foreign lvol in the store). The first converge reports the orphans pending and removes
    nothing; past the grace the next removes them and nothing else."""
    r = w.record
    p = r.pool(pool)
    c = r.cluster
    pc = prim_name(w, p)
    cid = r.cn(pc).id
    a = cn.agent(w, pc)
    tc = clients(w)(pc)
    lvs = store_name(w, p)
    o_gate = names.ns_gate(c, cid, p.id, SWEEP_ORPHAN_NS)
    o_lvol = '%s/%s' % (lvs, names.volume_lvol(SWEEP_ORPHAN_TD))
    f_gates = [names.ns_gate(c ^ 1, cid, p.id, SWEEP_ORPHAN_NS),
               'dnv-%s-%s-c6-zz' % (names.hex16(c), names.hex16(cid))]
    f_lvol = '%s/%s' % (lvs, FOREIGN_LVOL)
    for g in [o_gate] + f_gates:
        tc.dnv_gate_create(g, SWEEP_GATE_BLOCKS, block_size=BLOCK)
    tc.bdev_lvol_create(names.volume_lvol(SWEEP_ORPHAN_TD), 1, lvs_name=lvs, thin_provision=True)
    tc.bdev_lvol_create(FOREIGN_LVOL, 1, lvs_name=lvs, thin_provision=True)
    tc.nvmf_create_subsystem(SWEEP_ORPHAN_NQN, serial_number=names.serial(SWEEP_ORPHAN_SS),
                             model_number=names.MODEL, allow_any_host=False)
    tc.nvmf_create_subsystem(FOREIGN_SUB, serial_number='labsweep', model_number='lab',
                             allow_any_host=False)
    tc.nvmf_create_subsystem(SWEEP_ODD_NQN, serial_number='labsweep', model_number=names.MODEL,
                             allow_any_host=False)
    tc.call('bdev_malloc_create', {'name': SWEEP_FOREIGN_BDEV, 'num_blocks': SWEEP_GATE_BLOCKS,
                                   'block_size': BLOCK})
    orphans = sorted([o_gate, o_lvol, SWEEP_ORPHAN_NQN])
    foreign = sorted(f_gates + [f_lvol, FOREIGN_SUB, SWEEP_ODD_NQN, SWEEP_FOREIGN_BDEV])

    def present():
        have = set(lstatus.bdevs(tc)) | set(lstatus.subsystems(tc)) | set(lstatus.aliases(tc))
        return have

    old = a.grace_s
    a.grace_s = grace_s
    out = {'grace_s': grace_s}
    try:
        rows = a.converge()
        pend = sorted(x['object'] for x in rows.problems() if x['status'] == 'pending')
        check(pend == orphans and len(rows.problems()) == len(pend),
              '%s: the first sweep, want the orphans %s pending: %s'
              % (pc, orphans, rows_text(rows) or 'every row ok'))
        have = present()
        check(set(orphans) <= have, '%s: an orphan went before the grace: %s'
              % (pc, sorted(set(orphans) - have)))
        out['first'] = pend
        time.sleep(grace_s + 0.5)
        m = w.mark(pc)
        rows = a.converge()
        check_rows(rows, '%s: the sweep past the grace' % pc)
        have = present()
        check(not set(orphans) & have, '%s: orphans outlived the grace: %s'
              % (pc, sorted(set(orphans) & have)))
        check(set(foreign) <= have, '%s: the sweep removed objects it cannot attribute: %s'
              % (pc, sorted(set(foreign) - have)))
        out['swept'] = rpc_sequences(w, {pc: m}).get(pc, [])
        out['kept'] = foreign
    finally:
        a.grace_s = old
        have = present()
        for g in [o_gate] + f_gates:
            if g in have:
                tc.call('dnv_gate_delete', {'name': g})
        for alias in (o_lvol, f_lvol):
            if alias in have:
                tc.bdev_lvol_delete(alias)
        for nqn in (SWEEP_ORPHAN_NQN, FOREIGN_SUB, SWEEP_ODD_NQN):
            if nqn in have:
                tc.nvmf_delete_subsystem(nqn)
        if SWEEP_FOREIGN_BDEV in have:
            tc.call('bdev_malloc_delete', {'name': SWEEP_FOREIGN_BDEV})
    return out


def _wait_queued(cl, gname, timeout=10.0):
    """The gate's status once host IO queues in it (a suspend left by hand)."""
    return common.wait_until(lambda: (lambda g: g if int(g.get('queued') or 0) > 0 else None)(
        cl.get_gate(gname) or {}), timeout, 0.05, 'host IO to queue in gate %s' % gname)


def _check_gate_resumed(w, pool, exp, lds):
    """P-81: the namespace's gate on the primary suspended by hand (deadline 20 s, then fail
    with ANA Inaccessible), host IO queued in it; the next converge resumes it on its base
    with dnv_gate_resume and nothing else, long before the deadline; the hosts' loads go on."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    gname = exp.gates[pc]
    g0 = cl.get_gate(gname)
    rep0 = int((g0.get('counters') or {}).get('replayed') or 0)
    t0 = time.monotonic()
    ans = cl.dnv_gate_suspend(gname, HAND_SUSPEND_MS, 'fail', nvme_sct=cn.ANA_SCT,
                              nvme_sc=cn.ANA_SC)
    g1 = _wait_queued(cl, gname)
    check(g1.get('state') == 'suspended', 'gate %s after the suspend: %s' % (gname,
                                                                             g1.get('state')))
    m = w.mark(pc)
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: the converge over a gate suspended by hand' % pc)
    sent = [x['method'] for x in w.writes_since(pc, m)]
    check(sent == ['dnv_gate_resume'], '%s: the converge sent %s, want dnv_gate_resume only'
          % (pc, sent))
    paused = time.monotonic() - t0
    check(paused * 1000.0 < HAND_SUSPEND_MS, 'the gate was resumed after %.1f s, past its '
          'suspend\'s deadline' % paused)
    g2 = cl.get_gate(gname)
    rep = int((g2.get('counters') or {}).get('replayed') or 0) - rep0
    check(g2.get('state') == 'active' and not g2.get('queued') and rep >= int(g1['queued']),
          'gate %s after the converge: state %s, queued %s, replayed %d (queued %s before)'
          % (gname, g2.get('state'), g2.get('queued'), rep, g1.get('queued')))
    for ld in lds:
        loads.wait_progress(ld, 50)
    return {'suspend': ans, 'queued': g1.get('queued'), 'replayed': rep,
            'paused_s': round(paused, 3)}


def _check_restack_resumed(w, pool, exp, lds):
    """P-81: a slice left half torn down, as the agent's own order leaves it when it stops
    between two calls (a re-stack, a level change and back): by hand on the primary, the gate
    suspended (deadline 20 s, then fail), the store unloaded cleanly, the concat deleted and
    the data mirror stopped in order, under the hosts' loads. The next converge starts the
    mirror (dnv_mirror_start, nothing created), makes the concat, loads the store, gives the
    started mirror its token-0 bitmap and resumes the gate; the queued IO replays and the
    loads go on. Over several slices the agent's order deletes the volume's stripe after
    the gate's suspend (which closed its base) and before the store: so does the hand; the
    converge makes the stripe again (same name and UUID) after the load and before the
    resume."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    gname = exp.gates[pc]
    sname = exp.stripes.get(pc)
    lvs = store_name(w, p)
    cname = concat_name(w, p, pc)
    d0 = mirror_name(w, p, p.slices[0].data_groups[0], pc)
    g0 = cl.get_gate(gname)
    rep0 = int((g0.get('counters') or {}).get('replayed') or 0)
    t0 = time.monotonic()
    cl.dnv_gate_suspend(gname, HAND_SUSPEND_MS, 'fail', nvme_sct=cn.ANA_SCT, nvme_sc=cn.ANA_SC)
    if sname is not None:
        cl.dnv_stripe_delete(sname)
    cl.bdev_lvol_unload_lvstore(lvs_name=lvs)
    cl.dnv_concat_delete(cname)
    cl.dnv_mirror_stop(d0)
    common.wait_until(lambda: cl.get_mirror(d0) is None, 30.0, 0.1,
                      'mirror %s to stop' % d0)
    g1 = _wait_queued(cl, gname)
    t_hand = time.monotonic() - t0
    m = w.mark(pc)
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: the converge over a half torn-down slice' % pc)
    sent = [rpc_line(x) for x in w.writes_since(pc, m)]
    meths = [x.split(' ')[0] for x in sent]
    wants = ['dnv_mirror_start', 'dnv_concat_create', 'bdev_lvol_load_lvstore',
             'dnv_mirror_set_data_regions', 'dnv_gate_resume']
    if sname is not None:
        wants.append('dnv_stripe_create')
    for want in wants:
        check(want in meths, '%s: the converge did not send %s: %s' % (pc, want, sent))
    made = [x for x in meths if x in ('dnv_mirror_create', 'bdev_lvol_create_lvstore',
                                      'bdev_lvol_create', 'dnv_gate_create')]
    check(not made, '%s: the converge made objects again: %s' % (pc, made))
    check(meths.index('dnv_mirror_start') < meths.index('dnv_concat_create')
          < meths.index('bdev_lvol_load_lvstore') < meths.index('dnv_gate_resume'),
          '%s: the converge\'s order: %s' % (pc, sent))
    if sname is not None:
        check(meths.index('bdev_lvol_load_lvstore') < meths.index('dnv_stripe_create')
              < meths.index('dnv_gate_resume'), '%s: the converge\'s order (the stripe after '
              'the store, before the resume): %s' % (pc, sent))
    started = [x for x in sent if x.startswith('dnv_mirror_start')]
    check(started == ['dnv_mirror_start %s' % d0], '%s: started %s, want %s only'
          % (pc, started, d0))
    paused = time.monotonic() - t0
    check(paused * 1000.0 < HAND_SUSPEND_MS, 'the gate was resumed after %.1f s, past its '
          'suspend\'s deadline' % paused)
    g2 = cl.get_gate(gname)
    rep = int((g2.get('counters') or {}).get('replayed') or 0) - rep0
    check(g2.get('state') == 'active' and not g2.get('queued') and rep >= int(g1['queued']),
          'gate %s after the converge: state %s, queued %s, replayed %d (queued %s before)'
          % (gname, g2.get('state'), g2.get('queued'), rep, g1.get('queued')))
    common.wait_resync_done(cl, d0, REGION_WAIT_S)
    for ld in lds:
        loads.wait_progress(ld, 50)
    lstatus.assert_pool_sound(w, p)
    return {'queued': g1.get('queued'), 'replayed': rep, 'hand_s': round(t_hand, 3),
            'paused_s': round(paused, 3), 'sent': sent, 'given': token0_counts(rows)}


def _wait_gate_state(cl, gname, states, timeout=10.0):
    """The gate's status once its state is one of states."""
    return common.wait_until(lambda: (lambda g: g if g.get('state') in states else None)(
        cl.get_gate(gname) or {}), timeout, 0.05, 'gate %s to be %s' % (gname, '/'.join(states)))


def _check_member_restacked(w, pool, exp, lds):
    """P-81, a mirror stopped: the data mirror stopped by hand under its live concat (against
    the agent's own order, which stops a mirror only once its concat is gone) under the hosts'
    loads. The concat's member is removed, IO on it fails and the gate holds that IO
    (hold-on-error). The next converge re-stacks the slice in place: the gate suspended (resume
    at 20 s), the store unloaded cleanly, the concat deleted, then in the same pass the mirror
    started, the concat made again, the store loaded, token 0 given and the gate resumed; the
    held IO replays and no host IO fails. Over several slices (the stripe's DESIGN 15 point 18)
    the re-stack deletes the volume's stripe after the suspend and before the unload, and
    makes it again after the load and before the resume."""
    r = w.record
    p = r.pool(pool)
    pc = prim_name(w, p)
    cl = clients(w)(pc)
    gname = exp.gates[pc]
    sname = exp.stripes.get(pc)
    cname = concat_name(w, p, pc)
    d0 = mirror_name(w, p, p.slices[0].data_groups[0], pc)
    g0 = cl.get_gate(gname)
    c0 = g0.get('counters') or {}
    t0 = time.monotonic()
    cl.dnv_mirror_stop(d0)
    common.wait_until(lambda: cl.get_mirror(d0) is None, 30.0, 0.1, 'mirror %s to stop' % d0)
    lay = bitmap.concat_layout(cl.get_concat(cname))
    gone = [m.state for m in lay if m.bdev == d0]
    check(len(gone) == 1 and gone[0] in cn.GONE_MEMBER_STATES,
          'concat %s: member %s is %s after its mirror stopped'
          % (cname, d0, gone))
    g1 = _wait_gate_state(cl, gname, ('held',))
    m = w.mark(pc)
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: the converge over a concat that lost a member' % pc,
               allow=lambda x: x['object'] == cname and 're-stacking' in x['text'])
    sent = [rpc_line(x) for x in w.writes_since(pc, m)]
    meths = [x.split(' ')[0] for x in sent]
    order = ('dnv_gate_suspend', 'bdev_lvol_unload_lvstore', 'dnv_concat_delete',
             'dnv_mirror_start', 'dnv_concat_create', 'bdev_lvol_load_lvstore',
             'dnv_mirror_set_data_regions', 'dnv_gate_resume')
    if sname is not None:
        order = ('dnv_gate_suspend', 'dnv_stripe_delete', 'bdev_lvol_unload_lvstore',
                 'dnv_concat_delete', 'dnv_mirror_start', 'dnv_concat_create',
                 'bdev_lvol_load_lvstore', 'dnv_mirror_set_data_regions', 'dnv_stripe_create',
                 'dnv_gate_resume')
    for want in order:
        check(want in meths, '%s: the re-stack did not send %s: %s' % (pc, want, sent))
    check([meths.index(x) for x in order] == sorted(meths.index(x) for x in order),
          '%s: the re-stack\'s order: %s' % (pc, sent))
    made = [x for x in meths if x in ('dnv_mirror_create', 'bdev_lvol_create_lvstore',
                                      'bdev_lvol_create', 'dnv_gate_create')]
    check(not made, '%s: the re-stack made objects again: %s' % (pc, made))
    paused = time.monotonic() - t0
    g2 = cl.get_gate(gname)
    c2 = g2.get('counters') or {}
    rep = int(c2.get('replayed') or 0) - int(c0.get('replayed') or 0)
    holds = int(c2.get('holds') or 0) - int(c0.get('holds') or 0)
    check(g2.get('state') == 'active' and not g2.get('queued') and rep > 0 and holds >= 1,
          'gate %s after the re-stack: state %s, queued %s, replayed %d, holds %d'
          % (gname, g2.get('state'), g2.get('queued'), rep, holds))
    rows = converge_cn(w, pc)
    check_rows(rows, '%s: the converge after the re-stack' % pc)
    common.wait_resync_done(cl, d0, REGION_WAIT_S)
    for ld in lds:
        loads.wait_progress(ld, 50)
    lstatus.assert_pool_sound(w, p)
    return {'held': {k: g1.get(k) for k in ('queued', 'hold')}, 'replayed': rep,
            'holds': holds, 'paused_s': round(paused, 3), 'sent': sent}


def _load_failures(ld):
    """Failed IOs a running load has counted so far."""
    if isinstance(ld, loads.KernelLoad):
        st = ld.status()
    else:
        st = ld.last_status or {}
    return sum(int(st.get(k) or 0) for k in ('write_failures', 'read_failures',
                                             'submit_failures'))


def _check_lab_stopped(w, pool, lds, stop_s):
    """P-65 and P-66: every lab agent idle and every bitmap responder stopped for stop_s while
    the hosts' journaled loads run: no RPC reaches any CN or DN, the loads go on without a
    failed IO; then the lab restarts (new agents over the same node files) and their first
    converge on every node sends read methods only; the pool is sound."""
    r = w.record
    p = r.pool(pool)
    for n in w.cn_names():
        cn.agent(w, n).stop_responders()
    w.stop_responders()
    alive = [x.mirror for x in w.responders if x.is_alive()]
    check(not alive, 'bitmap responders still run: %s' % alive)
    m = marks(w)
    ios0 = {ld.name: ld.ios() for ld in lds}
    t0 = time.monotonic()
    samples = []
    while True:
        left = stop_s - (time.monotonic() - t0)
        if left <= 0:
            break
        time.sleep(min(STOP_SAMPLE_S, left))
        fails = {ld.name: _load_failures(ld) for ld in lds}
        samples.append({'s': round(time.monotonic() - t0, 1),
                        'ios': {ld.name: ld.ios() for ld in lds}})
        check(not any(fails.values()), 'with the lab stopped, a load counted failed IOs: %s'
              % fails)
    stopped_s = time.monotonic() - t0
    for n, mk in m.items():
        recs = w.rpc_log(n).since(mk)
        check(not recs, '%s got %d RPCs while the lab was stopped: %s'
              % (n, len(recs), [rpc_line(x) for x in recs[:5]]))
    ios = {ld.name: ld.ios() - ios0[ld.name] for ld in lds}
    check(all(v > 0 for v in ios.values()), 'a load stood still while the lab was stopped: %s'
          % ios)
    for d in w.dn_names():
        dn.new_agent(w, d)
    for c in w.cn_names():
        cn.new_agent(w, c)
    first = _idle_pass(w, 'the first converge after the lab\'s stop')
    lstatus.assert_pool_sound(w, p)
    return {'stopped_s': round(stopped_s, 1), 'ios': ios, 'samples': samples,
            'first_converge_reads': first}


def converge_sweep(w, name=DEFAULT_POOL, size_mib=128):
    """The converge over what it did not make and what it left half done (R36; P-65, P-66,
    P-80, P-81): the DNs finish two leg exports left half made; on the primary, the CN's sweep
    removes dnv orphans made by hand once past the grace and nothing it cannot attribute; a
    gate suspended by hand is resumed; a slice left half torn down (gate suspended, store
    unloaded, concat deleted, data mirror stopped) is rebuilt and its gate resumed; a data
    mirror stopped under its live concat is re-stacked in place while the gate holds the
    failed IO; every lab agent stopped for --stop-s under the hosts' writers changes nothing,
    and new agents' first converge reads only. Journaled loads through the kernel host and
    the host process run from the volume's export to the end: no failed IO, nothing lost, no
    kernel path or I/O error line."""
    start_world(w)
    r = w.record
    half = {}

    def prefill(w_, p_):
        half.update(_half_done_exports(w_, p_))
        return None
    res = create_pool(w, name, prefill=prefill)
    p = r.pool(name)
    out = Result(dn_half_done=_check_half_done_exports(w, p, half, res))
    exp = export_volume(w, p, 'v1', size_mib)
    kh = kernel_host(w)
    sh = spdk_host(w)
    attach_spdk(w, sh, exp)
    kmark = None
    half_blocks = exp.blocks // 2
    lds = [loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='sweep_s', offset=0,
                                    num=half_blocks, assume_zero=True, qd=SWEEP_LOAD_QD)]
    if kh is not None:
        connect_kernel(w, kh, exp)
        kmark = kh.klog.mark('converge_sweep: loads start')
        lds.append(loads.KernelLoad.for_world(w, kh, exp.nqn, exp.nsid, name='sweep_k',
                                              offset=half_blocks, num=half_blocks,
                                              assume_zero=True, threads=SWEEP_KLOAD_THREADS))
    for ld in lds:
        ld.start()
    for ld in lds:
        loads.wait_progress(ld, 100)
    out['cn_sweep'] = _check_cn_sweep(w, p)
    out['gate_resumed'] = _check_gate_resumed(w, p, exp, lds)
    out['restack_resumed'] = _check_restack_resumed(w, p, exp, lds)
    out['member_restacked'] = _check_member_restacked(w, p, exp, lds)
    out['lab_stopped'] = _check_lab_stopped(w, p, lds, float(w.args.stop_s))
    stats = {}
    for ld in lds:
        stats[ld.name] = ld.stop()
        ld.assert_clean()
    lds[0].verify(record=True)
    if kh is not None:
        lds[1].verify(record=False)
        errs = lhost.kernel_errors(kh.klog.findings(kmark))
        check(not errs, 'the kernel log shows path or I/O errors: %s' % ' | '.join(errs[:8]))
    out['loads'] = {n: {k: (st or {}).get(k) for k in ('ios', 'writes', 'reads', 'max_pause_ms')}
                    for n, st in stats.items()}
    out['host'] = 'kernel' if kh is not None else 'spdk'
    w.save_flow(converge_sweep=out)
    finish(w, kh, sh)
    return out


# M4_FLOWS: this module's flows in the suite's order (lab/tests/run_lab.py,
# scripts/vm-run.sh LANE_CASES[lab])
M4_FLOWS = ('dn_role', 'pool_create_delete', 'volume_create_delete', 'host_io', 'growth',
            'data_bitmap', 'discard', 'no_space', 'status', 'converge_idempotent', 'auto_grow',
            'converge_sweep')
