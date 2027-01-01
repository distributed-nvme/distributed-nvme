#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The lab's lane suite: every flow of the lab as a case of the suite "lab", 65 at one slice.

Each case runs one flow of lab/dnvlab/flows*.py in a World of its own (lab/dnvlab/world.py):
two CNs and three DNs, each a dnv_tgt started from the stage with its role's start-up config
and the lane layout's cores, memory and ports, with dnv's Go agent (the stage's
dnv-agent-test) beside it, which the flow drives over its gRPC as the scripted worker, and the
host process; the control-plane record in <case>/etcd.json, each agent's local store and test
hooks in <case>/agents/<node>/ and its log in <case>/agent-<node>.log, the RPCs the checks sent
to each node in <case>/rpc-<node>.jsonl and the flow's measurements in <case>/flow.json. A case
passes when its flow's checks hold, every pool is sound at its end, everything the case made is
deleted with nothing of it left on any node and every DN store all free, and no process exited
early or reported a sanitizer finding.

Run it on the lane only, from a stage (scripts/vm-run.sh lab, or lab-<case> for one case):
python/dnv_lane.py refuses to run without the test-VM marker and re-executes it as root. It
prints one "DNV-RESULT lab.<case> PASS|FAIL reps=<K> failed=<n>" line per case;
scripts/vm-run.sh compares them with LANE_CASES[lab].

The cases of lab/dnvlab/flows.py (flows.M4_FLOWS), in order (one slice per pool):
  dn_role               a 512-byte disk without the option blk4k (and the option over 4096)
                        refused; a DN killed and restarted with its files, then with them
                        lost: same sides, only the stored host admitted; a higher term before
                        the primary's fence (depose, resume); the DN sweep's grace
  pool_create_delete    sides over stale content and another array's superblock, exports,
                        fence host, mirrors, concat, store; a foreign host refused; the delete
                        gives every DN cluster back
  volume_create_delete  subsystem, thin volume, gates and namespaces on both cntlrs; zeros;
                        an lvol holding data never adopted; a new ss id under the same NQN
  host_io               identity and paths at the kernel host; isolation with raw leg reads
                        on the DNs; journaled loads through both hosts; Write Zeroes
  growth                a data mirror appended and the store grown under a journaled load
  data_bitmap           F3 and F4 exact; token 0 after a mirror start; a request answered
  discard               discards free whole clusters; fstrim; a deleted volume's clusters
  no_space              a write past a full store waits in the gate for the pool's gate
                        hold, then Capacity Exceeded; a grow resumes it in its pass; a stuck
                        store (several slices) answers within a second; at the ceiling at once
  status                every status read against the record; the "pool sound" predicate
                        names each break, and the converge repairs it
  converge_idempotent   converges with nothing to do issue reads only; stale syncups refused
  auto_grow             the worker's auto-grow reaction under journaled loads: one data group
                        per crossing of the mark, none past the pool's limit; the metadata
                        warning
  converge_sweep        half-done DN exports finished; the CN's sweep of hand-made orphans; a
                        gate suspended by hand and a half torn-down slice resumed; a mirror
                        stopped under its concat re-stacked; the lab stopped under the hosts'
                        writers (--stop-s), then reads only

The failover cases (lab/dnvlab/flows_m5.py), after them, in order; each runs its failovers under
the host check (both journaled loads, verified twice, the kernel log, the paths: "a pause, not an
error"), with the CNs started with dup_host_policy restrict_per_listener unless --cn-dup-host
allow:
  standby               a standby's exact objects and bare state; one added to a serving
                        pool; its process killed and started again
  planned_handover      A to B and back (exact release RPCs, clean starts and load, the lease
                        wait, the pause); a release that finds its gate suspended
  takeover              kill -9 under the fresh-cluster writer, bsinspect, the takeover time;
                        a DN restarted inside the fence; a fence held at one DN; three pools
                        and one CN cut off (its world: a loopback address per process)
  deposed_primary       fenced while serving (DN-side counters flat from each confirmation, a
                        single-path host waits); deposed while its legs still admit it (counters
                        and leg bytes flat from its freeze to its last detach); hung (SIGSTOP);
                        a stale stack torn down first, also with the node's files lost
  host_acl              an empty list admits nobody, a grant exactly that host; one NQN, two
                        pools
  host_cut              a host cut (its IO fails, the other untouched); a cut while a gate
                        holds IO waits; an emptied list; a reconnect during a hold refused
  park                  a park longer than the host IO timeout is a pause; across a handover;
                        parked wins over read-only
  read_only             reads served, writes refused through both hosts, the legs unchanged;
                        across a handover
  teardown_ladder       no_thinpool under IO is a pause; the whole ladder, each rung exact;
                        teardown under IO, a stopped DN, a leg bdev claimed by hand

The leg-operation cases (lab/dnvlab/flows_m6.py), after them, in order; each compares every leg's
data area raw after every operation and checks that each copy skipped the regions the data
bitmap marks empty; the 3-leg cases add dn4 (a fourth DN), the forced starts run 2-leg pools on
dn1 and dn2:
  md_leg_fail_readd     a metadata leg failed by an error, by a lost export, and held across
                        an unclean restart: catch-up, catch-up after a REMOVE, compare
  data_leg_fail_readd   a DN killed and back (both its legs caught up), an error under a data
                        leg, foreign bytes in a volume, an unclean restart with a DN down
  leg_deadline          a slow leg stays, a stuck one goes at the deadline, a 1 s cut of every
                        leg fails none, an idle cut leg goes by the probe, a silent DN
  md_leg_replace        a replace cancelled, a replace to dn4 whose copy source goes silent,
                        the new leg alone serving across an unclean restart
  data_leg_replace      F3 during a held allocation answered to a replace, the destination
                        killed mid-copy and the replace again, discards during the copy, the
                        skip in full, a replacement side holding a superblock, wiped by the
                        replace, the new leg alone serving
  leg_repair            a dead DN's legs of both mirrors repaired onto dn4, remove then add
  leg_repair_restart    a takeover between such a repair's remove and its add: each start
                        refuses the removed old leg by name and starts again without it
  scrub                 clean scrubs, a corrupted data and metadata copy found and repaired,
                        a read error during a scrub
  md_forced_start       the start rule; the in-sync leg dying during a repair copy, the
  data_forced_start     lab's and the mirror's refusals, the forced start with a fresh term,
                        the repair finished add then remove; a leg of another lineage

The snapshot cases (lab/dnvlab/flows_m7.py), after the leg-operation cases, in order; each starts
as the failover cases do and checks the pool's snapshots before its end (no hidden snapshot with
at most one clone, no torn file on the primary, no suspect store, the space adding up):
  snapshot              a snapshot under journaled loads through both hosts against the
                        barrier's cuts, again after copy-on-write; its RPCs, the gate's suspend
                        counter, both hosts' pauses below the deadline; a quiescent snapshot
                        byte-identical to its origin as read right before the take; the legs
                        equal
  snapshot_diverge      the origin and its snapshot volume (a second namespace) written apart,
                        each against its own journal, across a handover and a takeover back;
                        the space; a discard of a cluster the origin holds frees nothing; the
                        cluster owners
  snapshot_torn         kills of the primary at each stage of a take (after the suspend,
                        between snapshot and clone, after the clones, after the made note) and an
                        agent stopped in the window: torn snapshots deleted and taken again,
                        never finished; the origin intact; no false torn; a takeover's take
                        with no barrier, its load within the failover cases' takeover pause
                        guard
  snapshot_delete_order origin first, snapshot first, a tree in two seeded random orders: the
                        hidden snapshots go once one clone is left, survivors verify, the store
                        back to its baseline; the cluster owners

The stripe case (dnv_stripe, lab/dnvlab/flows_m8.py), after the snapshot cases; its pool has
four slices whatever --slices says:
  stripe_no_space       one full slice of four, auto-grow off: Capacity Exceeded at once through
                        both hosts for a new cluster on it and for a write across a unit end
                        into the next member, writes elsewhere and an overwrite fine, the gate
                        holds nothing; after a growth of that slice the writes succeed

The clone and transfer cases (lab/dnvlab/flows_m10.py), after it, in order; each starts as the
failover cases do, with a source pool p1 and a destination pool p2:
  transfer              a served origin's has-data read refused until it is parked;
                        it and a volume without a namespace exported under their transfers'
                        own NQN and identity, read-only, to the destination's host NQNs only;
                        a takeover of a pool with no namespace judged by the agent's
                        lease_waited and a raw compare (decision row 75); the export rebuilt
                        after a handover of the source pool
  clone                 served at once; writes and discards before the copy, the command size
                        limit through the kernel host during it, a load, the discard race rounds
                        under the running hydration; after the detach the source plus the
                        writes, a discard alone not remembered, holes zeros and unallocated,
                        the legs equal
  clone_takeover        the destination's primary killed a quarter into a running copy: the
                        clone not degraded on the new primary, which hydrates no cluster
                        mapped at the kill; the legs equal
  clone_force_delete    (a) a clone deleted with force a share into its copy, under a load:
                        detached under the gates' suspend with no final check before the
                        record drops it, copied clusters kept, the others zeros; (b, c, d) one
                        takeover: the detached clone kept with no source, a clone latched
                        before the kill detached by the new primary, a volume whose clone the
                        record dropped refused as degraded until its delete
  clone_source          (a) the transfer's listener removed for 4 s while the clone hydrates:
                        the hydrator waits, reads of clusters not copied are held, then
                        complete; (c) the listener's packets dropped (silent): the agent's
                        reset at 10 s, a copied cluster read at once; (b) a handover of the
                        source pool with hydrate calls across it; (e) a source slowed by a
                        read limit: a hydrate call past 10 s is slow, not reset
  clone_snapshot        a snapshot of the hydrating clone waits (a pending row), and is taken
                        after the detach
  live_migration        a served volume moved to p2 under the same NQN and identity, disjoint
                        cntlid ranges, the host's load across the park and the move

The single-path case (lab/dnvlab/flows_m11.py), after them:
  single_path           the kernel host on one path to the primary: a write in flight waits,
                        never fails, when the primary is deposed (it completes once a path to
                        the new primary exists) and at no_thinpool (once the pool is back)
The cases the Go agents add (lab/dnvlab/flows_go.py, its GO_FLOWS, declared by
flows_go.register), after them, at one slice only but the last: agent_restart,
data_plane_restart, reply_codes, hold_flip_handover, non_destructive_create (core cases), then
shared_dn_process, store_full, dn_disk_error, dn_side_held, attach_silent_dn, group_cut_long,
metadata_damage, volume_lost, handover_waits_served, release_unserved, forced_start_once,
clone_agent_restart, dn_partition, crafted_store_image, gate_hold_resumed, and shared_volume, at
several slices too (that module's docstring says what each shows).
(The consistency campaign is a suite of its own: lab/campaign/run_campaign.py.)

Several slices (--slices 2 or 4; stripe/design/DESIGN.md 13.4): the cases of flows.py, the
failover and the snapshot cases, clone, clone_takeover and clone_force_delete, and shared_volume
run with the same names, every pool over that many slices (each volume a dnv_stripe over its
slices' lvols; a clone's lvols over member views), the checks of the one slice made for each
slice: 30 cases at four slices. The leg-operation cases, transfer, clone_source, clone_snapshot and
live_migration, single_path and the other cases of flows_go.py are recorded at one slice only
(flows_go.ONE_SLICE_FLOWS): at --slices above 1 each fails at once, before any process starts,
naming the reason; scripts/vm-run.sh runs a lab run at several slices without them (its
LAB_ONE_SLICE) and refuses one that names them.

The lab's options (world.add_args, then failover.add_args, then flows_m7.add_args, then
flows_m10.add_args) follow the runner's own; --list prints the cases.
"""

import os
import sys

sys.dont_write_bytecode = True

_LAB_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _LAB_DIR not in sys.path:
    sys.path.insert(0, _LAB_DIR)

import dnvlab  # noqa: E402,F401  (puts python/ and the mirror harness on sys.path)
import dnv_lane  # noqa: E402
from common import TestFail  # noqa: E402  (mirror/test/harness)
from dnvlab import failover, flows, flows_m5, flows_m6, flows_m7, flows_m8, flows_m10  # noqa: E402,E501
from dnvlab import flows_m11  # noqa: E402
from dnvlab import flows_go  # noqa: E402
from dnvlab import world  # noqa: E402

S = dnv_lane.Suite('lab', __doc__)


def run_flow(ctx, fn, **kw):
    """One flow in a World of its own, with the options the flow cannot run without (its
    world_needs, over the run's); the World closes (cleanups, processes, the DN images of a
    case that passed) whatever happens."""
    with world.World(ctx, needs=getattr(fn, 'world_needs', None)) as w:
        return fn(w, **kw)


@S.case('dn_role')
def dn_role(ctx):
    """The DN role: a 512-byte disk without the disk option blk4k (and the option over a
    4096-byte disk) refused before anything is made; with the primary's process down, a DN
    killed and started again with its node files, then with them lost (the same sides, only
    the stored term's host admitted); a higher term before the primary's fence (depose; the
    primary, started again, resumes the fence); the DN sweep."""
    run_flow(ctx, flows.dn_role)


@S.case('pool_create_delete')
def pool_create_delete(ctx):
    """Pool create over sides holding stale content and another array's superblock (sides,
    exports, fence host, legs, mirrors, concat, store), a foreign host refused, and the delete
    leaving nothing."""
    run_flow(ctx, flows.pool_create_delete)


@S.case('volume_create_delete')
def volume_create_delete(ctx):
    """Subsystem, thin volume and namespace on both cntlrs; a new volume reads zeros; an lvol
    holding data is never adopted; a new ss id under the same NQN; delete."""
    run_flow(ctx, flows.volume_create_delete)


@S.case('host_io')
def host_io(ctx):
    """Kernel host identity and paths, isolation with raw reads of every leg, journaled loads
    through both hosts, a 4 MiB IO, Write Zeroes as a command."""
    run_flow(ctx, flows.host_io)


@S.case('growth')
def growth(ctx):
    """A data mirror appended and the store grown under a journaled load; new clusters land on
    the new mirror without a first sync."""
    run_flow(ctx, flows.growth)


@S.case('data_bitmap')
def data_bitmap(ctx):
    """F3 and F4 exact; token 0 after a mirror start marks the used regions; a new leg's
    request answered with its token and only those regions copied."""
    run_flow(ctx, flows.data_bitmap)


@S.case('discard')
def discard(ctx):
    """Host discards free whole clusters (F3, F4, free count); fstrim; a deleted volume gives
    its clusters back."""
    run_flow(ctx, flows.discard)


@S.case('no_space')
def no_space(ctx):
    """A write past a full store waits in the gate for the pool's gate hold, then Capacity
    Exceeded; a grow resumes it in its pass; a stuck store (several slices) answers within a
    second; at the ceiling at once."""
    run_flow(ctx, flows.no_space)


@S.case('status')
def status(ctx):
    """Every status RPC against the record; the pool-sound predicate names each break and the
    converge repairs it."""
    run_flow(ctx, flows.status)


@S.case('converge_idempotent')
def converge_idempotent(ctx):
    """Converges with nothing to do, with new revisions, and by new agents issue reads only,
    under host loads; stale syncups are refused."""
    run_flow(ctx, flows.converge_idempotent)


@S.case('auto_grow')
def auto_grow(ctx):
    """The worker polls the primary's store (free clusters, metadata pages) and grows a slice
    past the mark by exactly one data group, under journaled loads through the kernel host;
    two crossings, two growths; a third at the pool's limit refused with no RPC; the
    metadata warning."""
    run_flow(ctx, flows.auto_grow)


@S.case('converge_sweep')
def converge_sweep(ctx):
    """Half-done leg exports finished by the DNs; the CN's sweep removes dnv orphans past the
    grace and nothing it cannot attribute; a gate suspended by hand and a slice left half torn
    down are resumed by the next converge, and a mirror stopped under its concat is re-stacked;
    every lab agent stopped for --stop-s under the hosts' writers, then new agents read only."""
    run_flow(ctx, flows.converge_sweep)


@S.case('standby')
def standby(ctx):
    """A standby's exact RPCs and bare state (gate without base or lease, a read through it ANA
    Inaccessible, no DN admitting it); a standby added to a serving pool joins the head without
    a pause; its process killed and started again."""
    run_flow(ctx, flows_m5.standby)


@S.case('planned_handover')
def planned_handover(ctx):
    """A to B and back under the host check: the release's exact RPCs, clean starts and load,
    the lease wait, the pause; a release that finds its gate suspended."""
    run_flow(ctx, flows_m5.planned_handover)


@S.case('takeover')
def takeover(ctx):
    """kill -9 of the primary under the fresh-cluster writer, bsinspect of the metadata, the
    takeover time; a DN restarted inside the fence; a fence held at one DN; three pools and
    one CN cut off, in a world with a loopback address per process."""
    run_flow(ctx, flows_m5.takeover)


@S.case('deposed_primary')
def deposed_primary(ctx):
    """A deposed primary writes nothing to a leg: fenced while serving, deposed while its legs
    still admit it, hung; a single-path host waits; a stale stack torn down first."""
    run_flow(ctx, flows_m5.deposed_primary)


@S.case('host_acl')
def host_acl(ctx):
    """An empty host list admits nobody, a grant exactly that host; two pools naming one NQN."""
    run_flow(ctx, flows_m5.host_acl)


@S.case('host_cut')
def host_cut(ctx):
    """A host cut on both CNs, the other untouched; a cut while a gate holds IO waits; an
    emptied list; a reconnect during a hold refused under restrict_per_listener."""
    run_flow(ctx, flows_m5.host_cut)


@S.case('park')
def park(ctx):
    """A park longer than the host IO timeout is a pause; parked across a handover; parked wins
    over read-only."""
    run_flow(ctx, flows_m5.park)


@S.case('read_only')
def read_only(ctx):
    """Read-only serves reads and refuses writes, unmaps and Write Zeroes through both hosts,
    the legs unchanged; across a handover."""
    run_flow(ctx, flows_m5.read_only)


@S.case('teardown_ladder')
def teardown_ladder(ctx):
    """no_thinpool under IO is a pause; every rung down to disable and back exact on every
    node; teardown under IO, with a stopped DN and a leg bdev claimed by hand."""
    run_flow(ctx, flows_m5.teardown_ladder)


def one_slice_only(ctx, name):
    """The leg-operation cases, four of the clone and transfer cases and single_path are recorded
    at one slice only (flows_m11.ONE_SLICE_FLOWS): at --slices above 1 the case fails here,
    before any process starts."""
    slices = world.options(getattr(ctx, 'args', None)).slices
    if isinstance(slices, int) and slices != 1 and name in flows_m11.ONE_SLICE_FLOWS:
        rest = flows_m10.M10_ONE_SLICE + flows_m11.M11_FLOWS
        raise TestFail('lab.%s runs at one slice only (--slices %d): the leg operations, %s and '
                       '%s are recorded at one slice (flows_m11.ONE_SLICE_FLOWS; '
                       'scripts/vm-run.sh leaves them out of a run at several slices)'
                       % (name, slices, ', '.join(rest[:-1]), rest[-1]))


def run_m6(ctx, name):
    """A leg-operation flow in a World of its own topology (flows_m6.M6_WORLD: dn4, or none,
    whatever --dn4 says: the World's needs, over the run's options, as run_flow's world_needs);
    refused at several slices (one_slice_only)."""
    one_slice_only(ctx, name)
    with world.World(ctx, needs=flows_m6.M6_WORLD[name]) as w:
        return getattr(flows_m6, name)(w)


@S.case('md_leg_fail_readd')
def md_leg_fail_readd(ctx):
    """A metadata leg: a write error (catch-up), its export gone past ctrlr_loss_timeout_sec
    (catch-up after the REMOVE), held across an unclean restart (compare)."""
    run_m6(ctx, 'md_leg_fail_readd')


@S.case('data_leg_fail_readd')
def data_leg_fail_readd(ctx):
    """A DN killed and back within 5 s, a write error under a data leg, foreign bytes in a
    volume, an unclean restart served with a DN down, then compare re-adds."""
    run_m6(ctx, 'data_leg_fail_readd')


@S.case('leg_deadline')
def leg_deadline(ctx):
    """A slow leg stays; a stuck leg goes at the deadline; a 1 s cut of every leg fails none;
    an idle cut leg goes by the lease probe; a silent DN under synced writes."""
    run_m6(ctx, 'leg_deadline')


@S.case('md_leg_replace')
def md_leg_replace(ctx):
    """A metadata leg's replace cancelled; replaced onto dn4 while the copy's source goes
    silent; the new leg alone serving across an unclean restart."""
    run_m6(ctx, 'md_leg_replace')


@S.case('data_leg_replace')
def data_leg_replace(ctx):
    """F3 during a held allocation answered to a replace; the destination killed mid-copy;
    discards during the copy; the skip of empty regions; a replacement side holding a
    superblock, wiped by the replace; the new leg alone serving."""
    run_m6(ctx, 'data_leg_replace')


@S.case('leg_repair')
def leg_repair(ctx):
    """A dead DN's legs of both mirrors repaired onto dn4, remove then add, at once."""
    run_m6(ctx, 'leg_repair')


@S.case('leg_repair_restart')
def leg_repair_restart(ctx):
    """A takeover between the remove and the add of a repair at three legs, both mirrors: the
    new primary's start refuses the removed old leg (ENOENT), starts again without it with no
    error row, then the adds and fills."""
    run_m6(ctx, 'leg_repair_restart')


@S.case('scrub')
def scrub(ctx):
    """Clean scrubs over the data bitmap; a corrupted data and metadata copy found, repaired;
    a read error during a scrub."""
    run_m6(ctx, 'scrub')


@S.case('md_forced_start')
def md_forced_start(ctx):
    """The start rule; the metadata mirror's in-sync leg dying during a repair copy, the
    refusals, the forced start with a fresh term; a leg of another lineage."""
    run_m6(ctx, 'md_forced_start')


@S.case('data_forced_start')
def data_forced_start(ctx):
    """As md_forced_start for the data mirror."""
    run_m6(ctx, 'data_forced_start')


@S.case('snapshot')
def snapshot(ctx):
    """A snapshot under journaled loads through both hosts holds the origin at the barrier (the
    journals cut at the suspend); a quiescent one is byte-identical to it."""
    run_flow(ctx, flows_m7.snapshot)


@S.case('snapshot_diverge')
def snapshot_diverge(ctx):
    """The origin and its snapshot volume diverge independently, also across a handover and a
    takeover; a discard on the origin frees nothing; the cluster owners."""
    run_flow(ctx, flows_m7.snapshot_diverge)


@S.case('snapshot_torn')
def snapshot_torn(ctx):
    """A snapshot split by a kill of the primary, or by an agent stopped in its window, is
    found torn, deleted and taken again, never finished; no false torn."""
    run_flow(ctx, flows_m7.snapshot_torn)


@S.case('snapshot_delete_order')
def snapshot_delete_order(ctx):
    """Snapshot and origin deleted in either order, a tree in seeded random orders: the hidden
    snapshots go once one clone is left; the store back to its baseline."""
    run_flow(ctx, flows_m7.snapshot_delete_order)


@S.case('stripe_no_space')
def stripe_no_space(ctx):
    """One full slice of four: Capacity Exceeded at once through both hosts for a new cluster
    on it and for a write across a unit end into the next member, writes elsewhere and an
    overwrite fine, the gate holds nothing; after a growth of that slice the writes succeed.
    Four slices whatever --slices says."""
    run_flow(ctx, flows_m8.stripe_no_space)


@S.case('transfer')
def transfer(ctx):
    """A volume exported under the transfer's own NQN and identity, read-only, to the
    destination's host only; a volume with no namespace; the export rebuilt after a handover of
    the source pool. One slice."""
    one_slice_only(ctx, 'transfer')
    run_flow(ctx, flows_m10.transfer)


@S.case('clone')
def clone(ctx):
    """A clone served at once, filled in the background over the source's has-data clusters,
    detached: the source plus the writes made meanwhile, holes zeros and unallocated, a discard
    never undoes a later write; the command size limit through it."""
    run_flow(ctx, flows_m10.clone)


@S.case('clone_takeover')
def clone_takeover(ctx):
    """The destination's primary killed in mid-clone: the standby makes the source and the
    views before its stores load, the clone not degraded, hydration goes on, the journaled load
    loses nothing (the takeover in mid-clone that decision row 24 names)."""
    run_flow(ctx, flows_m10.clone_takeover)


@S.case('clone_force_delete')
def clone_force_delete(ctx):
    """A clone deleted with force a share into its copy: detached from its source, with no
    final check, before the record drops it, the copied clusters kept and the others zeros; one
    takeover: the detached clone kept with no source, a clone latched before the kill detached
    by the new primary, a volume whose clone the record dropped refused as degraded until its
    delete."""
    run_flow(ctx, flows_m10.clone_force_delete)


@S.case('clone_source')
def clone_source(ctx):
    """The source's export cut and given back in mid-clone: hydration waits, host reads held
    and completed; the source's path silent: the agent's reset at the keep-alive timeout
    (decision row 73); a handover of the source pool in mid-clone; a source slowed by a read
    limit, whose hydrate call runs past its bound: slow, not reset. One slice."""
    one_slice_only(ctx, 'clone_source')
    run_flow(ctx, flows_m10.clone_source)


@S.case('clone_snapshot')
def clone_snapshot(ctx):
    """A snapshot asked for on a hydrating volume waits, and is taken after the detach. One slice."""
    one_slice_only(ctx, 'clone_snapshot')
    run_flow(ctx, flows_m10.clone_snapshot)


@S.case('live_migration')
def live_migration(ctx):
    """A volume moved to another pool under the same NQN and namespace identity, disjoint
    cntlid ranges, the host's IO moved at the park with nothing lost. One slice."""
    one_slice_only(ctx, 'live_migration')
    run_flow(ctx, flows_m10.live_migration)


@S.case('single_path')
def single_path(ctx):
    """The kernel host on one path to the primary: a write in flight waits, never fails, when
    the primary is deposed (completing once a path to the new primary exists) and when the
    pool goes down to a teardown level (completing once it is back) (decision row 25, items (16)
    and (17)). One slice."""
    one_slice_only(ctx, 'single_path')
    run_flow(ctx, flows_m11.single_path)


flows_go.register(S, run_flow)


def add_args(ap):
    """The lab's options: world's, then the failover cases' (failover.add_args), then the
    snapshot cases' (flows_m7.add_args), then the clone and transfer cases' (flows_m10.add_args)."""
    world.add_args(ap)
    failover.add_args(ap)
    flows_m7.add_args(ap)
    flows_m10.add_args(ap)


if __name__ == '__main__':
    sys.exit(S.main(extra_args=add_args))
