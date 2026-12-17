<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# The lab

The lab is the Python that plays dnv's agents and worker over JSON-RPC on the lane. It starts the
`dnv_tgt` processes of a small cluster (two CNs, three DNs, a host process), keeps the
control-plane record that etcd keeps on `main`, hands each node its whole desired state (a
syncup), and runs that node's converge: probe by RPC, build what is missing bottom-up, sweep what
is not wanted. Each node keeps its term and desired state in files of its own, as `main`'s agents
keep their local store. Every flow (create a pool, a volume, grow a slice, take over...) is a
function, a case of the lane suite `lab`, and a section of the full-stack feature map
(`FEATURE_MAP.md` of the full-stack docs), which records the RPC sequence and the status fields
each flow uses. The agents are written so that porting them to Go is mechanical: they use
`main`'s object names, ids and formats wherever SPDK can hold them.

Start with the top-level [README.md](../README.md) for the rules: the lab is a test program and
runs **only on the lane, from a stage**, never on the build host (rule 1). Only its pure modules
(names, sizes, the bitmap mapping) and their unit tests run anywhere.

## What it holds

The package's core: the names, the sizes, the recording RPC client, the control-plane record, the
node files, the data-bitmap mapping and its responders, the lane topology, the status predicates,
the DN and CN agents, the hosts and the journaled loads. On the core, each feature area adds its
flows and the agents' and the worker's code they need. The suffix `_mN` of a module's name, in
`dnvlab/` and in `tests/unit/`, says which area the module belongs to (a module without one is of
the core, or names its area itself: `failover.py`, `legs.py`, `snapshots.py`, `stripes.py`,
`clones.py`, `campaign.py`, `hazard.py`); the tuple of an area's cases carries the same number
(`flows.M4_FLOWS`, `flows_m5.M5_FLOWS`, and so on):

| Suffix | Feature area | Modules |
|---|---|---|
| none | the core flows: a DN's role, pools, volumes, host IO, growth and auto-grow, the data bitmap, discard, no space, status, the converge and the sweep | `flows.py` (`M4_FLOWS`) and the core modules |
| `_m5` | failover: standby, handover, takeover, the deposed primary, host ACL and cut, park, the read-only level, the teardown ladder | `flows_m5.py`; `test_cn_m5.py`, `test_flows_m5.py` |
| `_m6` | leg operations: fail and re-add, the leg deadline, replace, repair, scrub, the forced starts | `flows_m6.py`, `faults_m6.py`; `test_bitmap_m6.py`, `test_cn_m6.py`, `test_dn_m6.py`, `test_flows_m6.py`, `test_lease_m6.py`, `test_record_m6.py`, `test_world_m6.py` |
| `_m7` | snapshots | `flows_m7.py` |
| `_m8` | several slices: the flows at four slices, the stripe, `stripe_no_space` | `flows_m8.py`; `test_cn_m8.py`, `test_flows_m8.py` |
| `_m10` | clone and transfer, live migration | `flows_m10.py` |
| `_m11` | a Linux host on a single path, and the list of the cases that run at one slice only | `flows_m11.py` |

**Failover** (`dnvlab/flows_m5.py`, nine cases): the faults (`dnvlab/faults.py`), the inspection
(`dnvlab/inspect.py`), the host check (`dnvlab/hostcheck.py`) and the worker's failover steps
(`dnvlab/failover.py`), with park, an added cntlr and the timeline events in the record and the CN
agent.

**Leg operations** (`dnvlab/flows_m6.py`, nine cases, at one slice only): the legs' roles in the
record, the CN agent's leg step (`dnvlab/legs.py`: re-add, add, replace, remove, fail, the forced
start, the scrub), test wrappers the DN agent makes itself, the lease wait counted from the legs a
start was given, the worker's leg operations (`dnvlab/legflows.py`, `dnvlab/faults_m6.py`) and the
oracle (a raw compare of every leg's data area, the checks that a copy skipped the regions the
data bitmap marks empty: `dnvlab/oracle.py`). Section 6 of the feature map, from 6.22, says what
each case does and checks.

**Snapshots** (`dnvlab/flows_m7.py`, four cases): the CN agent's step 11b (`dnvlab/snapshots.py`:
torn deletes, the GC of hidden snapshots, takes under a gate barrier), the record's rules for
snapshot volumes and the cluster-owner check of a metadata image (`dnvlab/owners.py`). A gate of a
dropped namespace still on the origin is in the barrier. Section 6 of the feature map, from 6.31,
says what each case does and checks.

**Several slices** (`dnvlab/flows_m8.py`, `dnvlab/stripes.py`): a pool keeps a stripe unit
(`main`'s `FitStripe`), a volume over N > 1 slices is a whole number of N x max(unit, cluster), and
the CN agent puts it on a `dnv_stripe` over its slices' lvols in slice order, which the gate
attaches; it adopts a stripe only as the record has it, and tears stripes down after the gates and
before the lvols and the stores (a volume delete, the sweep, a release, the deposed teardown, the
ladder's `no_thinpool` rung, a re-stack). Snapshots run over every slice under one barrier, the
snapshot volume a stripe over its clones. At one slice there is no stripe and no `dnv_stripe`
call. The flows run at 1, 2 or 4 slices (`flows.FLOW_SLICES`;
[stripe/design/DESIGN.md](../stripe/design/DESIGN.md) section 13.4): the cases of `flows.py`,
`flows_m5.py` and `flows_m7.py`, and `clone` and `clone_takeover`, keep their names with
`--slices 4` and check per slice what they check of the one slice, predicted only by the stripe's
map (`flows.locate_cluster` and its kin); `stripe_no_space` (always four slices) fills one slice of
four and wants Capacity Exceeded at both hosts, also for a write across a unit end into the next
member. Section 6 of the feature map, "The cases at four slices" and 6.35, says what each case
checks at four slices.

**The lease skip and the timers**: the slice stores' metadata ratio is 10 (`--md-ratio`; decision
row 138 of [docs/DECISIONS.md](../docs/DECISIONS.md)); a DN's own store keeps SPDK's 100, and the
leg-operation cases' pool keeps 100 (`flows_m6.M6_RATIO`; [open_questions.md](../open_questions.md)
A2). A pool's lease is 4 s and its leg deadline 2 s (`--lease-ms`, `--deadline-ms`), the margin
3 s (`cn.LEASE_MARGIN_S`), and the timer rule has two checks for them (decision row 140; below).
Step 13 of the CN agent serves a term without the lease wait when the pass confirmed the fence of
every leg of the pool and every mirror of every slice runs under the term and reports a clean
start (`dnv_mirror_get`'s `clean_start`, read at that moment: `cn.start_evidence`; decision row
139): the timeline's `lease_skipped`, with the term, the mirrors and the legs. Otherwise it waits
one lease and the margin after the last fence confirmation: `lease_waited`, whose `evidence` says
why the wait was not skipped (a mirror created, started unclean or forced, at another term or not
running; a leg not fenced in the pass). So a planned handover, whose mirrors the old primary
stopped in order, opens without the wait, and a takeover waits. What a clean start does not prove
is [open_questions.md](../open_questions.md) A1. Every promotion check reads which of the two rules
holds from the new primary's own mirrors, and its caller states the one it expects (`expect` of
`failover.promotion_checks`, below). `dnvlab/hazard.py` is the hazard case's step (the stale read
the wait protects against; decision row 142), which the kit's case `x_stale_read` runs
([perf/README.md](../perf/README.md)); the mirror's lease flag reads "not serving" while no mirror
of the pool runs on a node, and the gates there fail IO bound for a base (feature map R15). Every
dirty load of an lvol store recovers with the fork's batched scan (fork changes 61 and 62,
`recovery_qd` 16). The feature map's section 1 and R28 hold the rules, and "Working choices of the
lease skip and the hazard case" below the choices the code makes. The kit's matrix `failover`
(`x_failover`, `x_unclean`, `x_stale_read`) runs these rules on a 2-vCPU test machine
([perf/layouts/tiny-2cpu.json](../perf/layouts/tiny-2cpu.json)), on the release and the debug
stage: VERDICT PASS, no sanitizer report.

**Clone and transfer** (`dnvlab/flows_m10.py`, six cases): the record's transfers and clones
(`dnvlab/model.py`: a transfer is a subsystem of the source pool that exports one volume under
`main`'s `XferNqn` and `XferNsIdentity`; a clone is a volume of the destination pool with its
source and its has-data clusters), the CN agent's transfer export (the host side of
`dnvlab/cn.py`: on every cntlr of the source pool a gate in fail-writes mode, read-only on the
primary's base, with a bdev UUID of its own) and its clones (`dnvlab/clones.py`, on the
destination's primary: the source's `bdev_nvme` controller and, over several slices, the member
views before any store loads; each slice's lvol an esnap clone, served at once; a hydrator thread
that copies the has-data clusters in batches, whose call is also the source's keep-alive probe: a
silent source's connections are reset at 10 s; the final check and the detach under the suspend of
every gate on the clone's lvols; the views and the source dropped; a clone that loaded degraded
opened by a re-stack once its source is there), the park's drain of the writes in flight, and a
snapshot of a hydrating clone deferred until its detach. The cases are `transfer`, `clone`,
`clone_takeover`, `clone_source`, `clone_snapshot` and `live_migration`, at one slice, `clone` and
`clone_takeover` also at four (through member views); section 6 of the feature map, from 6.36,
says what each does and checks.

**The lineage rule, the single path and the campaign**: the lineage rule in the CN agent's leg
step (`dnvlab/legs.py`, `Record.confirm_lineage_wipe` in `dnvlab/model.py`; part (c) of
`md_forced_start` and `data_forced_start` shows it; below, "Working choices of the lineage rule and
the campaign"); the case `single_path` (`dnvlab/flows_m11.py`: the
lane's kernel host on one path waits, and never fails, at a deposed primary and at a teardown
level); and the suite `campaign` (`dnvlab/campaign.py`, `campaign/run_campaign.py`: thirteen
scenarios of faults under load with one oracle; below, "The consistency campaign").

The lab's processes are held to strict checks (the mirror harness's `spdk_proc.py`): a planned
kill -9 or SIGSTOP of a process that is not running fails the case with its exit and its log's
report lines; an unexpected exit is kept when the process is started again and reported at the
case's end; and glibc's failed-assert line counts as a sanitizer report, in the processes' logs
and in the lane's scan of a run. The host process starts with ASan's `handle_abort=1`, so that an
abort prints its stack ([open_questions.md](../open_questions.md) A17).

What each case does and checks, and where `main` differs, is section 6 of the feature map
([docs/fullstack/FEATURE_MAP.md](../docs/fullstack/FEATURE_MAP.md)).

## Running it

On the build host, from the spdk_prototype folder (after `make` and `make stage`, with the lane
described in `local.env`):

```
scripts/vm-run.sh --stage build/stage-dnv preflight --class fullstack
scripts/vm-run.sh --stage build/stage-dnv lab                 # every recorded case, in order
scripts/vm-run.sh --stage build/stage-dnv lab-host_io         # one case
scripts/vm-run.sh --stage build/stage-dnv lab --repeat 3 --keep-images --cn-cores 2
scripts/vm-run.sh --stage build/stage-dnv lab --slices=4      # every case but the one-slice ones
scripts/vm-run.sh --stage build/stage-dnv lab --slices=4 --only=host_io,snapshot
scripts/vm-run.sh --stage build/stage-dnv campaign             # the consistency campaign, every scenario once
scripts/vm-run.sh --stage build/stage-dnv --timeout 21600 campaign --repeat 3
scripts/vm-run.sh --stage build/stage-dnv campaign --only=merge_kill --kill-after 0.95
```

[scripts/vm-run.sh](../scripts/vm-run.sh) copies the stage to the lane and runs the suite there
through [python/dnv_lane.py](../python/dnv_lane.py), which re-executes it as root, refuses to run
without the test-VM marker, gives every case its own folder and processes, and prints one
`DNV-RESULT lab.<case> PASS|FAIL reps=<K> failed=<n>` line per case; the run passes when exactly
the recorded cases pass. `lab-<case>` runs one of them (`--only <case>`). With `--slices` above 1
(`--slices=4` or `--slices 4`) the cases recorded at one slice only are left out (the nine
leg-operation cases, `transfer`, `clone_source`, `clone_snapshot`, `live_migration` and
`single_path`): `scripts/vm-run.sh` expects every other recorded case (its `LAB_ONE_SLICE`), gives
a run without `--only` the `--only` of those, and refuses a run whose `--only` names a one-slice
case; `run_lab.py` itself fails such a case at once at several slices, before any process starts.

The pure unit tests (769) run on the build host (no SPDK, no socket, no device):

```
python3 -m unittest discover -s lab/tests/unit
```

### Recorded cases

The suite's cases, in order (`LANE_CASES[lab]` of `scripts/vm-run.sh`, `flows.M4_FLOWS` then
`flows_m5.M5_FLOWS` then `flows_m6.M6_FLOWS` then `flows_m7.M7_FLOWS` then `flows_m8.M8_FLOWS`
then `flows_m10.M10_FLOWS` then `flows_m11.M11_FLOWS`, the cases of `tests/run_lab.py`; a unit
test keeps the three equal, and `LAB_ONE_SLICE` equal to `flows_m11.ONE_SLICE_FLOWS`: the
leg-operation cases, `flows_m10.M10_ONE_SLICE` and `single_path`); each is one flow:

| Flows | Area | Cases |
|---|---|---|
| `flows.M4_FLOWS` | the core | `dn_role pool_create_delete volume_create_delete host_io growth data_bitmap discard no_space status converge_idempotent auto_grow converge_sweep` |
| `flows_m5.M5_FLOWS` | failover | `standby planned_handover takeover deposed_primary host_acl host_cut park read_only teardown_ladder` |
| `flows_m6.M6_FLOWS` | leg operations | `md_leg_fail_readd data_leg_fail_readd leg_deadline md_leg_replace data_leg_replace leg_repair scrub md_forced_start data_forced_start` (one slice only) |
| `flows_m7.M7_FLOWS` | snapshots | `snapshot snapshot_diverge snapshot_torn snapshot_delete_order` |
| `flows_m8.M8_FLOWS` | several slices | `stripe_no_space` (four slices whatever `--slices` says) |
| `flows_m10.M10_FLOWS` | clone and transfer | `transfer clone clone_takeover clone_source clone_snapshot live_migration` (all but `clone` and `clone_takeover` at one slice only) |
| `flows_m11.M11_FLOWS` | a host on a single path | `single_path` (one slice only) |

At one slice the suite has 42 cases. At `--slices 4` it has 28, with the same names: those of
`M4_FLOWS`, `M5_FLOWS`, `M7_FLOWS` and `M8_FLOWS`, and `clone` and `clone_takeover`. The expected
result is every case PASS (42 of 42 at one slice, 28 of 28 at four), with no sanitizer report and
no assertion line; one repetition takes about 64 minutes at one slice and about 50 minutes
at four. The campaign's scenarios are cases of their own suite, `campaign` (below), not of `lab`.

The failover cases (`flows_m5.py`) run every failover under the host check (`dnvlab/hostcheck.py`:
the SPDK host's and the kernel host's journaled loads on disjoint ranges of one namespace, verified
twice, the second time after the resync; the fresh-cluster writer at a takeover, none of its writes
failed; no failed IO at the kernel host and none at the host process but its ANA transition
timeout's (below); no kernel I/O error line, IO-queue command timeout or no-space line; the paths'
state changes) and its pause guard (`flows_m5.pause_guard`: the kernel host's longest IO and the
host process's longest time without a successful IO below the host IO timeout plus the time the case
itself holds the failover), check every promotion per pool (the lease step by the rule the new
primary's own mirrors call for, in the fence pass the agent decided in: with every mirror's start
clean and every leg confirmed, `lease_skipped` and the listener optimized no earlier than the last
fence confirmation; otherwise the lease wait, from the agent's timeline and from the DNs'
confirmations; then the attaches after the fence), check the timer rule before any process starts
(`failover.timer_problems`, with decision row 140's two checks: the leg deadline plus 0.1 s below
11/16 of the lease, the margin at least a lease poll, L/16, plus 0.5 s) and start the CNs with
`dup_host_policy` `restrict_per_listener` (as every case does). `takeover` runs in a world with one
loopback address per process whatever the run's options (its `world_needs`, `--addrs`), so that its
part (d) can cut one CN by nftables (its listener's address and port, its address to the DNs' ports)
from the hosts and the DNs alone; with its three pools (more with `--pools`), that part runs in
every run of the suite, the recorded one included. With addresses of their own, the processes start
with socket zero copy off (`sock_impl_set_options`), as SPDK keeps it on 127.0.0.1 by itself: SPDK
takes only an address assigned to the loopback interface for loopback, and with zero copy on, each
read at queue depth 1 between two lab processes takes 44 ms on the lane (a dirty load of 2,044
metadata pages, 90 s; [open_questions.md](../open_questions.md) D5).

The host process is SPDK's initiator, which stops waiting for a namespace whose every path has been
ANA Inaccessible for the target's ANATT (10 s; Linux waits): in a level held at `no_thinpool` or a
deposed primary's teardown longer than that, it fails IO in the last seconds. A handover that skips
the wait pauses for its bring-up alone; one that waits (no evidence) keeps every path inaccessible
for about 8 s on the lane at the lease of 4 s and the margin of 3 s (about 14 s, past ANATT, at a
lease of 10 s): the time from the release to the fence confirmation plus the longer of the wait (the
lease and the margin, 7 s) and the bring-up after the fence, which runs inside the wait. It stays
under ANATT unless the time to the confirmation runs some 2 s longer, or the bring-up after the
fence takes more than about 9 s. The host check accepts those failures only as exactly that
(`hostcheck.anatt_explains`, recorded under `spdk.anatt` in `flow.json`; a phase's end keeps such a
load running until the path sampler has seen a path back, `hostcheck.wait_spdk_path_back`, so the
rule has the sample it needs); the kernel host may not fail at all. The leg-operation cases' loads
are judged the same way in the phases that need it (`legflows.Loads.start(outage=True)`,
`hostcheck.spdk_failure_problems`, recorded as `loads_anatt_<load>`): a takeover by the same cntlr
brings the host process back to the restarted primary while its listener is inaccessible for the
lease wait (at the lease of 4 s and the margin of 3 s about 7 s plus the restart, near ANATT, so its
failures may come or not; 11 to 12 s at a lease of 10 s), and the forced starts leave the pool
unserved for longer than 10 s; every other phase of these cases fails no IO. `host_cut` (d) breaks
the kernel host's connection with a TCP reset of its own sockets to the primary's listener (`ss -K`,
`faults.reset_kernel_conns`). SPDK's initiator also never acts on a keep-alive left unanswered (it
times a command out only with `timeout_us`, and its reset then fails the IO in flight, with DNR): in
`takeover` (d), 10 s after the cut (its keep-alive timeout) the worker resets the host process's own
connections to the cut CN (`faults.reset_process_conns`), as a TCP reset would, and its IO waits for
the new primary; once the drops end, it resets the host process's connects still backing off, and
the paths must come back within 30 s.

The leg-operation cases (`flows_m6.py`) run their own topology, whatever `--dn4` says: the 3-leg
cases add `dn4`, a DN that holds no leg until a replace or a repair moves one there;
`md_forced_start` and `data_forced_start` run 2-leg pools on dn1 and dn2 with dn3 the repair target.
Each starts from the same "hole layout" (four volumes, one deleted, so that the data mirror's bitmap
has an interior hole and empty regions), runs the SPDK host's journaled load and a writer of one
block into each next cluster of a fresh volume (steady metadata writes) between operations, and ends
every operation with the oracle: the pool quiet, every member leg's data area read raw on its DN and
compared by cluster (byte-equal wherever the store can read: the used clusters, the regions a fill
or a repair wrote; a region a copy skipped still holding the new leg's prefill), the superblocks,
each fill's count of regions against the bitmap's and its DN-side bytes against a survivor's, the
gates, and the record against the mirrors. `data_leg_fail_readd` and `leg_deadline` use the kernel
host for a synced writer; with `--no-kernel-host` those parts run without it and say so.

The snapshot cases (`flows_m7.py`) start as the failover cases do and check, before their end,
the pool's snapshots on its primary: no hidden snapshot with at most one clone, every clone among
the volumes over a hidden snapshot, no torn file, no store marked suspect, the store's used
clusters (the fork's `bdev_lvol_get_lvstore_used_clusters`, F3 in the checks' texts; an lvol's
allocated clusters, `bdev_lvol_get_allocated_clusters`, are F4) equal to the metadata clusters
plus every lvol's. `snapshot` and `snapshot_diverge` hold each snapshot against its origin's
journals cut at the barrier (their size when the agent's suspend answered; the take must have
had that barrier); `snapshot`'s quiescent take holds the snapshot against the origin as read
right before it; `snapshot_diverge` ends with the snapshot volume deleted under a load on the
origin (the hidden snapshot merged under a live gate); `snapshot_torn` kills the primary from
the agent's own hooks at each stage of a take (its `--parts` are
`K1,K2,K4,K5_same,K5_kill,K2_alive`), cuts the journal once the killed process is gone and
asserts that the new primary's take had no barrier; `snapshot_delete_order` writes through
dnvtest in the primary CN to volumes that are not exported, beside a served volume nobody writes
(its handover's promotion checks need a listener to go optimized).

`stripe_no_space` (`flows_m8.py`) runs a pool of four slices whatever `--slices` says (its
`world_needs`): slice 2 filled alone, one block into each volume cluster the stripe's map puts on
member 2; a new cluster on member 2 answers 0/0x81 at once through the SPDK host and ENOSPC at the
kernel host, a 128 KiB write across the unit end from member 2 into member 3 answers 0/0x81, writes
into new clusters of the other members and an overwrite on member 2 succeed; the stripe counts the
errors on member 2 alone; the gate stays active with no new hold; after a growth of slice 2 the same
writes succeed. At four slices the cases of `flows.py`, `flows_m5.py` and `flows_m7.py` check each
slice where they check the one at one slice: the model and "pool sound" hold a stripe per volume,
the gate's base; the failover cases' teardowns' exact RPCs delete the stripes after the gates and
before the stores, and every promotion builds the four stores, then the stripes, then attaches the
gates; the snapshot takes are one suspend across the slices, the snapshot volume a stripe over its
clones, its hidden snapshots read raw and decoded in volume order (they have no single bdev).

The clone and transfer cases (`flows_m10.py`) start as the failover cases do, with two pools: the
source `p1` (primary `cn_a`) and the destination `p2` (primary `cn_b`), each with a cntlr on both
CNs (`live_migration`: one each, on `cn_a` and `cn_b`, the destination's in cntlid slot 1). The
source volume has a pattern in 15 of its 64 clusters and holes the checks read as zeros; a case
holds the hydration (`flows_m10.hold`) while it acts on clusters not copied yet. `transfer` serves
the origin `v1`, shows that its has-data read (P-41) is refused until its namespace is parked, then
exports it and a volume without a namespace under their transfers' own NQN and identity, read-only,
to the destination's host NQNs only, and rebuilds the export after a handover of the source pool; it
also takes over the destination while it serves nothing and judges that takeover by the agent's
`lease_waited` (the term served) and a raw compare of the legs, since the promotion checks need a
listener (decision row 75). `clone` serves the clone at once, writes and discards clusters not
copied yet, checks the command size limit through the kernel host during the copy, runs a journaled
load, lets the hydration go (1 cluster per call) under race rounds of discards, writes and reads
(P-78), and checks after the detach that the destination is the source plus the writes, that a write
after a discard stays and a discard alone is not remembered (the feature map's difference (18)),
that the holes read zeros and are not allocated, and that its legs compare equal. `clone_takeover`
kills the destination's primary a quarter into the copy, the hydration running up to the kill (its
load stopped right before), and wants the clone not degraded on the new primary, the copy finished
from the lvols' maps (no hydrate call of the new primary over a cluster mapped at the kill) and the
legs equal. `clone_source` (a) removes the transfer's listener for 4 s while the clone hydrates and
reads of clusters not copied are in flight (the hydrator waits, the reads are held and complete once
the destination's converge resumes them); (c) drops every packet of that listener (a silent path)
until the agent's reset at 10 s, while a cluster already copied reads at once; (b) hands the source
pool over with hydrate calls across it. `clone_snapshot` asks for a snapshot of the hydrating clone:
a pending row until the detach, then the take. `live_migration` moves a served volume to the other
pool under the same NQN and identity: one head at the host with a path into each pool, the
destination parked until the source is, the host's load through the destination after the unpark and
verified.

`single_path` (`flows_m11.py`) starts as the failover cases do and connects the lane's kernel host
to one volume through the primary's listener only (one path, one head): (a) the primary is cut from
the lab and the standby promoted; a write in flight through that path waits through the deposed
teardown, must still be in flight 8 s later (neither done nor failed), and must complete without an
error once the host has a path to the new primary; (b) on the new primary's path only, the pool goes
to `no_thinpool` with a write in flight, which must still be in flight 8 s later and complete
without an error once the level is back at `readwrite`. The journal is verified over the volume.
`main`'s host gets an IO error in both; this is the feature map's differences (16) and (17).

Every case ends the same way: the "pool sound" check on every pool, then a delete of everything it
made, which must leave no dnv object of the case on any node and every DN store all free.

### The consistency campaign

The suite `campaign` (`scripts/vm-run.sh campaign`, its runner
[campaign/run_campaign.py](campaign/run_campaign.py), a `dnv_lane.Suite('campaign')` over this
package; the scenarios and the oracle in [dnvlab/campaign.py](dnvlab/campaign.py)) faults the
lab's flows under load and judges every scenario by one oracle. Each scenario is a case in a World
of its own, printing `DNV-RESULT campaign.<scenario> PASS|FAIL reps=<K> failed=<n>`;
`scripts/vm-run.sh` compares them with `LANE_CASES[campaign]`. `--repeat` is the iteration count
and `--only` picks scenarios; the lab's options apply, and the campaign's own `--kill-after`
(below). The expected result is 13 of 13 scenarios PASS, with no sanitizer report and no assertion
line; every scenario once takes about 16 minutes.

A scenario builds the failover cases' world (no kernel host), a pool `p1` of one slice
(`--slices`) with 3-leg mirrors and a volume `v1` of 128 MiB served to the host process, runs a
journaled load on its first half (`assume_zero`: a block it never wrote must read zeros) with a
sampler of the host's paths, and, where it wants metadata writes, an allocation writer of one
block into each next cluster of the second half; then its operation and its fault, the recovery,
and the oracle (`campaign.end`): a successful write of each load after the recovery; every load
stopped and its journal verified (no acknowledged write lost, no read back in time), failed IO
judged by the scenario's rule (`none`; `anatt`, only the SPDK host's ANA transition timeout, the
failover cases' rule; `fails`, where the fault fails IO: a block whose write failed is
indeterminate until its next successful write); every leg healthy, the pool quiet, a raw compare
of every group's legs and their superblocks (the leg-operation cases' oracle); `bsinspect.py` on
every slice's store metadata; the pool sound on every node; and for scenarios 4 to 7 the cluster
owners (`owners.check_slices`) on the clean image of a planned handover. Each scenario also
asserts that its fault happened and what it did. The thirteen scenarios are the set of decision
row 128 of [docs/DECISIONS.md](../docs/DECISIONS.md):

| # | Scenario | Fault |
|---|---|---|
| 1 | `primary_kill` | kill -9 of the CN primary under steady writes and an allocation storm |
| 2 | `all_kill` | every CN and DN killed at once, all restarted, the same cntlr promoted again |
| 3 | `primary_stop` | SIGSTOP of the primary, a takeover, SIGCONT: the deposed CN writes nothing to a leg and serves nothing |
| 4 | `snapshot_kill` | kill -9 inside `bdev_lvol_snapshot`: the hidden snapshot whole or absent at the load, `is_snapshot` of every hidden snapshot |
| 5 | `merge_kill` | kill -9 inside a merge's `bdev_lvol_delete`: the state the load finds, the other snapshot unchanged |
| 6 | `clone_kill` | kill -9 of a clone destination's primary in mid-hydration, a load through the kill |
| 7 | `md_error` | one failed metadata write (under every metadata leg at once) at an allocation, a snapshot create, a clone create and a merge |
| 8 | `dn_kill` | kill -9 of a DN, its return and the re-add |
| 9 | `dn_cut` | the primary cut from every DN past the lease: lease losses and leg exclusions counted |
| 10 | `delete_kill` | kill -9 inside the delete of a large volume |
| 11 | `replace_kill` | kill -9 of the primary during a leg replace's copy |
| 12 | `growth_kill` | kill -9 of the primary in a growth's converge |
| 13 | `leg_error` | an error bdev under a metadata leg, then a data leg |

The kills inside an RPC (4, 5, 10) are timed from the request (`rpc.RpcLog.on_send`) and must land
before its answer: 4 and 5 over leg writes a delay bdev slows to 400 ms, 10 within the time a delete
of the same shape took just before. Each run draws the time in a window and records it in
`flow.json`; `--kill-after S` fixes it at S seconds, to reproduce a state a draw found. What each
scenario runs and checks in full, and what the campaign does not run (delay bdevs as a fault, packet
drops between a host and a CN, SIGSTOP of a DN, faults during a planned handover or a gate swap, a
damaged metadata page, long leg cuts, soaks; [open_questions.md](../open_questions.md) C6): the
feature map's 6.43.

### Options

Besides the runner's own (`--only`, `--repeat`, `--run-dir`, `--binary`, `--log-flag`,
`--stop-on-fail`, `--list`), from `dnvlab/world.py`:

| Option | Default | What |
|---|---|---|
| `--slices N` | 1 | slices per pool: 1, 2 or 4 (`flows.FLOW_SLICES`; the suite's cases are listed for 1 and 4), each volume a `dnv_stripe` over them; the cases of `flows_m11.ONE_SLICE_FLOWS` run at 1 only, `stripe_no_space` at 4 always |
| `--legs N` | 3 | legs per mirror |
| `--data-mib N` | 256 | data size of each data mirror |
| `--max-data-groups N` | 4 | data mirrors a slice may grow to |
| `--md-ratio N` | 10 | metadata pages per 100 clusters of the largest slice store (`sizes.MD_RATIO`; decision row 138); a DN's own store keeps SPDK's 100, and the leg-operation cases keep 100 for their pool (`flows_m6.M6_RATIO`; [open_questions.md](../open_questions.md) A2) |
| `--lease-ms`, `--deadline-ms`, `--hold-ms` | 4000, 2000, 10000 | the pool's lease, the mirrors' leg deadline, the gates' hold-on-error deadline (`model.LEASE_MS`, `DEADLINE_MS`, `HOLD_MS`; the lease and the deadline: decision row 140); a pool keeps the values it was made with |
| `--grace-s S` | 30 | the sweep's grace before an orphan goes |
| `--cn-cores 1\|2` | 1 | one core per CN (0x1, 0x4) or two (0x3, 0xc) |
| `--cn-mem-mb`, `--dn-mem-mb`, `--host-mem-mb` | 1024, 768, 768 | hugepage memory per process |
| `--cn-dup-host restrict\|allow` | restrict | the CNs' `dup_host_policy` in every case (DNs always run `restrict_per_listener`; allow: SPDK's default, an evidence run; `host_cut` (d) is skipped then) |
| `--cn-iobuf-large`, `--cn-iobuf-small`, `--cn-crdt` | not sent | CN start-up-only calls (`iobuf_set_options`, `nvmf_set_crdt`) |
| `--cn-no-zero-on-allocate` | off | the CNs start with zero-on-allocate off: a measuring configuration of the perf kit only (a thin volume then shows old bytes; [perf/README.md](../perf/README.md)) |
| `--dn-disk-gib N` | 4 | DN disk image size |
| `--dn4` | off | a fourth DN, for repairs and moves across DNs (the leg-operation cases set their own) |
| `--addrs` | off | one loopback address per process, so that one CN can be cut from the DNs alone (and socket zero copy off); `takeover` always has them |
| `--pools N`, `--load-seconds S` | 1, 10 | for the cases that take them |
| `--stop-s S` | 180 | `converge_sweep`: how long every lab agent stays stopped under the hosts' writers (P-65 asks for several minutes) |
| `--no-kernel-host`, `--keep-images` | off | skip the kernel host's checks; keep the DN images of a passing case |

The failover cases' own (`dnvlab/failover.py`):

| Option | Default | What |
|---|---|---|
| `--parts a,b` | all | a debug run of some parts of a case (the recorded run runs them all) |
| `--park-s S` | the host IO timeout + 5 | `park`: how long a namespace stays parked |
| `--hold-fence-s S` | 15 | `takeover` (c): how long one DN's fence is held |

The snapshot cases' own (`dnvlab/flows_m7.py`):

| Option | Default | What |
|---|---|---|
| `--snapshot-deadline-ms N` | 10000 | the snapshot barrier's suspend deadline (1 to 20000) |
| `--snapshot-retry-s S` | 30 | no take of a volume for this long after a failed try |
| `--snapshot-seed N` | the clock | `snapshot_delete_order`: the seed of its two delete orders (logged) |

The clone and transfer cases' own (`dnvlab/flows_m10.py`), set on every CN agent of the case
(`clone_takeover` and `clone_source` set 1 cluster per call and a 0.3 s pause of their own, and
`clone` does for its race rounds, so that the copy lasts):

| Option | Default | What |
|---|---|---|
| `--hydrate-batch N` | 4 | clusters per `bdev_lvol_hydrate` call (1 to 1024; small on the lane, so that a case acts in mid-copy) |
| `--hydrate-pause-s S` | 0.05 | the hydrator's pause between two calls |

The campaign's own (`dnvlab/campaign.py`, the suite `campaign` only):

| Option | Default | What |
|---|---|---|
| `--kill-after S` | drawn per run | the kill inside an RPC (`delete_kill`, `snapshot_kill`, `merge_kill`) S seconds after its request, a reproducer |

## The lane topology

| Process | Cores | Hugepage MB | Port | Address (`--addrs`) | Role |
|---|---|---|---|---|---|
| `cn_a` | 0x1 (0x3) | 1024 | 4420 | 127.0.0.11 | CN A |
| `cn_b` | 0x4 (0xc) | 1024 | 4430 | 127.0.0.12 | CN B |
| `dn1`, `dn2`, `dn3` | 0x10, 0x20, 0x40 | 768 each | 4421, 4422, 4423 | 127.0.0.21 to .23 | DNs |
| `dn4` (`--dn4`, the 3-leg leg-operation cases) | 0x8 (0x40, shared with dn3, with `--cn-cores 2`) | 768 | 4424 | 127.0.0.24 | DN |
| `host` | 0x80 | 768 | - | 127.0.0.1 | the SPDK host: its `bdev_nvme` reaches both CNs and runs the journaled load, so the journal survives a CN or DN fault |

The kernel's NVMe/TCP initiator, with native multipath, is the other host. Start order: DNs, CNs,
host; stop order: host, CNs (a store unloads at shutdown), DNs. Each process starts with
auto-examine off; the DNs with `dup_host_policy` `restrict_per_listener` and zero-on-allocate
off; the CNs with zero-on-allocate on and `bdev_nvme_set_options` `{timeout_us: 0,
action_on_timeout: "none", bdev_retry_count: 0}`
([mirror/design/CONTRACTS.md](../mirror/design/CONTRACTS.md) section 4), and `dup_host_policy`
`restrict_per_listener` too (in every case); the host process with `bdev_retry_count` 3 and
`nvme_error_stat` on (its error completions counted by status). DN disks are sparse image files
under `/var/tmp/dnvtest/lab/<cluster id>/`, deleted after a passing case (`scripts/vm/clean.sh`
removes what is left); the DN agents create their AIO bdevs with `fallocate`, so the disks have
native Write Zeroes and Unmap.

The performance kit ([perf/README.md](../perf/README.md)) builds a World from its machine layout
instead (`World(ctx, layout=...)`, [dnvlab/world.py](dnvlab/world.py)): the processes, cores,
memory, ports and addresses of the layout, and per DN a disk of one of the DN's kinds
([dnvlab/dn.py](dnvlab/dn.py), the SyncupDn's `disk.kind`):

| Kind | The DN's disk bdev | Its block size | The option `blk4k` |
|---|---|---|---|
| `aio-file` (the default, the lane's) | an AIO bdev over a sparse image file, as above | 4096, or 512 under the option (`disk.block_size`) | taken |
| `aio-dev` | the same AIO bdev over a kernel block device (`disk.path`); not used for reported numbers | 4096 | refused |
| `pcie` | a userspace NVMe drive: `bdev_nvme` controller `dnv-{c}-{dn}-dk` at `disk.traddr`, its namespace 1 `dnv-{c}-{dn}-dkn1` (its process may take that one PCI device) | the namespace's format in use: 4096, or 512 under the option | taken |

The disk option `blk4k` (`disk.blk4k`; a layout's disk `"blk4k": true`) is for a disk of 512-byte
blocks, such as the instance-store drives of the AWS layouts: the DN puts the adapter `dnv_blk4k`
([blk4k/README.md](../blk4k/README.md)) between the disk and its store, so the store, the sides and
the legs have 4096-byte blocks. The converge makes the disk, then the adapter, then loads or formats
the store, by the adapter's name only: the processes start with auto-examine off, and the fork would
load a store straight from the 512-byte base if asked (after a restart the converge makes the disk
and the adapter again before the load; the adapter writes nothing of its own and keeps no
configuration). The DN checks the adapter through `bdev_get_bdevs` (its base, 4096-byte blocks, the
base's bytes over 4096), or gives an error row and no store. A 512-byte disk without the option is
refused, its error row naming the option, and so are the option over a disk of 4096-byte blocks (a
drive that offers a 4096-byte format is not put under the adapter: whether that format is used is
the owner's to decide, decision row 50) and the option
on an `aio-dev` disk; the case `dn_role` probes the first two. The kit's World passes a layout
disk's `blk4k` and `block_size` through unchanged and leaves the refusals to the DN. The adapter's
lane suite runs the lab's DN role with the adapter under every DN's store (case `lab_dn_role`), and
the kit's clear of a store an earlier run left on a DN's disk (case `kit_stale_store`).

## Names

`main`'s formats where SPDK can hold them; ids are `%016x`, `{c}` the cluster id (fnv64a of the
cluster name `lab` and the case's start second, so that no two cases share names):

| Object | SPDK object | Name |
|---|---|---|
| DN disk | AIO bdev (a drive: `bdev_nvme` controller, bdev `...n1`) | `dnv-{c}-{dn}-dk` |
| DN disk adapter (the disk option `blk4k`) | `dnv_blk4k` over the disk | `dnv-{c}-{dn}-da` |
| DN disk format | lvol store | `dnv-{c}-{dn}` |
| side | thick lvol | `d4-{sp}-{side}` |
| leg export | NVMe-oF subsystem, nsid 1 | `nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}` |
| cntlr host | `bdev_nvme` host NQN | `nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}` |
| leg on a CN | `bdev_nvme` controller (bdev `...n1`) | `dnv-{c}-{cn}-c9-{sp}-{leg}` |
| group | `dnv_mirror` | `dnv-{c}-{cn}-ca-{sp}-{grp}` |
| slice's concat | `dnv_concat` | `dnv-{c}-{cn}-c1-{sp}-{slice}` |
| thin pool | lvol store | `dnv-{c}-{sp}-{slice}` |
| volume, per slice | thin lvol | `c3-{td}` |
| hidden snapshot of snapshot volume `{td}` | read-only lvol snapshot | `cb-{td}` |
| volume over N > 1 slices | `dnv_stripe`, UUID `DnvUuid("dnv-stripe", c, sp, td)` | `dnv-{c}-{cn}-c4-{sp}-{td}` |
| ns-dev | `dnv_gate` | `dnv-{c}-{cn}-c6-{sp}-{ns}` |
| transfer subsystem | NVMe-oF subsystem on every cntlr of the source pool; serial `{xfer}`; one namespace, nsid 1, uuid and nguid `main`'s `XferNsIdentity` | `main`'s `XferNqn`: `nqn.2024-01.io.dnv:4:{c}:{sp}:{xfer}` |
| transfer gate (kind `c8`) | `dnv_gate` in `fail_writes`, read-only on the volume's base; UUID `DnvUuid("dnv-xfer-gate", c, sp, xfer)` | `dnv-{c}-{cn}-c8-{sp}-{xfer}` |
| a clone's source (kind `c7`) | `bdev_nvme` controller of the transfer's NQN on the destination's primary, a path per source cntlr (bdev `...n1`) | `dnv-{c}-{cn}-c7-{sp}-{td}` (the destination's pool and volume) |
| member view i of a clone's source (kind `cd`) | `dnv_stripe` view, over N > 1 destination slices; UUID `DnvUuid("dnv-view", c, sp, td, i)`, the same in every term | `dnv-{c}-{cn}-cd-{sp}-{td}-{i}` (i: the destination stripe's member index) |
| lease group | mirror and gate lease | `dnv-{c}-{sp}` |
| host-facing subsystem | NVMe-oF subsystem | `nqn.2026-12.io.dnvlab:{pool}` |

A clone's lvols are the volume's `c3-{td}`, made as esnap clones; a transfer's gate does not take
its namespace's identity as its bdev UUID, as a host-facing gate does, because a CN that is the
destination's primary and the source pool's standby holds the source's `bdev_nvme` bdev, whose
UUID is that identity. Names on disk (stores, lvols) carry no CN id: they move with the legs to
the next primary. NQN kinds 5 (one subsystem per leg) and 6 (one host NQN per cntlr, the same in
every term, so a cntlr promoted again fences its own earlier controllers too) are the lab's;
`main` has kinds 0 to 4.
Each namespace has a fixed ANA group (its index), and a role change sets the listener's ANA state
for that group. The parsers are strict: a name that does not decode exactly is not the lab's.

## Files of a case

Under the runner's `<run dir>/<case>[_r<k>]/`: `test.log`; `<process>.log` of every `dnv_tgt`;
`rpc-<node>.jsonl`, one line per RPC the lab sent to that node (time, actor, method, params with
bitmaps elided, result or error, duration), from which the feature map's RPC sequences and the
takeover timings are read; `etcd.json`, the control-plane record; `nodes/<node>/`, the node's own
files (one per object: `dn-...`, `side-...`, `fence-...` on a DN; `cn-...`, `cntlr-...`,
`term-...`, `made-...` on a CN, with the made file's `snapshots` map and the torn files
`torn-...` of snapshot volumes; `seen.json`); `flow.json`, the flow's measurements; in the
snapshot cases the journals' cuts (`*.cut`), and there and in the campaign the metadata images of
the cluster-owner checks (`md-owners*.img`).
`scripts/vm-run.sh` deletes the `*.img` files of a passing run from its collected results; a
failed run keeps them.

## Module map

| Module | Owns |
|---|---|
| `dnvlab/__init__.py` | puts the stage's `python/` and the mirror harness on `sys.path` |
| `dnvlab/names.py` | ids, cluster id, the names and NQNs above, NVMe identities (`DnNsIdentity`, host ids, group UUIDs), cntlid slots; strict parsers |
| `dnvlab/sizes.py` | the sizes that must agree: mirror data offset, side size, `md_size` from the metadata ratio, the growth limit, what the store reports (`SliceSizes`); the stripe unit (`fit_stripe`) and a volume's size over several slices |
| `dnvlab/rpc.py` | `RecordingClient`: every call logged; a read-only mode that refuses any method outside `READ_METHODS`; twins for a helper thread; typed calls for lvol, nvmf, `bdev_nvme` and `dnv_gate`; errno helpers; a send hook (`RpcLog.on_send`: a test acts while a call is in flight) |
| `dnvlab/model.py` | the control-plane record (`Record`): DNs, CNs, hosts, pools with cntlrs, slices, groups, legs, sides, volumes, subsystems, namespaces; ids, revisions, terms, created flags; the syncups; transfers (a subsystem with `transfer`), clones (a volume with `clone`), a pool's first cntlid slot and a subsystem with another pool's NQN (a live migration's); a group's lineage confirmation (`confirm_lineage_wipe`, `lineage_ok`) |
| `dnvlab/node.py` | a node's files: atomic writes, the revision, term and fence gates, made objects, first-seen times, report rows |
| `dnvlab/bitmap.py` | a store's used clusters (F3) and an lvol's allocated clusters (F4), paged; clusters to mirror regions through the concat layout; token 0; the data-bitmap responders |
| `dnvlab/world.py` | the lane topology: processes, cores, memory, ports, addresses, start-up calls, disk images, RPC logs, node folders, cleanup |
| `dnvlab/status.py` | status readers, the "pool sound" and "nothing left" predicates |
| `dnvlab/dn.py`, `dnvlab/cn.py` | the DN and CN agents: syncup, converge, fence, sweep, levels |
| `dnvlab/host.py`, `dnvlab/loads.py` | test tools: the kernel and SPDK hosts, journaled loads |
| `dnvlab/faults.py` | kill -9, SIGSTOP and SIGCONT, restarts; nftables drops by port, of a listener by its address and port, or between an address and a port (table `inet dnvtest`; a restore that leaves the table is a problem); a TCP reset of the kernel host's own connections to a listener (`ss -K`); error, delay and holding bdevs; the worker's timeline |
| `dnvlab/inspect.py` | the DN-side write-silence meter, leg byte hashes, the metadata mirror's source leg, its image and `bsinspect.py`, RPC answers from the logs, process logs |
| `dnvlab/hostcheck.py` | the host check of a failover ("a pause, not an error"), the fresh-cluster writer, the kernel log's verdict, the path sampler, the host's NVMe parameters, the SPDK host's ANA transition timeout (`anatt_explains`) |
| `dnvlab/failover.py` | the timer rule and budgets, the takeover timings, the checks of a promotion (per pool: the lease step by the rule the new primary's mirrors call for, the skip or the wait, and the rule its caller expects) and the pause guards, handover, takeover, a CN cut from the lab, the fence watch, the re-add of out legs, hosts, park, levels |
| `dnvlab/hazard.py` | the hazard case (decision row 142): per part over an existing pool, the reads of one never-written block through the old primary's gate, the write of it through the new primary, the check (no zeros read after the write completed), the part's verdict, the old primary back as a standby; run by the kit's `x_stale_read` ([perf/README.md](../perf/README.md)) |
| `dnvlab/legs.py` | the CN agent's leg operations: the leg step by the legs' roles (a pure planner and its issue), the forced and the retried start, the token-0 refresh, the scrub; the lineage hold (`forced_record`, a leg's forced-start record read from its superblock) |
| `dnvlab/legflows.py` | the worker's leg operations: converge rounds, a new leg's side, the fill watch, fail, re-add, replace, repair, cancel, scrub, the forced-start confirmation and its guards, a takeover by the same cntlr, the writer of fresh clusters, the loads per phase, the check after an operation |
| `dnvlab/faults_m6.py` | the leg faults: the DN's test wrappers, injections, delays, a DN killed or cut, a listener removed, another lineage |
| `dnvlab/oracle.py` | the raw compare of every leg's data area by cluster class, the superblocks, the quiet point, the fill checks |
| `dnvlab/snapshots.py` | the CN agent's snapshots: step 11b (classify, torn delete, the GC of hidden snapshots, the take under a gate barrier), suspect stores, retries, hooks; its pure rules |
| `dnvlab/stripes.py` | the CN agent's stripes: a volume's stripe made or adopted (steps 11 and 11b), deleted, what holds a stripe and what a stripe holds; the stripe's maps (its DESIGN.md 2.2, 2.3, 2.5: which slice and lvol byte a volume byte lands on, what a discard frees), its refusals and the record's comparison |
| `dnvlab/owners.py` | the cluster owners of a store's metadata image (bsinspect.py's parsers): no cluster mapped twice, the used-cluster mask the union of the maps |
| `dnvlab/clones.py` | the CN agent's clones: the source's controller and the member views (step 6b), a slice's lvol as an esnap clone (step 11), a degraded clone's re-stack once its source is back, the hydrator thread per pool (its call the silent source's probe: the agent's `conn_reset`, `faults.reset_process_conns` in a World), the final check, the detach under the suspend of every gate on the lvols with its guard window, the views and the source dropped after the detach or after the stores; its pure helpers (ranges left, the next batch, the levels that hydrate) and the lab's mutant `clone_no_final_check` |
| `dnvlab/flows.py`, `dnvlab/flows_m5.py`, `dnvlab/flows_m6.py`, `dnvlab/flows_m7.py`, `dnvlab/flows_m8.py`, `dnvlab/flows_m10.py`, `dnvlab/flows_m11.py` | every flow as a function, by feature area (the table of "What it holds"); the flows' predictions by the stripe's map (`flows.locate_cluster`, `volume_cluster`, `slice_clusters`, `discard_frees`); the cases recorded at one slice only (`flows_m11.ONE_SLICE_FLOWS`: the leg-operation cases, four of the clone and transfer cases, and `single_path`); the worker's transfer and clone steps (`flows_m10.start_transfer`, `has_data`, `start_clone`, `wait_detached`, `end_transfer`) |
| `tests/run_lab.py` | the suite `lab`, one case per flow |
| `dnvlab/campaign.py`, `campaign/run_campaign.py` | the consistency campaign: its thirteen scenarios, the oracle, the kills inside an RPC (`InFlightKill`), the failed metadata write armed at an RPC (`ArmAt`); the suite `campaign`, one case per scenario |
| `tests/unit/` | the pure unit tests (769) |

Reused unchanged: [python/dnv_rpc.py](../python/dnv_rpc.py) (the client and the mirror and
concat calls), [python/dnv_lane.py](../python/dnv_lane.py) (the suite runner), and the mirror
harness in [mirror/test/harness](../mirror/test/harness) (`common.py`, `spdk_proc.py`,
`agent.py`, `checker.py`, `test_nvmf.py`). The lab starts its processes with the harness's
`SpdkProc` itself rather than through the runner's `Ctx.start()`, so that it can send the
start-up-only calls and use per-process addresses, and registers them with the runner so that its
exit, sanitizer and assert checks still apply. A planned kill -9 or SIGSTOP (`World.kill`,
`World.pause`) of a process that is not running fails the case: a process that died by itself is
a finding, and a fault that was not made did not happen. A process started again first closes
its ended run (its log scanned, an unexpected or unclean exit kept and reported at the case's
end), glibc's `Assertion ... failed.` line counts as a sanitizer report, and
`World.assert_running` fails a step that needs a process that is not running
([mirror/test/harness/README.md](../mirror/test/harness/README.md)). The host process starts with
ASan's `handle_abort=1`, so that an abort (its shutdown assert,
[open_questions.md](../open_questions.md) A17) prints its stack.

## Working choices of the leg cases

Section 5 of the full-stack feature map ([FEATURE_MAP.md](../docs/fullstack/FEATURE_MAP.md)),
"Working choices of the leg cases", lists the working choices of the CN agent's leg operations
and of the leg-operation cases with their reasons. In short: the agent passes `wipe` on every
`dnv_mirror_replace_leg`, as on every create and add (decision rows 84 and 133; without `wipe`
the mirror refuses a replacement side holding a superblock with -EEXIST): `data_leg_replace` (e)
shows a stale superblock overwritten and the leg filled; the lab still prefills a new side's head,
for the controls of the raw compare; dn4 runs on core 3 with `--cn-cores 1`; a leg another
lineage wrote is removed and added again with `wipe` by the agent at once, with a row and an event
(not when its superblock carries a forced-start record: "Working choices of the lineage rule and
the campaign" below); the lab's loss guard on forced starts stays; a forced start takes a fresh
term by a promote; the AllocWriter runs only in bounded bursts (a fault on a metadata leg, a
metadata fill) out of each case's budget of clusters, and a resume past it is a set-up failure.
The lease wait of a new term needs the confirmations of the legs given to a start, and counts
from the pass's latest confirmation of any leg (the rule the failover cases' promotion checks
hold); a term whose every mirror started clean, after a pass that confirmed every leg, is served
without the wait, and a leg not fenced keeps the wait even with clean starts. A leg-operation
case's topology is its World's needs (`flows_m6.M6_WORLD`), as `takeover`'s addresses are. A
phase's SPDK host load fails no IO, but in a phase that keeps every path inaccessible past ANATT
(a takeover by the same cntlr, the forced starts' (b)) only at its ANA transition timeout (the
failover cases' rule, with the killed CN's aborted commands, ABORTED - SQ DELETION, retried by
`bdev_nvme` as path errors, accepted too), and "pool sound" names a DN that is down instead of
failing on its socket. Those promotions pass the failover cases' promotion checks by the
lease-wait rule above, and a takeover's phase the failover cases' pause guard; a fill's bytes
are judged from the survivor's readings right before and after the agent's RPC (a test hook of
the CN agent); a catch-up copies what its slot showed missed right before its re-add, at most one
region more; an answer is checked against F3 as the worker reads it, and a data compare re-add
must skip an interior hole; `scrub`'s corrupted write is what SPDK v26.09's error bdev makes of it
(the leg misses the write, the corrupted copy lands on its superblock slot A, both checked;
[open_questions.md](../open_questions.md) B7); a DN cut drops its leg listener by address and
port.

## Working choices for several slices

Section 5 of the feature map, "Working choices for several slices", lists them with their
reasons; in short:
every pool keeps a stripe unit in the record (`main`'s `FitStripe`, 1 MiB up to 4 slices), which
the syncup carries only over several slices; the agent adopts a stripe by its members, unit,
size, members' states and state (not its UUID) and never heals one that differs; the sweep
deletes no stripe a gate holds and no lvol or store a stripe holds; a release stops at a stripe
that will not go, the deposed teardown goes on but is not done while one stays (the stripe is
then the pool's old stack, torn down before anything is built under a new term or as a
standby); a re-stack of a slice deletes the pool's stripes first and makes them again; a torn
snapshot volume's delete takes a stripe over its clones first; the probe lists stripes from the
bdev listing, so one slice costs no call; the timeline has `stripe_created` and
`stripes_deleted`; a four-slice world keeps the defaults of the options table (24 `bdev_nvme`
controllers per CN and pool, about 1 GiB per DN and pool: checked by estimate, and the suite's
four-slice run runs within them). The flows at several slices (choices
11 to 19 there): the flows run at 1, 2 or 4 slices (volume sizes of whole 4 MiB, the unit one
cluster), 1 and 4 in the suite's lists; the leg-operation cases, and four of the clone and
transfer cases and `single_path`, run at one slice only, refused at several by `run_lab.py` and
left out of a four-slice run's expected cases by `scripts/vm-run.sh`, which refuses a run that
names one; `stripe_no_space` runs at four slices always; a flow that reads or writes an lvol on
the CN at one slice uses the volume's stripe over several slices; the hidden snapshots of a
snapshot volume over several slices are read raw and decoded in volume order, and held to what
the snapshot volume's stripe reads (its clones holding nothing of their own), which the cuts
verify; each slice is checked where a one-slice run checks the one slice, a slice filled by one
block into each volume cluster the map puts on it; `lab.discard` runs P-34's discards of the
stripe, and `lab.auto_grow` grows every slice once per phase; a teardown's exact RPCs count a
stripe delete per stripe whatever it answers, the fence watch's end does not wait for stripes;
every promotion is held to the build's order (the stores, the stripes, the gates);
`snapshot_torn`'s K2 kills between slice 1 and slice 2. The fence and the agents' overlap
(choices 20 and 21 there): over several slices the agent calls the fence once per DN holding legs
of the pool and pass, each of that DN's legs taking its answer (one slice keeps a call per leg:
[open_questions.md](../open_questions.md) A9); the World's agents overlap, over several slices
only, the fences at the DNs, the leg attaches and the slices' steps 7 to 10 (the agent's
`parallel` option: each helper thread over a twin of the agent's client, the agent's own code one
helper at a time).

## Working choices of the snapshot cases

Five choices of the CN agent's snapshots and the snapshot cases, each a decision (rows 91, 89, 92,
93 and 75 of [docs/DECISIONS.md](../docs/DECISIONS.md)); also in section 5 of the feature map,
"Working choices of the snapshot cases", and its R22:

1. **Retake after a torn delete.** A torn snapshot is deleted (decision row 26) and the snapshot
   volume stays in the record: the agent takes it again, in the same pass when every delete
   answered, at a later instant (`main`'s "a try that fails is sent again"); `Volume.torn` counts
   it. The other reading would remove it from the record and fail the request (row 91).
2. **Discard after a snapshot.** While a volume has a hidden snapshot below it, a host discard on
   it frees no cluster and may keep reading the old bytes (dm-thin unmaps the block). This is
   the deliberate difference (14) (FEATURE_MAP section 4; row 89), with no fork change;
   `lab.snapshot_diverge` asserts it (a whole-cluster discard of a cluster the origin holds a
   copy of changes neither `free_clusters` nor the origin's own clusters), so that a change is
   noticed.
3. **The snapshot barrier and the converge.** The agent's step 12 resumes any gate it finds
   suspended on a primary, so a converge during a snapshot barrier would end it (FEATURE_MAP
   section 5, "A converge resumes a suspended gate"). The agent records its own barriers
   (`cn.CnAgent.barriers`: the gate, the deadline, the suspend counter read after the suspend)
   and step 12 leaves a gate in one suspended. The record lives in the agent object only, so a
   new agent (the old one crashed, its process alive) resumes the gate as any other and the take
   is found torn or not by the torn rule. The barrier stays in memory (row 92): the torn rule
   already makes a restart safe.
4. **Where the snapshot events are.** The take's stages, the torn deletes, the aborts and the GC
   are events of the CN agent's timeline (`snapshot_suspended`, `snapshot_taken`,
   `snapshot_checked`, `snapshot_resumed`, `snapshot_clone`, `snapshot_made`, `snapshot_torn`,
   `snapshot_abort`, `snapshot_gc`), not lines of the RPC log (`rpc-<node>.jsonl` holds the calls themselves).
   Every snapshot case keeps every CN agent's snapshot events in its `flow.json`
   (`snapshot_events`, `flows_m7.Events`), those of an agent object replaced in the case too.
   That is the shape for the Go port (row 93).
5. **Every snapshot case serves a volume.** `snapshot_delete_order` serves an unwritten 16 MiB
   volume to both hosts beside the volumes it writes on the CN, so that its cluster owners'
   handover has a listener to go optimized: the failover cases' promotion checks
   (`failover.promotion_checks`) time the lease wait by it, and a pool with no namespace never
   goes optimized. The checks are not changed for it; a takeover of a pool that serves no
   namespace is checked by the readiness signal of a term served, in `lab.transfer` (row 75;
   "Working choices of clone and transfer" below).

A take in a takeover's pass comes before the gates attach and before the pass's deferred lease
waits; the snapshot cases' handovers and takeovers run the failover cases' promotion checks per
pool; the snapshot cases need no World of their own; their loads may fail no IO at either host,
and every load's longest pause is bounded: by the snapshot deadline (plus the converge for an
agent stopped in its window), and for a load across a takeover by the failover cases' takeover
pause guard, as the failover cases' takeover parts are (feature map section 5, "Working choices of
the snapshot cases" 5).

## Working choices of the lease skip and the hazard case

Section 5 of the feature map, "Fast-failover working choices", lists the choices around the lease
skip on evidence and the timers of decision rows 137 to 143 with their reasons; in short: the
agent reads its evidence fresh, one `dnv_mirror_get` per mirror, only in a pass where the term is
not served, every slice is up and every leg's fence confirmed, never from a start's cached
answer; one pure function, `cn.start_evidence`, serves the agent and the checks and names
each mirror that is no evidence (missing, not running, another term, forced, `clean_start` not
true); the promotion checks judge the lease step by the fence pass the agent decided it in
(`failover.decision_pass`); `failover.promotion_checks` takes `expect` (`skip`, `wait`, or none,
by the mirrors): `failover.handover` expects the skip, `failover.takeover` the wait unless told
otherwise, and every direct caller states its rule; a planned handover's budgeted pause is the
bring-up alone; the pretend CN target of the unit tests models a start's cleanness from each
leg's superblock (an orderly stop makes the next start clean; a delete, a freeze or a lost
process does not; a create never is); the leg-operation cases' bounds follow the pool's lease
and deadline (`legflows.deadline_out_s`, `idle_out_s`, `out_bound_s`; `flows_m6.p40_hold_us`,
`lease_loss_bound_s`; their headroom at the 2 s deadline: [open_questions.md](../open_questions.md)
A6), while `deposed_primary`'s silence window and `takeover` (d)'s reset of the host process's
connections 10 s after the cut keep their values (they are not the lease or the deadline); the
leg-operation cases' pool keeps ratio 100, so that its metadata mirror keeps four regions
(open_questions.md A2).
The hazard case (`dnvlab/hazard.py`, the kit's `x_stale_read`): block B is the first block of the
volume's middle cluster; the reads through the old primary go 20 ms apart until one lease and the
margin after the write; parts 1 and 1n run at a lease of 15 s, so that the old primary answers
long enough for the negative run (1n, an agent whose margin is minus the lease) to show its stale
read (it rests on timing: open_questions.md A5); the part's verdict also wants the positive
control (zeros before the fault), an answered read after the write, every failure ANA
Inaccessible and no zeros after a failure, and in part 3 the old gate still `active` after the
stops, in mode `pass`, with its base and its lease not lost (`hazard.gate_after_problems`: only
then do its failures show the flag's "not serving").

## Working choices of clone and transfer

Section 5 of the feature map, "Working choices of clone and transfer", lists them as what the code
does; in short: a clone's source controller stays registered through an outage of the source
(`ctrlr_loss_timeout_sec` -1, no re-attach verb) and fails IO 1 s after its last path went, so a
hydrate call fails and is tried again and a host read of a cluster not copied fails up to the
destination's gate, which holds it for the pool's `hold_ms` (10 s; the agent's converge replays it);
a hydrate call with no answer in 10 s and no progress makes the agent reset its connections to the
source (a silent path, decision row 73; with progress, the event `source_slow` and no reset), and no
probe runs while no hydrate call does ([open_questions.md](../open_questions.md) B17); at `no_clone`
and `no_thinpool` nothing hydrates or detaches, a jump straight below `no_thinpool` stops the
hydrator too, and a clone's views and source go after the stores; the detach suspends every gate on
the clone's lvols or stripe for 10 s and stops before a slice if one reopened; a slice detached
already is done; the transfer's export is on every cntlr of the source pool, its gate with a bdev
UUID of its own; the hydration's batch and pause are options, the progress is the lvols' allocated
maps; the same-NQN case puts the two pools on two CN processes with disjoint cntlid slots and keeps
the destination parked until the source is; `clone_takeover`'s load stops before the kill; a pool
with no namespace is judged served by the agent's `lease_waited` (its term file's `served` mark);
P-41's refusal is the worker's (`flows_m10.has_data`), after a park that drains the writes in
flight; the record refuses a transfer's removal while a clone of it hydrates and the origin's unpark
while the transfer exists; a snapshot of a hydrating clone waits for the detach; a degraded clone is
no base until its source is back, and then the agent re-stacks its slice to open it; the sweep
deletes views after the stores and keeps a clone's source while a view of its own pool or an esnap
clone of its pool is listed. The limits of clone and transfer: open_questions.md B16.

## Working choices of the lineage rule and the campaign

Section 5 of the feature map, "Working choices of the lineage rule, the single-path case and the
campaign", lists them as what the code does (the lineage rule is decision row 90); in short: a
re-add refused -ESTALE (another lineage wrote the leg) makes the agent read the leg's superblock
first (`legs.forced_record`); a forced-start record that no confirmation names holds the leg (a
pending row naming the record's term and generation, the event `lineage_held` once per hold, nothing
removed or wiped), and so does a superblock it cannot read (the rule fails closed; the next pass
reads it again); a readable superblock with no record, and the other refusals the agent answers by a
remove and an add, are taken back at once. A person confirms with `Record.confirm_lineage_wipe(pool,
group, [(leg, forced_term, forced_generation)])`, naming the record the pending row showed: the
syncup hands it to the pool's current term only, the agent wipes the leg only while it holds that
record, and the report `lineage_wiped` uses it up (a second confirmation in the term adds its legs).
The hold is only a pending row: a replace or a leave of the held leg, or its DN's side delete, still
destroys its data with no confirmation (only tests do these in the lab; a port needs the hold in the
worker's repair: [open_questions.md](../open_questions.md) B15). The rule's test, "the superblock
carries a forced-start record", has a limit, a question of the mirror's design for the owner
(open_questions.md A12): the mirror copies the record into every later superblock, so after any
forced start of a group every later -ESTALE re-add of its legs waits for a person, while a leg of
another forced start that is older than the mirror's durable key is not refused by the mirror at all
and is taken back by a compare. In the campaign: a kill inside an RPC is drawn per run
(`--kill-after` fixes it); `md_error` fails one metadata write under every metadata leg at once
rather than through a stack of the campaign's own; the cluster owners are checked on the clean image
of a planned handover; and `md_error` counts the space only after the dirty load that reclaims a
failed insert's kept claim (fork change 58).
