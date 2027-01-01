<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# The lab

The lab is the data-plane suite of dnv's Go agents: Python that drives the agents on the lane as
a scripted worker. Each node of a small cluster (two CNs, three DNs, a host process) is a machine
of its role: a `dnv_tgt` started with the role's start-up config (the repository's `deploy/dnv/`,
staged) and the test build of the agent (`dnv-agent-test dn` per DN disk, `dnv-agent-test cn` per
CN) beside it, with its gRPC port, its local store and its log. The scripted worker keeps the
control-plane record, its stand-in for etcd (`dnvlab/model.py`), turns it into the schema's
requests (`dnvlab/pbconv.py`, the classes of the repository's `pb/schema.proto` that
`make -C dataplane pb` generates into `build/pb/`), sends each agent its syncups over gRPC and
reads the typed replies back into the record (`dnvlab/goagents.py`): every record flag an agent's
report sets is written by the scripted worker from the reply. The agents converge their nodes
themselves; the lab's checks (journals, raw leg compares, `bsinspect.py`, host checks) read SPDK
over JSON-RPC and the agents' logs. Faults and timing hooks go through the test build's hooks:
the DN agent's wrap file (error and delay wrappers), the CN agent's hold folder (a pass stopped at
a timeline event) and `DNV_LAB_MUTANT`. Every flow (create a pool, a volume, grow a slice, take
over...) is a function and a case of the lane suite `lab`; "The cases" says what each does and
checks. The consistency campaign, a suite of its own, faults the flows under load.

Start with the top-level [README.md](../README.md) for the rules: the lab is a test program and
runs **only on the lane, from a stage**, never on the build host (rule 1). Only its pure modules
(names, sizes, the bitmap mapping, the conversions) and their unit tests run anywhere.

## What it holds

The package's core: the names, the sizes, the recording RPC client, the control-plane record, the
atomic files, the data-bitmap mapping, the scripted worker (the conversions and the gRPC calls),
the lane topology, the status predicates, the hosts and the journaled loads. On the core, each
feature area adds its flows and the worker's code they need. The suffix of a module's name (`_mN`,
and `_go` for the cases of the agents' own rules), in `dnvlab/` and in `tests/unit/`, says which
area the module belongs to (a module without one is of the core, or names its area itself:
`failover.py`, `legflows.py`, `stripes.py`, `owners.py`, `campaign.py`, `hazard.py`); the tuple
of an area's cases carries the same suffix (`flows.M4_FLOWS`, `flows_m5.M5_FLOWS`, and so on, to
`flows_go.GO_FLOWS`):

| Suffix | Feature area | Modules |
|---|---|---|
| none | the core flows: a DN's role, pools, volumes, host IO, growth and auto-grow, the data bitmap, discard, no space, status, the converge and the sweep | `flows.py` (`M4_FLOWS`) and the core modules |
| `_m5` | failover: standby, handover, takeover, the deposed primary, host ACL and cut, park, the read-only level, the teardown ladder | `flows_m5.py`; `test_flows_m5.py` |
| `_m6` | leg operations: fail and re-add, the leg deadline, replace, repair, scrub, the forced starts | `flows_m6.py`, `faults_m6.py`; `test_flows_m6.py`, `test_record_m6.py`, `test_world_m6.py` |
| `_m7` | snapshots | `flows_m7.py`; `test_flows_m7.py` |
| `_m8` | several slices: the flows at four slices, the stripe, `stripe_no_space` | `flows_m8.py`; `test_flows_m8.py` |
| `_m10` | clone and transfer, a clone deleted with force, live migration | `flows_m10.py` |
| `_m11` | a Linux host on a single path | `flows_m11.py` |
| `_go` | the agents' own rules on the data plane: an agent's restart and the data plane's, the reply codes, the planned handover's hold and flip, the non-destructive creation, the served term before a handover, the forced start's one attempt; the faults under them (a DN process shared by several disks, a full local store, disk errors, a held side, a silent DN, long group cuts, damaged store metadata, a lost volume, an agent restart in mid-hydration, a partition as a disk); two namespaces of one volume; the suite's list of cases and of those at one slice only | `flows_go.py`; `test_flows_go.py` |

**Failover** (`dnvlab/flows_m5.py`, nine cases): the faults (`dnvlab/faults.py`), the inspection
(`dnvlab/inspect.py`), the host check (`dnvlab/hostcheck.py`) and the worker's failover steps
(`dnvlab/failover.py`), with park, an added cntlr and the timeline events in the record and the CN
agent.

**Leg operations** (`dnvlab/flows_m6.py`, ten cases, at one slice only): the legs' roles in the
record, the CN agent's leg step (`agent/cnagent`: re-add, add, replace, remove, fail, the forced
start, the scrub), test wrappers the DN agent makes itself, the lease wait counted from the legs a
start was given, the worker's leg operations (`dnvlab/legflows.py`, `dnvlab/faults_m6.py`) and the
oracle (a raw compare of every leg's data area, the checks that a copy skipped the regions the
data bitmap marks empty: `dnvlab/oracle.py`). "The cases" says what each case does and checks.

**Snapshots** (`dnvlab/flows_m7.py`, four cases): the CN agent's snapshot step (`agent/cnagent`:
torn deletes, the GC of hidden snapshots, takes under a gate barrier), the record's rules for
snapshot volumes and the cluster-owner check of a metadata image (`dnvlab/owners.py`). A gate of a
dropped namespace still on the origin is in the barrier. "The cases" says what each case does and
checks.

**Several slices** (`dnvlab/flows_m8.py`, `dnvlab/stripes.py`): a pool keeps a stripe unit (the
control plane's `model.FitStripe`: 1 MiB up to four slices), a volume over N > 1 slices is a whole
number of N x max(unit, cluster), and the CN agent puts it on a `dnv_stripe` over its slices' lvols
in slice order, which the gate attaches; it adopts a stripe only as the record has it, and tears
stripes down after the gates and before the lvols and the stores (a volume delete, the sweep, a
release, the deposed teardown, the ladder's `no_thinpool` rung, a re-stack). Snapshots run over
every slice under one barrier, the snapshot volume a stripe over its clones. At one slice there is
no stripe and no `dnv_stripe` call. The flows run at 1, 2 or 4 slices (`flows.FLOW_SLICES`;
[stripe/design/DESIGN.md](../stripe/design/DESIGN.md) section 13.4): the cases of `flows.py`,
`flows_m5.py` and `flows_m7.py`, and `clone`, `clone_takeover` and `clone_force_delete`, keep their
names with `--slices 4` and check per slice what they check of the one slice, predicted only by the
stripe's map (`flows.locate_cluster` and its kin); `stripe_no_space` (always four slices) fills one
slice of four and wants Capacity Exceeded at both hosts, also for a write across a unit end into
the next member.
"The cases at four slices" says what each case checks there.

**The lease skip and the timers**: the slice stores' metadata ratio is 10 (`--md-ratio`; decision
row 138 of [docs/DECISIONS.md](../docs/DECISIONS.md)); a DN's own store is sized by the sides it
can hold (decision row 154; on the lab's 4 GiB images of 64 MiB extents, 193 metadata pages at
ratio 302), and the leg-operation cases' pool keeps 100 (`flows_m6.M6_RATIO`; [open_questions.md](../open_questions.md)
A2). A pool's lease is 4 s and its leg deadline 2 s (`--lease-ms`, `--deadline-ms`), the margin 3 s
(`failover.LEASE_MARGIN_S`, the margin the scripted worker sends), and the timer rule has two checks
for them (decision row 140; below). The CN agent serves a term without the lease wait when the
`SyncupCntlr` it converges carries the fence confirmation of every leg of the pool at the term and
every mirror of every slice runs under the term with a clean start, not forced (`dnv_mirror_get`'s
`clean_start`, read at that moment: the agent's `skipEvidence`, `agent/cnagent/serve.go`; the
checks' `failover.start_evidence`; decision row 139): the timeline's `lease_skipped`, with the term,
the mirrors and the legs. Otherwise it waits one lease and the margin after its own latest receipt
of a confirmation of the legs given to a start at the term, on its own clock: `lease_waited`, with
the term and the count of the mirrors. Why the wait was not skipped (a mirror created, started
unclean or forced, at another term or not running; a leg not confirmed in the request) is in no
event and no row: the cntlr's PENDING row says only that the term waits for the lease and until
when ("waiting for the lease until ..."), or, while that end cannot be told, which legs given to a
start are not confirmed ("term N not served yet: ..."), and the checks work the reason out from
the mirrors (`failover.start_evidence`). So a planned handover, whose
mirrors the old primary stopped in order, opens without the wait, and a takeover waits. A mirror
stops in order only under a term served, and the worker starts a planned handover only once the
primary reports its term served (the cases `handover_waits_served` and `release_unserved`). Every
promotion check reads which of the two rules holds from the new primary's own mirrors, and its
caller states the one it expects (`expect` of `failover.promotion_checks`, below).
`dnvlab/hazard.py` is the hazard case's step (the stale read the wait protects against; decision row
142), which the kit's case `x_stale_read` runs ([perf/README.md](../perf/README.md)); the mirror's
lease flag reads "not serving" while no mirror of the pool runs on a node, and the gates there fail
IO bound for a base. Every dirty load of an lvol store recovers with the fork's batched scan (fork
changes 61 and 62, `recovery_qd` 16). The agents' rules are the repository's `doc/llm/cnagent.md`'s;
"Working choices of the lease skip and the hazard case" below holds the choices of the checks. The
kit's matrix `failover` (`x_failover`, `x_unclean`, `x_stale_read`) runs these rules on the lane;
its layout for a 2-vCPU machine ([perf/layouts/tiny-2cpu.json](../perf/layouts/tiny-2cpu.json)) has
not been run on dnv's Go agents ([open_questions.md](../open_questions.md) C1).

**Clone and transfer** (`dnvlab/flows_m10.py`, seven cases): the record's transfers and clones
(`dnvlab/model.py`: a transfer is a subsystem of the source pool that exports one volume under the
name and identity of the repository's `XferNqn` and `XferNsIdentity`; a clone is a volume of the
destination pool with its source and its has-data clusters, marked `parented` by the scripted
worker once the primary reports its copy started, and `deleting` once deleted with force), the CN
agent's transfer export (its host side, `agent/cnagent`: on every cntlr of the source pool a gate in
fail-writes mode, read-only on the primary's base, with a bdev UUID of its own) and its clones (on
the destination's primary: the source's `bdev_nvme` controller and, over several slices, the member
views before any store loads; each slice's lvol an esnap clone, served at once; a hydrator that
copies the has-data clusters in batches, whose call is also the source's keep-alive probe: a silent
source's connections are reset at 10 s; the final check and the detach under the suspend of every
gate on the clone's lvols, only for a clone whose record says its copy started; a clone deleted
with force detached without the final check before its record goes; the views and the source
dropped; a clone that loaded degraded opened by a re-stack once its source is there; a volume left
an esnap clone of a source no clone of the request names refused as degraded), the park's drain of
the writes in flight, and a snapshot of a hydrating clone deferred until its detach. The cases are
`transfer`, `clone`, `clone_takeover`, `clone_force_delete`, `clone_source`, `clone_snapshot` and
`live_migration`, at one slice, `clone`, `clone_takeover` and `clone_force_delete` also at four
(through member views); "The cases" says what each does and checks.

**The lineage rule, the single path and the campaign**: the lineage rule in the CN agent's leg
step (`agent/cnagent`; `Record.confirm_lineage_wipe` in `dnvlab/model.py`; part (c) of
`md_forced_start` and `data_forced_start` shows it; below, "Working choices of the lineage rule and
the campaign"); the case `single_path` (`dnvlab/flows_m11.py`: the
lane's kernel host on one path waits, and never fails, at a deposed primary and at a teardown
level); and the suite `campaign` (`dnvlab/campaign.py`, `campaign/run_campaign.py`: thirteen
scenarios of faults under load with one oracle; below, "The consistency campaign").

**The agents' own rules** (`dnvlab/flows_go.py`, twenty-one cases, all at one slice only but
`shared_volume`, at four slices too), each on the
lane's processes: an agent killed and started again while its `dnv_tgt` serves, and a `dnv_tgt`
killed and started again while its agent runs (`DATA_PLANE_RESTARTED`, the takeover or the same
cntlr promoted again); every reply code of the agents; the planned handover that holds the old
path, then flips; the creation that never builds over what may exist (`VOLUME_NOT_ADOPTED`, a
mirror started before it is created, a store loaded before it is made); the handover that waits
for a served term and the release under an unserved one; the forced start tried once per group
and term once it may have written, and again at every converge while the mirror refuses it before
any write; and the faults the agents meet: several DN agents on one DN process, a full local
store, errors under a DN's disk, a side the data plane refuses to delete, a DN silent to new
connections, every leg of a group cut for 2, 8 and 20 s, a damaged store super block on every
metadata leg (`STORE_LOAD_FAILED`), a created volume's lvol deleted by hand (`VOLUME_LOST`), the
destination's agent killed in mid-hydration, and a partition of a loop device as a DN's disk;
a new slice over a crafted store super block that a deleted pool left on reused extents,
which the new metadata mirror's create zeroes before the first load; a gate held on an error
of its base, which the primary's own gate watch resumes with no syncup; and two namespaces of one
volume, in two subsystems, served from the volume's one bdev by two gates under their shared
claim.
"The agents' own rules" in "The cases" says what each shows.

The lab's processes are held to strict checks (the mirror harness's `spdk_proc.py`): a planned
kill -9 or SIGSTOP of a process that is not running fails the case with its exit and its log's
report lines; an unexpected exit is kept when the process is started again and reported at the
case's end; and glibc's failed-assert line counts as a sanitizer report, in the processes' logs
and in the lane's scan of a run. The host process starts with ASan's `handle_abort=1`, so that an
abort prints its stack ([open_questions.md](../open_questions.md) A17).

## Running it

On the build host, from the dataplane folder (after `make` and `make stage`, with the lane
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
(`--slices=4` or `--slices 4`) the cases recorded at one slice only are left out (the ten
leg-operation cases, `transfer`, `clone_source`, `clone_snapshot`, `live_migration`,
`single_path` and twenty of the cases of `flows_go.py`, all but `shared_volume`):
`scripts/vm-run.sh` expects every other
recorded case (its `LAB_ONE_SLICE`), gives a run without `--only` the `--only` of those, and
refuses a run whose `--only` names a one-slice case; `run_lab.py` itself fails such a case at once
at several slices, before any process starts.

The pure unit tests (749) run on the build host (no SPDK, no socket, no device), after
`make pb` (the schema's Python classes in `build/pb/`; `make pyunit` runs both and the kit's unit
tests):

```
make pb
python3 -m unittest discover -s lab/tests/unit
```

### Recorded cases

The suite's cases, in order (`LANE_CASES[lab]` of `scripts/vm-run.sh`, `flows_go.LAB_FLOWS`:
`flows.M4_FLOWS` then `flows_m5.M5_FLOWS` then `flows_m6.M6_FLOWS` then `flows_m7.M7_FLOWS` then
`flows_m8.M8_FLOWS` then `flows_m10.M10_FLOWS` then `flows_m11.M11_FLOWS` then
`flows_go.GO_FLOWS`, the cases of `tests/run_lab.py`; a unit test keeps the three equal, and
`LAB_ONE_SLICE` equal to `flows_go.ONE_SLICE_FLOWS`: the leg-operation cases,
`flows_m10.M10_ONE_SLICE`, `single_path` and every case of `flows_go.GO_FLOWS`); each is one flow,
run on the Go agents by the scripted worker:

| Flows | Area | Cases |
|---|---|---|
| `flows.M4_FLOWS` | the core | `dn_role pool_create_delete volume_create_delete host_io growth data_bitmap discard no_space status converge_idempotent auto_grow converge_sweep` |
| `flows_m5.M5_FLOWS` | failover | `standby planned_handover takeover deposed_primary host_acl host_cut park read_only teardown_ladder` |
| `flows_m6.M6_FLOWS` | leg operations | `md_leg_fail_readd data_leg_fail_readd leg_deadline md_leg_replace data_leg_replace leg_repair leg_repair_restart scrub md_forced_start data_forced_start` (one slice only) |
| `flows_m7.M7_FLOWS` | snapshots | `snapshot snapshot_diverge snapshot_torn snapshot_delete_order` |
| `flows_m8.M8_FLOWS` | several slices | `stripe_no_space` (four slices whatever `--slices` says) |
| `flows_m10.M10_FLOWS` | clone and transfer | `transfer clone clone_takeover clone_force_delete clone_source clone_snapshot live_migration` (all but `clone`, `clone_takeover` and `clone_force_delete` at one slice only) |
| `flows_m11.M11_FLOWS` | a host on a single path | `single_path` (one slice only) |
| `flows_go.GO_FLOWS` | the agents' own rules | `agent_restart data_plane_restart reply_codes hold_flip_handover non_destructive_create shared_dn_process store_full dn_disk_error dn_side_held attach_silent_dn group_cut_long metadata_damage volume_lost handover_waits_served release_unserved forced_start_once clone_agent_restart dn_partition crafted_store_image gate_hold_resumed shared_volume` (one slice only but `shared_volume`) |

`dn_role`'s 512-byte refusal runs a probe DN agent (not in the record) beside the DN's
`dnv_tgt`, and the sweeps (`converge_sweep`, the sweep parts of the core cases) wait the agents'
own 30 s grace.

At one slice the suite has 65 cases: 12 of the core, 9 of failover, 10 leg operations, 4
snapshot cases, `stripe_no_space`, 7 of clone and transfer, `single_path` and the 21 of the
agents' own rules. At `--slices 4` it has 30, with the same names: those of `M4_FLOWS`,
`M5_FLOWS`, `M7_FLOWS` and `M8_FLOWS`, `clone`, `clone_takeover` and `clone_force_delete`, and
`shared_volume`. The expected result is every case PASS (65 of 65 at one slice, 30 of 30 at four),
with no sanitizer report and no assertion line; one repetition takes about 84 minutes at one slice
(17 of them the 18 cases of `flows_go.py` other than `crafted_store_image`, `gate_hold_resumed` and
`shared_volume`) and about 54 minutes at four, on the debug stage, without what no timed run holds
(those three cases, `clone_force_delete` and part (e) of `clone_source`). The campaign's scenarios
are cases of their own suite, `campaign` ("The consistency campaign"), not of `lab`: 13 of 13 PASS,
with no sanitizer report and no assertion line, every scenario once in about 18 minutes.

### Options

Besides the runner's own (`--only`, `--repeat`, `--run-dir`, `--binary`, `--log-flag`,
`--stop-on-fail`, `--list`), from `dnvlab/world.py`:

| Option | Default | What |
|---|---|---|
| `--slices N` | 1 | slices per pool: 1, 2 or 4 (`flows.FLOW_SLICES`; the suite's cases are listed for 1 and 4), each volume a `dnv_stripe` over them; the cases of `flows_go.ONE_SLICE_FLOWS` run at 1 only, `stripe_no_space` at 4 always |
| `--legs N` | 3 | legs per mirror |
| `--data-mib N` | 256 | data size of each data mirror |
| `--max-data-groups N` | 4 | data mirrors a slice may grow to |
| `--md-ratio N` | 10 | metadata pages per 100 clusters of the largest slice store (`sizes.MD_RATIO`; decision row 138); a DN's own store is sized by the sides it can hold (decision row 154), and the leg-operation cases keep 100 for their pool (`flows_m6.M6_RATIO`; [open_questions.md](../open_questions.md) A2) |
| `--lease-ms`, `--deadline-ms`, `--hold-ms` | 4000, 2000, 10000 | the pool's lease, the mirrors' leg deadline, the gates' hold-on-error deadline (`model.LEASE_MS`, `DEADLINE_MS`, `HOLD_MS`; the lease and the deadline: decision row 140); a pool keeps the values it was made with |
| `--grace-s S` | 30 | the sweep's grace before an orphan goes: the Go agents' own fixed 30 s (`common.OrphanGrace`), which the lab's waits for a sweep take from this option |
| `--cn-cores 1\|2` | 1 | one core per CN (0x1, 0x4) or two (0x3, 0xc) |
| `--cn-mem-mb`, `--dn-mem-mb`, `--host-mem-mb` | 1024, 768, 768 | hugepage memory per process |
| `--cn-dup-host restrict\|allow` | restrict | the CNs' `dup_host_policy` in every case (DNs always run `restrict_per_listener`; allow: SPDK's default, which the CN agent refuses: the World refuses a case under it before anything starts, and writes such a config only for a CN started without its agent, `World.start(name, agents=False)`) |
| `--cn-iobuf-large`, `--cn-iobuf-small`, `--cn-crdt` | not sent | CN start-up-only calls (`iobuf_set_options`, `nvmf_set_crdt`) |
| `--cn-no-zero-on-allocate` | off | the CNs start with zero-on-allocate off: a measuring configuration of the perf kit only (a thin volume then shows old bytes; [perf/README.md](../perf/README.md)), which the CN agent refuses (as `--cn-dup-host allow`) |
| `--dn-shared` | off | every DN node's agent beside one DN-role `dnv_tgt`, dn1's (a DN machine of several disks); each agent keeps its own disk, ports and local store |
| `--agent-log-level debug\|info\|warn` | info | the Go agents' `--log-level` (info: every mutating call to `dnv_tgt` logged, which the exact-RPC checks read) |
| `--dn-disk-gib N` | 4 | DN disk image size |
| `--dn4` | off | a fourth DN, for repairs and moves across DNs (the leg-operation cases set their own) |
| `--addrs` | off | one loopback address per process, so that one CN can be cut from the DNs alone: each CN agent starts with `--leg-src-addr`, its own address, so its leg and clone-source connections leave from it (and socket zero copy off); `takeover` always has them |
| `--pools N`, `--load-seconds S` | 1, 10 | for the cases that take them |
| `--stop-s S` | 180 | `converge_sweep`: how long every agent stays stopped under the hosts' writers (several minutes) |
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

The clone and transfer cases' own (`dnvlab/flows_m10.py`), sent as every clone's `HydrateConf`
in the `SyncupCntlr` (`clone_takeover` and `clone_source` set 1 cluster per call and a 0.3 s pause
of their own, and `clone` does for its race rounds, so that the copy lasts; `clone_source` (b)
sets a 1.5 s pause, so that its calls cross the handover, and (e) 32 clusters per call over a
slowed source; `clone_force_delete` sets 1 cluster per call and a 0.05 s pause over a slowed
source, so that a hydrate call runs at its latch):

| Option | Default | What |
|---|---|---|
| `--hydrate-batch N` | 4 | clusters per `bdev_lvol_hydrate` call (1 to 1024; small on the lane, so that a case acts in mid-copy) |
| `--hydrate-pause-s S` | 0.05 | the hydrator's pause between two calls |

The campaign's own (`dnvlab/campaign.py`, the suite `campaign` only):

| Option | Default | What |
|---|---|---|
| `--kill-after S` | drawn per run | the kill inside an RPC (`delete_kill`, `snapshot_kill`, `merge_kill`) S seconds after its request, a reproducer |

### The core fault cases on the release variant

The fault suites run the debug variant: the regression's lab and campaign runs deploy
`build/stage-dnv`. The program a release ships is the product build of the release variant. The
release variant's stage, `build-rel/stage-dnv` (`make VARIANT=release stage`), also holds a test
build of `dnv_tgt`, linked against the release SPDK tree, with the `dnvtest` RPCs and the error
and delay bdevs the lab needs, without the sanitizers and without `DEBUG`. These run on it once
before a set of changes is done, besides the regression's runs on the debug variant:

- the cases of the core faults: `host_io` (a pool serves IO), `takeover` (a kill of the primary's
  `dnv_tgt`; its part (d) cuts one CN from the DNs alone), `planned_handover`, `dn_role` (a DN
  killed and back), `md_leg_fail_readd` and `data_leg_fail_readd` (a leg out and back, and a leg
  whose controller gave up attached again once its DN answers), `leg_repair`, `md_leg_replace`
  and `data_leg_replace` (a leg moved to another DN), `snapshot`, `transfer` and `clone`;
- the lab's other fault cases: `deposed_primary`, `host_cut`, `leg_deadline`, `md_forced_start`,
  `data_forced_start`, `snapshot_torn`, `clone_takeover`, `agent_restart`, `data_plane_restart`,
  `store_full`, `dn_disk_error`, `dn_side_held`, `attach_silent_dn`, `group_cut_long`,
  `metadata_damage`, `volume_lost`, `forced_start_once`, `clone_agent_restart` and
  `dn_partition`;
- the cases of four faults that must never stand as a known limit: `crafted_store_image` (a new
  slice over a crafted store super block that a deleted pool left), `leg_repair_restart` (a start
  between a repair's remove and its add), `gate_hold_resumed` (a gate held on an error, resumed by
  the primary's own watch) and `clone_force_delete` (a clone deleted with force while it
  hydrates);
- the whole consistency campaign: every crash and fault scenario, judged by one oracle.

On the build host, from the dataplane folder (with the lane described in `local.env`), on a stage
built from the tree under test (never an older stage):

```
make VARIANT=release stage
scripts/regression.sh --release-hugepages \
  "--stage build-rel/stage-dnv preflight" \
  "--timeout 2400 --variant release campaign" \
  "--timeout 6000 --variant release lab --only host_io,takeover,planned_handover,dn_role,md_leg_fail_readd,data_leg_fail_readd,leg_repair,md_leg_replace,data_leg_replace,snapshot,transfer,clone,deposed_primary,host_cut,leg_deadline,md_forced_start,data_forced_start,snapshot_torn,clone_takeover,agent_restart,data_plane_restart,store_full,dn_disk_error,dn_side_held,attach_silent_dn,group_cut_long,metadata_damage,volume_lost,forced_start_once,clone_agent_restart,dn_partition,crafted_store_image,leg_repair_restart,gate_hold_resumed,clone_force_delete"
```

The run passes when every `SUITE` line has `exit=0` (the preflight's verdict is `-`, the other
two `PASS`), the last line starts `TOTAL suites=3 failed=0`, and each of the 35 cases named has
its `DNV-RESULT lab.<case> PASS` line in the regression's log, the file `regression.sh`'s first
line names after `log` (the suites' own output goes there, not to the terminal), and in the
`summary.txt` of the lab run's results folder, which its `SUITE` line names under `results=`.
Every case runs at one slice, the lab's default; the campaign's 13 scenarios run once each. The
preflight checks that every binary of the stage finds its libraries on the lane. The CSI driver's
path from a provision to a mount, a core case of the system, is no lab case: the repository's
Kubernetes suite runs it, on the debug variant.

What differs between the variants:

- the debug variant runs under the sanitizers and is several times slower, so a pause it measures
  is longer, and a race it loses the release variant can win (a kill placed in mid-copy can come
  after the copy has ended there, and the case's own check of the kill's effect then fails, such
  as `lab.data_leg_replace`'s replace that drops its new leg);
- SPDK compiles some constants by variant; one of them touches dnv: the bound on an NVMe-oF
  Fabrics Connect, absent under `DEBUG` and half a second otherwise. The agents give it on every
  attach of a leg or a clone's source as the pool's leg deadline, so it is the same in both
  variants;
- `assert()` is compiled out of the release variant, so a state a debug run stops on goes on
  there.

A case that passes on one variant and fails on the other is a finding, never noise: the program
that ships behaves otherwise than the build the suites prove. The failure is fixed: in the product
when the release `dnv_tgt` or an agent misbehaves, in the case when its timing assumed the debug
build (a bound read from a debug run, a kill placed by a sleep). A case of the core faults and the
four cases above are never recorded as a difference: the work stays on them. For another case of
the list that cannot be fixed, the difference is recorded under "Known differences" below: the
case and its part, what the release variant does, and why. The case stays in the list and stays
green on the debug variant.

**Known differences.** None recorded.

## The cases

One subsection per case of the suite `lab` (the case `lab.<flow>`): what it does and what it
checks. The calls are named in the order the agents send them to their `dnv_tgt` (the "tgt rpc"
records of `agent-<node>.log`; the test tools' own calls are in `<case>/rpc-<node>.jsonl`), with
the placeholders of the table below for the names of "Names". The cases are grouped by the module
that holds them:

- `lab.dn_role` to `lab.converge_sweep`, the stack and its converge: `flows.<flow>` of
  [dnvlab/flows.py](dnvlab/flows.py);
- `lab.standby` to `lab.teardown_ladder`, the failover cases: `flows_m5.<flow>` of
  [dnvlab/flows_m5.py](dnvlab/flows_m5.py), after a part of their own (their world, and findings
  about SPDK's initiator and its sockets);
- `lab.md_leg_fail_readd` to `lab.data_forced_start`, the leg-operation cases: `flows_m6.<flow>`
  of [dnvlab/flows_m6.py](dnvlab/flows_m6.py), after a part of their own (their world and oracle,
  and a finding about the SPDK host);
- `lab.snapshot` to `lab.snapshot_delete_order`, the snapshot cases: `flows_m7.<flow>` of
  [dnvlab/flows_m7.py](dnvlab/flows_m7.py), after a part of their own (their world and the
  barrier oracle);
- the cases at four slices: what changes when the stack, failover and snapshot cases run at four
  slices, and `lab.stripe_no_space` ([dnvlab/flows_m8.py](dnvlab/flows_m8.py));
- `lab.transfer` to `lab.live_migration`, clone and transfer: `flows_m10.<flow>` of
  [dnvlab/flows_m10.py](dnvlab/flows_m10.py), after a part of their own (their world);
- `lab.single_path` ([dnvlab/flows_m11.py](dnvlab/flows_m11.py));
- the twenty-one cases of the agents' own rules ([dnvlab/flows_go.py](dnvlab/flows_go.py));
- and the consistency campaign, the suite `campaign` of its own
  ([dnvlab/campaign.py](dnvlab/campaign.py)).

| Placeholder | Object | Name (the table of "Names") |
|---|---|---|
| `<t>` | the pool's term | 1 at creation, one more per promotion |
| `<pool>` | the pool's lease group | `dnv-{c}-{sp}` |
| `<disk>`, `<dn_lvs>` | a DN's disk bdev and its lvol store | `dnv-{c}-{dn}-dk`, `dnv-{c}-{dn}` |
| `<side>` | a side: a thick lvol in `<dn_lvs>` | `d4-{sp}-{side}` |
| `<leg_nqn>` | the subsystem that exports one leg's side on its DN | `nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}` |
| `<cn_host>`, `<old_host>` | the host NQN of the new and of the old primary cntlr at its term | `nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}:{term}` |
| `<leg>`, `<md2>` | the `bdev_nvme` controller of a leg on the CN (its bdev `<leg>n1`); a leg named by its group and DN | `dnv-{c}-{cn}-c9-{sp}-{leg}` |
| `<md>`, `<d0>` | the metadata mirror and a data mirror of a slice | `dnv-{c}-{cn}-ca-{sp}-{grp}` |
| `<concat>`, `<lvs>` | a slice's concat and the lvol store on it | `dnv-{c}-{cn}-c1-{sp}-{slice}`, `dnv-{c}-{sp}-{slice}` |
| `<vol>` | a volume's thin lvol in one slice, addressed as `<lvs>/<vol>` | `c3-{td}` |
| `<stripe>`, `<gate>` | a volume's stripe (none at one slice) and its namespace's gate | `dnv-{c}-{cn}-c4-{sp}-{td}`, `dnv-{c}-{cn}-c6-{sp}-{ns}` |
| `<nqn>` | the host-facing subsystem | `nqn.2026-12.io.dnvlab:{pool}` |
| `<xfer nqn>`, `<xfer gate>` | a transfer's subsystem and its gate on each CN of the source pool | `nqn.2024-01.io.dnv:4:{c}:{sp}:{xfer}`, `dnv-{c}-{cn}-c8-{sp}-{xfer}` |
| `<source ctrlr>` | a clone's source on the destination's primary (its bdev `<source ctrlr>n1`) | `dnv-{c}-{cn}-c7-{sp}-{td}` |

The used clusters of a slice store (the fork's `bdev_lvol_get_lvstore_used_clusters`) are F3 in
the checks' texts, an lvol's allocated clusters (`bdev_lvol_get_allocated_clusters`) F4. Levels
are the record's words: `no_thinpool` is the schema's `SP_LEVEL_NO_STORE` and `no_redund` its
`SP_LEVEL_NO_MIRROR`; the others are the same words (`dnvlab/pbconv.py`).

**Timers and sizes.** Every case runs at the lab's defaults ("Options"): a lease of 4 s, a leg
deadline of 2 s, a margin of 3 s, metadata ratio 10 (at the lab suite's 256 MiB data groups the
store has 2,044 metadata pages, as at ratio 100); the leg-operation cases make their pool at
ratio 100 (`flows_m6.M6_RATIO`, [open_questions.md](../open_questions.md) A2). Every dirty load
takes the batched scan. A promotion opens without the lease wait only on the evidence of decision
row 139 (every leg of the pool confirmed at the term in the request converged, every mirror running
at that term with a clean start, not forced): the promotion check of a planned handover expects
the skip, that of every other promotion the wait. The leg-operation cases' bounds follow the
pool's lease and deadline (`lab.leg_deadline`, `lab.data_leg_replace`, `lab.md_forced_start`). A
case's result is pass or fail: the lane is shared
and runs the debug build (ASan, UBSan), so its times show that a feature works, not how fast. The
lane's measured times, with the settings they were taken at, are in
[docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md) (sections 1.3 and 4).

**The world of every case** ([dnvlab/world.py](dnvlab/world.py)): on the WSL2 lane (the
top-level [README.md](../README.md), section 10), five `dnv_tgt` processes started with their
role's start-up config, each with its Go agents beside it ("The lane topology": `cn_a`, the
pool's primary cntlr; `cn_b`, its standby; `dn1` to `dn3`), a sixth as the SPDK host (its
`bdev_nvme` reaches both CNs and carries the journaled loads), and the lane's own kernel NVMe/TCP
initiator with native multipath, which every case that serves a volume connects through both CNs:
one head device with a path per cntlr, ANA optimized at the primary and inaccessible at the
standby. A pool has one slice: a metadata mirror of 8 MiB (`md_size`, ratio 10, room for four
data groups) and one data mirror of 256 MiB (64 MiB in `lab.no_space`), each with a leg on every DN
(three legs), cluster 1 MiB, region 8 MiB, lease 4 s, leg deadline 2 s. DN disks are 4 GiB sparse
image files (AIO, `fallocate`) whose stores have the extent of 64 MiB as their cluster: a side is
whole extents (the record's 9 MiB metadata side and 257 MiB data side, the mirror's data offset
plus its data, take 64 and 320 MiB).

**The end of every case** (`flows.finish`): every module's status against the record
(`flows.model_problems`) and the "pool sound" predicate (`dnvlab/status.py`); the hosts off (the
kernel host disconnects only the NQNs it connected, `nvme disconnect -n`; the host process detaches
its controllers); every namespace, volume, subsystem and pool deleted; then no object of the case's
cluster on any node and every DN store all free. A pool delete is, on the primary,
`bdev_lvol_unload_lvstore {abandon: true}`, `dnv_concat_delete`, `dnv_mirror_delete` per mirror,
`bdev_nvme_detach_controller` per leg, and on each DN `nvmf_delete_subsystem` then
`bdev_lvol_delete` per side: the reverse of the bring-up, at once, because a deleted pool's data
need not survive (the CN agent's sweep acts at once on what a syncup change dropped).

### `lab.dn_role`

- **What it does:**
  1. A probe DN agent that no record names, beside `dn3`'s `dnv_tgt`, refuses a disk of the wrong
     block size before anything is made on it: a disk bdev made by hand at 512-byte blocks without
     the disk option `blk4k`, and one of 4096-byte blocks under the option (a drive that offers a
     4096-byte format is the owner's to decide). Each time the `SyncupDn` reply holds an error row
     of the disk naming its file and the block size, the agent's log holds no mutating call, no
     store and no adapter are made, and the file's first bytes stay.
  2. Pool `p1` made (`lab.pool_create_delete`). The primary's machine (its agent and its
     `dnv_tgt`) is killed (`kill -9`) before any DN goes away: a live mirror excludes a leg that
     stays silent, and a leg's re-add is the leg-operation cases' (`lab.md_leg_fail_readd` on).
  3. `dn3`'s machine killed and started again with its agent's local store. The agent's start-up
     pass rebuilds from the store alone, with no syncup: `bdev_aio_create`,
     `bdev_lvol_load_lvstore` (the same side lvols, same UUIDs; nothing created), then per leg
     `nvmf_create_subsystem`, `nvmf_subsystem_add_ns`, `nvmf_subsystem_add_listener`,
     `nvmf_subsystem_add_host <cn_host>`. A connect with the standby cntlr's host NQN, and one
     with the SPDK host's, is refused; no controller is listed.
  4. The same with its local store lost: the agent knows nothing (`GetDnInfo`: an unknown DN)
     and writes nothing until the worker's syncups come again; after them, the same calls and the
     same sides from the disk's store, only the syncup's term's host admitted.
  5. A higher term before the primary comes back: with its machine still down, the same cntlr is
     promoted again (term 2, with its host NQN of term 2: one per cntlr and term) and the worker's
     fence round reaches every DN first; with no controller of the earlier host left, each DN
     removes every host, admits the new term's host and confirms at once; a connect with the
     earlier term's host NQN is refused. The primary's machine starts again; its `SyncupCntlr`
     carries the relayed confirmations of term 2, so it sends `bdev_nvme_attach_controller` x6,
     `dnv_mirror_start` x2 (unclean), `dnv_concat_create`, `bdev_lvol_load_lvstore`,
     `dnv_mirror_set_data_regions` with token 0, waits for the resync, and serves its term one
     lease and the margin after its receipt of the confirmations (unclean starts are no evidence
     for a skip); the pool is sound.
  6. The DN's sweep, on `dn1`: made by hand, a leg subsystem of this cluster with no namespace and
     the DN's own listener and a side lvol that no side names (dnv orphans), a subsystem with a
     foreign NQN, a leg subsystem of another cluster, `nqn.2024-01.io.dnv:5:zz` (in dnv's
     namespace, it decodes to nothing) and a foreign lvol in the DN's store. A `SyncupDn` before
     the agent's grace (30 s from its first listing) names the two orphans and leaves them (reply
     code 4); one past the grace deletes them; the others are never touched.

  The block-size adapter's suite runs the same case over DN disks of 512-byte blocks with the
  option `blk4k` under every DN's store (its case `lab_dn_role`).
- **Shows:** A disk of the wrong block size is refused before anything is written to it. A DN's
  sides come back from its store, not from its local files: restarted with its local store, or with
  it lost, the DN gets the same side lvols (same UUIDs) back, makes nothing again, and its exports
  admit only the host of its fence. A DN fenced for a higher term while the primary's machine is
  down admits that term's host alone. The DN's sweep removes only what it can attribute to itself,
  and only past its grace.

### `lab.pool_create_delete`

- **What it does:**
  1. DNs, sides not yet provisioned: `bdev_aio_create`, `bdev_lvol_load_lvstore` (a new disk:
     -EILSEQ, and the DN not yet formatted in the record), `bdev_lvol_create_lvstore` (the extent
     as its cluster), then a thick `bdev_lvol_create` per side (a metadata side of 64 MiB and a
     data side of 320 MiB on each DN: whole extents holding the mirror's data offset plus its
     data).
  2. Test tools on the DNs: each side's first 16 blocks, and each data side's last 16, get the
     DN's pattern; then a valid superblock of another array at term 1000 in both slots of every
     side (a `dnv_mirror` made with `wipe` over the side alone and stopped in order).
  3. The sides provisioned. Each DN takes the fence of term 1, the primary's host of that term,
     from its `SyncupSide` (no earlier fence, no other host, no controller: confirmed at once) and
     exports each leg: `nvmf_create_subsystem`,
     `nvmf_subsystem_add_ns`, `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host <cn_host>`.
  4. The primary, its `SyncupCntlr` carrying the relayed confirmations of every leg:
     `bdev_nvme_attach_controller` x6, a superblock read of every leg (none of this group's
     array: the stale array's is another's), `dnv_mirror_create {wipe: true}` for the metadata
     group then the data group, `dnv_concat_create [<md>, <d0>]`, `bdev_lvol_load_lvstore`
     (-EILSEQ, the store not yet created in the record), `bdev_lvol_create_lvstore {md_size:
     8 MiB}`, then one lease and the margin from its receipt of the confirmations before
     anything is served (a first bring-up is no evidence for a skip). The standby makes nothing:
     no subsystem yet.
  5. The delete (the end of every case).
- **Checked:** each leg's two superblock slots hold the new array's superblock at term 1 or
  zeros (the stale array gone from both), and each data side's last blocks, never allocated,
  still hold the pattern (the positive control); a connect to a leg export with another host NQN
  is refused by the DN, from the host process and from the kernel host; the standby holds no
  stack object and no DN admits its host; the store has 256 of 256 data clusters free and F3
  lists the 8 metadata clusters; after the delete every DN store is all free again.
- **Shows:** A DN store hands out thick sides of whole extents and gets every cluster back at the
  delete. No byte a reused extent holds reaches a host: the mirror's create replaces another array's
  superblock planted at a higher term, while the blocks of a data side the store never allocated
  keep the DN's pattern (the positive control; a new volume reads zeros,
  `lab.volume_create_delete`). Each leg has one export, which admits exactly the primary's host NQN
  of the term, and each leg controller connects under it. A standby holds no stack object, and no DN
  admits its host.

### `lab.volume_create_delete`

- **What it does:**
  1. The subsystem, on each cntlr: `nvmf_create_subsystem` (the same NQN, serial = the subsystem
     id, model `dnv`, the cntlr's cntlid range, ANA reporting, at most 4 namespaces),
     `nvmf_subsystem_add_listener` (ANA inaccessible), `nvmf_subsystem_add_host` x2 (the kernel
     and the SPDK host).
  2. The volume, on the primary: a thin `bdev_lvol_create` of 64 MiB.
  3. The namespace. Primary: `dnv_gate_create`, `nvmf_subsystem_add_ns` (nsid 1, the namespace's
     uuid and nguid, ANA group 1), `dnv_gate_attach <lvs>/<vol>`,
     `nvmf_subsystem_listener_set_ana_state` optimized for the namespace's group. Standby:
     `dnv_gate_create` with no base, `nvmf_subsystem_add_ns`; its listener stays inaccessible.
  4. The kernel host, through both CNs: the whole volume reads zeros; a write reads back.
  5. An lvol made by hand under the name of a volume not yet made, holding a cluster: the converge
     refuses it by name (`VOLUME_NOT_ADOPTED`) and deletes nothing; deleted by hand, the next
     converge makes the volume.
  6. The record gives the subsystem a new id under the same NQN; each cntlr sends
     `nvmf_delete_subsystem` and makes it again with the new serial (namespace, listener, hosts),
     its gates untouched; the kernel host reconnects and reads its block.
  7. The delete. Namespace: primary `dnv_gate_set_mode fail_all`, `dnv_gate_suspend` with a fail
     action, `nvmf_subsystem_remove_ns`, `dnv_gate_delete`; standby `nvmf_subsystem_remove_ns`,
     `dnv_gate_delete`; the head goes from the kernel host. Volume: `bdev_lvol_delete`; the store
     is back to its counts before the volume. Subsystem: `nvmf_delete_subsystem` on each cntlr.
- **Shows:** A new volume reads zeros whole (through its stripe at four slices). Create and delete
  leave nothing behind: the store gets the volume's clusters back, and a namespace deleted while the
  kernel host is connected takes the host's head with it. A volume not yet created is never built
  over an lvol of its name that holds data: the lvol is refused by name and left untouched until it
  is gone. A subsystem made again under its NQN with a new serial leaves its gates alone, and the
  host reconnects and reads its data.

### `lab.host_io`

- **What it does:** a pool whose data sides hold each DN's pattern in their first 32 clusters before
  they are provisioned, and a 192 MiB volume served to both hosts (`lab.volume_create_delete`).
  1. Identity at the kernel host: one head with a path per cntlr, the namespace's uuid and nguid,
     each path's serial, model, cntlid within its cntlr's range, ANA state and group; no volatile
     write cache; IO limits within 4 MiB.
  2. Isolation: 16 never-written clusters written once each (one block): each write allocates
     exactly one store cluster (F3 before and after), the cluster reads zeros but for the write,
     and a raw read of every leg on its DN shows the same at the cluster's leg offset; a
     prefilled cluster the store never allocated still holds the DN's pattern on every leg.
  3. One 4 MiB write and read.
  4. Journaled loads for 10 s: the kernel host (4 threads, 70 % writes) on [0, 32 MiB) and the
     host process (queue depth 16) on [64, 128 MiB); no failure; both journals verified (no lost
     write, no read back in time; the kernel's also through the host process).
  5. Write Zeroes: `blkdiscard -z` of 4 MiB through the kernel head reaches the data mirror as
     Write Zeroes (`counters.write_zeroes` up, `counters.writes` unchanged); the range reads zeros;
     the journal verifies.
- **Shows:** A partial first write never shows old bytes: each newly allocated cluster reads zeros
  but for the write, through the host and raw on every leg, while a prefilled cluster never
  allocated keeps its DN's pattern on every leg. Write Zeroes reaches the mirrors as Write Zeroes,
  not as written zeros. Every cntlr exports one NQN and one namespace identity, so the host sees one
  multipath head with a path per cntlr, each path's cntlid in its cntlr's range, optimized at the
  primary and inaccessible at the standby; every path reports no volatile write cache, and the host
  never sends a command larger than the 4 MiB the target takes.

### `lab.growth`

- **What it does:** a volume twice the data mirror's size, served to both hosts; the store filled
  (one block per free cluster, through the host process); a journaled load in the host process on
  allocated clusters; then the growth: the DNs make, provision and export a side per leg of a new
  data group; the primary sends `bdev_nvme_attach_controller` x3, `dnv_mirror_create`,
  `dnv_concat_append`, `bdev_lvol_grow_lvstore`, and the worker waits until the store lists the
  new data clusters. A second journaled load, through the kernel host, then writes clusters only
  the new mirror can hold.
- **Checked:** both loads clean and verified; the new mirror never resyncs
  (`resync.active` false, `counters.copied_regions` 0) and takes the second load's writes; F3 lists
  used clusters in the new mirror's part of the concat; `total_data_clusters` 256 then 512.
- **Shows:** A data group appended under load grows the store by exactly its clusters, needs no
  first sync and takes the new clusters; no host IO fails.

### `lab.data_bitmap`

- **What it does:** a pool with two legs per mirror (on `dn1`, `dn2`), two 64 MiB volumes served
  to the kernel host, one block written in each of 9 chosen volume clusters.
  1. F3 and F4 exact: F3's used clusters are the metadata clusters plus every lvol's allocated
     ones; each volume's F4 is exactly its written clusters; the data mirror's regions holding a
     used cluster, by the lab's mapping and by brute force, agree.
  2. Token 0 after a mirror start: the primary's machine killed and started again, the cntlr
     promoted to term 2 and fenced; its converge attaches the confirmed legs, sends `dnv_mirror_start` x2,
     `dnv_concat_create`, `bdev_lvol_load_lvstore`, and `dnv_mirror_set_data_regions` with token 0
     to each mirror it started (the metadata mirror all regions, the data mirror exactly the
     regions with used clusters); the resync ends; every written block reads back; nothing is
     created again (no `bdev_lvol_create`, `bdev_lvol_create_lvstore` or `dnv_mirror_create`).
  3. A request: a third leg on `dn3`, its side prefilled with a pattern, joins the data mirror in
     the record (role joining), and the CN agent's converge adds it (`dnv_mirror_add_leg {wipe:
     true}`; `flows_m6.data_bitmap_add_leg`). The mirror asks for a data bitmap; the CN agent's
     responder reads F3 only then and answers with the request's token (the status shows a token only while
     it is wanted); the fill is a copy of exactly those regions. The legs are compared byte-exact
     over the whole data area (`oracle.compare_legs`: dnvtest's pattern decoder does not apply to
     lvol data): every cluster F3 lists and every cluster of the copied regions equal on the three
     legs, a region outside them holding the new side's prefill on it alone (the control).
- **Shows:** The bitmap reads are exact: F3 is the metadata clusters plus every lvol's allocated
  ones, F4 an lvol's written clusters, and the regions the agent gives a mirror, token 0 after a
  start or the answer to a fill's request, are exactly those that hold a used cluster (every region
  of the metadata mirror). A takeover by the same cntlr makes nothing again: the pool is started and
  loaded, never created.

### `lab.discard`

- **What it does:** a 128 MiB volume served to the kernel host.
  1. 8 fresh clusters written (one block each): F3 +8, the store's free count -8, F4 = 0 to 7.
  2. An aligned 4 MiB `blkdiscard`: 4 clusters freed (F3, F4, free count); a 512 KiB one: none.
     The journal verifies.
  3. `fstrim`: a fresh volume with `mkfs.ext4`, a 16 MiB file written and removed, `fstrim`: the
     volume's F4 drops by at least 14 clusters.
  4. A volume holding 64 MiB deleted: the store's counts back to before it.
- **Recorded, not asserted** (whether a deleted volume's clusters reach the DN as unmaps):
  the unmap and Write Zeroes counters of the mirrors, the concat's members and the leg bdevs, and
  each DN side's `bdev_get_iostat`; the ext4 volume's F4 after `mkfs`, with the file and after
  `fstrim`.
- **Shows:** A discard frees whole clusters only: an aligned 4 MiB discard frees 4 clusters, a 512
  KiB one none, and `fstrim` frees a removed file's whole clusters; a deleted volume's clusters go
  back to the store. Whether they reach the DN as unmaps is recorded, never relied on.

### `lab.no_space`

- **What it does:** a pool with a 64 MiB data mirror, `max_data_groups` 2 and a gate hold of 15 s
  (it outlasts a grow, about 6 s on the lane), and a 256 MiB volume per slice, served to both
  hosts. (1) Slice 0's store filled through the host process (one block per free cluster), then an
  async write of the host process into a new cluster of slice 0 (its own bound 120 s: the host
  process sends a write that failed with Capacity Exceeded again three times, each try one gate
  hold). (2) The same write again, then a growth of slice 0 (`lab.growth`). (3) At several slices
  only: slice 0, now at its ceiling, filled again while the others can still grow, and a write into
  a new cluster of it, then the next. (4) Every other slice grown to its ceiling, every slice
  filled; then a write into a new cluster through the host process, an overwrite of an allocated
  block, and a write into another new cluster through the kernel host. Then, since no grow can
  give a store room any more, an unmap through the host process of the last cluster the fills
  wrote in each slice, so that every store has room for the end every case shares.
- **Checked:** (1) the gate's hold on no-space is on; the write waits: the gate `held` with reason
  `no_space`, `holds_no_space` one more and `holds` unchanged, the store's row OK with
  `RES_REASON_NO_SPACE`, a check read of the primary clean (code 0); the write answers 0/0x81 no
  sooner than the hold less 200 ms, and the gate is `active` in `pass` by `rpc` on its base.
  (2) The write is held, then completes without error once the grow lands, and the agent's log
  shows `bdev_lvol_grow_lvstore` before the gate's `dnv_gate_resume` in that pass, and no
  `gate_watch_resumed` event of the gate. (3) The write answers 0/0x81 in less than the gate
  hold: the agent's log shows `dnv_gate_set_options` with `hold_on_no_space` false and a
  `dnv_gate_resume` of the gate with no syncup sent; the gate's `failed_deadline` unchanged since
  the start of (3); the next write answers under 5 s. (4) The gate's hold on no-space is off;
  the host process's write completes at once with 0/0x81 in under 5 s; the gate stays active and
  holds nothing (its counters unchanged); the overwrite succeeds; the kernel host's write fails with ENOSPC, and the
  kernel log since the step shows no path or I/O error line (its no-space lines are `I/O Cmd(0x1)
  ... (sct 0x0 / sc 0x81)` and `critical space allocation error`). The end: each unmapped cluster
  was allocated before and is not after, and its store lists one free cluster where it listed
  none.
- **Shows:** A write that needs a new cluster of a full store waits in the gate while the pool can
  grow: for the gate hold at most, after which it fails with Capacity Exceeded, or until the grow
  lands, the pass that grows the store resuming it; a stuck store in a pool whose other slices can
  grow fails it within about a second (the gate watch switches the hold off); with no slice able to
  grow it fails at once at both hosts and queues nothing, the host logging no path error, and an
  overwrite succeeds.

### `lab.status`

- **What it does:** a pool with a volume served to the kernel host; every module's status call
  read on every node (CN: `bdev_get_bdevs`, `bdev_lvol_get_lvols`, `bdev_lvol_get_lvstores`,
  `bdev_nvme_get_controllers`, `dnv_concat_get`, `dnv_gate_get`, `dnv_mirror_get`,
  `nvmf_get_subsystems` and the listeners; DN: the bdevs, lvols, store, subsystems, controllers and
  listeners) and checked against the record. Then the breaks below (the first five at any slice
  count, the sixth over several slices), each named by the "pool sound" predicate and repaired:
  1. a parked gate (`dnv_gate_set_mode fail_all` by hand): named as the gate's mode; the converge
     sets it back to pass;
  2. the primary's listener set inaccessible by hand (the kernel host sees it): named as the
     listener's ANA state; the converge sets it optimized and the host sees optimized again;
  3. a stray host added to a leg export by hand: named on that DN's leg; the DN's converge
     removes it;
  4. a failed leg (`dnv_mirror_fail_leg`): named as the mirror's leg state; a re-add
     (`dnv_mirror_readd_leg`, the agent's leg-step call, made by hand) and the resync repair it;
  5. a full store (a volume filled by hand): named as "no free cluster"; deleting that volume
     repairs it;
  6. over several slices only (`flows.missing_stripe`): the volume's stripe deleted on the
     primary under its gate, as the agent's own teardown order leaves it (`dnv_gate_suspend`
     with the fail action, which closes the gate's base, then `dnv_stripe_delete`): named as
     the stripe missing and as the gate's base not the stripe; the converge makes the stripe
     again (same name and UUID) and resumes the gate on it.
- **Shows:** One "pool sound" predicate over the modules' status calls names each unsound item (a
  parked gate, a listener's ANA state, a stray host on a leg export, a failed leg, a full store, a
  missing stripe), and the converge or a re-add repairs each.

### `lab.converge_idempotent`

- **What it does:** a pool with a 64 MiB volume, a journaled load in the host process on its first
  half and one through the kernel host on its second half, both running throughout. Four passes
  over every node: a second converge with the same syncups; one after new revisions with nothing
  changed; every agent started again over its local store (its start-up pass, then the syncups);
  one after the refusals below. Every row of every pass is ok, and the agents' logs show no
  mutating call to their `dnv_tgt` in any of them. Refused (reply codes 1 and 7), and nothing
  changed in the agent's local store: a `SyncupSide` of a lower revision at a DN; a
  `SyncupCntlr` of a lower revision and one of a lower term at each CN. Both loads clean and
  verified.
- **Shows:** A converge with nothing to do, and every agent started again over its local store, send
  only reads to `dnv_tgt` under host loads; a request below the held revision or term is refused and
  changes nothing.

### `lab.auto_grow`

- **What it does:** a pool of small data groups (64 MiB) whose limit is three data groups (its
  metadata sized for three), a 192 MiB volume served to the kernel host, and the worker's
  auto-grow reaction (`flows.grow_reaction`) in passes every 0.5 s: per pool, the typed store
  fields its primary reports (used data clusters against the mark, 50 %, and used metadata pages
  against the total, 80 %); a slice past the mark gets one data
  group through the growth of `lab.growth` (DN sides and exports, then on the primary
  `bdev_nvme_attach_controller` x3, `dnv_mirror_create`, `dnv_concat_append`,
  `bdev_lvol_grow_lvstore`), at most one per pool per pass. Three journaled loads through the
  kernel host, each on a fresh range of the volume and each kept running to the end:
  1. clusters 0 to 47 of 64: the mark (32) is crossed, one growth, 128 data clusters; 48 of 128
     stays below the mark;
  2. clusters 48 to 87 of 128: one more growth, 192; 88 of 192 stays below;
  3. clusters 88 to 119 of 192: past the mark at the pool's limit: a pending row ("at 3 of 3
     data groups, the pool's limit: not grown"), and those passes send no RPC to any node.
  No range ever reaches the store's size, so no write meets a full store whatever the
  reaction's delay.
- **Checked:** each growth: the concat's new last member present at the old size,
  `total_data_clusters` up by exactly its clusters, the new mirror running, never resynced, no
  region copied, no data bitmap wanted; exactly one growth per crossing (the passes go on for 3 s
  after it, and until the load's whole range is allocated, without another); every load clean and
  verified; the kernel log since the loads began shows no path or I/O error line. Below its mark the
  metadata warning never fires (the metadata region does not grow); with the mark set at the store's
  own use (`used_md_pages` 3 of 2044) the reaction gives one warning row naming the store, grows
  nothing and sends nothing.
- **Shows:** The worker's auto-grow adds exactly one data group per crossing of the mark and none at
  the pool's limit; the metadata region does not grow: its warning fires only past its mark and
  grows nothing.

### `lab.converge_sweep`

- **What it does:** a pool and a 128 MiB volume, a journaled load in the host process (queue depth
  2) on its first half and one through the kernel host (2 threads) on its second half, both from
  the export to the case's end.
  1. Half-done exports: before the sides are provisioned (the agent exports only a provisioned
     side), the export of one leg on `dn1` is left by hand as an agent dying after
     `nvmf_create_subsystem` leaves it, and one on `dn2` after `nvmf_subsystem_add_ns`; the
     provisioning converge sends exactly what each
     lacks (`nvmf_subsystem_add_ns`, `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host`;
     `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host`) and nothing is made again.
  2. The CN's sweep on the primary: made by hand, a gate of an unknown namespace, a thin lvol
     `c3-{td}` of an unknown volume in the served store, and a host-facing subsystem of model `dnv`
     with a 16-hex-digit serial are named and left at the first converge (reply code 4) and removed
     past the agent's grace, 30 s from its first listing (`dnv_gate_delete`, `bdev_lvol_delete`,
     `nvmf_delete_subsystem`); a malloc bdev, a subsystem of model `lab`, one of model `dnv` whose
     serial is no id, another cluster's gate, a gate whose dnv name does not decode and a foreign
     lvol in the store are left.
  3. A gate suspended by hand (deadline 20 s, then fail with ANA Inaccessible), host IO queued
     in it: the next converge sends `dnv_gate_resume` alone; the queue replays.
  4. A slice left half torn down in the agent's own order (gate suspended as in 3, store unloaded
     cleanly, concat deleted, data mirror stopped in order): the next converge sends
     `dnv_mirror_start` (nothing created), `dnv_concat_create`, `bdev_lvol_load_lvstore`,
     `dnv_mirror_set_data_regions` (token 0 for the mirror it started) and `dnv_gate_resume`.
  5. A data mirror stopped under its live concat, against the agent's order: the concat's member
     goes `closed`, IO on it fails and the gate holds it (hold-on-error); one converge re-stacks
     the slice in place (`dnv_gate_suspend` with resume at 20 s, `bdev_lvol_unload_lvstore`,
     `dnv_concat_delete`, then `dnv_mirror_start`, `dnv_concat_create`,
     `bdev_lvol_load_lvstore`, token 0, `dnv_gate_resume`); the held IO replays, the next
     converge is clean and the pool sound.
  6. The control plane stopped: the scripted worker silent and every agent stopped (SIGTERM,
     the CN agents' data-bitmap answers with them) for 180 s (`--stop-s`) under the two loads: no
     agent calls its `dnv_tgt`, the loads go on without a failed IO; then every agent starts
     again over its local store, neither its start-up pass nor the first syncups on every node
     send anything but reads, and the pool is sound.
- **Checked** as well: both loads clean and verified (no write lost, no read back in time),
  the kernel log since the loads began shows no path or I/O error line.
- **Shows:** A half-done step is resumed with exactly the calls it lacks: a leg export left half
  made, a gate left suspended, a slice left half torn down, a mirror stopped under its live concat
  (re-stacked in place while the gate holds the failed IO), with no host IO failed. The CN's sweep
  removes only what it can attribute to itself, past its grace. The data plane serves without the
  control plane: with every agent stopped for 180 s no host IO fails, and the agents started again
  send only reads.

### The failover cases: what they share

**The world.** That of `lab.dn_role` to `lab.converge_sweep` (above), with the CNs'
`dup_host_policy` (`restrict_per_listener`, as in every case) read back from each CN with
`framework_get_config`, and the timer rule checked before any process starts
(`failover.check_timers`): D 2 s < L 4 s, D + 0.1 s < 11 L / 16, H 10 s (at most 19 s), every
suspend deadline in [1 ms, 20 s], L + H 14 s < the host's IO timeout, the gate's 20 s age cap < the
IO timeout, margin 3 s at least 0.5 s, at least D and at least L / 16 + 0.5 s; the lane's
`nvme_core` reads `io_timeout` 30 s and `max_retries` 5. A pool `p1` (one slice, 3-leg mirrors)
whose first cntlr, on `cn_a`, is primary at term 1 and `cn_b` standby; one 192 MiB volume served to
both hosts. Every failover runs under the host check (`hostcheck.HostCheck`): the SPDK host's
journaled load on [0, 96 MiB), the kernel host's on [96, 144 MiB), both running from before the
fault until both make progress again after it, both journals verified twice (after the recovery and
after every mirror's resync), the kernel log since a mark judged (no I/O error line, no command of
an IO queue timed out at a target, no no-space line, no unexplained line; a readahead read failed on
a path device is a path line, since no application sees it fail: `host.readahead_on_path`), no write
of the fresh-cluster writer failed (the writer keeps its device open, so that udev does not probe it
again after each write), the paths' ANA states sampled, write cache "write through" on the head and
every path. Each failover part then asserts its pause guard (`flows_m5.pause_guard`): the kernel
host's longest IO and the host process's longest time without a successful IO below the host IO
timeout (30 s) plus the time the case itself holds the failover (an inspection, a held fence, a
silence window and its snapshots, a park, a level held; recorded as `pause_guard_s` with each part).
`lab.takeover`'s world gives every process a loopback address of its own (127.0.0.11 for `cn_a`, .12
for `cn_b`, .21 to .23 for the DNs: the flow's `world_needs`, the option `--addrs`), and each CN agent
starts with `--leg-src-addr`, its own address, so that its legs leave from that address and its
part (d) can cut one CN from the DNs alone; those processes start with socket zero copy off (below).
The lab waits for each controller the host process detached to go before it stops that process
(`host.SpdkHost.close`), against a stock race in the process's shutdown
([open_questions.md](../open_questions.md) A17).

**The SPDK host's ANA transition timeout (a finding).** SPDK's initiator, the lab's host process,
stops waiting for a namespace whose every path has been ANA Inaccessible for the controller's
ANATT: the target reports 10 s (a constant, `spdk-26.09/lib/nvmf/ctrlr.c`
`ANA_TRANSITION_TIME_IN_SEC`), each path's inaccessible state starts a timer of that length in
`bdev_nvme`, and once every path's has fired an IO that finds no usable path fails at once
(`bdev_nvme.c` `_nvme_ns_set_ana_state`, `any_io_path_may_become_available`); only a path going
optimized again clears it. Linux applies ANATT to the ANA change state only, and waits. Every
fault that keeps all of a namespace's paths inaccessible for longer than 10 s therefore fails
the SPDK host's IO for its last seconds: a level at `no_thinpool` held longer than that, a
deposed primary's teardown long before the new primary opens (`lab.deposed_primary` (b)), a
single path to a deposed primary. A dead or hung primary does not (its path is disconnected or
still optimized, so not timed out), and a planned handover whose mirrors start clean opens
without the lease wait, so its pause is the bring-up alone. The host check accepts such
failures only when they are exactly that (`hostcheck.anatt_explains`: every failure timed by the
load's status sampler; before the first, every path connected and ANA inaccessible for at least
ANATT less 1.5 s, the path sampler's interval and its call's time (a disconnected path never
times out so); none after a path was usable again, the phase's end keeping the loads running
until the path sampler, which reads the SPDK host's paths once a second, has seen a path back (at
most 10 s, `hostcheck.wait_spdk_path_back`); the host's error completions, read at the phase's
start and end, ANA Inaccessible only; and every other check of the load); the kernel host may not
fail at all. The host process's failures end its pause as `dnvtest` counts it
(`max_pause_ms`, completions failed or not), so the pause guards read its longest time without
a successful IO (`max_ok_pause_ms`). It matters beyond the lab: any SPDK-based initiator of a
dnv namespace (a clone's source, read by a CN's `bdev_nvme`) sees IO errors in any phase
that keeps every path of the namespace inaccessible for longer than 10 s (the hosts' requirements:
[open_questions.md](../open_questions.md) B30).

**SPDK's initiator and a path that goes silent (a finding).** The host process never gives up a
path whose packets are dropped: `bdev_nvme` sends a keep-alive every half of its 10 s timeout but
acts on no missing answer, and its IO in flight there waits until TCP gives up (minutes). A
command times out only with `bdev_nvme_set_options` `timeout_us` (`timeout_admin_us`), and the
timeout's action, a controller reset, aborts the IO in flight with DNR set (a reset sets
`dont_retry`, and `bdev_nvme_reset_destroy_qpair` then `spdk_nvme_qpair_set_abort_dnr`), so the
IO fails instead of going to another path (ABORTED - SQ DELETION, DNR 1). Linux recovers the
path at its keep-alive timeout and requeues the IO on the head. In `takeover` (d) the worker
therefore resets the host process's own connections to the cut CN at its keep-alive timeout,
10 s after the cut (`ss -K`, `faults.reset_process_conns`): the qpairs fail as on a TCP reset,
the IO is aborted without DNR and waits ("may come back": the path's controller reconnects,
`ctrlr_loss_timeout_sec` -1), and goes to the new primary once it is optimized. Once the drops
end it also resets the connects still waiting on the kernel's SYN backoff (which can hold a
reconnect for minutes, a detach failing with -110 meanwhile). Every SPDK-based reader of a dnv
namespace needs an answer of its own: without a command timeout it hangs on a silent path, with
one it fails the IO in flight (a clone's source reader: the CN agent resets its connections at
10 s, [open_questions.md](../open_questions.md) B17; failure detection over a real network:
open_questions.md C3).

**Socket zero copy on the lab's own loopback addresses (a finding).** SPDK's posix sockets send with
`MSG_ZEROCOPY` on the target side (`enable_zerocopy_send_server` defaults to true) unless the socket
is on a loopback interface, and `spdk_net_is_loopback` (`spdk-26.09/lib/util/net.c`) decides that by
finding the socket's own address among the interfaces' addresses: 127.0.0.1 is `lo`'s, but
127.0.0.11, .21 and the others are routed to `lo` without being assigned to it, so they count as not
loopback. With zero copy on, a read at queue depth 1 from a CN to a DN takes about 44 ms on the lane
while the DN's AIO disk answers in 0.5 ms, so a dirty load of the 2,044 metadata pages by the serial
scan, one page at a time, takes about 90 s; with zero copy off, under 2 s (every lvol store load
takes the batched scan). The roles' start-up configs therefore turn zero copy off
(`sock_impl_set_options`), and the lab starts the host process so too: what SPDK chooses by itself
for 127.0.0.1. The kernel mechanism behind the 44 ms is not established (40 ms is Linux's least
delayed-ACK time), nor whether reads at queue depth 1 stall the same way over a real NIC, where SPDK
turns zero copy on by design ([open_questions.md](../open_questions.md) C3).

### `lab.standby`

- **What it does:**
  1. A subsystem, a 192 MiB volume and its namespace added to the record in one change; the
     standby's converge sends exactly `nvmf_create_subsystem` (the pool's serial, model `dnv`, its
     own cntlid range 15000-19999, ANA reporting, at most 4 namespaces), `dnv_gate_create`
     (no base, no lease, the namespace's uuid and size, hold on error 10 s, queue limit 1024),
     `nvmf_subsystem_add_ns` (nsid 1, uuid, nguid, ANA group 1),
     `nvmf_subsystem_add_listener` (inaccessible) and `nvmf_subsystem_add_host` for each of the
     two hosts.
  2. Its gate `no_base`, no base, no lease, the primary's size and UUID; a read through it
     (`dnvtest_io`) completes 3/0x02 (ANA Inaccessible); no DN lists its host on a leg export
     or a controller of it, and each refuses a connect with it. At the kernel host: one head, a
     path per cntlr, optimized at the primary and inaccessible at the standby, the same uuid,
     nguid, serial and model through both.
  3. A second pool made on `cn_a` alone, served to both hosts under the host check; a standby
     added on `cn_b` (`model.Record.add_cntlr`): the same six calls, its path joins the same head
     inaccessible (kernel and host process); the pool deleted after.
  4. Under the host check, the standby's machine (its agent and its `dnv_tgt`) killed (`kill -9`)
     and started again: the same six calls, its path back inaccessible, a second syncup writes
     nothing.
- **Checked** as well: with the standby added (3) and with its machine killed and started again
  (4), the host process's longest pause and the kernel host's longest IO stay under 1 s (the
  host process's load status is read every 100 ms).
- **Shows:** A standby holds no stack (no leg controller, mirror, concat or store), one gate per
  namespace with no base and no lease, and its path inaccessible; no DN lists or admits its host. A
  standby added to a serving pool, and one whose machine restarts, joins the host's head with no
  pause above 1 s.

### `lab.planned_handover`

- **What it does:** three handovers under the host check, `cn_a` to `cn_b` (term 2), back
  (term 3), and to `cn_b` again (term 4) after the worker has suspended `cn_a`'s gate for 10 s
  with the action resume (a snapshot barrier's suspend) under the loads. Each holds, then flips:
  1. The worker waits until the old primary reports its term served, then sends it its standby
     `SyncupCntlr` at the new term with the release HOLD. Its release writes exactly: per gate
     `dnv_gate_suspend` with a queue, the gate's longest deadline (20 s) and the action that fails
     the queue with ANA Inaccessible, then `bdev_lvol_unload_lvstore` (clean, answered `true`;
     sent again on -EBUSY), `dnv_concat_delete`, `dnv_mirror_stop` x2 (each `true`),
     `bdev_nvme_detach_controller` x6; its listener stays optimized, so the hosts' IO queues in
     the gates. Then it reports `released` at the new term. In the third, before the suspend:
     `dnv_gate_resume {name}` of the gate found suspended with the action resume; right after
     the release the gate has no base and its `hold.action` is `fail`, and until past the
     worker's suspend deadline it never opens a base again.
  2. The worker's fence round: the DNs fenced for the new term (the old host removed, the new
     one admitted).
  3. The new primary: `dnv_gate_set_lease`, `bdev_nvme_attach_controller` x6 (each after its
     DN's confirmation), `dnv_mirror_start` x2 (clean: `resync.active` false), `dnv_concat_create`,
     `bdev_lvol_load_lvstore` (clean: no "Performing recovery"),
     `dnv_mirror_set_data_regions` x2 (token 0), `dnv_gate_attach` (in the second, an attach or a
     resume of a gate still suspended, then `dnv_gate_set_mode pass`: the earlier flip had left
     that gate `fail_all`), then no lease wait: every leg is confirmed at the term in the request
     and every mirror runs at it with a clean start, not forced (decision row 139), so the
     promotion check wants `lease_skipped`, no
     `lease_waited`, and the listener optimized no earlier than the last fence confirmation;
     `nvmf_subsystem_listener_set_ana_state` optimized.
  4. Once the new primary serves, the old primary's FLIP: its listener's ANA group set
     inaccessible, then each gate's queue failed at once with the path status
     (`dnv_gate_set_mode fail_all` with ANA Inaccessible), so that the hosts retry on the new
     path, all before the HOLD's deadline; its gates end with no base. Every DN admits only the
     new host; the new gate's lease is the new term's, not lost; the pool sound; the identity at
     the kernel host the same, the paths' ANA states swapped.
- **Checked** as well: the kernel host fails no IO; the pause guard is the host IO timeout (30 s),
  in the third plus the time the worker's suspend held IO before the release; clean starts, so no
  resync after any handover. A sampler of both listeners' ANA states is `lab.hold_flip_handover`'s.
- **Shows:** A planned handover is a pause, never an error: no host IO fails; the old primary's
  store unloads clean and its mirrors stop in order, so the new primary starts clean, loads clean,
  needs no resync and skips the lease wait; the paths' ANA states swap.

### `lab.takeover`

- **What it does:** three takeovers under the host check, then a CN cut that moves two pools.
  1. (a) The fresh-cluster writer (four jobs, one 4 KiB write of a never-written cluster every
     0.1 s each, through the kernel head) half way through its 48 clusters, then `kill -9` of the
     primary. Between the kill and the promotion, the metadata mirror's resync source (by its
     legs' superblocks) imaged and checked with `bsinspect.py`: `super` (signature, CRC, `clean`
     0), `md0` and the volume's `chain`, each exit 0 (timed apart as the inspection, left out of
     the takeover time). The standby promoted (term 2): the same calls as a handover's new
     primary, with unclean starts (`resync.active` true, then narrowed by token 0), a dirty load
     ("Performing recovery on blobstore" once in its log, `lvols_found` = `lvols_opened`) and one
     lease and the margin after the last fence confirmation before the listener opens
     (`lease_waited`); no `bdev_lvol_create`, `bdev_lvol_create_lvstore` or `dnv_mirror_create`.
     The fresh-cluster writer's writes are all acknowledged and read back, its other blocks zeros.
     The killed CN started again comes back a standby.
  2. (b) The new primary killed, the old one promoted (term 3) with the worker fencing first; in
     the fence's shadow `dn2`'s machine is killed (after the worker's fence confirmations) and
     started again, its agent rebuilding from its local store (no syncup): each of its leg
     exports lists only the new host and refuses the old one. Then the new primary's converge
     (the relayed confirmations still hold).
  3. (c) The primary killed and the standby promoted (term 4) with the fence of `dn3` held by
     the test for 15 s (the worker's round sends `dn3` nothing, so its sides never confirm the
     new term and the new primary attaches none of its legs): the new primary's rows name the
     legs not confirmed and are otherwise pending, every `dnv_mirror_start` it sends (the
     attached legs only) refused -EAGAIN "healthy legs missing", none with `force`, no concat, no
     store, the gate without base, the listener inaccessible, the hosts waiting. Released, the
     fence round confirms `dn3`, the worker sends the new primary its `SyncupCntlr` again with
     the added confirmations, and it attaches, starts, loads dirty and serves one lease and the
     margin after its receipt of them.
  4. (d) Three pools and one CN cut, in the case's world with an address per process: two more pools
     made, each served to both hosts, with primaries on both CNs (`p2` on the other CN, `p3` on the
     cut one), each under a host check of its own (`p1`'s goes on from (a) to (c)). Before the cut,
     the CN to be cut lists one leg controller for each leg of each pool it serves, every path of
     each leaving from its own address (`host.addr`: its agent's `--leg-src-addr`;
     `flows_m5.source_problems`), and reads through each such pool's gate from its own process
     (`dnvtest_io` of block 0, one after the other, 0.1 s apart, until the checks during the cut)
     succeed. Every packet of the primary of `p1` dropped (nftables: its listener, its address and
     port, both ways, and its address to each DN's port, both ways, these last rules counting what
     they drop); the two pools it served promoted to the other CN, each its own term and lease
     group, and converged there (the fence round, attach, unclean starts, a dirty load for each
     pool, then each pool's lease wait from its own receipt of its confirmations); at the host
     process's keep-alive timeout (10 s) the worker resets the host process's own connections to the
     cut listener (SPDK's initiator acts on no missed keep-alive: the finding above). Checks: each
     moved pool's promotion (its lease wait, from the agent's timeline and from the DNs'
     confirmations, and its legs' attaches after the fence) and its pause guard (the takeover's,
     30 s); every host check clean (no host IO error, the journals verified twice); the pool the
     other CN served paused under 1 s at both hosts, with its mirrors running, its lease held and no
     leg out. While the drops still stand: both pair rules of each DN of a moved pool dropped
     packets (`Firewall.hits`: the cut CN's to the DN, the DN's to the cut CN); every leg export of
     a moved pool admits the new primary's host of the new term alone and lists no controller of the
     cut CN's host of the old term; the cut CN, which no call of the worker reaches, froze each
     moved pool's lease group by its own fence watch (its timeline event `frozen`) within one lease,
     the leg deadline and 3 s of the cut, and starts the teardown there: every mirror of the pool on
     it is frozen with its lease lost, or gone; every read through its gate that started later than
     that bound after the cut failed with a path status (status code type 3), none that started
     after the new primary's listener turned optimized succeeded and at least one started after it
     (`flows_m5.cut_read_problems`), and the gate's lease reads lost or the gate has no base; every
     leg attach of the new primary carries its own address (`hostaddr`) and the pool's leg deadline
     as its Fabrics Connect bound (`fabrics_connect_timeout_us`). Then the drops restored (the table
     checked gone): the cut CN's teardown ends, its two stacks gone (abandon unload) and its gates
     released at their deadline (`no_base`); the host process's connects still backing off are reset
     and its paths to the cut CN must be back within 30 s; the CN converges back as their standby.
     The part's record (`cut`) holds each rule's dropped packets and, per moved pool, the freeze's
     time after the cut, the reads' kinds, the end of the last read that succeeded and the start of
     the first that failed.
- **Checked** as well: each part's pause guard is the host IO timeout (30 s) plus what the part
  itself holds (the inspection in (a), the DN's restart in (b), the 15 s hold in (c)). A dead
  primary's path is disconnected for the host process, so its ANATT does not fail the IO there.
- **Shows:** A takeover from a dead primary loses no acknowledged write, a completed write to a new
  cluster included, and fails no host IO; the new primary's dirty load passes over metadata
  `bsinspect.py` finds sound. A DN restarted inside the fence round admits only the new host. A
  promotion that outruns the fence attaches nothing over the DN not fenced and serves nothing until
  it confirms: the hosts wait, none fails. A CN that holds several primaries fails over only its own
  pools, each once, each under its own term and lease group, while the other CN's pool pauses under
  1 s. A primary cut from every DN while a standby still reaches them stops serving by its lease
  alone, before the new primary opens: the DNs' fence ends its connections with no word reaching
  it, and a read through its gate answers a path status.

### `lab.deposed_primary`

- **What it does:** under the host check throughout.
  1. (a) Fenced while serving. The primary cut from the lab (no call of the scripted worker
     reaches it; its machine runs on and serves, and its agent's own loops, the fence watch and
     the data-bitmap answers, are the only actors there), the standby promoted (term 2), and the
     worker fences DN by DN, reading at each DN's confirmation the DN-side write counters of its
     sides (`bdev_get_iostat`: writes, unmaps, copies) and the hash of their superblock areas.
     Until one lease, the leg deadline and 3 s after the last confirmation, sampled every 0.5 s:
     no counter moves, and the old primary's mirrors go `frozen` with `lease.held` false and its
     gate's `lease.lost` true (the gate holds the IO that fails meanwhile, hold on error, and
     fails it at the lease loss or at the hold's deadline, whichever comes first). The new
     primary's converge, its counters and hashes read again at its `fence_confirmed` event
     (before its first attach): unchanged. The out legs (the old primary excludes the legs of the
     DNs fenced first, as it should) re-added by the new primary's leg step
     (`dnv_mirror_readd_leg`). The old primary's agent's fence watch then sends exactly the
     deposed teardown: `dnv_mirror_freeze`, the listener inaccessible per group, the gates' release
     (`dnv_gate_suspend` with the fail action; their mode is `fail_all` already),
     `bdev_lvol_unload_lvstore {abandon: true}`, `dnv_concat_delete`, `dnv_mirror_delete` x2 (no
     stop), `bdev_nvme_detach_controller` x6. Before the freeze the old primary sends nothing but
     its gate watch's `dnv_gate_resume`, at most one answered per gate of the pool, each with its
     `gate_watch_resumed` event (why `error`) before the `frozen` event; a resume that failed has
     the watch's record of it (`cn gate watch failed`, `resume the hold:`), and the next round
     may send it again; the watch's only other record is a failed listing after an answered
     resume (`not listed:`); none after the freeze: once its last legs are fenced, its gates
     hold the IO that fails, and while its lease still reads held the watch resumes each held
     gate once (`failover.deposed_split`). The same holds in (c). In (b) the old primary sends
     nothing before its freeze, and its gate watch neither acts nor fails: every leg admits it,
     so no gate holds.
  2. (e, inside a) A single-path host: a second volume in a subsystem of its own, served only to the
     host process through the old primary's listener; a write in flight on it from the last
     confirmation on: it neither completes nor fails while the old primary is deposed (its ANA
     Inaccessible completions counted; the listener optimized through the silence window, and
     inaccessible from the old primary's teardown on, for 2 s before the next step), and once a path
     through the new primary is added it completes there (the fence watch held at its freeze until
     the new primary serves); the block reads its seed. The host process's ANATT (10 s from the
     listener going inaccessible) bounds how long such a write can wait; the part stays inside it.
  3. (b) Deposed while every leg still admits it: the other CN promoted (term 3) and the old
     primary's syncup pushed first, so its converge finds a stack of an older term and runs the
     deposed teardown before any DN changes. A hold of its agent's test hooks at the `frozen` event
     (right after `dnv_mirror_freeze`): every mirror `frozen`; after the leg deadline and 0.5 s, the
     snapshot S0 (the DN-side counters, the hashes of each leg's superblock area, metadata, 32
     sampled used clusters and the store's 8 next free clusters, and its own leg bdevs' counters);
     then 2.5 s more with its listener still optimized under both loads, during which the SPDK host
     gets ANA Inaccessible completions from it (the frozen node refuses their IO at its gates) and
     no counter moves. Then its teardown goes on: the same deposed calls, and the counters and
     hashes equal to S0 after its last detach (its own leg bdevs' at the `detaching` event). The
     positive control: every data side's write counter rises under the load up to the freeze.
  4. (c) A hung primary: `SIGSTOP`, the standby promoted (term 4), the worker's fence (the DNs'
     targets drop the stopped node's controllers themselves), `SIGCONT` at once; the same silence
     window as (a), the old primary frozen once it runs again, its fence watch's teardown. The
     host process's path to the hung node stops being current at its freeze, not by a keep-alive
     (the finding "SPDK's initiator and a path that goes silent", above).
  5. (d) A stale stack: a handover to the other CN (term 5); that CN cut while serving, its agent
     stopped (SIGSTOP: its fence watch does not run), and the first promoted (term 6), the cut CN
     keeping its term-5 stack on its `dnv_tgt`, frozen by the lease; its agent goes on, and a
     planned handover back to it (term 7): its own fence watch or the new term's term step tears
     the stale stack down (freeze, abandoned unloads, deletes, detaches) before any call of the
     new term, and its log names the old stack. Then the same with its agent's local store lost
     (killed, the store deleted, started again): the old stack's reason "no term file". In each
     round the legs the cut primary wrote while the other fenced DN by DN are out, and are
     re-added.
- **Checked** as well: each part's pause guard is the host IO timeout (30 s) plus the time from
  the fault to the new primary's converge (the worker's fence and the silence window in (a), the
  freeze, the snapshots and the held window in (b), the stop, the fence and the silence window in
  (c)); in (d) each failover's guard is the IO timeout.
- **Shows:** A deposed primary writes nothing to a leg: from each DN's confirmation that DN sees no
  write of it, its mirrors freeze within one lease, its gates fail IO with a path status, and its
  teardown freezes, unloads abandoned and deletes, never stopping a mirror in order. A primary cut
  off from the control plane, or hung, fails over as a pause: no host write fails. A host on a
  single path to a deposed primary waits and completes on the new primary's path. A re-promoted node
  tears down a stale stack of an earlier term, with its local store or without it, before it builds
  anything.

### `lab.host_acl`

- **What it does:**
  1. (a) A subsystem with an empty host list: a connect of the kernel host and of the host
     process refused through both CNs (the kernel's `nvme connect` "could not add new
     controller", the host process's attach -EIO). The kernel host granted: each CN sends exactly
     `nvmf_subsystem_add_host` of that host; it connects through both (one head, optimized and
     inaccessible), while the host process is still refused; then granted too, its write lands.
  2. (b) A second pool (both CNs, `cn_a` primary) whose subsystem names the first pool's NQN
     (set in the record by hand: the record refuses it, so the agent's own rule is what shows): on
     each CN its converge builds nothing under the NQN, its row an error with the reason
     `SHARED_NQN`; the first pool's data reads back. Once the hosts have left the
     NQN and the first pool's namespace and subsystem are gone, the next converge builds the second
     pool's subsystem under the NQN with its serial; the kernel host reads its volume as zeros.
- **Shows:** An empty host list admits no host, and a grant admits exactly the host granted. Of two
  pools on one CN that name one NQN the second builds nothing under it and names the first, whose
  data stays served, and builds once the first has left.

### `lab.host_cut`

- **What it does:** the kernel host connected with `fast_io_fail_tmo` 5 and `ctrl_loss_tmo` 30,
  the host process on the same namespace; both loads under the host check.
  1. (a) The kernel host cut: on each CN exactly `nvmf_subsystem_remove_host {timeout_ms:
     15000}`, no controller of it left; its controllers leave `live`, their reconnects refused;
     its first write fails within `fast_io_fail_tmo` and 2 s (the kernel's "failfast expired",
     then "no available path - failing I/O" per IO); the host process sees no failure and no
     pause (under 1 s). Granted again, it reconnects and its next load runs clean.
  2. (b) A cut while the primary's gate holds IO (the worker's suspend with the action resume):
     the primary's pass reports "removal of hosts <host> waits: gates <gate> hold IO" and sends
     no `nvmf_subsystem_remove_host`; the standby removes it at once. The same pass then resumes
     the gate (the converge resumes any gate it finds suspended on a primary but one of its own
     snapshot barriers), and the next pass removes the host; the host process sees
     no failed IO.
  3. (c) An emptied list: no controller of either host left on either CN; a connect of either
     refused (the host process's own controller detached first, so that its probe reaches the
     CNs); restored, both back.
  4. (d) With `restrict_per_listener`, a write W1 held in the primary's suspended gate (8 s,
     action resume) while the kernel host's connection to it breaks, twice. First by `nvme
     reset`: it takes the rest of the hold, and no reconnect is refused (Linux disables the
     controller before it reconnects, and SPDK's target completes that only once the
     controller's IO has drained, so the old controller is gone first; recorded, not asserted).
     Then by a TCP reset of its sockets (`ss -K` of exactly the kernel's sockets to that
     listener): its reconnects are refused ("Host ID is already attached", Connect without DNR)
     until the gate replays W1 at its deadline and the old controller goes; W1 then completes,
     W2 follows, the block reads W2 and the journal verifies.
- **Shows:** A host taken off a list loses its connection on every CN and cannot connect again,
  while the other host sees no failure; a removal waits while a gate holds the host's IO; an emptied
  list leaves no controller. With `restrict_per_listener` a reconnect is refused until the old
  controller's IO has drained, so an old copy of a held write never lands after a newer write.

### `lab.park`

- **What it does:** two 64 MiB namespaces in one subsystem, v1 (ANA group 1) under the kernel
  host's load and v2 (group 2) under the host process's.
  1. (a) v1 parked for the host's IO timeout plus 5 s (35 s): the primary sends exactly
     `nvmf_subsystem_listener_set_ana_state` inaccessible (group 1), `dnv_gate_set_mode
     fail_all` 3/0x02, then the drain of the v1 gate's writes in flight, `dnv_gate_suspend
     {deadline_ms: 10000, action: "resume"}` and `dnv_gate_resume`; the standby nothing.
     Every second of the park: the v1 head present, both its paths inaccessible, its load
     blocked without a failure, v2 optimized through the primary, the v1 gate `active` on its
     base, `fail_all`, nothing queued. Unparked: `dnv_gate_set_mode pass`, then group 1
     optimized; the v1 load's longest IO at least the park's length less 3 s, above the host's
     30 s IO timeout, with no IO-queue command timeout and no I/O error line in the kernel log
     (the IO waits at the host, not at a target); v2's longest time without a successful IO
     under 1 s; both journals verify; the pause guard the IO timeout plus the park.
  2. (b) v1 parked across a handover: the new primary sets the v1 gate `fail_all` before its
     attach and opens group 2 only; unparked there; the pause guard the IO timeout.
  3. (c) Parked wins over read-only: at `readonly` v1's gate stays `fail_all` and v2's goes
     `fail_writes`; back to `readwrite` and unparked, both `pass`.
- **Shows:** A park keeps the namespace and the host's head: the host's IO waits without failing,
  past its own IO timeout, and completes after the unpark, while another namespace of the subsystem
  goes on; a park holds across a handover and wins over read-only.

### `lab.read_only`

- **What it does:**
  1. (a) A journaled pattern through both hosts; then `readonly`: the primary sends exactly
     `dnv_gate_set_mode fail_writes` (status 0/0x06), the standby and the DNs nothing. Both
     journals verify through reads; through the host process a write, an unmap and a Write
     Zeroes each fail 0/0x06 (after its retries); through the kernel host a write and a
     discard fail EIO (I/O error lines expected here); 5 s later every side's write counters
     and the hashes of their heads, metadata and used clusters unchanged. Back to
     `readwrite`: exactly `dnv_gate_set_mode pass`; both loads clean.
  2. (b) A handover at `readonly`: the new primary attaches its gate and sets `fail_writes`
     before its listener opens; a write fails after the handover; back to `readwrite` there.
- **Shows:** At the read-only level reads are served, writes, unmaps and Write Zeroes fail, and the
  legs' bytes do not change; a new primary sets the mode before its listener opens.

### `lab.teardown_ladder`

- **What it does:**
  1. (a) Under the host check, `readwrite` to `no_thinpool` and back with 10 s there: the hosts
     wait (listener inaccessible, gate without base), the kernel host fails nothing and the
     host process nothing its ANATT does not explain (above); the store loads clean on the way
     back; the pause guard the IO timeout plus the 10 s held.
  2. (b) The loads stopped and verified; down one rung at a time to `no_side`, the hosts off,
     `disable`, and back up one rung at a time to `readwrite`, each rung's objects exact on
     every node (`flows_m5.ladder_expect`: subsystem, listener state, gate state and mode,
     leg controllers, mirrors, concat, store and volumes on the primary; the standby's
     subsystem and gate; the DNs' sides and leg exports): going down the CNs converge first,
     going up the DNs first. No dirty load, every mirror start clean.
  3. (c) Teardown under IO: `readwrite` straight to `no_side` in one converge (gates released,
     a clean unload, the concat, the mirrors stopped, the legs detached), the sides' counters
     flat after the last detach, and back, the pause guard the IO timeout. A DN stopped
     (`SIGSTOP`) while the mirrors stop (`no_thinpool` to `no_redund`): only that DN's legs' rows
     are not ok on the primary, a call to the stopped DN times out (the test's call,
     2 s); once it runs again the primary's leg controllers to it reconnect (waited for: they
     leave `reconnect_is_delayed`), and climbing back the mirrors find its legs out with a saved
     map, re-added by a catch-up. A passthru made by hand over a leg bdev (`labhold`): the
     mirror's start refused twice naming that leg, then started once it is gone; made again on
     the way down, the leg's detach takes it with the leg.
- **Shows:** Every rung of the level ladder holds exactly the objects it keeps on every node, and
  climbing back builds them again with clean starts and a clean load; at the levels that keep no
  gate base the hosts wait and none fails. A teardown finishes under IO, past a stopped DN (only its
  legs' rows wait; its legs come back by a catch-up) and past a leg bdev another claim holds (the
  mirror's start waits, naming it).

### The leg-operation cases: what they share

Each of the ten cases runs in phases, (a), (b), ...: a fault or an operation on a leg under the
loads, then the oracle of every operation (below). They run at one slice only (the cases at four
slices: "The cases at four slices").

**The world.** The failover cases' start (`failover.start_world`: the timer rule, the CNs with
`restrict_per_listener`), and a topology per case (`flows_m6.M6_WORLD`, the flow's World needs):
the eight 3-leg cases add `dn4` (port 4424, 768 MB; core 3, `0x8`, or dn3's core `0x40` with
`--cn-cores 2`), a DN that holds no leg until a
replace or a repair moves one there, and make `p1` on `dn1` to `dn3`; `md_forced_start` and
`data_forced_start` make `p1` with 2-leg mirrors on `dn1` (A) and `dn2` (B), `dn3` the repair
target, no `dn4`. Every pool of these cases has `max_data_groups` 31 at metadata ratio 100
(`flows_m6.MAX_DG`, `flows_m6.M6_RATIO`), whatever the lab's default (ratio 10;
[open_questions.md](../open_questions.md) A2), so its metadata mirror is 32 MiB (4 regions;
`md_len` 8188 pages) and its data mirror 256 MiB (32 regions; the record's sides of 33 and
257 MiB are 64 and 320 MiB of whole extents). Each case
starts from the same "hole layout": `v1` (64 MiB) written by the SPDK host's journaled load until
its 64 clusters are allocated, `v2` (64 MiB) one block per cluster on the primary, `v3` (32 MiB)
one block per cluster with its seeds kept, `v2` deleted; F3 then lists 128 used clusters,
`[[0, 96], [160, 32]]` (32 of metadata, `v1`'s, `v3`'s), so the data mirror's regions 0 to 7 and
16 to 19 hold data and 8 to 15 (an interior hole) and 20 to 31 none. `v4` (64 MiB) is the
AllocWriter's: one 4 KiB write into each next cluster, 2 per second, in bounded bursts where a
phase needs metadata writes, out of the case's budget of clusters (a resume past it is a set-up
failure); its clusters land in the hole.

**The oracle of every operation** (`legflows.op_check`,
[lab/dnvlab/oracle.py](dnvlab/oracle.py)): the loads stopped and checked
(no failed IO, but in a phase that keeps every path inaccessible past ANATT the SPDK host's ANA
transition timeout, below; the journal verified recording what it read, the AllocWriter's clusters
read back, its other blocks zeros); the pool quiet (no fill, resync or scrub; the mirrors' write
counters unchanged over 500 ms); every member leg's data area read raw on its DN
(`dnvtest_read_raw`, 16 blocks a call, 8 threads per DN, the DNs at once) and compared per 1 MiB
cluster: byte-equal on every leg for every cluster of the metadata mirror and every cluster of the
data mirror that F3 lists or that a fill or a repair wrote or compared (its answered regions), a
control region (outside every answer, no used cluster) on a prefilled new leg still holding its
prefill seed and the old legs not, everything else counted per leg; every member's newest
superblock against the mirror's status (array, term, durable generation, the member table, the
healthy slots), a removed leg's own copy marking it removed; each fill's check (a copy or a
compare: the answer holds every region F3 mapped before the request and none F3 does not map after
the fill, F3 read by the worker itself, and `copied` or `compared` is its size; a data mirror's
answer has an interior hole; a catch-up copies the regions its slot showed missed right before the
re-add, at most one more, and its fill's total; the new leg's DN-side `bytes_written` less the
regions copied times 8 MiB within 2 MiB (`oracle.EDGE_SLACK`) of a survivor's from the fill's
start: the scripted worker's watch (`legflows.FillWatch`) samples the mirror's status and the
legs' `bytes_written` every 0.1 s, the fill's start, its RPC as the CN agent's timeline gives it,
falls between two samples, and the check counts from that window); every
gate active
with nothing queued and no hold since the phase began; the record's legs following the mirrors
(members exactly the healthy slots, UUIDs equal, no joining or leaving leg left). A takeover's
promotion passes the failover cases' promotion checks (`failover.promotion_checks`, expecting the
lease wait): the wait counts from the agent's latest receipt of a confirmation of the legs given
to a start at the term.

**The SPDK host's ANA transition timeout in these cases.** A takeover by the same cntlr
(`legflows.takeover_same`: `kill -9` of the primary's process, started again, promoted to a new
term) brings the host process's path back soon after the process is started again, to a listener
that stays inaccessible for the lease wait, while the standby's path is inaccessible too: once
every path has been inaccessible for the ANATT (10 s; the failover cases' finding above),
`bdev_nvme`'s ANA transition timeout fails the host process's IO until the listener goes
optimized. The forced starts' part (b) keeps the pool unserved from the lease loss to the forced
start, every path connected and inaccessible, and can fail the host process's IO the same way. No
kernel IO runs across a takeover of these cases (the kernel host is connected in
`data_leg_fail_readd` and `leg_deadline` only, and its writer runs in neither's takeover). Those
phases alone (`legflows.Loads.start(outage=True)`) may fail such IO, judged by the failover cases'
rule (`hostcheck.spdk_failure_problems`: every failure timed by the load's status sampler,
every path connected and ANA inaccessible for at least ANATT less 1.5 s before the first, none
after a path was usable again, every other check of the load clean) with one addition: the host's
error completions may hold, beside ANA Inaccessible, ABORTED - SQ DELETION, the status of the
commands in flight on the killed CN's qpairs (16, the load's queue depth), which
`bdev_nvme_check_retry_io` retries as path errors without counting `bdev_retry_count` while any
path may become available, so that it fails an IO only in the state the timeout makes. Every other
phase fails no IO, and the kernel host fails none in any phase; the failover cases' host check
keeps its rule (no such status accepted). The judgement is kept per phase in `flow.json`
(`loads_anatt_<load>`); a takeover's phase also bounds the host process's longest time without a
successful IO by the failover cases' takeover guard (the host IO timeout, 30 s, plus the
inspection the takeover holds; `failover.pause_guard_s`).

### `lab.md_leg_fail_readd`

- **What it does:** an error bdev under `md2`'s side (`EE_<side>`, made by `dn2`'s agent before the
  side's first export), the SPDK host's load in every phase.
  1. (a) With the AllocWriter's next allocations to come, one write failure injected under `md2`
     (`bdev_error_inject_error {io_type: write, error_type: failure, num: 1}` on `dn2`): `md2`
     goes `out`, `failure.reason` `write_error`, 0/0x06, at the next metadata write; once its slot
     shows a missed region, the agent's converge sends `dnv_mirror_readd_leg {name: <md>, bdev:
     <md2>n1}` (the leg stays attached: the short path); `fill.mode` `catchup`.
  2. (b) `md2`'s leg export loses its listener on `dn2` (`nvmf_subsystem_remove_listener`, the
     test's) under metadata writes: `md2` goes `out` at the next write; its controller is gone from
     `bdev_nvme_get_controllers` at `ctrlr_loss_timeout_sec` (30 s), the mirror's slot closed by the
     REMOVE (`bdev` null) with its missed map kept; a fresh check reply of the primary cntlr reads
     `md2`'s row `RES_STATUS_MISSING`, and its verdict is the leftover code naming `md2` when a TCP
     connect from the lab to `dn2`'s listener succeeds (the port stays open for `dn2`'s other
     exports), clean otherwise: the agent's read dials the listener of a leg with no controller;
     40 s after the removal `dn2`'s converge adds the listener back, the primary's converge attaches the controller again and re-adds `md2`
     (the probe path, its superblock an older key of the array): `catchup` again.
  3. (c) `md2` failed by an injection and held (`Leg.hold`); `kill -9` of `cn_a`, started again
     and promoted (term 2): every mirror starts unclean with `md2` given and `out`
     (`missed_regions` `unknown`), the store loads dirty, token 0, the lease wait (the promotion
     checked as above); `md2` released: a compare re-add over every metadata region, which
     writes only the pieces that differ.
- **Shows:** A leg lost under IO costs no write, and a returning leg gets only what it missed: a
  catch-up copies the regions its slot showed missed. A leg whose export goes away past the
  controller-loss timeout comes back by a new controller and catches up. A leg held across an
  unclean start comes back by a compare.

### `lab.data_leg_fail_readd`

- **What it does:** an error bdev under `d02`'s side; the kernel host connected (a 16 MiB volume
  `vk`).
  1. (a) Under the SPDK host's load and a kernel synced writer (1 thread, 4 KiB, O_DIRECT, 100 %
     writes): `dn1`'s machine killed, started again 5 s later, its agent rebuilding from its local
     store (its store's dirty load, its sides, its exports admitting only the stored host);
     `bdev_nvme` reconnects by itself (the leg bdevs never go away) and the agent re-adds `md1` and
     `d01` (`catchup` both); the kernel writer's longest write at most 2 s (a kill is seen at once).
  2. (b) A write failure under `d02` (no allocation needed): `out` `write_error` 0/0x06, `catchup`.
  3. (c) Foreign bytes through the kernel host (O_DIRECT, `host.write_probe`): at `v3`'s
     byte 0 the 8 KiB of `md1`'s superblock slots, at its last cluster the first block of the
     metadata mirror's data area (the store's super block). This part and (d)'s checks of them
     need the kernel host (skipped with `--no-kernel-host`).
  4. (d) `dn1` killed and kept down, then the takeover by the same cntlr (term 2): the fences of
     `dn1`'s legs error rows (allowed), the mirrors start from `md2`, `md3` and `d02`, `d03` (their
     superblocks mark `dn1`'s legs out), the pool is served one lease and the margin after its
     receipt of the confirmations of the legs given to the starts with `dn1` down (listener
     optimized, gates active; the lease wait checked from the agent's timeline and from `dn2`'s and
     `dn3`'s own confirmations, every attach after its DN's confirmation). Then every mirror at its
     own array UUID and term 2, the host reads its 8 KiB and 4 KiB back as written, `nvme
     list-subsys` lists no leg NQN. `dn1` back: its fence of term 2 confirmed and relayed, the
     attaches, compare re-adds of `md1` and `d01` (the data compare skipping the empty regions, the
     compared ones byte-equal on every leg after it).
- **Shows:** A DN that dies under writes gives a pause, never an error, and its legs catch up once
  it is back. Bytes a host writes never confuse the stack: copies of a mirror superblock and of a
  store super block written into a volume change nothing at a takeover, and the lane's kernel never
  holds a controller of a leg subsystem. A takeover with a DN down starts the mirrors from the legs
  the newest superblocks call healthy.

### `lab.leg_deadline`

- **What it does:** a delay bdev under `d02`'s side (`bdev_delay_create`, made by `dn2`'s
  agent); the kernel host connected. The bounds follow the pool's lease L and leg deadline D (4 s
  and 2 s by default; `legflows.deadline_out_s`, `legflows.idle_out_s`), each with 1 s of slack
  for the polls.
  1. (a) Every write to `d02`'s side delayed 1 s for 10 s under the SPDK load
     (`bdev_delay_update_latency`, avg and p99): every leg stays `healthy`, `d02`'s `resets` and
     `failure` unchanged, the load advancing; the host process's longest write (`bdev_get_iostat`
     `max_write_latency_ticks` after a `maxmin` reset) in [1 s, D), [1, 2) s by default.
  2. (b) 5 s writes: `d02` goes `out` `deadline` within D + 1.5 s (3.5 s by default), `resets` one
     more; the host's longest write at most 8 s; the delay back to 0, 6 s for the IO held at the
     old latency, the agent's re-add (`catchup`).
  3. (c) Every leg of both mirrors cut for 1.0 s (`dn1` to `dn3`, nftables: each DN's leg listener,
     its address and port) under the SPDK load and the AllocWriter: no leg fails, no failure
     recorded, no failed IO; the longest pause at least 0.9 s and below D (little headroom at the
     2 s default: [open_questions.md](../open_questions.md) A6).
  4. (d) Idle for 3 s, then `dn2` cut: `md2` and `d02` go `out` within L/4 + D + 3 s (6 s by
     default), for `probe` or `deadline` (the lease probe's read stuck to the leg deadline); the
     newest superblock of `md1` and `md3` (and `d01`, `d03`), read raw, marks `dn2`'s slot out at
     the mirror's durable generation; the cut restored, both re-added.
  5. (e) `dn3` cut for 10 s under the SPDK load, the AllocWriter and the kernel synced writer:
     `md3`, `d03` go `out` (`deadline` or `probe`), no failed write at either host, the kernel
     writer's longest write at most 8 s; restored, re-added.
- **Shows:** A slow leg below the leg deadline stays healthy; a stuck leg is failed by its deadline
  and the IO goes on; an idle leg that is cut is failed by the lease probe, and the survivors'
  superblocks record it out; a cut of every leg shorter than the deadline fails nothing; a DN silent
  under writes gives the host a pause of at most 8 s, never an error.

### `lab.md_leg_replace`

- **What it does:**
  1. (a) The pool's rate 4 MiB/s (`dnv_mirror_set_options {rate_mib_s}`, the agent's step 7c); a
     new leg `Y1` on `dn4` joining with `replaces` `md3` (its side prefilled, exported, attached):
     the agent's `dnv_mirror_replace_leg {name: <md>, old: <md3>, new: <Y1>n1, deadline_s: 0,
     wipe: true}` (a replace has no deadline);
     at `Y1`'s first region the test's `dnv_mirror_remove_leg` of `Y1` is refused -EBUSY
     ("filling; fail it first"); the worker cancels `Y1` (leaving): the agent's
     `dnv_mirror_fail_leg`, the replace drops `Y1` (its slot empty), `md3` `healthy` throughout,
     `Y1` reported gone and its side deleted on `dn4`; a scrub of the metadata mirror finds 0
     mismatches.
  2. (b) A new `Y2` on `dn4` replacing `md3` at 4 MiB/s, metadata writes during the copy, and
     `dn1` (the copy's source, `md1` in slot 0) cut (nftables, its leg listener) at the first
     region: `md1` goes `out` `deadline`, the copy goes on from `md2` (at least 4 regions
     copied); `Y2` `healthy`, the members `md1`, `md2`, `Y2`, the mirror removes `md3` (its own
     superblock marks it removed) and the agent reports it gone, `dn3` deletes its side; the cut
     restored, `md1` and `d01` re-added.
  3. (c) The new leg alone: `md1`, `md2` failed (`dnv_mirror_fail_leg`) and held, `d01`, `d02`
     too, so that `Y2` and `d03` are their mirrors' only healthy legs; `kill -9` of `cn_a`, `Y2`'s
     metadata image checked by `bsinspect.py` between the kill and the promotion (`super`, `md0`
     and each volume's `chain` exit 0), the store's dirty load from `Y2` alone, every
     acknowledged write read back; the four legs re-added by compare.
- **Shows:** A leg move cancelled after it started leaves the old legs healthy and equal (a scrub
  finds nothing). A moving leg's copy goes on from another leg when its source goes silent. A moved
  leg alone holds the data: with every other leg failed, an unclean takeover loads the store from it
  and every acknowledged write reads back.

### `lab.data_leg_replace`

- **What it does:** delay bdevs under the three metadata legs' sides.
  1. (a) A new leg `Y` on `dn4` joining with `replaces` `d03`, held and attached: the test's
     `dnv_mirror_add_leg` of it is refused -ENOSPC ("already has 3 legs (use replace)"). The rate
     8 MiB/s; every metadata write delayed by the pool's leg deadline less 0.5 s
     (`flows_m6.p40_hold_us`: 1.5 s at the 2 s default), so that no metadata leg fails; a host
     process write into `v4`'s last cluster: 0.5 s later it is still pending and F3 lists one new
     cluster, `c*` (claimed in memory, its metadata not durable), the first of the hole
     (region 8), whose region held no used cluster before. `Y` released: the agent's replace; the
     mirror asks for a data bitmap and the responder reads F3 then (`c*`'s region in the answer).
     Whether the answer came before the held write completed is recorded, not asserted
     ([open_questions.md](../open_questions.md) A6).
  2. (b) At `Y`'s second region `dn4` killed: the replace drops `Y`, `d03` stays `healthy`; `dn4`
     back 5 s later, the replace again, a new token, the copy from the start (mode copy).
  3. (c) During that copy: `v3`'s clusters 24 to 27 discarded, then 24 and 25 written again: `v3`
     allocates 32, 28, then 30 clusters; the data mirror's `unmaps` rise; 26, 27 read zeros, 24,
     25 their new seeds.
  4. (d) The skip, with the AllocWriter writing the rest of its budget (48 clusters of `v4` in
     all, so that region 15 stays empty) into the hole during and after the copy: first writes
     into regions the copy skipped, byte-equal on every leg after it (zero-on-allocate wrote
     their whole clusters); `v4` reads zeros past them. The controls are regions 15 and 20, still
     holding `Y`'s prefill (the lab prefills a new side's head for these controls).
  5. (e) A second new leg `Y3` on `dn4`, another array's superblock planted on its side before its
     export, replacing `d02`: the agent's replace passes `wipe` (its timeline's `leg_replace`
     event says so), the mirror zeroes both superblock slots and copies over the data bitmap
     (mode copy), `d02` goes; `Y3`'s superblock then names the data mirror's array; the raw
     compare of every leg.
  6. (f) The new leg alone: `d01`, `Y3` failed and held, `Y` the data mirror's only healthy leg;
     the takeover; `d01`, `Y3` re-added by compare.
- **Shows:** The copy skips what the pool never wrote, and a first write into a skipped region later
  leaves every leg equal there. The destination's death mid-copy drops the new leg, and the replace
  copies again from the start. Discards and writes during a copy leave the legs equal and the host
  reading its writes. A replace wipes another array's superblock on its new leg. An allocation held
  on its metadata write already shows in the used clusters a data bitmap is read from. The moved leg
  alone serves after a takeover.

### `lab.leg_repair`

- **What it does:** `dn3` killed under the SPDK load (`md3`, `d03` `out`); a new leg of each mirror
  on `dn4` (`Ym`, `Yd`), held and attached; the test's `dnv_mirror_add_leg` of `Yd` is refused
  -ENOSPC; the rate 8 MiB/s; the worker makes `md3`, `d03` leaving and releases `Ym`, `Yd`: in each
  mirror the agent removes the dead leg first (`dnv_mirror_remove_leg {leg: <uuid>}`; its own
  "removed" copy not written, its DN down) and adds the new one on the next pass
  (`dnv_mirror_add_leg {wipe: true}`), the two copies at once (metadata writes during them);
  `dn3` back: its syncups no longer name `md3`'s and `d03`'s sides, deleted at once, its store all
  free.
- **Checked:** the two fills run at the same time; in each mirror every remove of the agent comes
  before its first add; the oracle, with a control region on `Yd`.
- **Shows:** A repair moves a dead DN's legs to a fresh DN under writes, both mirrors at once: at
  three legs the dead leg is removed before the new one is added, and each copy is exactly the
  regions its answer names.

### `lab.leg_repair_restart`

- **What it does:** `md3` and `d03` failed by `dnv_mirror_fail_leg` and held (`out`, `dn3` alive);
  a new leg of each mirror on `dn4` (`Ym`, `Yd`), held and attached; the worker makes `md3`,
  `d03` leaving (the record's repair: each request names the old leg as the repair's bad leg, a
  member, until the new leg is healthy); one `SyncupCntlr` of the primary with `Ym`, `Yd`
  released, in which the agent removes each old leg first (three legs) and leaves the add to its
  next pass, then `Ym`, `Yd` held again; the primary's machine killed and the same cntlr
  promoted (`legflows.takeover_same`); `Ym`, `Yd` released at 8 MiB/s: added and filled.
- **Checked:** after the one pass, on the primary, each old leg in no slot and its own
  superblock copy marking it removed (`dnv_mirror_read_superblock`), each new leg in no slot, the
  record still holding the old legs; the takeover's converge shows no error row and the term is
  served; among the agent's `dnv_mirror_start` calls of the takeover's term, each mirror's start
  refused with `ENOENT` naming its old leg (`leg was removed from the array`) and its last start
  given two legs and answered; the oracle after the fills, with a control region on `Yd`.
- **Shows:** A primary that starts between a repair's remove and its add leaves out the leg the
  mirror removed, whatever role the record still gives it, and serves the group from the rest:
  the group is not held down until the operator ends the repair.

### `lab.scrub`

- **What it does:** error bdevs under `md2`'s and `d02`'s sides; `d01` is the data mirror's slot 0
  (the repair source).
  1. (a) Clean scrubs (the agent's token-0 refresh from F3 first, `dnv_mirror_scrub {action:
     start}`): the metadata mirror `scrub.total` 4, the data mirror the regions of F3 (12), 0
     mismatches each.
  2. (b) Loads stopped; one write of `v3` (block 9 of its first cluster, data region 16) made to
     differ on `d02` only by the error bdev (`error_type` `corrupt_data`, `corrupt_offset` 100,
     `corrupt_value` 255), which in SPDK v26.09 writes its corrupted copy at the side's byte 0
     ([open_questions.md](../open_questions.md) B7): `d02` misses the write (its block keeps the
     previous seed) and its superblock slot A holds exactly the host's block with byte 100 flipped,
     slot B still the newest superblock, the mirror's; the raw compare finds one differing cluster,
     on `d02` alone; the scrub finds 1 mismatch in its region and changes nothing (the compare again
     the same); `dnv_mirror_scrub {action: repair, regions: [R]}` from slot 0 (`d01`) makes every
     leg hold the other legs' copy of the cluster; a scrub again 0; the host reads the written seed
     back five times.
  3. (c) The same for a metadata page (`md1` the metadata mirror's slot 0): a write into a fresh
     cluster of `v4`, its allocation's metadata write missed by `md2` (its slot A no superblock
     after it, slot B the mirror's).
  4. (d) Under the SPDK load, a read failure injected under `d02` and a scrub: `d02` goes `out`
     `read_error`, the scrub ends over the other legs with 0 mismatches, no host error, `d02`
     re-added (`catchup`); the data mirror's `counters.read_retries` (reads sent again to another
     leg after a leg's error) before and after recorded.
- **Shows:** A scrub of equal legs finds nothing; one that meets a region whose legs differ counts
  and records it and changes nothing, and a repair of that region makes every leg equal. A read
  error during a scrub fails only that leg, the host sees nothing, and the leg comes back.

### `lab.md_forced_start` and `lab.data_forced_start`

- **What it does:** one flow (`flows_m6.forced_start_case`), T the metadata mirror
  (`lab.md_forced_start`) or the data mirror (`lab.data_forced_start`), U the other; 2-leg mirrors,
  A on `dn1`, B on `dn2`.
  1. (a) The start rule: at `no_redund` (an orderly stop) a start of T from A alone is refused
     -EAGAIN naming B's UUID; both start clean; B failed under the load and its missed map saved
     by the next orderly stop; B alone is refused naming A; both start clean with B `out` and its
     saved map, and B catches up from it.
  2. (b) B failed and held, the rate set, a repair of B onto `dn3` (C joining, B leaving); at C's
     first region `dn1` (A, T's last healthy leg) killed: T's IO fails up to the gates (held), T
     loses its lease, and `cn_a`'s fence watch runs the deposed teardown within the pool's lease,
     its leg deadline and 33 s (`flows_m6.lease_loss_bound_s`: 39 s at the lab's defaults); the
     promotion (term 2): T's start refused -EIO for C (wiped, never a member), again without it
     -EAGAIN naming A, no listener optimized at term 2, every attach after its DN's confirmation;
     the scripted worker's guard refuses a forced start of U while it runs, of C (joining) and of B
     alone (it was out while A was healthy: a loss); the mirror refuses a forced start from B at its
     own term (-ESTALE, -116) and one from C (-EIO); `dn1` back, the person's confirmation of A and
     B: a fresh term (3) by a promote, the old stack torn down, T's `dnv_mirror_start {legs: [A, B],
     force: true}` starts with a warning and `forced` true, then the agent adds C (`wipe`, a copy)
     and only then removes B ("add, then remove": every successful add of C before the first
     successful remove of B); term 3's promotion check expects the lease wait (a forced start is no
     evidence for a skip); a forced start of T while it runs refused by the worker's guard. The host
     process's IO may fail at its ANA transition timeout from the teardown to the forced start
     (above).
  3. (c) Another lineage: C failed and held, its controller detached (the slot closed), its export
     deleted; on `dn3` a forced start of a mirror over C's side alone at term 1000, then deleted; C
     exported again and released: `dnv_mirror_readd_leg` is refused -ESTALE (-116, "written by a
     newer term"). C's superblock carries the forced start's record, so the agent holds C (a
     pending row naming the record, "its superblock carries a forced-start record (term 1000,
     generation N): its wipe waits for a person's confirmation of that record", the event
     `lineage_held`, C not taken back: "Working choices of the lineage rule and the campaign");
     the case confirms that record (`Record.confirm_lineage_wipe`), and only then the agent
     removes C and adds it with `wipe` (the event `lineage_wiped`), a copy; the confirmation is
     used up; neither of C's superblock slots holds term 1000 after.
- **Shows:** The start rule: a lone stale leg is refused, and a start needs every leg the newest
  superblock calls healthy. A forced start, at a fresh term from the leg that holds the data, brings
  the group back after its copy target and its source were lost; its guards refuse a running mirror,
  a joining leg and a set that would lose acknowledged writes, and the mirror refuses a term that is
  not fresh and a leg with no superblock. A leg another lineage wrote is never taken back silently:
  the agent holds it until a person confirms that lineage's record.

### The snapshot cases: what they share

**The world.** The failover cases' start (`flows_m5.setup`: the timer rule, the CNs with
`restrict_per_listener`, `p1` of one slice with 3-leg mirrors on `dn1` to `dn3`, `cn_a` primary
at term 1 and `cn_b` standby, a volume `v1` served to the host process and the kernel host
through both CNs), no World of its own; every agent's snapshot deadline 10 s and retry time 30 s
(`flows_m7.tune`; the options `--snapshot-deadline-ms` and `--snapshot-retry-s`). A snapshot is
asked for as a client would (`flows_m7.create_snapshot`: `Record.add_volume` with `snapshot_of`,
the live CNs' converges until it reads created in every slice, every row ok). The loads may fail
no IO at either host, and every load's longest pause is bounded: by the snapshot deadline (plus
the converge for an agent stopped in its window), and for a load across a takeover by the failover
cases' takeover pause guard. Every case ends with the pool's snapshot checks
(`flows_m7.snapshot_problems`: no hidden snapshot with at most one clone, every `c3-` clone over a
`cb-`, no store marked suspect, F3's used clusters equal to the
metadata clusters plus every lvol's `num_allocated_clusters`), then `flows.finish`.

**The barrier oracle** (`flows_m7.Barrier`). Each load's journal size is read
right before the converge that takes and at the agent's `snapshot_suspended` event (every
suspend of the barrier answered); the journal cut at that size is verified (`dnvtest_verify`,
recording) on the snapshot volume's `c3-` and on its hidden `cb-` in the primary CN's process,
`dnvtest_close` after: every write acknowledged before the suspend answered must be there, a
write issued after it must not (a seed of it is "unexpected"), one in flight across it may be
either. A recorded verify of the same cut later catches any change to the snapshot. The agent
emits `snapshot_suspended` for a take with no gate too, so a case asserts that the take its cut
was read at had the barrier it expects (the event's gates). For a take at a takeover the cut is
the journal at the kill, read once the killed process is gone, and the case asserts that the new
primary's take had no barrier (no gate in its `snapshot_made` event: step 11b runs before step 12
attaches the gates), which is what makes that cut its oracle. A gate still on the origin's lvol
whose namespace the record dropped is in the barrier too; no case makes one. Every case keeps
every CN agent's snapshot events, the "cn timeline" records of its log across its restarts, in
its `flow.json` (`snapshot_events`, `flows_m7.Events`): the take's stages, the torn deletes, the
aborts and the collection of hidden snapshots are timeline events (`snapshot_suspended`,
`snapshot_taken`, `snapshot_checked`, `snapshot_resumed`, `snapshot_clone`, `snapshot_made`,
`snapshot_torn`, `snapshot_abort`, `snapshot_gc`), not lines of the RPC log.

### `lab.snapshot`

- **What it does:** `v1` 96 MiB; the host process's journaled load on its first half (queue depth
  16, 70 % writes, 5 % Write Zeroes, 5 % unmaps) and the kernel host's on its second (4 threads),
  for 10 s, then the snapshot `s1` under both. The primary's step 11b: `dnv_gate_suspend {name:
  <v1's gate>, deadline_ms: 10000, action: "resume"}`, `dnv_gate_get`; `bdev_lvol_snapshot
  {lvol_name: <lvs>/c3-{v1}, snapshot_name: cb-{s1}}`; `dnv_gate_get` (the window: `suspended`,
  `hold.reason` `suspend`, the counter unchanged); `dnv_gate_resume`; `bdev_lvol_clone
  {snapshot_name: <lvs>/cb-{s1}, clone_name: c3-{s1}}`; the take noted in the made file under the
  term, then the report. Then 20 s more of copy-on-write on `v1` under the loads. Then, with no IO:
  `c3-{v1}` read whole on the primary (`dnvtest_io read`, decoded runs; the raw bytes of every block
  that decodes as garbage and of 16 random 64 KiB windows), its `num_allocated_clusters` and F4; the
  quiescent snapshot `s2`; `c3-{v1}`, `c3-{s2}` and `cb-{s2}` read the same way.
- **Checked:** `s1` created; `c3-{v1}` and `c3-{s1}` clones whose `base_snapshot` is `cb-{s1}`,
  whose `clones` are exactly the two; the gate `active` with `counters.suspends` one more; the
  agent's calls in the order suspend, snapshot, get, resume, clone; both cuts verified clean on
  `c3-{s1}` and on `cb-{s1}`, and again after the copy-on-write; the loads fail no IO, both hosts'
  longest pause below the deadline, the kernel log clean since the mark; `v1` clean against both
  whole journals. For `s2`: `free_clusters` unchanged, `used_md_pages` up by 2 to 4; each of the
  three reads identical to the read before the take (after the take all three read through
  `cb-{s2}`, so only the read before it can show a block the take lost or changed); `cb-{s2}`
  holding the clusters `c3-{v1}` held, both clones none, F4 of both `c3-{v1}`'s before the take
  (it counts the ancestors' clusters). The legs equal (the metadata legs by sha256 on the DNs,
  every data region by `checker.compare_legs`).
- **Shows:** A snapshot holds its origin at one moment: exactly the writes acknowledged before the
  barrier's suspend, and none of the origin's writes after it; the hosts' pause stays below the
  barrier's deadline, and a quiescent take changes no byte of the origin.

### `lab.snapshot_diverge`

- **What it does:** `v1` 64 MiB. Its top quarter filled alone by a journaled load of the host
  process (5 s), then a load on `[0, 3/4)` running across the take of the snapshot `v` and 2 s
  past it, `v`'s journal the cut at the barrier. `v` exported as the subsystem's namespace 2 (a
  second bdev in the host process, a second head at the kernel host); `v1` and `v` verified
  through the host process. Single-block writes in the middle of four top-quarter clusters that
  both volumes still share with `cb-{v}`, on each volume: each copies its cluster
  (`num_allocated_clusters` of each clone up by exactly four, nothing else writing). Then loads on
  `[0, 3/4)` of both at once (Write Zeroes and unmaps included), each on its own journal (`v`'s
  seeds above `v1`'s); both verified; a handover (a clean load on `cn_b`), both verified; a
  takeover back (`kill -9`, a dirty load on `cn_a`), both verified; every load's longest pause
  below the deadline. F3 = the metadata clusters + every lvol's. A whole-cluster discard on `v1`
  of the first of the four shared clusters, which its single-block write copied into `c3-{v1}`
  (through the host process, journaled): `free_clusters` and `c3-{v1}`'s own
  `num_allocated_clusters` unchanged (a discard on a volume with a hidden snapshot below it frees
  no cluster, asserted so that a change is seen; F4, which counts
  `cb-{v}`'s clusters too, recorded), `v1` verified. The cluster owners after a clean unload: a
  handover whose check runs between the release and the promotion (`owners.check_pool`: the
  metadata mirror's leg imaged and parsed with `bsinspect.py`'s parsers; no cluster mapped by two
  blobs, the used-cluster mask the union of the maps and the metadata).
  Last, `v` deleted (its namespace first, its bdev and head gone from the hosts) while a load runs
  on `v1`: in the converge of the delete the sweep deletes `c3-{v}` and the GC `cb-{v}`, merged
  into `c3-{v1}` under its live gate; `cb-{v}` gone, `c3-{v1}` no longer a clone, the load clean
  with its longest pause below the deadline, `v1` verified, F3 adding up. Every verify must find
  no seed of one volume in the other.
- **Shows:** An origin and its snapshot diverge: neither sees the other's writes, across a handover
  and a takeover too; a discard on a volume with a hidden snapshot below it frees no cluster; the
  delete of a snapshot merges its hidden snapshot into the origin under its live gate with no host
  error.

### `lab.snapshot_torn`

- **What it does:** `v1` 96 MiB, a journaled load of the host process on its first half in every
  step (it survives every kill); each step a new snapshot volume, a hold of the taking agent's test
  hooks at a timeline event (its hold folder), for a kill a takeover by the other CN
  (`failover.takeover` with the hook's kill as its fault; the failover cases' promotion checks) and
  the killed CN started again as the standby. Each step ends with the load stopped and clean (no IO
  failed: a dead primary's path is disconnected for the host process, never timed out by its ANATT,
  as in `lab.takeover`), `v1` clean against its journal, the snapshot volume created and clean
  against the cut at the kill (or at its barrier), the pool's snapshot checks, and the volume
  deleted (its hidden snapshot merged away in the same converge). After a kill the new primary's
  take has no barrier (no gate in its `snapshot_made` event) and the load's longest pause is within
  the failover cases' takeover pause guard (T_io, 30 s, plus the case's own time from the kill to
  the takeover).
  1. K1: `kill -9` of the primary at `snapshot_suspended` (its gate suspended, nothing made): the
     new primary finds nothing of `k1` and takes it with no barrier (its gate `no_base`: step 11b
     comes before step 12 attaches the gates); `torn` 0 and no `snapshot_torn` event.
  2. K2: killed at `snapshot_taken` (after `bdev_lvol_snapshot` answered, before the clone, the
     gate still suspended): the new primary's `snapshot_torn` event, before any delete, names the
     pieces it found (the hidden snapshot of the slice); its calls `bdev_lvol_load_lvstore`,
     `bdev_lvol_delete` (`cb-{k2}`, merged into `c3-{v1}`), `bdev_lvol_snapshot`,
     `bdev_lvol_clone` in that order; `torn` 1.
  3. K4: killed at the last slice's `snapshot_clone` (every clone made, no made note): the new
     primary deletes `c3-{k4}` first, then `cb-{k4}`; `torn` 1; taken again.
  4. K5, the same machine: the agent killed at `snapshot_made` (the made note written, no
     report; its take under the barrier of the volume's gate, its load's longest pause below the
     deadline), its `dnv_tgt` alive; the agent started again over the same local store and term
     adopts it, with no `bdev_lvol_*` call; `torn` 0.
  5. K5 with a kill at `snapshot_made`: the next primary (another term) finds both pieces and no
     note of its term: torn, `torn` 1, taken again.
  6. K2', the agent killed at `snapshot_taken`, its `dnv_tgt` alive: the gate stays
     `suspended`; the agent started again (its barriers lived in the old agent's memory only)
     deletes `cb-{k2p}` (torn) and leaves the take pending while the gate is suspended (a
     pending row of its first pass naming the gate), resumes the gate in step 12 of that pass and
     takes the snapshot under a barrier of its own in the next (its calls on the gate: resume,
     suspend, resume; the gate in its `snapshot_made` event); `torn` 1; the load's longest pause
     below the deadline plus the agent's converge.
- **Shows:** A take cut by a crash at any stage is found torn, deleted and taken again, never
  finished or kept; the origin stays whole.

### `lab.snapshot_delete_order`

- **What it does:** volumes of 96 MiB written and read on the primary through dnvtest in its process
  (journaled, `flows_m7.CnIo`; not exported), beside the served `v1` (16 MiB, never written: the
  promotion checks time a lease wait by the listener going optimized, which a pool with no
  namespace never does); the baseline is the
  store's `free_clusters` after the pool's creation.
  1. Origin first: `o` with 64 MiB written; the record refuses `o`'s delete while a snapshot of it
     (`s9`) is not created, then `s9` is removed; `v` taken; 16 MiB more on each. `o` deleted:
     in its converge the agent deletes `c3-{o}`, then the GC `cb-{v}` (exactly these two deletes,
     in that order); `c3-{v}` no longer a clone, clean against its journal, F4 equal to its
     `num_allocated_clusters`; F3 adding up; `v` deleted: the baseline.
  2. Snapshot first: the same with `v` deleted first (`cb-{v}` merged into `c3-{o}`), `o` clean.
  3. A tree, twice: `o`; `s1` and `s2` of `o`; `s3` of `s1`; 8 + 4 MiB written to `o` and 4 to each
     snapshot; the four deleted in an order drawn from a seed (`--snapshot-seed`, the clock's by
     default, logged); after each delete no hidden snapshot with at most one clone, F3 adding up,
     every survivor clean against its journal; at the end the baseline. In the first tree, after
     two deletes, the cluster owners after a clean unload (a handover, its promotion checked).
- **Shows:** A snapshot and its origin can be deleted in either order, and a tree in any order: the
  hidden snapshot goes once at most one clone is left, every survivor stays whole, and the store
  gets its clusters back.

### The cases at four slices: what changes

`scripts/vm-run.sh lab --slices=4` runs 30 cases of the suite with the same names, every pool over
four slices, unit 1 MiB: the cases of `lab.dn_role` to `lab.teardown_ladder` and of `lab.snapshot`
to `lab.snapshot_delete_order`, `lab.stripe_no_space`, `lab.clone`, `lab.clone_takeover` and
`lab.clone_force_delete` (whose sections say what changes for them), and `lab.shared_volume`, whose
two gates stand on the volume's stripe. The leg-operation cases, `lab.transfer`, `lab.clone_source`,
`lab.clone_snapshot`, `lab.live_migration`, `lab.single_path` and the other cases of the agents'
own rules run at one slice only (`flows_go.ONE_SLICE_FLOWS`: refused at several slices
by `run_lab.py` and left out of a four-slice run's expected cases by `scripts/vm-run.sh`).
`lab.stripe_no_space` runs at four slices whatever `--slices` says, so the one-slice run of the
suite runs it too. Each volume is a thin lvol per slice under one `dnv_stripe`
(`dnv-{c}-{cn}-c4-{sp}-{td}`), the gate's base. At one slice the cases are what their sections say;
at four, the checks of the one slice are each slice's, predicted only by the stripe's map (the
stripe's DESIGN.md 2.2 and 2.3: volume cluster x is member cluster x / 4 of slice x mod 4), as the
stripe's DESIGN.md section 13.4 lists them:

- **Every case**: the model (`flows.model_problems`) and "pool sound" want one stripe per volume
  made in every slice, on the primary only, `online`, members the volume's lvols in slice order,
  each `present`, the pool's unit and the volume's size, and the primary's gates on it; the end
  deletes the stripe after the gate's release and before the lvols; nothing is left on any node
  Every slice has its metadata and data mirrors (24 leg controllers per CN at 3 legs).
- `lab.volume_create_delete`: the new volume read whole through the stripe reads zeros; the
  hand-made lvol holding data sits in slice 0's store: refused by name, the other slices
  build, no stripe is made until the lvol goes; every slice's store gets its clusters back.
- `lab.host_io`: the 16 isolation writes go to every slice in turn; each allocates exactly one
  store cluster, in the slice the map gives (F3 of every slice's store before and after), found
  on every leg of that slice at the leg LBA its concat and mirror give, zeros around it; a
  prefilled cluster never allocated keeps each DN's pattern, per slice. The 4 MiB IO is one row of
  the stripe; the host's `optimal_io_size` and `max_sectors_kb` stay within 4 MiB: the
  target takes the namespace's boundary from the gate, which declares none. Write Zeroes reaches
  the data mirrors of the slices as a command.
- `lab.growth`: slice 0 filled (one block into each volume cluster on it) and grown under a load
  over every slice; load B's new clusters of slice 0 land on its new mirror, which needs no first
  sync; the other slices' data groups, concats and store sizes unchanged.
- `lab.data_bitmap`: F3, F4 and the data mirror's regions per slice, against the clusters the map
  gives each slice; token 0 after the restart for every slice's mirrors; the leg add of (c) on
  slice 0's data mirror.
- `lab.discard` (unit 1 MiB): four clusters written in every slice; an aligned discard of
  4 x 1 MiB frees one cluster per slice; one unit short (3 MiB) frees on slices 0 to 2 only; an
  aligned 1 MiB frees one cluster of slice 0; a 512 KiB discard frees nothing (F3, F4 and
  `free_clusters` per slice); `fstrim` frees at least the file's whole clusters over the four
  lvols; the deleted 64 MiB volume gives each slice its 16 clusters back.
- `lab.no_space`: (1) and (2) on slice 0 alone; (3), the stuck store, runs at four slices only;
  (4) grows slices 1 to 3 to their ceiling and fills every slice: 0/0x81 at once for a new cluster
  of each slice through the SPDK host and ENOSPC through the kernel host; the gate holds nothing.
- `lab.status`, `lab.auto_grow`, `lab.converge_sweep`: the model with the stripes; the full store
  is slice 0's, filled through the volume's stripe; `lab.status`'s sixth break deletes the
  volume's stripe under its suspended gate, named as the stripe missing and the gate's base not
  the stripe, and repaired by the converge; each auto-grow phase grows every slice once (one
  slice per pass, so the phase's bound is 90 s per slice, `flows.GROW_PHASE_S`: 360 s at four
  slices), the last refused for each; the half teardown made by hand deletes the stripe as the
  agent's order does, and the converge makes it again after the store and before the gate's
  resume; the re-stack of a slice whose mirror stopped deletes and makes the stripe again in the
  same pass.
- The failover cases (`standby planned_handover takeover deposed_primary host_acl host_cut park
  read_only teardown_ladder`): a release's and the deposed teardown's exact RPCs delete each
  volume's stripe after the gates' release and before the four stores (the deposed primary writes
  nothing to a leg: the counters and leg bytes of every slice); every promotion builds the four
  stores, then the stripes, then attaches the gates (`failover.build_order_problems`); takeover
  (a) inspects every slice's metadata image and wants four dirty loads; the ladder counts a
  concat, a store and an lvol per slice and a stripe per volume until `no_thinpool` deletes it.
- The snapshot cases (`snapshot snapshot_diverge snapshot_torn snapshot_delete_order`): one gate
  suspend across the four slices, a snapshot and a clone per slice, the snapshot volume a stripe
  over its clones; the snapshot volume verified against the cuts through its stripe; the hidden
  snapshots, which have no single bdev, read raw and decoded in volume order and held to what the
  stripe reads (their clones holding nothing of their own), which the cuts verify; trees, space
  and cluster owners per slice; `snapshot_torn`'s K2 kills the primary between slice 0 and slice
  1 (after slice 0's snapshot: a hold stops at the first event of its name) and the next primary
  deletes slice 0's hidden snapshot, K4 after slice 0's clone.

The four-slice world keeps the lab's defaults (24 `bdev_nvme` controllers per CN and pool at 3
legs, about 1.5 GiB of each DN's disk per pool with one data group), but for `lab.takeover`, whose
three pools at four slices take DN disks of 8 GiB (its `world_needs`).

### `lab.stripe_no_space`

It shows that Capacity Exceeded from one full slice reaches the host (the stripe's DESIGN.md 13.4).

- **What it does** (`flows_m8.stripe_no_space`): pool `p1` of four slices whatever `--slices` says
  (its `world_needs`), data groups of 64 MiB, unit 1 MiB, `low_water_mark_pct` 101 (auto-grow off,
  so no slice can grow and the gate's hold on no-space is off, which is checked before the
  growth); a volume of 1 GiB (each slice's lvol 256 MiB) served to both hosts.
  1. Slice 2 filled alone: one block written through the SPDK host into each volume cluster the
     map puts on member 2 until its store has no free cluster; the other three stores' counts
     unchanged.
  2. A write into a new cluster of member 2 answers 0/0x81 at once (below 5 s, the gate's hold
     being 10 s) at the SPDK host, and ENOSPC at the kernel host for the next one; a 128 KiB write
     (32 blocks) that begins 64 KiB before the end of member 2's unit in a fresh row and ends
     64 KiB into member 3 answers 0/0x81 too (the bdev layer splits it at the unit end: member 3's
     piece succeeds, member 2's status passes up, the stripe's DESIGN.md 5.4); then writes into
     new clusters of members 0, 1 and 3 and an overwrite in an allocated cluster of member 2
     succeed.
  3. The gate stays `active`, no hold, `counters.holds` unchanged; `dnv_stripe_get`: member 2's
     `errors` rise and its `last_error` is `{nvme_sct: 0, nvme_sc: 129}`, no other member counts
     an error, no member's `refused` rises (the stripe fails nothing itself); the kernel log shows
     no path or I/O error line (its no-space lines are the I/O error with sct 0x0 / sc 0x81 and
     "critical space allocation error").
  4. Slice 2 grown by a data group (the scripted worker's grow): the other slices' data groups, concats and store sizes
     unchanged; the same new-cluster writes through both hosts and the write across the unit end
     succeed.

### Clone and transfer: what the cases share

**The world** (`flows_m10.setup`). The failover cases' start (`failover.start_world`: the timer
rule, the CNs with `restrict_per_listener`) and two pools of one slice (`--slices`; `clone`,
`clone_takeover` and `clone_force_delete` also run at four), each with 3-leg mirrors on `dn1` to
`dn3`: the source `p1` with its primary on `cn_a` and the destination `p2` with its primary on
`cn_b`, each with a cntlr on both CNs (`live_migration`: one cntlr each, "Working choices of clone
and transfer"); the host process (not in `clone_snapshot`) and, in `clone` and `live_migration`,
the kernel host. Every CN agent hydrates at the options (`--hydrate-batch` 4, `--hydrate-pause-s`
0.05), except where a case sets its own: 1 cluster per call and a 0.3 s pause in `clone_takeover`,
in `clone_source` but its parts (b) (a 1.5 s pause) and (e) (32 clusters per call over a slowed
source), and in `clone` for its race rounds ("Working choices of clone and transfer"), and 1
cluster per call and a 0.05 s pause over a slowed source in `clone_force_delete`: at the options
the whole has-data set is copied within one poll of a case, so that `clone_takeover`'s clone could
be detached before its kill. The source volume
`v1` of 64 MiB has block 7 of each of 15 clusters written with a seed on the source's primary
through its lvol (or stripe), before any transfer: clusters 0 to 3, 5, 8, 13, 21, 34, 50 to 53, 60
and 63 (the has-data set); 4, 6, 7, 9, 11, 30 and 62 are never written (the
holes). Clusters 48 to 55 are the journaled loads' region, and no case reads its pattern there,
also the cases that run no load. A case holds the hydration where it acts on clusters not copied
yet (`flows_m10.hold`: the agents' paused set, a test's switch), and its converges allow the
hydrator's pending row and a source path not reachable yet (`flows_m10.allow_clone`). The agent
detaches only a clone whose record says its copy started (`parented`), which the scripted worker
writes once the primary's report shows it (`goagents.apply_cntlr_reply`), as dnv's worker does; so
every detach of the cases also checks that round trip. After the detach
(`flows_m10.wait_detached`: converge rounds until the agent's report) every case but
`clone_snapshot` checks the destination's lvols (`check_detached`: no slice an esnap clone or
degraded or naming an external snapshot; every has-data cluster allocated; nothing allocated but
those, the host's writes and the load's region; `clone_force_delete` holds its forced detach to its
own check, `check_force_deleted`) and reads every pattern block outside the load's region; `clone`,
`clone_takeover` and `clone_force_delete` also compare the destination's legs raw
(`flows_m10.compare_dst_legs`). Then the transfer goes (`flows_m10.end_transfer`) and
`flows.finish` ends the case as every case.

Besides the hydrate and the detach (fork changes 52 and 53), the cases rest on three more fork
changes: a hydrate takes turns with the host writes queued behind it on its channel (fork change
55); an op of a clone (a hydrate call, a host read of a cluster not copied) whose channel to the
source cannot be made while the source's controller resets fails with -ENOMEM, where a stock
debug build asserts (fork change 56; `clone_source` (a)); and a blobstore channel that goes gives
its esnap channels back through their device: in stock SPDK the bdev esnap device of a clone
whose blobstore channel goes before its detach is never freed, a leak LeakSanitizer reports in
`clone` and `live_migration` (fork change 57).

### `lab.transfer`

- **What it does** (`flows_m10.transfer`, one slice): `v1` (the 15 pattern blocks), then a
  namespace of it in `p1`'s subsystem; `v2` (three pattern blocks, clusters 0, 7 and 33) with no
  namespace. F4 of `v1` (`flows_m10.has_data`, through the primary's `GetThinDeviceBm`) is refused
  while its namespace passes writes; the namespace is parked (the agent's park drains the gate's
  writes in flight). Both volumes are transferred
  to `p2`'s cntlrs (`start_transfer`); the transfer of `v1` has neither the origin's NQN nor its
  identity; F4 of `v1` is let through. Every cntlr of `p1` sends, per transfer,
  `nvmf_create_subsystem {nqn: <xfer nqn>, serial_number: <xfer>, model_number: "dnv",
  min_cntlid, max_cntlid}`, `dnv_gate_create {name: <xfer gate>, uuid: <xfer gate>'s}` (the lease
  on the primary), `dnv_gate_set_mode {mode: "fail_writes"}`, `nvmf_subsystem_add_ns {nsid: 1,
  anagrpid: 1, uuid, nguid}`, `nvmf_subsystem_add_listener {ana_state: "inaccessible"}`,
  `nvmf_subsystem_add_host` for each of `p2`'s two clone-source host NQNs (kind 7, one per
  cntlr of the destination); the primary then `dnv_gate_attach
  {base: <lvs>/c3-{v}, read_only: true}` and sets the listener optimized. Checks per transfer:
  the model on every CN (the subsystem, its range and hosts, the namespace's identity, the gate
  in `fail_writes` with a read-only base on the primary and none on the standby); the identity is
  not the origin namespace's; a test controller of the host process, under `p2`'s first host
  NQN, reads every pattern block of the volume through the source's primary, and a write through
  it fails. The host process's own NQN, which the transfer does not list, is refused at connect
  (the attach fails with -5, EIO). A takeover of a pool with no namespace
  (`flows_m10.takeover_unserved`): `p2`, which serves nothing, loses its primary (`cn_b`, kill
  -9) and `cn_a` takes over without the failover cases' promotion checks, which wait for a
  listener to go optimized; the agent's `lease_waited` for the new term is held to the rule those
  checks hold `ana_optimized` to ("Working choices of clone and transfer"), every group's
  legs are compared raw, and `cn_b` comes back as a standby (and rebuilds its side of `p1`'s two
  exports). Then a planned handover of `p1` to `cn_b` (the failover of the source pool is this
  handover, not a kill): the new primary attaches its transfer gates read-only and opens
  their listeners, and the checks and reads above pass again. Last, both transfers are removed:
  per CN, where the gate has a base, its release (`fail_all`, a suspend with the action fail),
  then `nvmf_subsystem_remove_ns`, `dnv_gate_delete`, `nvmf_delete_subsystem`; no transfer
  subsystem is left.
- **Shows:** A transfer exports its origin read-only under an identity of its own, never the
  origin's: a host it does not list is refused, and the listed one reads the origin and cannot write
  it, on every cntlr of the source pool and after a handover of it. A clone source's has-data
  clusters are read only while the source is quiet: the read is refused while its namespace passes
  writes and let through once it is parked.

### `lab.clone`

- **What it does** (`flows_m10.clone`; also at four slices): the transfer of `v1`, which has no
  namespace; F4 of `v1` on `p1`'s primary (`flows_m10.has_data`), exactly the 15 has-data clusters,
  mapped to `p2`'s slices; the hydration held; the clone `c1` recorded with them and served to the
  host process. `p2`'s primary sends `bdev_nvme_attach_controller {name: <source ctrlr>, subnqn:
  <xfer nqn>, hostnqn: <the cntlr's clone-source host NQN, kind 7>, multipath: "multipath",
  ctrlr_loss_timeout_sec: -1, reconnect_delay_sec: 1, fast_io_fail_timeout_sec: 1}` once per source
  cntlr, at four slices `dnv_stripe_view_create` per member, `bdev_lvol_clone_bdev` per slice, then
  (four slices) the stripe, the subsystem, the gate, the namespace. Checks before any hydrate: every
  slice's lvol an esnap clone, not degraded, holding no cluster; every pattern block reads the
  source's seed through the host process (served at once). While the hydration is held: host writes
  of block 7 of clusters 3 (has data) and 10 (a hole); a whole-cluster discard, then a write, of
  clusters 21 and 34 (has data, not copied); a discard alone of cluster 13 (has data, not copied: a
  discard of a cluster not copied is not remembered). During the copy, through the kernel host: its
  identity checks (the head's uuid, nguid, size, a path per cntlr with its serial, model, cntlid and
  ANA state, "write through", the head's `max_sectors_kb` and `optimal_io_size` at most 4 MiB), a 4
  MiB O_DIRECT write into holes (clusters 40 to 43) and its read, and a 4 MiB read across clusters 0
  to 3, which only the source holds but cluster 3's write. Then a journaled load of the host process
  on clusters 48 to 55, the hydration let go at 1 cluster per call with a 0.3 s pause, and race
  rounds for up to 10 s: per round a whole-cluster discard, a write and a read back of clusters 1,
  2, 5, 8 and 60 (has data), each read its write; at least two rounds, and hydrate calls during them
  (the rounds overlap the copy). The case waits for the detach (the agent: the hydrate calls, the
  final check, the gate's suspend, the detach, the resume, the report, the source's controller
  detached); the load stopped, clean, verified; `check_detached`; the destination's legs compared
  raw. After it: every pattern block reads the source's seed or the host's last write; every write
  kept (a write after a discard is never undone); cluster 13 reads the source's seed (the hydration
  copied it after the discard); clusters 4, 6, 7, 9, 11, 30 and 62 read zeros, whole; the 4 MiB read
  again through the kernel host. Last, the transfer is removed: the clone still reads cluster 0's
  seed (after the detach the source can go).
- **Shows:** A clone serves at once, copies in the background only the clusters the source wrote,
  and after its detach holds the source's data and every host write made during the copy; the
  clusters the source never wrote stay unallocated and read zeros. A discard during the copy never
  undoes a later write, and a discard alone of a cluster not copied yet is not remembered. No path
  lets the host send a command larger than the target takes. After the detach the source can go.

### `lab.clone_takeover`

- **What it does** (`flows_m10.clone_takeover`; also at four slices; 1 cluster per call, 0.3 s
  pause): `c1` served with the hydration held, a journaled load of the host process on clusters
  48 to 55; the hydration let go until a quarter (2) of the 11 has-data clusters outside the
  load's region is allocated; the load stopped, clean, right before the kill ("Working choices
  of clone and transfer") while the hydration runs on; at least 2 has-data clusters left at the
  kill; kill -9 of `p2`'s primary `cn_b` (a hydrate call may be in flight), the hydration held
  for the new primary, the takeover by `cn_a` under the promotion checks (a takeover: the lease
  wait expected). The new primary attaches the source (and at four slices makes the views with
  the same UUIDs) before its stores load: every slice's lvol an esnap clone, not degraded. The
  hydration let go, the detach waited for, the load verified; `cn_b` back as a standby (after
  the detach: it has no source to build). From the new primary's own calls (its agent's log
  since the takeover): none of its `bdev_lvol_hydrate` calls covers a cluster that was mapped at
  the kill, and it makes at least one. `check_detached`; the destination's legs compared raw;
  every pattern block reads the source's seed.
- **Shows:** A clone's copy survives a takeover of its primary: the new primary opens the clone with
  its source and copies nothing that was mapped at the kill.

### `lab.clone_force_delete`

- **What it does** (`flows_m10.clone_force_delete`; also at four slices; 1 cluster per call, 0.05 s
  pause): (a) `c1` served with the hydration held and recorded `parented` (a set-up check: the
  scripted worker writes it from the primary's report), a journaled load of the host process on
  clusters 48 to 55, which the load's writes allocate (a set-up wait). A read limit of 1 MiB/s on
  `v1`'s bdev at `p1`'s primary (`flows_m10.source_read_limit`: `bdev_set_qos_limit`
  `r_mbytes_per_sec`, a stock RPC), so that each hydrate call takes about a second and one nearly
  always runs; the hydration let go until the primary has made two hydrate calls since (its rounds
  run at the 0.05 s pause from the second on) and a quarter of the has-data clusters outside the
  load's region is allocated, at least 3 of them left (a set-up check: the call running at the
  latch, and the next one when the forced pass is slower than a call, copy two of them, so one
  stays not copied). The clone latched for deletion in the record while a hydrate call runs
  (`flows_m10.wait_hydrate_call`: a read of one of `c1`'s lvols answers `-EBUSY`;
  `model.Record.latch_clone`, dnv's `DeleteClone` with force: `deleting` in every request until
  the primary reports it detached), and one converge of the primary's cntlr: its own calls
  and events hold the timeline event `clone_detached` with `forced` and each slice's
  `bdev_lvol_detach_parent_bdev` answered before it, and no `source_reset`. The forced pass stops
  the hydrator and the stop waits for the call in flight, so the final check's reads answer; a
  pass that left the hydrator running would read that lvol busy, reset the source and detach
  nothing, or nearly always meet the next call (0.05 s after) at its suspend or its detach (a
  pass that ends inside that pause is not caught). Then the CNs converged until the record
  reads it detached, and the limit goes. From the primary's own calls since the
  latch: its gate suspended (deadline 10 s, action resume) before the detaches and resumed after,
  no `bdev_lvol_hydrate` from that suspend on (the call running at the stop answers, and is
  logged, before the stop ends), no `source_reset`, exactly one `bdev_lvol_detach_parent_bdev` per
  slice naming its source, each answered before the timeline event `clone_detached` with
  `forced`, then (four slices) every member view deleted and the source's controller detached
  (`flows_m10.forced_detach_problems`; the case first waits until the primary lists neither, as
  the next converge's sweep removes one the detach's pass kept). The primary's next reply: every
  row ok, code 0; the request carries no clone. The load stopped, clean, verified;
  `check_force_deleted`: no slice an esnap clone, degraded or naming an external snapshot,
  the has-data clusters copied read the source's seed and the others zeros and unallocated (some of
  each), the holes zeros and unallocated; the destination's legs compared raw. Then one takeover for
  the parts (b), (c) and (d). Its set-up: the hydration held again; `c1`'s transfer removed; a third
  clone `c3` of a new transfer, held, dropped from the record with no detach
  (`model.Record.forget_clone`: no path of dnv's leads there) and its transfer removed (the
  converges allow the source controller the sweep keeps, reply code 4), its lvols still esnap
  clones; a second clone `c2` of another transfer, held, recorded `parented`, still copying, latched
  in the record with no converge. Kill -9 of `p2`'s primary `cn_b` and the takeover by `cn_a` (no
  promotion checks: `c3`'s volume never gets a stripe or a gate base (over several slices its
  stripe's row reads missing, "no stripe")). (c) The new primary attaches
  `c2`'s source before its first `bdev_lvol_load_lvstore` of `p2`, detaches every slice and reports
  `c2` detached (its event `clone_detached` with `forced`); `c2`'s lvols plain; its source
  controller gone. (b) No attach of `c1`'s source on the new primary; `c1`'s lvols plain; its copied
  clusters read the source's seed and the others zeros through the new primary; the load's journal
  verified again. (d) Over three converges of the new primary's cntlr, `c3`'s lvol row of every
  slice reads an error with `RES_REASON_VOLUME_DEGRADED` and its gate's row pending with no base; a
  fresh read gives the last converge's lvol rows (status, reason and text of each slice); no
  `dnv_gate_attach` of that gate since the takeover. `cn_b` back as a standby; `c3`'s namespace and
  volume deleted: no lvol of it on either CN and no clone-source controller of `p2`.
- **Shows:** A clone deleted with force is detached from its source before its record goes, so its
  volume keeps the clusters copied and reads zeros in the others, and nothing of the clone is left;
  a clone latched while its primary dies is detached by the next primary, which attaches its source
  before its stores load; and a volume left an esnap clone of a source no clone names serves
  nothing, with an error row and no gate base, until it is deleted.

### `lab.clone_source`

- **What it does** (`flows_m10.clone_source`, one slice; 1 cluster per call, 0.3 s pause): `c1`
  served to the host process with the hydration held. (a) The transfer's listener removed on the
  source's primary ("Working choices of clone and transfer"), the hydration let go; four reads of
  block 7 of clusters 0, 1, 2 and 5 (has data, not copied) sent through the host process at
  once; 4 s later: the hydrator's calls have failed (while the source's controller resets, no
  channel to the source can be made: -ENOMEM, fork change 56) and it waits (`state` `waiting`),
  at most one cluster was hydrated during the cut, no read is answered (a read waits in the lvol
  bdev while no channel to the source can be made, or in the destination's gate: "Working
  choices of clone and transfer"). The source primary's converge adds the listener back; the
  destination primary's converges (which resume a gate that holds reads; a gate still held after
  its replay is allowed) until every read is answered, all good, within 30 s; the hydrator calls
  again; the four clusters read the source's seed. (c) The silent source
  (`flows_m10.silent_source`): with the hydration running and at least two has-data clusters
  left, every packet of the source primary's listener dropped (nftables); reads of the last two
  clusters left sent; a cluster hydrated already reads at once (within 5 s) with the source's
  seed; the agent's `source_reset` comes 10 s after the drops (`flows_m10.SRC_KATO_S`, the hydrate
  call's bound), not before,
  and resets every path; 2 s later no held read is answered; the drops end; the destination's
  converges (which resume the gate that holds the reads and replay them) until every read is
  answered, all good; the hydration goes on; the two clusters read the source's seed. (b) At
  least two has-data clusters left; the hydrator at a 1.5 s pause, so that its calls cross the
  handover; a planned handover of `p1` (the source) once a call has run; clusters still left when
  it ends; a cluster hydrated after it, through the new source primary. The detach waited for;
  `check_detached`; every pattern block reads the source's seed; the transfer removed. (e) The slow
  source (`flows_m10.slow_source`): a second source volume `v2` with clusters 0 to 23 written, its
  transfer, and a read limit of 1 MiB/s on its bdev at `p1`'s primary (`bdev_set_qos_limit`
  `r_mbytes_per_sec`, a stock RPC); a clone `c2` of it made with the hydration held, then let go at
  32 clusters per call, so that one hydrate call outlasts its 10 s bound while the source completes
  a read about every second. The destination's agent logs at least one `source_slow` event and no
  `source_reset`; the clone detaches; `check_detached`; every cluster of `c2` reads the source's
  seed on the CN. The limit goes, then the transfer.
- **Shows:** A source that goes away mid-clone, or goes silent, stops the copy, not the clone:
  copied clusters read at once, reads of the others wait and complete once the source is back (a
  silent source's connections are reset at the hydrate call's timeout), and the copy goes on. A
  handover of the source pool mid-clone keeps the copy going through the new source primary. A
  source that answers slowly, so that a copy call runs past its bound, is not reset.

### `lab.clone_snapshot`

- **What it does** (`flows_m10.clone_snapshot`, one slice, no host process): `c1` made with the
  hydration held and not exported (no gate); the snapshot `s1` of `c1` recorded
  (`model.Record.add_volume {snapshot_of}`). `p2`'s primary gives `s1` a pending row ("its
  origin is a clone that hydrates still: the take waits for its detach") and takes nothing: no
  slice of `s1` created. The hydration let go; the detach (no gate to suspend; converge rounds
  that allow the snapshot's pending row); converge rounds until `s1` is created in
  every slice (the take after the detach: `bdev_lvol_snapshot` of `c3-{c1}` as `cb-{s1}`, then
  `bdev_lvol_clone` `c3-{s1}`); `s1` read on the CN reads the source's seed in every pattern
  block. No `check_detached` here.
- **Shows:** No snapshot is taken of a volume still being filled: the take waits, pending, until the
  clone is detached, and then holds the source's data.

### `lab.live_migration`

- **What it does** (`flows_m10.live_migration`, one slice; "Working choices of clone and
  transfer"): `p1` with one cntlr on `cn_a` (slot 0: cntlids 10000 to 14999), `p2` with one on
  `cn_b` (slot 1: 15000 to 19999). `v1` written with its pattern on the CN, then exported in
  `p1`'s subsystem; the host process and the kernel host attached through `cn_a`; a journaled
  load of the host process on clusters 48 to 55. Step 1, the transfer of `v1` while it serves.
  Step 2, `p2`'s subsystem under `p1`'s NQN and serial, the clone `v1` without its has-data
  clusters, its namespace with `p1`'s nsid, uuid and nguid, parked; both hosts given `cn_b`'s
  path: the kernel host's one head (waited for up to 15 s to show both paths) has the source's
  uuid and nguid and a path into each pool, each path's cntlid in its cntlr's range, the two
  ranges disjoint. Step 3: `p1`'s namespace parked (drained; the converge allows the
  clone's pending row); F4 of `v1`, now allowed, recorded as the clone's has-data clusters;
  `p2`'s namespace unparked: the hosts' IO moves to `cn_b` with no host action. Step 4: the
  hydration and the detach; the host's load does more than 100 IOs through the destination after
  the unpark; the load stopped, clean, verified (it runs across the park and the move);
  `check_detached`; every pattern block reads the source's seed through the host process's one
  controller under the NQN, which the destination's path alone serves.
- **Shows:** A volume moves to another pool with no change on the hosts' side: the destination
  exports the source's NQN, serial and namespace identity from cntlid slots disjoint from the
  source's, the host sees one head with a path into each pool, and after the park and the unpark its
  IO goes on through the destination.

### `lab.single_path`

A case of the suite `lab`, at one slice only. It shows that a host waits, and never fails, at a
deposed primary and at a level that keeps no gate base.

- **What it does** (`flows_m11.single_path`, one slice): the failover cases' start
  (`failover.start_world`, the kernel host), a pool `p1` and a volume `v1` of 32 MiB served on both
  cntlrs; the lane's kernel host connected through the primary's listener only (one path, one head).
  (a) A journaled write; the primary cut from the lab (`failover.cut`: its machine runs, no call of
  the worker reaches it) and the standby promoted; a one-block journaled write started in a thread
  of its own; the cut primary's deposed teardown watched to its end (its lease lost, its listener
  inaccessible, its gates without a base); 8 s later (`flows_m11.WAIT_S`) the write is still in
  flight, neither done nor failed; the host connected through the new primary's listener; the write
  completes within 60 s, without an error. The old primary back as a standby. (b) The host connected
  through the new primary's listener only; the pool set to `no_thinpool` (the gates released, the
  listener inaccessible) with a write started; 8 s later still in flight; the level back to
  `readwrite`; the write completes without an error. Then the journal verified over the whole volume
  (no acknowledged write lost, no read that goes back in time), and `flows.finish`. Each write's
  time from its start to its completion is the case's 8 s hold and the path's or the level's return.

### The agents' own rules

The twenty-one cases of `flows_go.py`, at one slice only but `shared_volume`, all but
`crafted_store_image`, `gate_hold_resumed` and `shared_volume` (below) start as the failover
cases do: pool `p1`
with three legs on `dn1` to `dn3`, a cntlr on `cn_a` (A, the primary) and one on `cn_b` (B, the
standby), volume `v1` served to the host process, whose journaled load runs where data matters
(no acknowledged write lost, nothing read back in time; across a takeover only the SPDK host's ANA
transition timeout may fail IO). Each measures its pauses (`pause_s=` lines, `pauses` in
`flow.json`; a measure, never a bound) and ends as every case does. What each shows:

| Case | What it shows |
|---|---|
| `agent_restart` | every agent (the DNs', the standby's, the primary's) killed -9 and started again over its local store while its `dnv_tgt` serves, under the load, with a snapshot volume present: its start and its first converge issue reads only, its stamp names a new agent start and no data-plane restart, the primary serves its term again from its term file with no lease wait, a syncup of a revision below the stored one is refused (code 1) and changes nothing, the load sees no failure; then the new primary's agent killed during its lease wait after a takeover: once started again it waits a full lease and the margin from its own restart |
| `data_plane_restart` | `dnv_tgt` alone killed and started again, the agents running on: (a) a DN's: its agent sees the new instance and rebuilds every object from its local store with no syncup (nothing made again, the exports admitting only the stored host), the primary re-adds its legs, the host sees no failure; (b) the standby's: its standby shape again; (c) the primary's: every row of its cntlrs of the old term an error with `DATA_PLANE_RESTARTED` and nothing built under that term, the pool taken over by the standby, the old CN a standby at the new term; (d) a pool with no other cntlr: the same cntlr promoted again under a new term, its mirrors started, not created, its data intact |
| `reply_codes` | every reply code of the agents: 0 (an equal revision applied again with no write, a higher one accepted), 1 (a lower revision of each syncup), 2 (an unknown disk node, side, cntlr), 3 (a zero extent size, a fence of term 0, a zero lease margin), 4 (an orphan named and left, the request applied), 5 (a probe DN agent whose local store is full: refused, its local-store row an error, accepted once freed), 6 (a probe CN agent beside a DN-role `dnv_tgt` and a probe DN agent beside a CN-role one: each answers "starting" with the reason and applies nothing), 7 (a lower term); every refusal leaves the local store byte-equal and the agent's `dnv_tgt` untouched |
| `hold_flip_handover` | planned handovers A to B to A under the load while a sampler reads both listeners' ANA states every 20 ms: no sample has every path inaccessible, and the old path is never inaccessible before the new one is optimized; the old primary's HOLD runs at the new, higher term on its served stack (its mirrors stopped in order, none deleted), its `released` before its event of the new term; the new primary skips the lease wait; no IO fails |
| `non_destructive_create` | (a) a takeover after the reports of the groups, the store and two volumes never reached the record: the new primary starts the mirrors (never creates them), adopts the store and the empty volume, and refuses the one holding data (`VOLUME_NOT_ADOPTED`, nothing deleted) until the record says created; (d) a superblock read that fails is never taken as "none": the group neither started nor created; (e) a create that never completed (generation 1, no orderly stop, a member with no superblock) made again with wipe; (c) a formatted DN whose store's super block is damaged: an error row and no format, the store back once the bytes are restored |
| `shared_dn_process` | the three DN agents beside one DN `dnv_tgt` (`--dn-shared`), each with its own disk, store, listener and exports: of orphans made for two of them each agent's sweep names and removes its own only; one agent killed and started again, with its local store and then without it, leaves the others' objects and the host's IO untouched |
| `store_full` | a DN agent's local store on a full 1 MiB tmpfs: a new pool's `SyncupDn` refused (code 5) at a new revision with nothing made and its sides unknown (code 2), the local-store row an error, the served pool untouched; freed: accepted; full again across a restart of the agent: it serves its sides |
| `dn_disk_error` | an error bdev under a DN's disk (the wrap file's `disk`): read failures, then a write failure, fail only that DN's legs on the primary (the host sees none), the error bdev counts the failed IOs, and the legs come back once cleared |
| `dn_side_held` | a side lvol held while its pool is deleted (read-only, with two clones made by hand, which SPDK refuses to delete; a claim holds nothing against a delete): the DN names it (code 4), keeps its file and tries again at every syncup, and removes it once the hold is gone |
| `attach_silent_dn` | a DN dropping every packet of its listener while the primary runs, then while a new primary attaches its legs: each `SyncupCntlr` answers within the worker's bound (the CN role's start-up config bounds a TCP connect at 3 s), the start uses the other legs, the term is served, only that DN's legs wait, and they come back once the drops end |
| `group_cut_long` | every leg of every group cut for 2, 8 and 20 s under the load: each cut's outcome measured (the primary keeps its lease, or its own fence watch deposes it and the standby takes over) with its pause; no acknowledged write lost |
| `metadata_damage` | the slice store's super block damaged on every metadata leg (raw, on the DNs' disks) after a crash of the primary: the new primary's load fails with `STORE_LOAD_FAILED`, no store made over it, the term not served; the bytes restored: loaded, served, nothing lost |
| `volume_lost` | a created volume's lvol deleted by hand: `VOLUME_LOST` on the primary and, after a takeover, on the new one, never made again, the other volume served; the volume's delete by the worker clears it |
| `handover_waits_served` | a planned handover asked while the primary's term is not served yet waits for it (the HOLD only after its lease wait ended); a primary that cannot serve within the bound (a lease longer than it) is taken over instead, with no HOLD and no FLIP |
| `release_unserved` | a HOLD sent to a primary whose term is not served: its mirrors deleted, none stopped in order; the next primary's start is unclean and waits a lease |
| `forced_start_once` | a forced start the mirror refuses before any write (the leg it names cannot be read: its refusal begins with `nothing written: `) is tried again at every converge of its term, and its row says so; one whose call fails after its write is tried once per group and term (the agent's made file), across syncups and an agent restart; the next term's confirmation tries it again; the lost DN's legs come back, or the lineage rule holds them |
| `clone_agent_restart` | the destination primary's agent killed in mid-hydration with its `dnv_tgt` alive: the host's load on the clone goes on without failure, the new agent's hydration goes on from the lvols' maps (no cluster hydrated twice) and the clone detaches with the source's data; the new agent's log holds a `bdev_lvol_detach_parent_bdev` of every slice's lvol, answered, before its event `clone_detached`, whose report the record reads (`flows_m10.detach_problems`) |
| `dn_partition` | a probe DN agent over a partition of a loop device of 4096-byte sectors: its size, its store made, and loaded again by the agent started again; a partition of 512-byte sectors refused without the option `blk4k` |
| `crafted_store_image` | a new slice over what a deleted pool left on reused extents. Pool `p1` (no host process load): a volume over its store's whole free space, and the kernel host writes a crafted store super block (`bsinspect.py craft`: `cluster_size` 0, a valid signature and CRC; `inspect.crafted_super`) at every 4 KiB of it; every data side of data group 0 is checked to hold it at its mirror's data offset, read from the DN's image. `p1` deleted with that volume still in it, so that its controller node abandons the store and no unmap reaches the sides (a volume deleted on its own unmaps its clusters, and the DN's image file then reads zeros there), a thick lvol `lab-spacer` the size of its metadata side made by hand on each DN takes that side's extents, so that pool `p2`'s metadata sides land on the extents `p1`'s data sides had: before they are provisioned each is checked to hold the crafted block at its mirror's data offset (a set-up check, without which the case proves nothing). Then: the metadata mirror's create zeroes the start of its data area, the primary's first `bdev_lvol_load_lvstore` of the slice's concat answers -84 (no valid store) and a `bdev_lvol_create_lvstore` follows; the primary's `dnv_tgt` log since `p2` began holds no `Super block layout:` line, the fork's notice for a super block whose layout it refuses, so the load read zeros and never parsed the crafted block (without the zeroing the fork refuses the block with the same -84); every controller node's `dnv_tgt` keeps the instance it had at the start; `p2` serves the kernel host (a pattern written and read back). The spacers are deleted before the end. It needs the kernel host |
| `gate_hold_resumed` | the primary's own gate watch. Pool `p1` with one leg per group, a gate hold of 3 s (`setup`'s `hold_ms`), an error bdev under the data group's side (`faults_m6.wrap_sides`), volume `v1` served to the host process and the kernel host and its range written once, so that later writes allocate nothing; the scripted worker sends nothing, and each fault write is one async write of the host process with the journaled load stopped. (a) One injected write failure: the primary's gate counts one more hold (a set-up check: the one-leg mirror passes a write that fails on its last healthy leg up), and with no syncup the write ends without error in less than the gate hold, the gate `active` in `pass` with no hold, the agent's log holding one `dnv_gate_resume` of the gate and one timeline event `gate_watch_resumed` with why `error`, no converge and the pool's revision unchanged; the load, started again, fails nothing. (b) Begun once the gate has read healthy for the gate hold and 1.5 s more: two injected failures; the watch resumes the first, the replayed write fails again and the gate holds again (two more holds); for 2 s no further resume; the hold's deadline counts in `failed_deadline`; within 2 s the agent logs `gate_watch_resumed` with why `hold_deadline` and one `dnv_gate_set_mode` to `pass`, and the gate is `active` in `pass` by `rpc`; the write has ended with 3/0x02 or, sent again by the host process, without error; a new write succeeds; no converge, the revision unchanged; the load, started again, goes on and its journal verifies. Slice 0's concat on the primary counts each failure that went up on the data group's mirror, none at the start (a set-up check), one after (a) and three after (b), and none on another member; at the end the pool's soundness names that count alone, so the case ends with a planned handover to the standby, whose own concat counts none, and the load, started again there, goes on and its journal verifies. The data mirror, whose writes failed on its one leg, carries `no_orderly` (a check before the handover; mirror `DESIGN.md` 5.2 step 8), so its HOLD writes no orderly-stop flag and the new primary waits one lease (the handover's `expect='wait'`) |
| `shared_volume` | two namespaces of one volume. Pool `p1`, volume `v1` exported by a namespace in each of two subsystems, both served to the host process and the kernel host. Set-up checks of the premise: the two namespaces lie on `v1` with identities and NQNs of their own; each host sees two devices; on the primary both gates are `active`, read-write, on the volume's one bdev (the lvol at one slice, the stripe at four), which bdev_get_bdevs lists claimed `read_many_write_shared`. A pattern written through the first namespace reads back through the second at both hosts, and the reverse. Journaled loads on disjoint ranges: the host process on the first namespace, the kernel host on the second. A snapshot of `v1` under both loads (`flows_m7.Barrier`, `flows_m7.create_snapshot`): its `snapshot_suspended` event names both gates, each gate counts one more suspend, no IO fails, and the snapshot reads each range as its journal had it at the barrier (`flows_m7.cut_journal`, `flows_m7.verify_on_cn`); each load's journal also verifies through the host process's bdev of the other namespace. The first namespace parked: its drain reported (`parked_drained`), its gate `fail_all`, no gate step on the second gate, whose load goes on; unparked, a pattern crosses again. The first namespace deleted, the hosts off its subsystem first: its gate goes, the second serves on the bdev, still claimed |

Every case ends the same way: the "pool sound" check on every pool, then a delete of everything it
made, which must leave no dnv object of the case on any node and every DN store all free.

### The consistency campaign (`campaign.<scenario>`)

The suite `campaign` faults the lab's flows under load and judges every scenario by one oracle.

- **What it covers:** the takeovers and their dirty loads (every takeover's dirty load and
  `bsinspect.py`); a deposed primary that runs again (`primary_stop`); the crash states of a
  snapshot create and of a merge (`snapshot_kill`, `merge_kill`; what a hidden snapshot with no
  clone reads at the load is recorded, not asserted: [open_questions.md](../open_questions.md)
  C6), of a clone's hydration, a large delete, a leg replace and a growth; failed metadata writes;
  a DN killed, cut or failing under its legs; the kill of every process at once in place of a
  power cut (decision row 107).
- **The suite** (`scripts/vm-run.sh campaign`; [campaign/run_campaign.py](campaign/run_campaign.py),
  a `dnv_lane.Suite('campaign')` over the lab's package): one case per scenario, each in a World
  of its own, on dnv's Go agents, printing `DNV-RESULT campaign.<scenario> PASS|FAIL reps=<K>
  failed=<n>`; `scripts/vm-run.sh` compares them with `LANE_CASES[campaign]`. `--repeat` is the
  iteration count, `--only` picks scenarios; the lab's options apply, and the campaign's own
  `--kill-after S` fixes the kill inside an RPC at S seconds after its request, to reproduce a
  state a draw found. Every scenario once takes about 18 minutes.
- **The world** (`campaign.setup`): the failover cases' start (no kernel host), the pool `p1` of
  one slice (`--slices`) with 3-leg mirrors, a volume `v1` of 128 MiB served to the host process;
  the steady load, a journaled `dnvtest` load on its first half (16,384 blocks) with
  `assume_zero` (a block it never wrote must read zeros), and the path sampler; where a scenario
  wants metadata writes, the allocation writer (`legflows.AllocWriter`: one block into each next
  cluster of the second half, at most 48); where it needs one, a delay or an error wrapper under
  every leg's side. `replace_kill` adds `dn4`, `dn_cut` gives each process its own loopback
  address, and `clone_kill` runs in the clone cases' world (two pools; the oracle on the clone's
  destination `p2`).
- **The oracle** (`campaign.end`, every scenario): after the scenario's recovery mark, a successful
  write of the steady load and, when it runs, of the allocation writer; every load stopped and its
  journal verified (no acknowledged write lost, no read that goes back in time), its failed IO by
  the scenario's rule: `none` (`dn_kill`, `leg_error`: the mirror hides a leg's fault), `anatt`
  (after a takeover: only the SPDK host's failures at its ANA transition timeout, the failover
  cases' rule over the path samples, `hostcheck.spdk_failure_problems`) or `fails` (`all_kill`,
  `md_error`: the fault fails IO; a block whose write failed is indeterminate until its next
  successful write, the mirror's accepted cost, and never an acknowledged one); the allocation
  writer's verify (an acknowledged cluster reads its block; a failed one its block or zeros, only
  where failures are allowed); every leg healthy, the pool quiet (`oracle.quiesce`), a raw compare
  of every group's legs and their superblocks against the mirror's status (the leg-operation cases'
  oracle); `bsinspect.py` on every slice's store metadata as a metadata leg holds it; the pool sound
  on every node; for scenarios 4 to 7 the cluster owners (`owners.check_slices`) on the clean image
  a planned handover leaves: no cluster mapped twice, the used mask the union of the maps and the
  metadata clusters. A takeover's dirty load is judged by the takeover itself (its converge rows,
  the promotion checks `failover.promotion_checks`). Every fault is asserted to have happened: a
  planned kill or SIGSTOP of a process that is not running fails the scenario (the harness's process
  checks, [mirror/test/harness/README.md](../mirror/test/harness/README.md)), and each scenario
  checks its own fault's effect (below). A kill inside an RPC (`InFlightKill`: `snapshot_kill`,
  `merge_kill`, `delete_kill`) is drawn per run in a window after the request (`KILL_AFTER`: 0.08 to
  1.0 s for a snapshot or a merge, over leg writes slowed to 400 ms; up to 10 ms for a delete, over
  DNs whose `dnv_tgt` is stopped from the CN agent's hold at `gates_attached` until the kill), and
  the RPC's record must show no answer before it.
- **The scenarios**, thirteen, most important first (decision row 128; `campaign.SCENARIOS`,
  `LANE_CASES[campaign]` of `scripts/vm-run.sh`):

  | # | Scenario | Under | Fault, and the scenario's own checks |
  |---|---|---|---|
  | 1 | `primary_kill` | steady writes and an allocation storm | kill -9 of the CN primary, a takeover with the promotion checks (`failover.takeover`) |
  | 2 | `all_kill` | the same | every CN and DN killed at once; all restarted and the same cntlr promoted again (a new term: unclean mirror starts, a dirty load), its promotion checks by the leg-operation cases' rule (`complete=False`) |
  | 3 | `primary_stop` | steady writes | SIGSTOP of the primary, the standby promoted, SIGCONT: the deposed CN's own leg write counters, from the leg deadline after SIGCONT to its teardown's detach, do not move; its gates released |
  | 4 | `snapshot_kill` | a snapshot create, leg writes slowed to 400 ms | kill -9 inside `bdev_lvol_snapshot`, timed from the request and before its answer (`InFlightKill`); at the new primary's load the hidden snapshot whole (`is_snapshot`, the origin its clone) or absent, every hidden snapshot with a clone `is_snapshot` true and one with no clone recorded with what it reads; the torn rule then takes it again |
  | 5 | `merge_kill` | the delete of snapshot `s1` of a chain `s1`, `s2` (`cb-s1` merged into `cb-s2`), leg writes slowed | kill -9 inside that `bdev_lvol_delete`; at the load `cb-s1` gone (`cb-s2` with no base) or still `cb-s2`'s base; the merge then finishes and `s2` reads as before |
  | 6 | `clone_kill` | a clone in mid-hydration (1 cluster per call), a journaled load on its own clusters through the kill | kill -9 of the destination's primary a quarter into the copy: the clone not degraded, no cluster mapped at the kill hydrated again, the detach, the pattern read back; the oracle on the destination pool |
  | 7 | `md_error` | an allocation storm, snapshots, a clone, a merge | one failed metadata write under every metadata leg at once (rather than through a stack of the campaign's own), timed to an allocation, a snapshot create, a clone create and a merge's delete: each failure seen (the metadata mirror's `failed_up`) with the operation it hit (the snapshot, the clone and the merge's delete answer an error); a takeover after each failed operation, a last one with pending rows only; the space counted after that last dirty load |
  | 8 | `dn_kill` | steady writes | kill -9 of a DN, back after the leg deadline and 2 s, its legs re-added |
  | 9 | `dn_cut` | steady writes | every packet of each DN's listener dropped for one lease and 5 s (every CN cut, the primary the only one connected to the DNs; the cut of one CN alone is `lab.takeover` (d)): every mirror of the cut primary lost its lease or froze (asserted); the lease losses and the legs out counted; the standby promoted |
  | 10 | `delete_kill` | the delete of a 128 MiB volume with a block in each cluster | kill -9 inside its `bdev_lvol_delete`, with every DN's `dnv_tgt` stopped (SIGSTOP) from the CN agent's hold at `gates_attached`, just before the call, until the kill: a delete writes only Write Zeroes and Unmaps, which a delay bdev does not slow, and can be answered in the RPC server round that first shows its bdev gone, so the delete waits on its first metadata writes; the volume gone after the takeover (what the delete left, the sweep removes after its grace for orphans, `--grace-s`, 30 s) |
  | 11 | `replace_kill` | a replace of data group 0's last leg onto `dn4` at 8 MiB/s | kill -9 of the primary at the first poll that sees the copy (asserted); the takeover; the replace finishes |
  | 12 | `growth_kill` | a data group appended to slice 0 | kill -9 right after the growth's first call is answered; after the takeover the store larger and its concat one member more |
  | 13 | `leg_error` | steady writes and allocations | an error bdev fails every write of a metadata leg, then of a data leg: each goes out and is re-added |

  The expected result: 13 of 13 scenarios PASS, no sanitizer report or assert line in any
  process's log. Two fork changes are on the campaign's paths: `md_error`'s failed clone create,
  whose new blob is not made (fork change 59; stock asserts in a debug build), and in
  `merge_kill` a kill late in the delete, after the clone's metadata sync (fork change 60: the
  load frees the snapshot's own clusters; a kill late in the window, such as `--kill-after 0.95`,
  can land there).
- **Shows:** Under every fault no acknowledged write is lost and no read goes back in time; a
  completed write to a new cluster survives the primary's death; every takeover's dirty load
  passes over store metadata that `bsinspect.py` finds sound; a deposed primary that runs again
  writes nothing to its legs; and after each recovery every leg is healthy and every group's legs
  are equal.
- **Not in the campaign** ([open_questions.md](../open_questions.md) C6): a delay bdev as a
  fault (the campaign uses one only to time a kill), packet drops between a host and a CN,
  SIGSTOP of a DN, faults during a planned handover or a gate swap, a damaged metadata page (the
  case `lab.metadata_damage` damages a store's super block instead), long cuts of one group's
  legs past the leg deadline beyond `lab.group_cut_long`'s, soak-like faults (a delay below the
  check timeout, a small loss, a token bucket on a leg), any soak.

### What no case runs

Each of these checks has no case; the open question named says what it would take:

- the metadata region of a new slice store reading zeros beyond its used pages (`bsinspect.py`
  after the create); the negative control of `lab.host_io`'s isolation check, run with
  zero-on-allocate off, where it must fail; and, after an allocation storm and a snapshot, every
  metadata page inside concat member 0 and the first data cluster at `md_size / cluster`
  (`bsinspect.py`), with the data mirrors' writes only in their own ranges and the metadata
  mirror taking the metadata writes (`bdev_get_iostat`) ([open_questions.md](../open_questions.md)
  C8);
- the discard through a stripe of two slices, and the three pools of `lab.takeover` (d) across a
  restart of the agents alone or of a CN's `dnv_tgt` (each runs with one pool:
  `lab.agent_restart`, `lab.data_plane_restart`) ([open_questions.md](../open_questions.md) C8);
- a metadata page other than the super block damaged on the legs of an unloaded store (the
  strict dirty load must refuse it); every leg of one group cut for 60 s; a delay below the check
  timeout, a small loss or a token bucket on a leg held for a soak, where nothing may react
  ([open_questions.md](../open_questions.md) C6);
- the abort of a live migration before any host write through the destination, which must lose
  nothing ([open_questions.md](../open_questions.md) C7);
- a takeover of a clone's source pool by a kill of its primary; `lab.clone_source` (b) hands it
  over instead ([open_questions.md](../open_questions.md) B16).

## The lane topology

| Process | Cores | Hugepage MB | Port | Address (`--addrs`) | Role |
|---|---|---|---|---|---|
| `cn_a` | 0x1 (0x3) | 1024 | 4420 | 127.0.0.11 | CN A |
| `cn_b` | 0x4 (0xc) | 1024 | 4430 | 127.0.0.12 | CN B |
| `dn1`, `dn2`, `dn3` | 0x10, 0x20, 0x40 | 768 each | 4421, 4422, 4423 | 127.0.0.21 to .23 | DNs |
| `dn4` (`--dn4`, the 3-leg leg-operation cases) | 0x8 (0x40, shared with dn3, with `--cn-cores 2`) | 768 | 4424 | 127.0.0.24 | DN |
| `host` | 0x80 | 768 | - | 127.0.0.1 | the SPDK host: its `bdev_nvme` reaches both CNs and runs the journaled load, so the journal survives a CN or DN fault |

The kernel's NVMe/TCP initiator, with native multipath, is the other host. Start order: DNs, CNs,
host; stop order: host, CNs (a store unloads at shutdown), DNs. Each DN and CN `dnv_tgt` starts
with its role's start-up config (the repository's `deploy/dnv/dnv-tgt-dn.json` and
`dnv-tgt-cn.json`, staged): auto-examine off and socket zero copy off; the DNs with
`dup_host_policy` `restrict_per_listener`, zero-on-allocate off and up to 4,096 subsystems; the
CNs with zero-on-allocate on, `bdev_nvme_set_options` `{timeout_us: 0, action_on_timeout: "none",
bdev_retry_count: 0}` ([mirror/design/CONTRACTS.md](../mirror/design/CONTRACTS.md) section 4) and
a TCP connect bounded at 3 s (`tcp_connect_timeout_ms`, so that an attach to a DN silent to new
connections ends within a converge), and `dup_host_policy` `restrict_per_listener` too (in every
case); each leg and clone-source attach of a CN's agent carries the Fabrics Connect bound of the
pool's leg deadline (`fabrics_connect_timeout_us`, which the start-up config does not set:
[mirror/design/CONTRACTS.md](../mirror/design/CONTRACTS.md) section 4); then its Go agents start
beside it. The host process starts with `bdev_retry_count` 3 and
`nvme_error_stat` on (its error completions counted by status). DN disks are sparse image files
under `/var/tmp/dnvtest/lab/<cluster id>/`, deleted after a passing case (`scripts/vm/clean.sh`
removes what is left); the DN agents create their AIO bdevs with `fallocate`, so the disks have
native Write Zeroes and Unmap.

The performance kit ([perf/README.md](../perf/README.md)) builds a World from its machine layout
instead (`World(ctx, layout=...)`, [dnvlab/world.py](dnvlab/world.py)): the processes, cores,
memory, ports and addresses of the layout, and per DN a disk of one of the DN's kinds (the
record's `disk.kind`, the DN agent's `--disk-kind` and `--blk4k`:
[dnvlab/world.py](dnvlab/world.py)):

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

The names the agents give the SPDK objects (the repository's `common/name_fmt.go`; the lab's
`dnvlab/names.py` holds the same formats and their strict parsers); ids are `%016x`, `{c}` the
cluster id (fnv64a of the cluster name `lab` and the case's start second, so that no two cases
share names):

| Object | SPDK object | Name |
|---|---|---|
| DN disk | AIO bdev (a drive: `bdev_nvme` controller, bdev `...n1`) | `dnv-{c}-{dn}-dk` |
| DN disk adapter (the disk option `blk4k`) | `dnv_blk4k` over the disk | `dnv-{c}-{dn}-da` |
| DN disk format | lvol store | `dnv-{c}-{dn}` |
| side | thick lvol | `d4-{sp}-{side}` |
| leg export | NVMe-oF subsystem, nsid 1 | `nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}` |
| cntlr host at a term | `bdev_nvme` host NQN | `nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}:{term}` |
| a cntlr's host toward transfers | `bdev_nvme` host NQN of a clone's source | `nqn.2024-01.io.dnv:7:{c}:{sp}:{cntlr}` |
| leg on a CN | `bdev_nvme` controller (bdev `...n1`) | `dnv-{c}-{cn}-c9-{sp}-{leg}` |
| group | `dnv_mirror` | `dnv-{c}-{cn}-ca-{sp}-{grp}` |
| slice's concat | `dnv_concat` | `dnv-{c}-{cn}-c1-{sp}-{slice}` |
| slice store | lvol store | `dnv-{c}-{sp}-{slice}` |
| volume, per slice | thin lvol | `c3-{td}` |
| hidden snapshot of snapshot volume `{td}` | read-only lvol snapshot | `cb-{td}` |
| volume over N > 1 slices | `dnv_stripe`, UUID `DnvUuid("dnv-stripe", c, sp, td)` | `dnv-{c}-{cn}-c4-{sp}-{td}` |
| namespace gate | `dnv_gate` | `dnv-{c}-{cn}-c6-{sp}-{ns}` |
| transfer subsystem | NVMe-oF subsystem on every cntlr of the source pool; serial `{xfer}`; one namespace, nsid 1, uuid and nguid `XferNsIdentity`'s | `nqn.2024-01.io.dnv:4:{c}:{sp}:{xfer}` |
| transfer gate (kind `c8`) | `dnv_gate` in `fail_writes`, read-only on the volume's base; UUID `DnvUuid("dnv-xfer-gate", c, sp, xfer)` | `dnv-{c}-{cn}-c8-{sp}-{xfer}` |
| a clone's source (kind `c7`) | `bdev_nvme` controller of the transfer's NQN on the destination's primary, a path per source cntlr (bdev `...n1`) | `dnv-{c}-{cn}-c7-{sp}-{td}` (the destination's pool and volume) |
| member view i of a clone's source (kind `cd`) | `dnv_stripe` view, over N > 1 destination slices; UUID `DnvUuid("dnv-view", c, sp, td, i)`, the same in every term | `dnv-{c}-{cn}-cd-{sp}-{td}-{i}` (i: the destination stripe's member index) |
| lease group | mirror and gate lease | `dnv-{c}-{sp}` |
| host-facing subsystem | NVMe-oF subsystem | `nqn.2026-12.io.dnvlab:{pool}` |

A clone's lvols are the volume's `c3-{td}`, made as esnap clones; a transfer's gate does not take
its namespace's identity as its bdev UUID, as a host-facing gate does, because a CN that is the
destination's primary and the source pool's standby holds the source's `bdev_nvme` bdev, whose
UUID is that identity. Names on disk (stores, lvols) carry no CN id: they move with the legs to
the next primary. NQN kinds 5 (one subsystem per leg), 6 (one host NQN per cntlr and term, so
that no controller of an earlier term, of the same cntlr or of another, matches the host a fence
admits) and 7 (the host NQN by which a cntlr reads the transfers its pool's clones copy from, with
no term: a transfer is never fenced) are the agents' (`pbconv.cntlr_host_nqn`,
`pbconv.clone_src_host_nqn` give them to the agents); kind 4 is a transfer's subsystem.
Each namespace has a fixed ANA group (its index), and a role change sets the listener's ANA state
for that group. The parsers are strict: a name that does not decode exactly is not the lab's.

## Files of a case

Under the runner's `<run dir>/<case>[_r<k>]/`: `test.log`; `<process>.log` of every `dnv_tgt` and
`dnv-tgt-<process>.json`, its start-up config (the role's, with the case's additions);
`agent-<node>.log`, the Go agent's JSON log (its "cn timeline" records of the timeline events,
"tgt rpc" records of its calls to `dnv_tgt`, the DN agents' fence confirmations), from which the
cases' RPC sequences, the takeover timings and the exact-RPC checks are read;
`agents/<node>/`, the agent's local store (`store/`), a DN agent's wrap file (`wrap.json`) and a
CN agent's hold folder (`hold/`); `rpc-<node>.jsonl`, one line per RPC the lab's checks sent to
that node (time, actor, method, params with bitmaps elided, result or error, duration);
`etcd.json`, the control-plane record; `flow.json`, the flow's measurements; in the snapshot
cases the journals' cuts (`*.cut`), and there and in the campaign the metadata images of the
cluster-owner checks (`md-owners*.img`).
`scripts/vm-run.sh` deletes the `*.img` files of a passing run from its collected results; a
failed run keeps them.

## Module map

| Module | Owns |
|---|---|
| `dnvlab/__init__.py` | puts the stage's `python/` and the mirror harness on `sys.path` |
| `dnvlab/names.py` | ids, cluster id, the names and NQNs above, NVMe identities (`DnNsIdentity`, host ids, group UUIDs), cntlid slots; strict parsers |
| `dnvlab/sizes.py` | the sizes that must agree: mirror data offset, side size, `md_size` from the metadata ratio, the growth limit, what the store reports (`SliceSizes`); the stripe unit (`fit_stripe`) and a volume's size over several slices |
| `dnvlab/rpc.py` | `RecordingClient`: every call logged; a read-only mode that refuses any method outside `READ_METHODS`; twins for a helper thread; typed calls for lvol, nvmf, `bdev_nvme` and `dnv_gate`; errno helpers; a send hook (`RpcLog.on_send`: a test acts while a call is in flight) |
| `dnvlab/pbconv.py` | the record -> the schema's requests (`SyncupDn`, `SyncupSide` with the pool's fence, `SyncupCn`, `SyncupCntlr` with the term, the relayed confirmations, the release, scrub and forced-start requests, each group's forced term, the lineage confirmations, transfers' clone-source hosts and paths, repairs and migrations for the legs' roles); the `Relay`, the scripted worker's memory beside the record; clone bitmaps |
| `dnvlab/goagents.py` | the Go agents' gRPC by method path (unary calls, `CheckCntlr` streams; a call bounded at 75 s, at 195 s while the case holds that agent at a timeline event); the typed replies read back into the record (`Dn.formatted`, `Side.provisioned`, `Group.created`, `Slice.store_created`, legs, a forced start's mark dropped and the group's forced term raised from `CntlrInfo.grp_id_to_forced_term`, clones detached, term served, released); the scripted worker's procedures: syncups (`sync_dns`, `sync_cns`), the fence round, waits on typed fields, a fresh read (`fresh_cntlr_info`), has-data, clone chunks, the forced start's dry run (`InspectGrp`) |
| `dnvlab/model.py` | the control-plane record (`Record`): DNs, CNs, hosts, pools with cntlrs, slices, groups, legs, sides, volumes, subsystems, namespaces; ids, revisions, terms, created flags; transfers (a subsystem with `transfer`), clones (a volume with `clone`), a pool's first cntlid slot and a subsystem with another pool's NQN (a live migration's); a group's forced-start confirmation (`confirm_forced_start`, `force`) and the term of its last forced start that acted (`forced_term`); a group's lineage confirmation (`confirm_lineage_wipe`, `lineage_ok`) |
| `dnvlab/node.py` | atomic JSON files (the record's, the start-up configs, the wrap files, `flow.json`) |
| `dnvlab/bitmap.py` | a store's used clusters (F3) and an lvol's allocated clusters (F4), paged; clusters to mirror regions through the concat layout (the checks' map of what a copy takes) |
| `dnvlab/world.py` | the lane topology, each node a machine of its role: `dnv_tgt` started with its role's start-up config (`deploy/dnv`, staged; a case's additions in `<case>/dnv-tgt-<process>.json`) and the check of its `dnv_tgt_get_info` after every start (its API version 2, an instance that is a UUID and new at each start: decision row 145); the Go agents (`dnv-agent-test`) beside it with their ports (gRPC = NVMe/TCP port + 20000), local stores (`<case>/agents/<node>/store`), logs (`<case>/agent-<node>.log`), test hooks (hold folder, wrap file, `DNV_LAB_MUTANT`) and the waits for an agent's start; the faults on a machine (kill, machine_reset, kill_tgt, kill_agent, ...); cores, memory, addresses, disk images, the residue check at close; `--dn-shared`, `--agent-log-level` |
| `dnvlab/status.py` | status readers, the "pool sound" and "nothing left" predicates (the DNs admit the primary's host NQN of the pool's term; under `--dn-shared` each DN node checks its own store) |
| `dnvlab/host.py`, `dnvlab/loads.py` | test tools: the kernel and SPDK hosts, journaled loads |
| `dnvlab/faults.py` | kill -9, SIGSTOP and SIGCONT of a machine (its agents and its `dnv_tgt`), restarts (`World.start`); the agents' logs read (`agent_events`: the CN agent's "cn timeline" records; `agent_rpcs`: "tgt rpc" records); the hold folder's holds (`EventHold`); the wrap file's error and delay wrappers; nftables drops by port, of a listener by its address and port, or between an address and a port (table `inet dnvtest`; the last kind counts what it drops, `Firewall.hits`; a restore that leaves the table is a problem); a TCP reset of the kernel host's own connections to a listener (`ss -K`); a holding bdev; the worker's timeline |
| `dnvlab/inspect.py` | the DN-side write-silence meter, leg byte hashes, the metadata mirror's source leg, its image and `bsinspect.py`, RPC answers from the logs, process logs |
| `dnvlab/hostcheck.py` | the host check of a failover ("a pause, not an error"), the fresh-cluster writer, the kernel log's verdict, the path sampler, the host's NVMe parameters, the SPDK host's ANA transition timeout (`anatt_explains`) |
| `dnvlab/failover.py` | the scripted worker on the protocol: the timer rule and budgets, the takeover timings, the checks of a promotion (per pool: the lease step by the rule the new primary's mirrors call for, the skip or the wait, and the rule its caller expects; the lease and attach checks read the agents' logs: CN "cn timeline" and "tgt rpc" records, DN "dn fence confirmed") and the pause guards; a planned handover holds then flips (the old primary's term served first, else a takeover or the case fails; release HOLD and the typed released; the fence round; the new primary served; the FLIP until the old gates have no base, within the HOLD's deadline, its writes checked); a takeover fences every side first (`goagents.fence_round`) and waits for the term served; a CN cut from the lab (it gets no call); the wait for the agents' own fence watch; the out legs back by the agent's own leg step (`legs_back`: nothing written to a mirror); a held fence; hosts, park, levels |
| `dnvlab/hazard.py` | the hazard case (decision row 142): per part over an existing pool, the reads of one never-written block through the old primary's gate, the write of it through the new primary, the check (no zeros read after the write completed), the part's verdict, the old primary back as a standby (part 1n: the new primary given the lab's default lease and a 1 ms margin while the old one holds 15 s; part 3's stop of the mirrors a test fault); run by the kit's `x_stale_read` ([perf/README.md](../perf/README.md)) |
| `dnvlab/legflows.py` | the worker's leg operations on the protocol: converge rounds (syncups and check rounds; predicates read the primary's typed `CntlrInfo`), a new leg's side (provisioned from the DN's report), the fill watch, fail, re-add, replace, repair, cancel, scrub (the scrub request), the forced-start confirmation and its guards (no mirror of the group running on any live CN, read fresh, the primary's `InspectGrp` dry run), the lineage confirmation (the primary's typed held legs), a takeover by the same cntlr, the writer of fresh clusters, the loads per phase, the check after an operation |
| `dnvlab/faults_m6.py` | the leg faults: the DN agent's test wrappers through its wrap file, injections, delays, a DN killed or cut, a DN's restart (the machine started, its `CheckDn` and `CheckSide` rows), a listener removed, another lineage |
| `dnvlab/oracle.py` | the raw compare of every leg's data area by cluster class, the superblocks, the quiet point, the fill checks (the data-bitmap answer is the agent's: its logged count, the set F3's when the lab's two reads agree) |
| `dnvlab/stripes.py` | the stripe's maps (its DESIGN.md 2.2, 2.3, 2.5: which slice and lvol byte a volume byte lands on, what a discard frees), its refusals and the comparison of a `dnv_stripe_get` with the record (`status_problems`, the checks') |
| `dnvlab/owners.py` | the cluster owners of a store's metadata image (bsinspect.py's parsers): no cluster mapped twice, the used-cluster mask the union of the maps |
| `dnvlab/flows.py`, `dnvlab/flows_m5.py`, `dnvlab/flows_m6.py`, `dnvlab/flows_m7.py`, `dnvlab/flows_m8.py`, `dnvlab/flows_m10.py`, `dnvlab/flows_m11.py`, `dnvlab/flows_go.py` | every flow as a function, by feature area (the table of "What it holds"); the flows' predictions by the stripe's map (`flows.locate_cluster`, `volume_cluster`, `slice_clusters`, `discard_frees`); the suite's cases (`flows_go.LAB_FLOWS`) and those recorded at one slice only (`flows_go.ONE_SLICE_FLOWS`: the leg-operation cases, four of the clone and transfer cases, `single_path` and the cases of `flows_go.py`); the worker's transfer and clone steps (`flows_m10.start_transfer`, `has_data` through `GetThinDeviceBm` once the origin's namespaces are parked and drained, `start_clone`, `wait_detached`, `end_transfer`); exact RPCs from the agents' logs, the fence round, the hold folder's holds |
| `dnvlab/flows_go.py` | the cases of the agents' own rules (`GO_FLOWS`, declared by `register`): probe agents beside a `dnv_tgt` (not in the record), `dnv_tgt` restarted under a running agent, a fresh read made after a call, a side held as SPDK refuses its delete, a forced start written into the record per group, raw damage of a store on a DN's image |
| `tests/run_lab.py` | the suite `lab`, one case per flow |
| `dnvlab/campaign.py`, `campaign/run_campaign.py` | the consistency campaign: its thirteen scenarios, the oracle, the kills inside an RPC (`InFlightKill`: at a hold, or at a deleted lvol's bdev leaving the listing), the agent's log followed as it grows (`AgentTail`), the holds at `store_loaded` and `detaching`, the failed metadata write armed at an RPC (`ArmAt`); the suite `campaign`, one case per scenario |
| `tests/unit/` | the pure unit tests (749) |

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

Where a design leaves a point open, the CN agent's leg operations and the leg-operation cases make a
working choice; each is described as what the code does. The agent passes `wipe` on every
`dnv_mirror_replace_leg`, as on every create and add (decision rows 84 and 133; without `wipe` the
mirror refuses a replacement side holding a superblock with -EEXIST), but not over a joining leg
whose superblock it cannot read or that names itself a healthy member of the array (its `wipeGuard`,
`agent/cnagent/mirrors.go`): `data_leg_replace` (e) shows a stale superblock overwritten and the leg
filled; the lab still prefills a new side's head, for the controls of the raw compare; dn4 runs on
core 3 with `--cn-cores 1`; a leg another lineage wrote is removed and added again with `wipe` by
the agent at once, with a row and an event (not when its superblock carries a forced-start record:
"Working choices of the lineage rule and the campaign" below); the scripted worker guards a forced
start against loss (every live CN read fresh, and the primary's `InspectGrp` dry run); a forced
start takes a fresh term by a promote; the AllocWriter runs only in bounded bursts (a fault on a
metadata leg, a metadata fill) out of each case's budget of clusters, and a resume past it is a
set-up failure. The lease wait of a new term needs the confirmations of the legs given to a start,
and counts from the agent's latest receipt of one of them (the rule the failover cases' promotion
checks hold); a term whose every mirror started clean, under a request that confirmed every leg, is
served without the wait, and a leg not confirmed keeps the wait even with clean starts. A
leg-operation case's topology is its World's needs (`flows_m6.M6_WORLD`), as `takeover`'s addresses
are. A phase's SPDK host load fails no IO, but in a phase that keeps every path inaccessible past
ANATT (a takeover by the same cntlr, the forced starts' (b)) only at its ANA transition timeout (the
failover cases' rule, with the killed CN's aborted commands, ABORTED - SQ DELETION, retried by
`bdev_nvme` as path errors, accepted too), and "pool sound" names a DN that is down instead of
failing on its socket. Those promotions pass the failover cases' promotion checks by the lease-wait
rule above, and a takeover's phase the failover cases' pause guard; a fill's bytes are judged from
the survivor's samples on either side of the fill's start, taken every 0.1 s by the scripted
worker's watch (`legflows.FillWatch`), with 2 MiB of slack (`oracle.EDGE_SLACK`); a catch-up copies what its slot showed missed right before its re-add, at most one region more; an
answer is checked against F3 as the worker reads it, and a data compare re-add must skip an interior
hole; `scrub`'s corrupted write is what SPDK v26.09's error bdev makes of it (the leg misses the
write, the corrupted copy lands on its superblock slot A, both checked;
[open_questions.md](../open_questions.md) B7); a DN cut drops its leg listener by address and port.

## Working choices for several slices

Every pool keeps a stripe unit in the record (the control plane's `model.FitStripe`, 1 MiB up to 4
slices), which the syncup carries only over several slices; the agent adopts a stripe by its
members, unit, size, members' states and state (not its UUID) and never heals one that differs; the
sweep deletes no stripe a gate holds and no lvol or store a stripe holds; a release stops at a
stripe that will not go, the deposed teardown goes on but is not done while one stays (the stripe is
then the pool's old stack, torn down before anything is built under a new term or as a standby); a
re-stack of a slice deletes the pool's stripes first and makes them again; a torn snapshot volume's
delete takes a stripe over its clones first; the probe lists stripes from the bdev listing, so one
slice costs no call; the timeline has `stripe_created` and `stripes_deleted`; a four-slice world
keeps the defaults of the options table (24 `bdev_nvme` controllers per CN and pool, about 1.5 GiB
per DN and pool in sides of whole 64 MiB extents: checked by estimate, and the suite's four-slice run
runs within them). The flows at
several slices: the flows run at 1, 2 or 4 slices (volume sizes of whole 4 MiB, the unit one
cluster), 1 and 4 in the suite's lists; the leg-operation cases, and four of the clone and transfer
cases and `single_path`, run at one slice only, refused at several by `run_lab.py` and left out of a
four-slice run's expected cases by `scripts/vm-run.sh`, which refuses a run that names one;
`stripe_no_space` runs at four slices always; a flow that reads or writes an lvol on the CN at one
slice uses the volume's stripe over several slices; the hidden snapshots of a snapshot volume over
several slices are read raw and decoded in volume order, and held to what the snapshot volume's
stripe reads (its clones holding nothing of their own), which the cuts verify; each slice is checked
where a one-slice run checks the one slice, a slice filled by one block into each volume cluster the
map puts on it; `lab.discard` runs its discards over the stripe, and `lab.auto_grow` grows every
slice once per phase; a teardown's exact RPCs count a stripe delete per stripe whatever it answers,
the fence watch's end does not wait for stripes; every promotion is held to the build's order (the
stores, the stripes, the gates); `snapshot_torn`'s K2 and K4 stop at slice 0's event (the hold
folder's hold stops at the first event of its name: K2 after slice 0's snapshot, K4 after slice 0's
clone). The fence and the agents' overlap: the scripted worker's fence round sends every side of the
pool its `SyncupSide` at once, and a DN agent runs one fence of a pool at a time whatever number of
its sides' calls arrive (its fence lock, `agent/dnagent/fence.go`); the CN agent attaches a pass's
legs at once, and over several slices builds the slices' steps 7 to 10 at once (at most 8 calls of
one step; a slice to re-stack makes the pass take them one by one: `agent/cnagent/converge.go`).

## Working choices of the snapshot cases

Five choices of the CN agent's snapshots and the snapshot cases, each a decision (rows 91, 89, 92,
93 and 75 of [docs/DECISIONS.md](../docs/DECISIONS.md)):

1. **Retake after a torn delete.** A torn snapshot is deleted (decision row 26) and the snapshot
   volume stays in the record: the agent takes it again, in the same pass when every delete
   answered, at a later instant; `Volume.torn` counts it. The other reading would remove it from the
   record and fail the request (row 91).
2. **Discard after a snapshot.** While a volume has a hidden snapshot below it, a host discard on
   it frees no cluster and may keep reading the old bytes; space comes back when the origin or
   its snapshot volume is deleted (row 89), with no fork change;
   `lab.snapshot_diverge` asserts it (a whole-cluster discard of a cluster the origin holds a
   copy of changes neither `free_clusters` nor the origin's own clusters), so that a change is
   noticed.
3. **The snapshot barrier and the converge.** The agent's step 12 resumes any gate it finds
   suspended on a primary, so a converge during a snapshot barrier would end it. The agent keeps its
   own barriers (the gates in its snapshot barrier, `agent/cnagent/snapshots.go`), and its gate step
   leaves a gate in one suspended. They live in the agent's memory only, so an agent started again
   (its `dnv_tgt` alive) resumes the gate as any other and the take is found torn or not by the torn
   rule. The barrier stays in memory (row 92): the torn rule already makes a restart safe.
4. **Where the snapshot events are.** The take's stages, the torn deletes, the aborts and the GC are
   events of the CN agent's timeline (`snapshot_suspended`, `snapshot_taken`, `snapshot_checked`,
   `snapshot_resumed`, `snapshot_clone`, `snapshot_made`, `snapshot_torn`, `snapshot_abort`,
   `snapshot_gc`), not lines of an RPC log (the agent's log holds its calls as "tgt rpc" records).
   Every snapshot case keeps every CN agent's snapshot events in its `flow.json` (`snapshot_events`,
   `flows_m7.Events`: the "cn timeline" records of the agent's log, across its restarts in the case
   too; row 93).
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
pause guard, as the failover cases' takeover parts are.

## Working choices of the lease skip and the hazard case

The choices around the lease skip on evidence and the timers of decision rows 137 to 143: the
agent reads its evidence fresh, one `dnv_mirror_get` per mirror, only in a pass where the term is
not served, every slice is up and every leg's fence confirmed, never from a start's cached
answer; the checks' `failover.start_evidence` names each mirror that is no evidence
(missing, not running, another term, forced, `clean_start` not true), as the agent's
`skipEvidence` (`agent/cnagent/serve.go`) decides; the promotion checks judge the lease step by the
fence pass the agent decided it in (`failover.decision_pass`); `failover.promotion_checks` takes
`expect` (`skip`, `wait`, or none, by the mirrors): `failover.handover` expects the skip,
`failover.takeover` the wait unless told otherwise, and every direct caller states its rule; a
planned handover's budgeted pause is the bring-up alone; the leg-operation cases' bounds follow the
pool's lease and deadline (`legflows.deadline_out_s`, `idle_out_s`, `out_bound_s`;
`flows_m6.p40_hold_us`, `lease_loss_bound_s`; their headroom at the 2 s deadline:
[open_questions.md](../open_questions.md) A6), while `deposed_primary`'s silence window and
`takeover` (d)'s reset of the host process's connections 10 s after the cut keep their values (they
are not the lease or the deadline); the leg-operation cases' pool keeps ratio 100, so that its
metadata mirror keeps four regions (open_questions.md A2).
The hazard case (`dnvlab/hazard.py`, the kit's `x_stale_read`): block B is the first block of the
volume's middle cluster; the reads through the old primary go 20 ms apart until one lease and the
margin after the write; parts 1 and 1n run at a lease of 15 s, so that the old primary answers
long enough for the negative run (1n, a new primary given the lab's default lease of 4 s and a
1 ms margin while the old one holds 15 s) to show its stale read (it rests on timing:
open_questions.md A5); the part's verdict also wants the positive
control (zeros before the fault), an answered read after the write, every failure ANA
Inaccessible and no zeros after a failure, and in part 3 the old gate still `active` after the
stops, in mode `pass`, with its base and its lease not lost (`hazard.gate_after_problems`: only
then do its failures show the flag's "not serving").

## Working choices of clone and transfer

Where the stripe's design and the clone's leave a point open, the code does this: a clone's source
controller stays registered through an outage of the source (`ctrlr_loss_timeout_sec` -1, no
re-attach verb) and fails IO 1 s after its last path went, so a hydrate call fails and is tried
again and a host read of a cluster not copied fails up to the destination's gate, which holds it for
the pool's `hold_ms` (10 s; the agent's converge replays it); while a hydrate call with no answer in
10 s still runs, a source that completes no read for 10 s makes the agent reset its connections to
it (a silent path, decision row 73) and one that completes reads gets the event `source_slow` and no
reset, a call that ended late resets nothing, and no probe runs while no hydrate call does
([open_questions.md](../open_questions.md) B17); at `no_clone` and `no_thinpool` nothing hydrates or
detaches, a jump straight below `no_thinpool` stops the hydrator too, and a clone's views and source
go after the stores; the detach suspends every gate on the clone's lvols or stripe for 10 s and
stops before a slice if one reopened; a slice detached already is done; the transfer's export is on
every cntlr of the source pool, its gate with a bdev UUID of its own; the progress is the lvols'
allocated maps; the same-NQN case puts the two pools on two CN processes with disjoint cntlid slots
and keeps the destination parked until the source is; `clone_takeover`'s load stops before the kill;
a pool with no namespace is judged served by the term the agent reports served
(`CntlrInfo.term_served`); the refusal of a has-data read while the origin serves writes is the
worker's (`flows_m10.has_data`), after a park that drains the writes in flight; the record refuses a
transfer's removal while a clone of it is not detached, latched for deletion or not, and the
origin's unpark while the transfer exists; the scripted worker writes a clone's `parented` from the
primary's report and pushes no chunk of a clone latched for deletion; a snapshot of a hydrating
clone waits for the detach; a degraded clone is no base until its source is
back, and then the agent re-stacks its slice to open it; the sweep deletes views after the stores
and keeps a clone's source controller while a view over its bdev, or an lvol of any pool of the
node whose external snapshot is that bdev, is listed. The hydration's batch and pause are the
clone's `HydrateConf` in the `SyncupCntlr`, and a held hydration
(`flows_m10.hold`) is the slowest one (one cluster per call, 10 s apart), not a stop, held in every
case while the clone is made (the converge that first carries a clone starts its hydrator before the
has-data chunks can be pushed); a transfer names its origin namespace, so the `transfer` case's
second source is a volume exported by a parked namespace only; `live_migration` makes the clone
after the source's park, with its has-data clusters known. The limits of clone and transfer:
open_questions.md B16.

## Working choices of the lineage rule and the campaign

What the code does (the lineage rule is decision row 90): a re-add refused -ESTALE (another lineage
wrote the leg) makes the agent read the leg's superblock first (the agent's `lineageHold`,
`agent/cnagent/mirrors.go`); a forced-start record that no confirmation names holds the leg (a
pending row naming the record's term and generation, the event `lineage_held` once per hold, nothing
removed or wiped), and so does a superblock it cannot read (the rule fails closed; the next pass
reads it again); a readable superblock with no record, and the other refusals the agent answers by a
remove and an add, are taken back at once. A person confirms with `Record.confirm_lineage_wipe(pool,
group, [(leg, forced_term, forced_generation)])`, naming the record the pending row showed: the
syncup hands it to the pool's current term only, the agent wipes the leg only while it holds that
record, and the report `lineage_wiped` uses it up (a second confirmation in the term adds its legs).
The hold is only a pending row: a replace or a leave of the held leg, or its DN's side delete, still
destroys its data with no confirmation (only tests do these in the lab; the worker's repair never
replaces a leg the primary reports held). The rule's test, "the superblock carries a forced-start
record", has a limit, a question of the mirror's design for the owner (open_questions.md A12): the
mirror copies the record into every later superblock, so after any forced start of a group every
later -ESTALE re-add of its legs waits for a person, while a leg of another forced start that is
older than the mirror's durable key is not refused by the mirror at all and is taken back by a
compare. In the campaign: a kill inside an RPC is drawn per run (`--kill-after` fixes it);
`md_error` fails one metadata write under every metadata leg at once rather than through a stack of
the campaign's own; the cluster owners are checked on the clean image of a planned handover; and
`md_error` counts the space only after the dirty load that reclaims a failed insert's kept claim
(fork change 58).
