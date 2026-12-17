<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Feature map: `main`'s kernel data plane on SPDK

For each feature of `main`'s kernel data plane, this file gives how `main` does it, what replaces it
on SPDK v26.09 with dnv's own modules, the JSON-RPC calls an agent issues in order, the status fields
it reads to know that a step worked, what it does when a step fails, and the lab function and lane
case that play it. It is the reference for the later port of dnv's Go agents (the cn and dn
agents, and the worker's calls into them) from the kernel to this stack.

**The lab's cases.** The lab plays the rows with the flows of
[lab/dnvlab/flows.py](../../lab/dnvlab/flows.py), each the case `lab.<flow>` of the lane suite `lab`
([lab/tests/run_lab.py](../../lab/tests/run_lab.py); `scripts/vm-run.sh lab-<flow>` runs one): the
twelve cases from `lab.dn_role` to `lab.converge_sweep` (section 6, 6.1 to 6.12). The other flow
modules add cases of the same suite, with the CN agent's steps they rest on:

- the failover cases ([lab/dnvlab/flows_m5.py](../../lab/dnvlab/flows_m5.py)): R3, R15 to R17 and
  R28 to R33 (6.13 to 6.21);
- the leg-operation cases ([lab/dnvlab/flows_m6.py](../../lab/dnvlab/flows_m6.py)), with the CN
  agent's leg step ([lab/dnvlab/legs.py](../../lab/dnvlab/legs.py)): R5 to R10, R26 and R27 (6.22
  to 6.30);
- the snapshot cases ([lab/dnvlab/flows_m7.py](../../lab/dnvlab/flows_m7.py)), with the CN agent's
  step 11b ([lab/dnvlab/snapshots.py](../../lab/dnvlab/snapshots.py)): R22, R18 and R34 (6.31 to
  6.34);
- the stripe: the CN agent's stripes ([lab/dnvlab/stripes.py](../../lab/dnvlab/stripes.py)), the
  cases at four slices and `lab.stripe_no_space`
  ([lab/dnvlab/flows_m8.py](../../lab/dnvlab/flows_m8.py)): R13, R14, R18, R21, R22, R28 and R33
  to R35 (section 6, the cases at four slices, and 6.35);
- clone and transfer: the CN agent's transfer exports (the host side of
  [lab/dnvlab/cn.py](../../lab/dnvlab/cn.py)), its clones
  ([lab/dnvlab/clones.py](../../lab/dnvlab/clones.py): the source, the member views, the
  hydration, the detach) and the cases of [lab/dnvlab/flows_m10.py](../../lab/dnvlab/flows_m10.py):
  R23 to R25, R15, R22, R27, R28 and R31, and the agent's rung `no_clone` in R33 (no clone or
  transfer case sets a level) (6.36 to 6.41);
- `lab.single_path` ([lab/dnvlab/flows_m11.py](../../lab/dnvlab/flows_m11.py)), a Linux host on a
  single path: R28 and R33, the differences (16) and (17) (6.42);
- the suite `campaign` ([lab/dnvlab/campaign.py](../../lab/dnvlab/campaign.py)), thirteen
  scenarios `campaign.<scenario>` that fault the rows' flows under load with one oracle (6.43).

The suite `lab` has 42 cases at one slice and 28 at four: the leg-operation cases, four of the
clone and transfer cases (`transfer`, `clone_source`, `clone_snapshot`, `live_migration`) and
`lab.single_path` run at one slice only. Every row's State is `exists` but R20's (not built: the
difference (4)), and every row's Lab field names the cases that play it, the campaign's scenarios
among them.

Section 1 gives the timers, the old primary's freeze bound and a pool's fixed lease. The
promotion that skips the lease wait on the evidence of clean starts is R28 (decision row 139);
the mirror's `clean_start` and the pool's lease flag with its value "not serving"
(`lease.serving`) are in R5 to R7 and R15; a store's dirty load by the batched scan is in R12 and
R30 (decision row 137). What stays open about them: [open_questions.md](../../open_questions.md)
A1, A2 and A4 to A6. The lineage rule is in R7: a leg that another lineage wrote and whose superblock
carries a forced-start record waits for a person's confirmation (decision row 90; section 5, the
working choices of the lineage rule). The decisions of the full-stack prototype are rows 12 to 32 of
[DECISIONS.md](../DECISIONS.md); the lab's checklist of what `main`'s tests prove is
[PARITY.md](PARITY.md).

## 0. How to read this

- **One section per row**, one row per feature of `main`'s kernel data plane, R1 to R36. The
  index is section 3.
- **Fields of a section:**
  - **main**: the kernel mechanism, from [dnv_main_digest.md](../background/dnv_main_digest.md)
    section 3.
  - **SPDK**: what replaces it.
  - **RPCs**: the calls in order, each as `node: method {key: value, ...}`. Node is `DN`, `CN`
    (the pool's primary cntlr), `standby` or `old primary`. Only the parameters that matter are
    written; keys are the exact JSON names, quotes left out.
  - **Confirm**: the fields of the answers, or of a status call, that show the step worked, by their
    exact JSON names. `a.b` is field `b` of object `a`; `a[]` is every element of an array.
  - **On failure**: one or two lines.
  - **State**: `exists` when the RPCs the row uses are in the tree; it says nothing of whether a
    case passes. Every row is `exists` but R20, which is not built (`-`).
  - **Lab**: the lab function (`flows.<name>` of `lab/dnvlab/flows.py` or of another flow module
    above, or the agent's step the row rests on) and the lane cases that play the row
    (`lab.<case>`, printed by the lane runner as `DNV-RESULT lab.<case> PASS|FAIL`, and the
    campaign's `campaign.<scenario>`); a check of the parity list that no case takes says **not
    run** (section 5, "Lab names"); and the parity checks (`P-nn`) the case covers: entries of
    [PARITY.md](PARITY.md), which lists what `main`'s own tests prove about its data plane and the
    lab check for each. The case names are those of [lab/README.md](../../lab/README.md).
  - **Difference**: present when the row is one of the accepted differences from `main`
    (decision row 25, items (1) to (13); rows 89 and 87 hold (14) and (15), row 88 (16) and (17),
    row 136 (18); section 4 below).
- **One subsection per lab case** in section 6, 6.1 to 6.42, and the campaign's scenarios in
  6.43: what each does, what it checks and measures, and where `main` behaves differently.
- **Placeholders** stand for the deterministic names the lab gives (`lab/dnvlab/names.py`), in
  the third column: `{c}` is the cluster id, the other ids are `main`'s
  (`{dn}`, `{cn}`, `{sp}`, `{cntlr}`, `{slice}`, `{grp}`, `{leg}`, `{side}`, `{td}`, `{ns}`), all
  16 hex digits. Store and lvol names are written on disk and move with the legs to the next
  primary, so they carry no CN id.

  | Placeholder | Object | Lab's name |
  |---|---|---|
  | `<t>` | the pool's term (`main`'s primary revision) | 1 at creation, one more per promotion |
  | `<pool>` | the pool's lease group, one per pool | `dnv-{c}-{sp}` |
  | `<disk>`, `<dn_lvs>` | a DN's disk bdev and its lvol store | `dnv-{c}-{dn}-dk`, `dnv-{c}-{dn}` |
  | `<side>` | a side: a thick lvol in `<dn_lvs>` | `d4-{sp}-{side}` |
  | `<leg_nqn>` | the subsystem that exports one leg's side on its DN | `nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}` |
  | `<cn_host>`, `<old_host>` | the host NQN of the new and of the old primary cntlr | `nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}`, one per cntlr, the same in every term |
  | `<leg>` | the `bdev_nvme` controller of a leg on the CN; its bdev is `<leg>n1` | `dnv-{c}-{cn}-c9-{sp}-{leg}` |
  | `<md>`, `<d0>`, `<dN>` | the metadata mirror and the data mirrors of a slice | `dnv-{c}-{cn}-ca-{sp}-{grp}`; array UUID `DnvUuid("dnv-grp", c, sp, grp)` |
  | `<concat>`, `<lvs>` | a slice's concat and the lvol store on it | `dnv-{c}-{cn}-c1-{sp}-{slice}`, `dnv-{c}-{sp}-{slice}` |
  | `<vol>` | a volume's thin lvol in one slice; addressed as `<lvs>/<vol>` | `c3-{td}` |
  | `<stripe>`, `<gate>` | a volume's stripe (absent at one slice) and its namespace's gate | `dnv-{c}-{cn}-c4-{sp}-{td}`, `dnv-{c}-{cn}-c6-{sp}-{ns}` |
  | `<nqn>`, `<ns_idx>` | the host-facing subsystem (the user's NQN) and the namespace's index | the lab's: `nqn.2026-12.io.dnvlab:{pool name}`; the NSID, 1 to 4 |
  | `<listen>` | a listen address `{trtype: "TCP", adrfam: "IPv4", traddr, trsvcid}` | the node's address and port |
  | `<base>` | what a gate attaches: `<stripe>`, or `<lvs>/<vol>` at one slice | as above |
  | `<xfer>`, `<xfer nqn>` | a transfer (an id of the source pool) and its subsystem on each source cntlr | `main`'s `XferNqn`: `nqn.2024-01.io.dnv:4:{c}:{sp}:{xfer}`; serial `{xfer}`; namespace nsid 1, uuid and nguid `main`'s `XferNsIdentity` |
  | `<xfer gate>` | the transfer's gate on each CN of the source pool | `dnv-{c}-{cn}-c8-{sp}-{xfer}`; bdev UUID `DnvUuid("dnv-xfer-gate", c, sp, xfer)` |
  | `<source ctrlr>`, `<source bdev>` | a clone's source on the destination's primary: the `bdev_nvme` controller of `<xfer nqn>` and its namespace bdev | `dnv-{c}-{cn}-c7-{sp}-{td}` and `<source ctrlr>n1` (`{sp}` and `{td}` the destination's) |
  | `<view i>` | member view i of a clone's source over N > 1 destination slices | `dnv-{c}-{cn}-cd-{sp}-{td}-{i}`; UUID `DnvUuid("dnv-view", c, sp, td, i)` |

- **Errors.** dnv's modules (mirror, concat, gate) and the fork's new RPCs answer a failed
  operation with the negative errno as the JSON-RPC error code (the mirror answers a malformed
  parameter with -32602); older stock lvol RPCs answer -32602 (invalid params) with the errno's
  text. An agent matches codes, not text. The one message an agent reads is the
  mirror's start refusal, which names the missing leg UUIDs.
- **Polling.** "Poll" means a bounded poll of a status call, never a fixed sleep; a poll that gets
  no answer fails.

## 1. Defaults and timers

The sizes are parameters with these defaults (decision rows 19, 138 and 140), and the timers
nest (lease plus gate hold stays below the host's 30 s IO timeout). With L the lease, D the leg
deadline and M the lease margin, the lab checks the timers before any process of a case starts
(`failover.check_timers`, by `timer_problems`; the case fails if one does not hold), in every
case that starts as the failover cases do (`failover.start_world`: every lab case but the twelve
of `flows.py` and `lab.stripe_no_space`, and every campaign scenario) and at every start of the
kit's dnv stack: D < L, M >= D, M >= 0.5 s, the gate's hold above 0 and at most 19 s, the
suspend deadlines of a release, of a slice's re-stack and of the failover cases' own suspends
from 1 ms to 20 s, L + hold and the gate's age cap below the host's IO timeout (the kernel
host's, read from sysfs; 30 s assumed without one), and two from the old primary's freeze bound
below (decision row 140): D + 0.1 s < 11 L / 16 (an idle leg is probed after a quarter lease,
and a hung probe ends by L/4 + L/16 + D + 0.1 s, the lease poll and the deadline poller
included, which must stay inside the lease) and M >= L/16 + 0.5 s (the margin covers the old
primary's lease poll on top of the 0.5 s floor). The same check wants, for each kind of fault,
the longest time one host command can stay at a target below the host's IO timeout
(`at_target_problems`).

| Value | Default | Where it is set |
|---|---|---|
| Lvol cluster | 1 MiB (1048576) | `bdev_lvol_create_lvstore {cluster_sz}` |
| Mirror region | 8 MiB (8388608), always larger than the cluster | `dnv_mirror_create {region_size}` |
| Concat alignment | 8 MiB, a multiple of the cluster and of the region | `dnv_concat_create {alignment}` |
| Block size | 4096 on every leg, so every volume | disk bdev; the mirror refuses other legs |
| Metadata size | member 0's size: metadata pages = ratio x (largest cluster count the slice may grow to) / 100, plus the masks, rounded up to whole regions; ratio 10 for the slice stores (`sizes.MD_RATIO`, the lab's `--md-ratio`; decision row 138), but the leg-operation cases' pool keeps 100 (`flows_m6.M6_RATIO`; [open_questions.md](../../open_questions.md) A2); a DN's own store keeps SPDK's default of 100. `total_md_pages` of a slice store of at most 4 data groups, at ratio 10 (at 100): 256 MiB groups 2,044 (2,044), 1 GiB 2,044 (6,140), 2 GiB 2,044 (10,236), 128 GiB 53,226 (528,332); the snapshots that leaves room for: R22 | `bdev_lvol_create_lvstore {md_size}` |
| Leg deadline | 2 s (`model.DEADLINE_MS`, the lab's `--deadline-ms`; decision row 140); the mirror module's fallback for a call that gives none is 3 s (`DNV_DEFAULT_DEADLINE_MS`); a pool keeps the deadline it was made with | `dnv_mirror_create/start {deadline_ms: 2000}` |
| Lease | 4 s (`model.LEASE_MS`, the lab's `--lease-ms`; decision row 140); the mirror module's fallback for a call that gives none is 10 s (`DNV_DEFAULT_LEASE_MS`); a pool keeps the lease it was made with (below) | `dnv_mirror_create/start {lease_ms: 4000}` |
| Lease margin | 3 s (decision row 140), at least the leg deadline and at least one lease poll (L/16) plus 0.5 s: the new primary opens one lease plus 3 s after its last fence confirmation, so a leg IO of the old primary that hangs instead of failing has met its deadline and the old primary has frozen; no wait when every mirror of the pool started clean under the term after a fence pass that confirmed every leg (the agent's step 13, R28; decision row 139; the timeline's `lease_skipped`, else `lease_waited`) | the CN agent (`cn.LEASE_MARGIN_S`) |
| Gate hold on error | 10 s (`model.HOLD_MS`, the lab's `--hold-ms`, and the gate's own default; decision row 27), at most 19 s (gate DESIGN 1 item 11; every held IO fails 20 s after it arrived, the gate's age cap); lease + hold below the host's 30 s IO timeout | `dnv_gate_create {hold_deadline_ms}` |
| Gate suspend deadline | none in the gate: every suspend gives one, 1 ms to 20 s (gate DESIGN 1 item 11); the lab's: 10 s for a snapshot's barrier (`snapshots.DEADLINE_MS`; the detach and the park's drain below), a release's 5 s (`cn.RELEASE_DEADLINE_MS`, R28), 20 s while a slice is re-stacked in place (`cn.RESTACK_DEADLINE_MS`) | `dnv_gate_suspend {deadline_ms}` |
| Stripe unit | 1 MiB, unit x slices <= 4 MiB | `dnv_stripe_create {unit}` |
| Legs per mirror | 3 in redundancy tests (1 to 3) | `dnv_mirror_create {legs}` |
| Leg controller | `ctrlr_loss_timeout_sec` 30, `reconnect_delay_sec` 1, `fast_io_fail_timeout_sec` 0, `bdev_retry_count` 0, `timeout_us` 0, `action_on_timeout` none | section 2; R4 |
| A clone's source controller | `ctrlr_loss_timeout_sec` -1 (kept through an outage), `reconnect_delay_sec` 1, `fast_io_fail_timeout_sec` 1; the CN's global options as for the legs | `clones.SRC_CTRLR_OPTS` of [lab/dnvlab/clones.py](../../lab/dnvlab/clones.py); R23 |
| Hydration | 4 clusters per `bdev_lvol_hydrate`, 0.05 s between two calls, 1 s after a refused or failed one (small, for the lane) | `clones.HYDRATE_BATCH`, `HYDRATE_PAUSE_S`, `HYDRATE_BACKOFF_S`; the lab's `--hydrate-batch`, `--hydrate-pause-s` |
| The gates' suspend around a detach | 10 s, action resume; a gate past it stops the detach before the next slice | `clones.DETACH_DEADLINE_MS`; R23 step 7 |
| A clone source's keep-alive probe | 10 s, SPDK's keep-alive timeout: a hydrate call with no answer and nothing of its range mapped meanwhile resets the CN's connections to the source | `clones.SRC_KATO_S` (the hydrator's call timeout); R23 step 5a |
| A park's drain | 10 s, the deadline of the suspend that waits for the gate's writes in flight after the mode `fail_all` | `cn.PARK_DRAIN_MS`; R31 |

Sizes that must agree: every concat member is a whole number of clusters and of regions; a mirror's
data size is a whole number of regions; a side is the mirror's data offset plus that data size
(the data offset is the end of the saved-map area, 8192 + 4096 x (5 x ceil(regions / 32256) + 1)
bytes, rounded up to 1 MiB: [mirror DESIGN](../../mirror/design/DESIGN.md) 3.1, 3.4); the store's
`md_size` equals member 0's size.

**The old primary's freeze bound** (from the mirror's code, the lease poll of
`mirror/module/dnv_mirror_core.c`). A deposed primary's lease flag is set no later than
T + L + P + J: T the time it processed its last successful leg completion (no later than the
last fence confirmation), P the lease poll's period, max(L/16, 10 ms), and J that poller's
lateness, which the code does not bound; the leg deadline does not add to it. Until then it can
still answer a host command that needs no leg IO (a read of a thin volume's unallocated cluster
returns zeros from memory), the hazard the new primary's lease wait guards against (R28). The
margin covers P and J, and the wait tolerates a stall of the old primary of up to M - P:

| L / D / M | Old primary's flag set by | New primary opens | Stall tolerated | 11 L / 16 - 0.1 s against D |
|---|---|---|---|---|
| 10 / 3 / 3 s (the mirror module's fallback lease and deadline) | T + 10.625 s | T + 13 s | 2.375 s | 6.775 against 3 s |
| 4 / 2 / 3 s (the lab's defaults) | T + 4.25 s | T + 7 s | 2.75 s | 2.65 against 2 s |

Two limits hold with either set of values, and the timer values do not create them; they are
recorded with these bounds, not fixed (decision row 141;
[open_questions.md](../../open_questions.md) B12;
[mirror/docs/DESIGN_ISSUES.md](../../mirror/docs/DESIGN_ISSUES.md) issue 21): IO already below
the gate when the flag flips is not checked again, and a whole-process stall of the old primary
that ends later than M - P after the last confirmation, with successes waiting in its sockets,
lets the two primaries overlap.

**A pool's lease is fixed when the pool is created** (a requirement of the product's agent,
not built: decision row 141; [open_questions.md](../../open_questions.md) C10). The new primary
waits by the pool record's lease (the agent's step 13: the last confirmation plus the record's
`lease_ms` plus the margin), while a running stack keeps the lease it was started with. If a
live pool's lease were ever lowered, the first term after the change must wait the larger value.
The lab never changes a pool's lease (the record has no call for it).

## 2. Process start, per node role

One `dnv_tgt` per node, started with `--wait-for-rpc`. A node never runs both roles in one
process (zero-on-allocate is one switch per process).

In the order the lab sends them (`world.World.start`,
[lab/dnvlab/world.py](../../lab/dnvlab/world.py)):

| # | CN | DN |
|---|---|---|
| 1 | `bdev_set_options {bdev_auto_examine: false}` | the same |
| 2 | `iobuf_set_options {large_pool_count, small_pool_count}` only when a case sizes the pools for the gates' queue limits (gate DESIGN 5.7; the lab's `--cn-iobuf-large`, `--cn-iobuf-small`); SPDK's pools otherwise. `nvmf_set_crdt {crdt1}` only with the lab's `--cn-crdt` | - |
| 3 | `nvmf_set_config {dup_host_policy: "restrict_per_listener"}`, as on a DN, in every case (decision row 108; its reason: section 5; the lab's `--cn-dup-host allow` keeps SPDK's default, `allow`, for an evidence run) | `nvmf_set_config {dup_host_policy: "restrict_per_listener"}` |
| 4 | `framework_start_init`, `framework_wait_init` | the same |
| 5 | `bdev_lvol_set_options {zero_on_allocate: true}` (false only with `--cn-no-zero-on-allocate`, a measuring configuration of the perf kit) | `bdev_lvol_set_options {zero_on_allocate: false}` (the default, sent so that the role is explicit) |
| 6 | `bdev_nvme_set_options {timeout_us: 0, action_on_timeout: "none", bdev_retry_count: 0}` | - |
| 7 | `nvmf_create_transport {trtype: "TCP"}` | the same |

With the lab's `--addrs` (a loopback address per process), every process, the host process too,
also sends `sock_impl_set_options {impl_name: "posix", enable_zerocopy_send_server: false,
enable_zerocopy_send_client: false}` at step 2: socket zero copy off, which SPDK does by itself
only for an address assigned to a loopback interface.

The lab's host process (the SPDK host that carries the journaled loads) sends 1, 4 and
`bdev_nvme_set_options {bdev_retry_count: 3, nvme_error_stat: true}`: `bdev_nvme` retries a path
error on another path only with a retry count, and counts every error completion by its status
(`bdev_get_iostat` `nvme_error`; the failover cases read the ANA Inaccessible round trips of a
deposed primary there).

- **Confirm:** `framework_get_config {name: "bdev"}` holds `method` `bdev_set_options` with
  `params.bdev_auto_examine` false, `method` `bdev_lvol_set_options` with `params.zero_on_allocate`
  true on a CN and false on a DN, and on a CN `method` `bdev_nvme_set_options` with the three values
  of step 6; on a DN, `framework_get_config {name: "nvmf"}` holds `method` `nvmf_set_config` with
  `params.dup_host_policy` `restrict_per_listener` (on a CN too: `failover.start_world` reads it
  back in every case that starts as the failover cases do); `nvmf_get_transports` lists `trtype`
  TCP (`cn.start_problems`, `dn.startup_problems`, at every start of a case).
- **On failure:** steps 1 to 3 exist only before `framework_start_init` (`SPDK_RPC_STARTUP`);
  steps 5 and 6 are also allowed after it, but `bdev_lvol_set_options` refuses a change with -EBUSY
  once a store exists and `bdev_nvme_set_options` refuses with -EPERM once a controller exists:
  restart the process. The node's files (its terms and desired state, one file per object,
  `lab/dnvlab/node.py`) survive the restart; the first converge rebuilds from them (R36).

**A requirement of a product build** (recorded only, no code here: decision rows 108 and 132;
[open_questions.md](../../open_questions.md) C11): the product's `dnv_tgt` links an explicit list
of SPDK's bdev modules, so that SPDK's raid module stays out (row 4: no stock raid1). The
prototype's `dnv_tgt` keeps every SPDK bdev module, which `spdk_bdev.pc` pulls in (row 132): the
perf case `stock_forklvol` runs stock raid1 inside it, and the perf raw stack, the unclean-load
tool and the blk4k lane suite use `bdev_split`. A DN's drive has its own requirement (R1).

## 3. Index

| R | `main` feature | SPDK | State |
|---|---|---|---|
| R1 | DN disk format, sides as dm-linear over extents | DN lvol store; a side is a thick lvol | exists |
| R2 | Zeroing a new side before export | zero-on-allocate; store zeroes its metadata; mirror wipes its superblocks | exists |
| R3 | Per-CN side export, dm-error fence | one subsystem per leg; fence = stored term + host removal | exists |
| R4 | CN reaches legs (kernel NVMe host) | `bdev_nvme` with fixed settings | exists |
| R5 | Leg health probe (health block) | the mirror's leg deadline, lease probe and status | exists |
| R6 | Redundancy (md RAID1, 2 legs, bitmap) | `dnv_mirror`, 1 to 3 legs | exists |
| R7 | Resync after a crash, re-add of a returning leg | mirror resync; `dnv_mirror_readd_leg` | exists |
| R8 | Repair (replace a failed leg) | `dnv_mirror_replace_leg`, or add then remove | exists |
| R9 | Forced start | `dnv_mirror_start {force: true}` | exists |
| R10 | md check (scrub) | `dnv_mirror_scrub` | exists |
| R11 | Concat of groups under a thin pool | `dnv_concat` | exists |
| R12 | Thin pool per slice, metadata and data on separate devices | lvol store with `md_size` on the concat | exists |
| R13 | Thin volumes; unwritten space reads zeros | thin lvols; zero-on-allocate | exists |
| R14 | Striping across slices (dm-striped) | `dnv_stripe` | exists |
| R15 | ns-dev: a live-reloadable device under each namespace | `dnv_gate` | exists |
| R16 | Host export: NQN, namespace identity, cntlid ranges, ACL, ANA | SPDK NVMe-oF target | exists |
| R17 | Host cut (nvmet debugfs) | `nvmf_subsystem_remove_host` | exists |
| R18 | Create and delete a volume | per slice a thin lvol; stripe; gate; namespace | exists |
| R19 | Pool growth: append a data group; auto-grow on a mark | new mirror, concat append, store grow | exists |
| R20 | Pool growth: append a meta group | not built | - |
| R21 | Pool full | Capacity Exceeded to the host | exists |
| R22 | Snapshot (all slices, origin suspended, torn flag) | gate suspend; per slice snapshot + clone | exists |
| R23 | Clone: pull from an NVMe-oF namespace | esnap clone; hydrate; detach | exists |
| R24 | Transfer: export a volume to another pool | second subsystem through a fail-writes gate | exists |
| R25 | Cross-pool live migration | R23 + R24, same NQN and identity | exists |
| R26 | Leg migration between DNs | `dnv_mirror_replace_leg` through the CN | exists |
| R27 | Bitmap reads (`GetThinDeviceBm`, `GetLegBm`) | store used clusters; lvol allocated clusters | exists |
| R28 | Failover: demote, fence round, promote; fence watch; term | term, lease, freeze; DN fence; abandon unload; gate; ANA | exists |
| R29 | Standby: connected legs, parked namespaces | gates with no base; legs at takeover | exists |
| R30 | `thin_check` on a pool that needs it | strict dirty load; `force_recover` | exists |
| R31 | Park a namespace | ANA inaccessible + gate fail-all | exists |
| R32 | Read-only level (dm-flakey) | gate fail-writes | exists |
| R33 | Level ladder | ordered teardown by RPC | exists |
| R34 | Discard and Write Zeroes from the host | passed down as commands; unmap frees whole clusters | exists |
| R35 | Status read from the kernel | a status RPC per module | exists |
| R36 | Idempotent converge and sweep by deterministic names | the lab's converge and sweep | exists |

The State column says whether the RPCs a row uses are in the tree (`exists`), not whether its
cases pass; R20 is not built (the difference (4)).

---

## R1. DN disk format, sides as dm-linear over extents

- **main:** dnv's own disk format (header, two volume-table slots, clone-metadata area, extent
  area); a side is a dm-linear over extent runs; the on-disk table is authoritative. 512-byte disks.
- **SPDK:** one lvol store per DN disk (fork, stock behaviour); a side is a thick lvol. The store's
  metadata is the on-disk table: a restarted DN finds its sides by loading the store. Disks have
  4096-byte blocks.
- **RPCs:**
  1. DN: `bdev_aio_create {name: <disk>, filename, block_size: 4096, fallocate: true}` on the lane
     (native Write Zeroes and Unmap on the image file; `bdev_nvme_attach_controller` over PCIe on
     real drives).
  2. DN: `bdev_lvol_load_lvstore {bdev_name: <disk>}` first. A disk the control plane says is new
     (`formatted` false) whose load fails (no store: -EILSEQ; a transient -EEXIST, -EBUSY, -ENOMEM,
     -EPERM or -ENODEV is retried at the next pass instead) gets `bdev_lvol_create_lvstore
     {bdev_name: <disk>, lvs_name: <dn_lvs>, cluster_sz: 1048576, clear_method: "none"}` and is
     reported formatted; a store of another name is never formatted over.
  3. DN, per side: `bdev_lvol_create {lvs_name: <dn_lvs>, lvol_name: <side>, size_in_mib:
     (data offset + data size) / 1 MiB, thin_provision: false, clear_method: "none"}`.
  4. DN, side delete (after its export is gone, R3): `bdev_lvol_delete {name: <dn_lvs>/<side>}`.
- **Confirm:** `bdev_get_bdevs {name: <disk>}`: `block_size` 4096. Load: `name`, `lvols_found` =
  `lvols_opened`. `bdev_lvol_get_lvstores {lvs_name: <dn_lvs>}`: `cluster_size`, `free_clusters`,
  `total_data_clusters` (free = total minus the sides' clusters). `bdev_lvol_get_lvols {lvs_name:
  <dn_lvs>}`: per side `name`, `uuid`, `is_thin_provisioned` false, `num_allocated_clusters` = side
  size / `cluster_size`.
- **On failure:** a disk with another block size is refused before anything is written. A disk
  said to be formatted whose load fails is an error, and nothing is exported. A side lvol already
  listed under the side's name (a create whose answer was lost) is adopted when it is thick and of
  the side's size, else it is an error and left alone; no space: report the DN full and place the
  side elsewhere.
- **The drive of a product's DN** (a requirement of the DN agent, recorded only:
  [DECISIONS.md](../DECISIONS.md) row 99; [open_questions.md](../../open_questions.md) C11):
  SPDK's userspace NVMe driver on a whole drive (step 1 over PCIe), which the agent takes only
  after an acceptance check: a 4096-byte LBA format, or the adapter `dnv_blk4k` over the drive's
  512-byte blocks with a stated promise that a 4 KiB write is atomic (on AWS the promise rests on
  AWS's torn write prevention, row 52); no volatile write cache (row 2); and native Write Zeroes,
  strongly preferred: the AWS drives lack it, and their first writes measured up to ten times
  slower with zero-on-allocate on than off ([MEASURED_VALUES.md](../MEASURED_VALUES.md) 3.3,
  `dnv_zoa_off` against `dnv_base`). The lab's DN checks the block size only (above).
- **State:** exists.
- **Lab:** `dn.DnAgent.converge` (disk, store, sides; [lab/dnvlab/dn.py](../../lab/dnvlab/dn.py)) in
  every case; `flows.model_problems` checks the thick sides of the right size and the store's
  `free_clusters` = total minus the sides in `flows.pool_create_delete` (`lab.pool_create_delete`),
  whose delete gives every cluster back. `flows.dn_role` (`lab.dn_role`): a disk of 512-byte
  blocks (said so by the SyncupDn, or an AIO bdev made by hand) gets one error row naming disk,
  file and size, and no bdev or store is made (the file's first bytes unchanged); with the
  primary's process down, a DN killed and started again with its node files, then with them lost
  (converging only once the syncups come again), gets the same side lvols (same UUIDs) back from
  its store, nothing made again. Parity: P-01, P-02.
- **Difference:** (3), the other way round: 4096-byte blocks only.

## R2. Zeroing a new side before export

- **main:** the DN zeroes the first `zero_bytes` of a new side with `blkdiscard --zeroout` (a meta
  side whole, a data side over its meta region and first data block), records the progress on
  disk, and only then is the side `provisioned` and exported. dm-thin's whole-block writes cover the
  rest.
- **SPDK:** nothing on the DN is zeroed. On the CN, zero-on-allocate zeroes each new cluster of a
  thin lvol with one Write Zeroes before its mapping exists; the store zeroes its metadata region
  when it is created; the mirror zeroes both superblock slots of every leg it creates or adds with
  `wipe`, so a stale superblock left in a reused DN cluster is never adopted.
- **RPCs:**
  1. CN, at start: `bdev_lvol_set_options {zero_on_allocate: true}` (section 2).
  2. CN, new mirror: `dnv_mirror_create {..., wipe: true}` (R6). New leg: `dnv_mirror_add_leg
     {name, bdev, wipe: true}` (R8).
  3. CN, new store: `bdev_lvol_create_lvstore` (R12) writes zeros over its metadata region.
- **Confirm:** `framework_get_config {name: "bdev"}`: `bdev_lvol_set_options` `params.zero_on_allocate`
  true. The mirror's answer: `generation`, `term` and every given leg in `legs[].state` `healthy`.
- **On failure:** `bdev_lvol_set_options` refused with -EBUSY: the process started in the wrong
  order; restart it. A create without `wipe` over a leg with a valid superblock is refused: the lab
  always passes `wipe` for a new leg.
- **State:** exists.
- **Lab:** `flows.pool_create_delete` (`lab.pool_create_delete`): the first blocks of every side,
  and the last ones of each data side, hold the DN's pattern before the side is provisioned; after
  the create each leg's superblock slots hold only the new array's superblock (or zeros) at the
  pool's term, and the data sides' last blocks, never allocated, still hold the pattern (the
  positive control). `flows.host_io` (`lab.host_io`): zero-on-allocate over
  prefilled clusters, read raw on every leg (P-29). Over the pattern, every side's head holds a
  valid superblock of another array at a higher term (`flows.plant_stale_superblocks`: a
  `dnv_mirror` made with `wipe` over the side alone on its DN and stopped in order, so both slots
  hold it) before the create, which must replace it. `bsinspect.py` of the metadata region after
  the create: **not run** ([open_questions.md](../../open_questions.md) C8). Parity: P-03, P-29.
- **Difference:** (10).

## R3. Per-CN side export, dm-error fence

- **main:** per leg and per CN of the pool, an nvmet subsystem over a per-CN dm-linear that points
  at the side (the primary's CN) or at a dm-error (a standby's); the NQN names the leg. The fence
  reloads the old primary's dm-linear onto its dm-error, and the new primary's path opens only once
  every other one is proven fenced.
- **SPDK:** one subsystem per leg (not per CN), one namespace, `allow_any_host` off, the allowed
  list holding only the current term's primary host. The fence is the term stored on the DN plus
  host removal: `nvmf_subsystem_remove_host` answers only when no controller of that host is left,
  and a queue pair with IO outstanding ends only after its IO (guarantee G1 of
  [CONTRACTS](../../mirror/design/CONTRACTS.md) section 3). `restrict_per_listener` refuses a
  reconnect while the old controller still drains (G2).
- **RPCs, export of a leg (DN):**
  1. `nvmf_create_subsystem {nqn: <leg_nqn>, serial_number: <leg id, 16 hex digits>, model_number:
     "dnv", allow_any_host: false, min_cntlid: 10000, max_cntlid: 14999, max_namespaces: 1}`.
  2. `nvmf_subsystem_add_ns {nqn: <leg_nqn>, namespace: {bdev_name: <dn_lvs>/<side>, nsid: 1, uuid,
     nguid}}`.
  3. `nvmf_subsystem_add_listener {nqn: <leg_nqn>, listen_address: <listen>}`.
  4. `nvmf_subsystem_add_host {nqn: <leg_nqn>, host: <cn_host>}`.
- **RPCs, fence for term t (DN, per leg):**
  1. Write t and the new host to the node's fence file and sync it, before anything else.
  2. `nvmf_subsystem_add_host {nqn: <leg_nqn>, host: <cn_host>}`.
  3. `nvmf_subsystem_remove_host {nqn: <leg_nqn>, host: <old_host>, timeout_ms}`.
  4. Confirm to the new primary only when the old host has no controller left.

  This is CONTRACTS 3 item 3's order. The lab's fence (`dn.DnAgent.fence`,
  [lab/dnvlab/dn.py](../../lab/dnvlab/dn.py)) writes the record `{term, host, confirmed: false}`
  first, removes every host (the new one too when the same cntlr comes back under a higher term:
  its host NQN is one per cntlr, the same in every term), waits until no controller of another
  host, nor an earlier one of this host, is left, and only then adds the new host per leg and
  confirms; both orders are safe, because the new primary attaches only after the confirmation. A
  fence with the stored term and another host is refused. The DN of a new pool (or a restarted
  DN whose node files were lost), holding no record, listing no other host and with no controller
  on the pool's leg subsystems, takes the term and host from its syncups at its first converge;
  with a controller there, even of the same host NQN (one per cntlr, the same in every term), it
  deposes the pool and the cntlr's own fence waits for every controller listed then.
- **Confirm:** `nvmf_get_subsystems {nqn: <leg_nqn>}`: `allow_any_host` false, `hosts[].nqn` =
  [`<cn_host>`], `namespaces[].nsid` 1, `namespaces[].bdev_name`, `uuid`, `nguid`, `serial_number`,
  `model_number`, `min_cntlid`, `max_cntlid`. Fence: `nvmf_subsystem_remove_host` answers true, and
  `nvmf_subsystem_get_controllers {nqn: <leg_nqn>}` lists no entry whose `hostnqn` is `<old_host>`.
- **On failure:** `remove_host` timed out (SPDK answers -32603 "Timeout reached during host
  removal", not -ETIMEDOUT): keep polling `nvmf_subsystem_get_controllers` and do not confirm
  until the old host is gone; a host already off the list answers -32603 "Internal error". After
  a DN restart the converge admits only the stored term's host; a request with a lower term than
  the stored one is refused.
- **State:** exists.
- **Lab:** `flows.pool_create_delete` (`lab.pool_create_delete`): each export's identity, one
  namespace, `allow_any_host` false, only the primary cntlr's host (`flows.model_problems`;
  `status.pool_sound` at the end of every case), a connect with another host NQN refused from the
  host process and from the kernel host. `lab.data_bitmap` restarts the primary's process and fences
  for its next term (the self-fence). The fence under writes and across a DN restart (sections
  6.16 and 6.15): `flows_m5.deposed_primary` (`lab.deposed_primary`) part (a) fences
  DN by DN while the old primary writes and reads each DN's side counters (`bdev_get_iostat`) and
  head bytes from its confirmation to the new primary's first attach (`inspect.side_iostat`,
  `inspect.leg_hashes`), and part (b) deposes a primary whose legs still admit it (frozen, its
  listener kept optimized for 2.5 s under the hosts' IO, which it refuses; the counters and the
  leg bytes, the store's next free clusters among them, flat to its last detach). SPDK 26.09's
  `bdev_get_iostat` counts reads, writes, unmaps and copies, not Write Zeroes
  (`lib/bdev/bdev.c` `bdev_io_update_io_stat`), so a Write Zeroes (the store's
  `zero_on_allocate`) shows only in the hashed bytes, and not at all over a range that already
  reads zeros;
  `flows_m5.takeover` (`lab.takeover`) part (b) restarts a DN inside the worker's fence: from its
  files alone it admits only the new host and refuses the old one. Every promotion checks that
  each leg's attach came after its DN's confirmation (`failover.attach_problems`). The
  consistency campaign (6.43): `campaign.primary_stop` stops the primary (SIGSTOP), promotes the
  standby and lets the old one run again; its own leg write counters do not move from the leg
  deadline and 0.5 s after the SIGCONT to its teardown's first leg detach. Parity: P-04, P-05,
  P-06.
- **Difference:** (8).

## R4. CN reaches legs (kernel NVMe host)

- **main:** `nvme connect` to each side with the CN's host NQN and a host id derived from it, a fast
  IO fail timeout; a leg device (dm-linear) over the leg's multipath namespace.
- **SPDK:** one `bdev_nvme` controller per leg, with the settings of CONTRACTS section 4; its
  namespace bdev `<leg>n1` is the mirror's leg. The host id cannot be set per controller (one
  random id per process).
- **RPCs:**
  1. CN, at start: `bdev_nvme_set_options {timeout_us: 0, action_on_timeout: "none",
     bdev_retry_count: 0}` (section 2).
  2. CN, per leg, after its fence is confirmed: `bdev_nvme_attach_controller {name: <leg>, trtype:
     "TCP", adrfam: "IPv4", traddr, trsvcid, subnqn: <leg_nqn>, hostnqn: <cn_host>,
     ctrlr_loss_timeout_sec: 30, reconnect_delay_sec: 1, fast_io_fail_timeout_sec: 0}`, with
     `hostaddr: <cn addr>` when the nodes have addresses of their own (the lab's `--addrs`).
  3. CN, to drop a leg: `bdev_nvme_detach_controller {name: <leg>}`.
- **Confirm:** the attach answers the bdev names (`<leg>n1`). `bdev_nvme_get_controllers {name:
  <leg>}`: `ctrlrs[].state` `enabled`, `ctrlrs[].trid.subnqn`, `trid.traddr`, `trid.trsvcid`,
  `ctrlrs[].host.nqn` = `<cn_host>`, `ctrlrs[].cntlid`. `bdev_get_bdevs {name: <leg>n1}`:
  `block_size` 4096, `num_blocks`.
- **On failure:** a refused connect (fence not yet confirmed, or the old controller still
  draining): retry after the confirmation. A controller lost for `ctrlr_loss_timeout_sec` removes
  its bdev, and the mirror fails the leg (`legs[].failure.reason` `remove_event`); the next converge
  attaches it again and re-adds it (R7).
- **State:** exists.
- **Lab:** `cn.CnAgent` step 6 ([lab/dnvlab/cn.py](../../lab/dnvlab/cn.py)) in every case;
  `flows.model_problems` checks each leg controller's `trid.subnqn`, address and `host.nqn`
  (`lab.pool_create_delete`), and `cn.start_problems` the process-wide settings at every CN start. A
  leg whose export goes away and comes back: `flows_m6.md_leg_fail_readd` part b
  (`lab.md_leg_fail_readd`, 6.22): the leg's listener removed for 40 s, its controller gone past
  `ctrlr_loss_timeout_sec` and the slot closed with its missed map, then the controller attached
  again by the next converge and the leg caught up (R7). Parity: P-07, P-08.

## R5. Leg health probe (health block)

- **main:** the primary writes and reads back a health block at the end of each leg's meta region
  through the leg device; a standby reports transport liveness; the agent fails an md member early
  once its probe failed twice.
- **SPDK:** the mirror's per-leg IO deadline (a stuck leg IO is ended by a reset and the leg is
  failed), its lease probe (a superblock read when a healthy leg had no IO for a quarter of the
  lease), and its per-leg status. A slow leg below the deadline stays healthy.
- **RPCs:**
  1. CN: the deadline and lease are given at `dnv_mirror_create` / `dnv_mirror_start` (`deadline_ms:
     2000`, `lease_ms: 4000`, section 1); `dnv_mirror_set_options {name, deadline_ms}` changes the
     deadline.
  2. CN: poll `dnv_mirror_get {name}`.
  3. CN, the agent's reaction (`legs.py`): a leg `out` whose controller
     (`bdev_nvme_get_controllers {name: <leg>}`) lists `ctrlrs[].state` `enabled`:
     `dnv_mirror_readd_leg {name, bdev: <leg>n1}` (R7); not enabled: wait (a pending row).
- **Confirm:** per leg `legs[].state` (`healthy`, `failing`, `out`, `filling`, `removed`, `empty`),
  `legs[].failure.reason` (`deadline`, `probe`, `write_error`, `read_error`, `remove_event`, ...),
  `legs[].failure.nvme_sct`, `nvme_sc`, `time`, `legs[].ms_since_contact`, `legs[].errors`,
  `legs[].resets`; `lease.held`, `lease.serving` (R7), `lease.legs[].ms_since_contact`;
  `deadline_ms`. The values the leg-operation cases expect: `deadline` for a stuck leg (and
  `resets` one more), `probe` or `deadline` for an idle cut, `write_error` with 0/0x06 for an
  error on the DN (an error bdev's failure), `read_error` for a failed read.
- **On failure:** a leg `out`: the agent checks its path (`bdev_nvme_get_controllers`) and re-adds it
  (R7) or repairs it (R8). `lease.held` false: the node is deposed (R28).
- **State:** exists.
- **Lab:** the CN agent's leg step (`legs.step`, step 7b of `cn.CnAgent`); the case
  `flows_m6.leg_deadline` (`lab.leg_deadline`): a slow leg (1 s writes under a delay bdev) stays,
  the host's longest write between 1 s and the leg deadline; a stuck one (5 s) goes `deadline`
  within D + 1.5 s, the longest host write at most 8 s; every leg cut for 1 s fails none (a pause
  below the deadline); an idle cut leg goes out within L/4 + D + 3 s (its lease probe's read meets
  the leg deadline, so the reason is `deadline`; the case accepts `probe` too) and the survivors'
  newest superblock marks it out; a silent DN under the kernel host's synced writes (no failed
  write, the longest at most 8 s). The bounds follow the pool's timers
  (`legflows.deadline_out_s`, `idle_out_s`): 3.5 s and 6 s at the defaults of section 1. The
  consistency campaign (6.43), under steady writes:
  `campaign.dn_kill` (a DN killed, back after the leg deadline and 2 s, its legs re-added) and
  `campaign.dn_cut` (every packet between the primary and each DN dropped for one lease and 5 s:
  every mirror of the cut primary loses its lease, the standby is promoted). Parity: P-12, P-13,
  P-14, P-15 (the short cut).
- **Difference:** (7).

## R6. Redundancy (md RAID1, 2 legs, bitmap)

- **main:** md RAID1 over two leg devices with an internal write-intent bitmap; created only over
  legs with no superblock, assembled otherwise; a lone stale leg is refused; a one-leg group is a
  dm-linear.
- **SPDK:** `dnv_mirror`, 1 to 3 legs, region 8 MiB: a write is acknowledged when every healthy leg
  has it; per-leg missed maps in memory, saved at an orderly stop; md's start rule.
- **RPCs:**
  1. CN, new mirror: `dnv_mirror_create {name: <dN>, legs: [<leg>n1, ...], region_size: 8388608,
     term: <t>, lease_group: <pool>, uuid: <array UUID>, size: <data size>, wipe: true, lease_ms:
     4000, deadline_ms: 2000}`; the agent records the mirror as made and reports it before it
     builds on it.
  2. CN, existing mirror: `dnv_mirror_start` (R7, R28).
- **Confirm:** the create answers the status object: `state` `running`, `uuid`, `term` = t,
  `region_size`, `region_count`, `block_size` 4096, `size`, `data_offset`, every `legs[].state`
  `healthy`, `lease.group` = `<pool>`, `lease.term` = t, `lease.held` true, `lease.serving` true,
  `clean_start` false (a created mirror is never a clean start: R7), `resync.active` false.
- **On failure:** -EINVAL (`region_size` not a multiple of 4096, `size` not whole regions); a leg
  refused (block size, a foreign superblock without `wipe`): nothing is registered, fix and retry.
  A create in a lease group and term whose lease is lost is refused: a new term is needed.
- **State:** exists.
- **Lab:** `cn.CnAgent` step 7 in every case; `flows.model_problems` checks each mirror's `uuid`,
  `state`, `term`, `region_size`, `size`, `data_offset`, legs (the group's member legs),
  `lease.group`, `lease.term`, `lease.lease_ms` and `deadline_ms` (`lab.pool_create_delete`);
  `lab.data_bitmap` has the agent add a leg and compares every leg byte-exact over the copied
  regions and the used clusters. The start rule on the full stack in
  `flows_m6.forced_start_case` (`lab.md_forced_start`, `lab.data_forced_start`, part a:
  after an orderly stop a start from one leg is refused -EAGAIN naming the other's UUID, both start
  clean; with B out and its map saved, B alone is refused naming A, both start clean and B catches
  up from its saved map); foreign bytes in a volume and an unclean restart with a DN down in
  `flows_m6.data_leg_fail_readd` (`lab.data_leg_fail_readd`, parts c and d: the mirrors start from
  their real superblocks, the store loads, the host reads its bytes back, the kernel lists no leg
  subsystem). The consistency campaign (6.43): `campaign.md_error` fails one metadata write on
  every metadata leg at once, which the mirror fails upward (the metadata mirror's `failed_up`),
  and `campaign.leg_error` fails every write of one leg, which the mirror hides (no host IO
  fails); every scenario ends with a raw compare of every group's legs and superblocks. Parity:
  P-09, P-17.
- **Difference:** (13).

## R7. Resync after a crash, re-add of a returning leg

- **main:** md resyncs after a crash by its bitmap; a member that comes back is removed and added
  again, which mdadm turns into a re-add that copies only the regions the bitmap marks.
- **SPDK:** an unclean start resyncs by compare, with equalize-before-read; a clean start uses the
  saved maps. `dnv_mirror_readd_leg` takes a returning leg back: a catch-up from its missed map, or a
  compare over the data bitmap when its history is unknown.
- **RPCs:**
  1. CN, start: `dnv_mirror_start {name: <dN>, legs: [the fenced legs], term: <t>, lease_group:
     <pool>, lease_ms: 4000, deadline_ms: 2000}`; a start refused for a leg that is joining or
     leaving ("start refused: <verdict>: leg <bdev>", -EIO, -ENOENT, -EINVAL) is tried again
     without it.
  2. CN, after the store is up: the data bitmap with token 0, to narrow the resync (R27).
  3. CN, a leg back: after a lost controller `bdev_nvme_attach_controller` (R4) first; then, for a
     leg `out` whose controller is `enabled`, `dnv_mirror_readd_leg {name: <dN>, bdev: <leg>n1}`
     (an attached leg takes the short path with no superblock probe; a closed one is probed).
  4. CN, if the status asks for a data bitmap: answer it with its token (R27).
  5. CN, a re-add refused -ESTALE (another lineage wrote the leg) or for a leg the mirror cannot
     take back (-EINVAL "no usable superblock", -ENOTSUP, -EPERM, -ENOENT):
     `dnv_mirror_remove_leg {name, leg: <slot uuid>}`, then `dnv_mirror_add_leg {name, bdev:
     <leg>n1, wipe: true}`; the agent's row says "another lineage", and its timeline has
     `lineage_wiped` (CONTRACTS 5 item 8). -EINVAL "another array" or another geometry: an error
     row, nothing written. Before that remove, for -ESTALE, the agent reads the leg's
     superblock (the lineage rule, decision row 90); a forced-start record holds the leg (a
     pending row naming the record's term and generation, the event `lineage_held`, nothing
     written) until a person confirms the wipe of that leg with that record for the pool's term
     (`Record.confirm_lineage_wipe`, used once: the report `lineage_wiped`), and a superblock it
     cannot read holds it too. A leg whose superblock has no such record, and a refusal other
     than -ESTALE, are taken back at once. The rule, its scope and its limits: section 5, the
     lineage rule's working choices 1 to 4; [open_questions.md](../../open_questions.md) A12 (its
     scope) and B15 (the hold is only a pending row).
- **Confirm:** start: `state` `running`, `no_orderly`, `resync.active`, `resync.source_slot`,
  `resync.unverified`, `resync.total`, `resync.position` (a clean start: `resync.active` false).
  `clean_start` (decision row 139): true only for an instance whose `dnv_mirror_start` decided
  clean (the newest superblock carries the orderly stop and every healthy leg's own superblock has
  its key: mirror DESIGN 7.2 step 5), false after an unclean or a forced start and after a create;
  kept for the instance's life, so that `dnv_mirror_get` answers it as the start did (R28's step
  13 reads it). `lease.held`: the lease is not lost. `lease.serving` (row 139): the node's lease
  flag for the group and term reads 0, a mirror of the pool runs on this node; false before the
  first one runs and after the last one stops, freezes or is deleted (the flag then reads "not
  serving", R15), and once the lease is lost.
  Re-add: the leg's `legs[].state` `filling` with `fill.mode` (`catchup` or `compare`),
  `fill.done`, `fill.total`, `missed_regions` (a number, or `unknown` after an unclean start);
  done when it is `healthy` and `fill` is null. `counters.copied_regions` (a catch-up's regions),
  `counters.compared_regions` (a compare's), `counters.equalized_regions`;
  `data_bitmap.token`, `wanted`, `given`.
- **On failure:** start refused -EAGAIN, the message naming the missing leg UUIDs: wait for them, or
  a forced start with a person (R9). Re-add -EBUSY: next pass. A leg that becomes unreachable during
  the fill goes back to `out` and keeps its map: retry later.
- **State:** exists.
- **Lab:** the agent's leg step (`legs.step`, step 7b; the start's retry `legs.start`, 7a) on every
  converge; the leg-operation cases `flows_m6.md_leg_fail_readd`
  (`lab.md_leg_fail_readd`: a write error, catch-up from the missed map; the export's listener
  gone past `ctrlr_loss_timeout_sec`, the controller deleted and the slot closed, then re-attached
  and caught up by the probe path; held across an unclean restart, a compare of every region) and
  `flows_m6.data_leg_fail_readd` (`lab.data_leg_fail_readd`: a DN killed and back within 5 s, both
  its legs caught up; a write error; compare re-adds over the data bitmap after an unclean restart
  with the DN down), and every other leg-operation case's re-adds; each fill checked by
  `oracle.fill_problems` (a catch-up copies the regions its slot showed missed right before the
  re-add, at most one more, and exactly its fill's total; the returning side's DN-side bytes less
  the regions copied within 2 MiB of a survivor's bytes from the fill's start, read around the
  agent's RPC). P-26's -ESTALE: `lab.md_forced_start` and `lab.data_forced_start` (part c: the leg
  is held with a pending row and the event `lineage_held` until the case confirms the record the
  event names, then taken back, the confirmation used up). `lab.status` fails a leg and re-adds it
  with its missed map. The consistency campaign (6.43): the re-adds after `campaign.dn_kill` and
  `campaign.leg_error` (an error bdev under a metadata leg, then under a data leg), and the
  unclean starts after `campaign.all_kill` (every CN and DN killed at once). Parity: P-08, P-11,
  P-26.

## R8. Repair (replace a failed leg)

- **main:** a repair adds a new leg on another DN to the running array; md copies onto it; the
  finish puts it in the bad leg's place and keeps the bad leg as a retired leg.
- **SPDK:** `dnv_mirror_replace_leg` (an add, then a remove, as two superblock writes), or
  `dnv_mirror_add_leg` then `dnv_mirror_remove_leg`. The copy skips regions the data bitmap marks
  empty. No retired leg is kept.
- **RPCs:**
  1. DN (another DN, holding no leg of the mirror): a side and its export (R1, R3), fenced for t.
  2. CN: `bdev_nvme_attach_controller` for the new leg (R4).
  3. CN, by the mirror's leg count (the worker sets the record: the new leg joining, the old one
     leaving or replaced; the agent issues):
     - below 3 legs: `dnv_mirror_add_leg {name: <dN>, bdev: <new leg>n1, wipe: true}`, answer the
       bitmap (R27), the new leg `healthy`, then `dnv_mirror_remove_leg {name, leg: <old leg>}`
       ("add, then remove");
     - at 3 legs with a dead leg: `dnv_mirror_remove_leg {name, leg: <dead leg uuid>}` first (an add
       first is -ENOSPC "already has 3 legs (use replace)"; the dead leg's own "removed" copy is not
       written when its DN is down, which the mirror allows), then the add;
     - or `dnv_mirror_replace_leg {name, old: <leg uuid or bdev>, new: <new leg>n1, deadline_s:
       600, wipe: true}`.
  4. CN: when `data_bitmap.wanted`, answer with its token (R27).
  5. CN, the old leg gone from the mirror: the agent reports it gone, the record drops it;
     `bdev_nvme_detach_controller {name: <old leg>}` (the sweep); DN: `nvmf_delete_subsystem` of
     its export, `bdev_lvol_delete` of its side (R3, R1), the CN first.
- **Confirm:** the call answers when the fill starts. Then: the new leg's `legs[].state` `filling`,
  `fill.mode` `copy`, `fill.done` / `fill.total`; done when the new leg is `healthy` and the old
  leg's slot is no longer `healthy` (`removed`, then `empty`); the healthy count is the full leg
  count. `counters.copied_regions` = the answered bitmap's count (the leg-operation cases check
  it: fewer than the region count, an interior hole skipped, a skipped region still holding the
  new side's old pattern).
- **On failure:** the new leg fails or `deadline_s` passes before it is healthy: it is dropped, the
  old leg stays; retry. The mirror stops or freezes after the new leg became healthy but before the
  old one was removed: both are members; finish with `dnv_mirror_remove_leg` of the old leg (the
  agent does). A remove of the last healthy leg is -EBUSY.
- **State:** exists.
- **Lab:** the agent's leg step (`legs.plan`: the add, the remove first at 3 legs, the replace);
  the worker's `legflows.repair_leg`, `legflows.replace_leg`; the leg-operation cases
  `flows_m6.leg_repair` (`lab.leg_repair`: a dead DN's legs of both mirrors repaired
  onto dn4 at once, remove then add, -ENOSPC for an add first), `flows_m6.md_leg_replace` and
  `flows_m6.data_leg_replace` (the replace), `flows_m6.forced_start_case` part b
  (`lab.md_forced_start`, `lab.data_forced_start`: "add, then remove" on a 2-leg mirror). Parity:
  P-18.
- **Difference:** (6).

## R9. Forced start

- **main:** mdadm's forced assembly from a named leg, after zeroing the other leg's superblock, on
  an operator's mark.
- **SPDK:** `dnv_mirror_start` with `force`. It skips the start rule; its term must be larger than
  every term on the given legs. A person confirms it.
- **RPCs:**
  1. Worker: the person's confirmation for one group and legs, refused by the lab when the group's
     mirror runs on a live CN, when a given leg is joining (never a member), and, unless the person
     accepts a loss, when a leg left out holds a newer superblock than every given leg or cannot be
     read and was healthy while a given leg was out; then a fresh term t' (the primary promoted:
     the whole pool comes up again under t').
  2. DNs: fence for t' (R3).
  3. CN: `dnv_mirror_start {name: <dN>, legs: [<leg>n1 of the confirmed legs], term: t',
     lease_group: <pool>, force: true, lease_ms, deadline_ms}`, one attempt per confirmation (the
     agent reports it tried; the confirmation is consumed).
  4. CN, the legs left out, by the leg step: a compare re-add (`dnv_mirror_readd_leg`, R7), or a
     remove and an add with `wipe` when refused (a leg refused -ESTALE whose superblock carries
     a forced-start record waits for a person's confirmation first, R7 step 5); a joining leg
     added with `wipe` (R8).
- **Confirm:** the answer's `warning` (writes may have been lost), `forced` true, `clean_start`
  false, `state` `running`, `resync.active` true; the slots of the legs left out are not
  `healthy`.
- **On failure:** -ESTALE (the term not fresh: "a forced start needs a fresh term ..."), -EIO (a
  given leg with no superblock, refused before any write), -ENODEV (no given leg healthy in the
  newest superblock); the lab's refusals come before any RPC.
- **State:** exists.
- **Lab:** `model.Record.confirm_forced_start`, `legflows.confirm_forced_start` (the lab's guards),
  `legs.start` (the agent's forced start, step 7a); the leg-operation cases
  `flows_m6.md_forced_start` and `flows_m6.data_forced_start` (`lab.md_forced_start`,
  `lab.data_forced_start`, one flow `forced_start_case`): the in-sync leg killed during a repair
  copy, the lease lost and the deposed teardown, the starts refused at the next term (the new leg
  -EIO, then -EAGAIN naming the dead leg), the lab's refusals (a running mirror, a joining leg, a
  set that would lose acknowledged writes), the mirror's (-ESTALE at the legs' own term, -EIO from a
  leg with no superblock), the forced start with a fresh term once the leg is back, the repair
  finished; a leg of another lineage refused -ESTALE and taken back with `wipe` (after a person's
  confirmation of the forced-start record its superblock carries). Parity: P-24, P-25, P-26.

## R10. md check (scrub)

- **main:** md's check, one group at a time per pool, scheduled by the worker; md rewrites an
  unreadable sector from the other leg; a failed rewrite records a bad-block range.
- **SPDK:** `dnv_mirror_scrub` compares every healthy leg region by region (over the data bitmap
  when one was given), counts and records mismatches, changes nothing; `repair` equalizes listed
  regions. A read error fails the leg (missed map) instead of recording a range.
- **RPCs:**
  1. CN: the data bitmap refreshed from the store's used clusters first
     (`bdev_lvol_get_lvstore_used_clusters`, R27; `dnv_mirror_set_data_regions {name, token: 0,
     region_count, bitmap}`: the stored one is the last answer and goes stale as the store
     allocates).
  2. CN: `dnv_mirror_scrub {name: <dN>, action: "start", rate_mib_s}`.
  3. CN: poll `dnv_mirror_get {name: <dN>}` until `scrub.active` is false.
  4. CN, for recorded mismatches: `dnv_mirror_scrub {name: <dN>, action: "repair", regions: [...]}`
     (about 8000 regions per call at most), then a scrub again. `action: "stop"` ends a scrub.
- **Confirm:** `scrub.active`, `scrub.done`, `scrub.total` (the bitmap's region count: a data
  mirror skips the regions without data; the metadata mirror has every region), `scrub.mismatches`,
  `scrub.regions` (the first 1024 recorded).
- **On failure:** a leg failed by a scrub read: re-add it (R7). Mismatches: repair, then scrub again.
- **State:** exists.
- **Lab:** `legs.scrub` and `legs.refresh_bitmaps` (worker-called on the primary's agent),
  `legflows.scrub`; the case `flows_m6.scrub` (`lab.scrub`): clean scrubs (`scrub.total` 4 for
  the metadata mirror, the regions of the store's used clusters for the data mirror); a write
  lost on one leg by an error bdev's `corrupt_data` (SPDK v26.09 writes the corrupted copy at
  byte 0 of the side, over superblock slot A, not at the write's blocks: section 5, working
  choice 27 of the leg cases; [open_questions.md](../../open_questions.md) B7; the case checks
  both) found by the raw compare and by the scrub (one mismatch, its region), unchanged by the
  scrub, repaired from the other legs (every leg holds their copy after), then 0; the same for a
  metadata page; a read error during a scrub (the leg out `read_error`, the scrub ends over the
  other legs, the leg re-added). Parity: P-16.
- **Difference:** (6), no bad-block ranges.

## R11. Concat of groups under a thin pool

- **main:** two dm-linear concats per slice, one over the meta groups and one over the data groups,
  reloaded with a new group to grow.
- **SPDK:** one `dnv_concat` per slice, `[<md>, <d0>, <d1>, ...]`: member 0 is the metadata mirror.
  Nothing on disk; members are appended while open, never removed; a member's status passes up
  unchanged; a lost member leaves a hole that fails IO, and the concat stays.
- **RPCs:**
  1. CN: `dnv_concat_create {name: <concat>, members: [<md>, <d0>], alignment: 8388608}` (`uuid`
     optional; the lab gives none: a concat keeps nothing on disk); after a takeover, the same
     members in the same order.
  2. CN, growth: `dnv_concat_append {name: <concat>, member: <dN>}` (R19).
  3. CN, teardown: `dnv_concat_delete {name: <concat>}`, only once the store is unloaded (R28, R33).
- **Confirm:** create and append answer the status object; `dnv_concat_get {name: <concat>}`:
  `state` `online`, `operation` null, `size`, `alignment`, `block_size` 4096, `members[].index`,
  `members[].bdev`, `members[].state` `present`, `members[].offset`, `members[].size`. Errors seen:
  `members[].errors`, `members[].refused`, `members[].last_error.nvme_sct` / `nvme_sc`.
- **On failure:** -EINVAL (a size not a multiple of `alignment`, another block size, a volatile write
  cache), -EPERM (a member claimed elsewhere): nothing is made, fix and retry. A member `removed`:
  its range fails, the rest serves; the slice is rebuilt by the next start. Delete refused -EBUSY: a
  store is still on it; unload it first.
- **State:** exists.
- **Lab:** `cn.CnAgent` step 8 in every case; `flows.model_problems` checks the members, their
  offsets and sizes and the concat's size (`lab.pool_create_delete`); the append in
  `flows.grow_slice` (`lab.growth`, `lab.no_space`). Parity: P-30 (the layout part).

## R12. Thin pool per slice, metadata and data on separate devices

- **main:** a dm thin-pool per slice with its metadata device (the meta concat) and data device (the
  data concat).
- **SPDK:** one lvol store per slice on the concat, created with `md_size` = member 0's size, so
  every metadata write lands on the metadata mirror and data starts at the first data mirror. This
  section also holds the bring-up of a slice on the primary; R28 uses it.
- **RPCs, bring-up of a slice (CN):**
  1. Fence every leg of every mirror of the slice at its DN for t, and wait for every confirmation
     (R3).
  2. Attach each leg (R4).
  3. New pool: `dnv_mirror_create` for `<md>` and each data mirror (R6). Existing pool:
     `dnv_mirror_start` (R7).
  4. `dnv_concat_create` over the mirrors in order (R11).
  5. New pool: `bdev_lvol_create_lvstore {bdev_name: <concat>, lvs_name: <lvs>, cluster_sz: 1048576,
     clear_method: "none", md_size: <member 0 size>, max_growable_size: <largest slice size>}`.
     Existing pool: `bdev_lvol_load_lvstore {bdev_name: <concat>}` (R30 for a dirty store).
     The agent waits for the load as long as the store's metadata needs: a dirty load reads
     the whole metadata region, used pages or not, so the wait is at least 60 s plus 1 ms per
     metadata page, not the agent client's usual 60 s (decision row 64; a requirement of the
     product's agent, [open_questions.md](../../open_questions.md) C11). The rates it rests on,
     0.11 to 0.14 ms a page on the AWS box, are the serial scan's, one page at a time. The dirty
     load of every lvol store scans the region in chunks of up to 256 pages with up to 16 reads
     in flight (`recovery_qd` 16, no switch; fork changes 61 and 62, upstream reviews 29524 and
     29525; decision row 137), then reads the chains of the blobs it found and rebuilds the masks
     serially (R30), so those rates are an upper bound. At ratio 10 (section 1) a large slice's
     region is about a tenth of its size at ratio 100.
  6. Data bitmaps: token 0 to every mirror this pass started (none for a mirror just created);
     a responder per mirror answers its requests (R27).
  7. Per volume: the volume's stack and gate (R18; the lvols themselves are opened by the load).
  8. ANA optimized (R16): at once when the pass confirmed the fence of every leg of the pool and
     every mirror of every slice runs under t with `clean_start` true; otherwise one lease (plus
     a margin) after the last fence confirmation (R28, the agent's step 13).
- **Confirm:** create answers the store UUID; load answers `uuid`, `name`, `base_bdev`,
  `lvols_found` = `lvols_opened`. `bdev_lvol_get_lvstores {lvs_name: <lvs>}`: `md_size` =
  `dnv_concat_get` `members[0].size`, `cluster_size` 1048576, `block_size` 4096,
  `total_data_clusters`, `free_clusters`, `total_md_pages`, `used_md_pages`, `max_growable_size`
  (the room of the used-cluster mask reserved at creation, whole mask pages: at least the value
  given, often far more, 32728 MiB for one 4 KiB page at 1 MiB clusters), `base_bdev` = `<concat>`.
- **On failure:** create refused: `md_size` not whole clusters, or given with a ratio; -EEXIST: the
  name is taken (another store loaded). Load: -EPERM (auto examine on: section 2), -EBUSY (a load or
  create in progress: wait for its answer), -EILSEQ (damaged metadata, R30).
- **State:** exists.
- **Lab:** `flows.create_pool` with `cn.CnAgent` steps 1 to 14 (`lab.pool_create_delete`; every case
  makes its pool this way); `flows.model_problems` checks `md_size` = member 0's size,
  `cluster_size`, `total_data_clusters`, `total_md_pages`, `max_growable_size` at least the lab's
  limit, `base_bdev`; the bring-up of an existing pool (unclean starts, dirty load, token 0, one
  lease) in `lab.data_bitmap`. `bsinspect.py` and the IO statistics of P-30: **not run**
  ([open_questions.md](../../open_questions.md) C8). Parity: P-30.

## R13. Thin volumes; unwritten space reads zeros

- **main:** one dm-thin volume per volume per slice; dm-thin returns zeros for unmapped blocks and
  writes a new block whole, zeros around a partial write.
- **SPDK:** a thin lvol per volume per slice; zero-on-allocate zeroes a new cluster before its
  mapping exists, so a partial first write never shows old bytes; an unallocated cluster reads zeros.
  A write is acknowledged only once a new cluster's mapping is on disk.
- **RPCs:**
  1. CN: `bdev_lvol_create {lvs_name: <lvs>, lvol_name: <vol>, size_in_mib, thin_provision: true}`.
- **Confirm:** the answer is the lvol UUID. `bdev_lvol_get_lvols {lvs_name: <lvs>}`: `name`,
  `uuid`, `is_thin_provisioned` true, `num_allocated_clusters` 0. `bdev_get_bdevs {name:
  <lvs>/<vol>}`: `block_size` 4096, `num_blocks`, `driver_specific.lvol.thin_provision` true.
- **On failure:** -EEXIST: an lvol of that name exists. Adopt it if the desired volume is marked
  created, or if it holds no data (`num_allocated_clusters` 0: a create whose answer was lost);
  one that holds data while the volume is not yet created is refused by name and nothing is
  touched (R18, R36; P-32). No metadata pages left: the pool needs a new slice (R20).
- **State:** exists.
- **Lab:** `cn.CnAgent` step 11; `flows.volume_create_delete` (`lab.volume_create_delete`): a new
  volume reads zeros whole; an lvol holding data is refused by name and made once deleted by hand;
  `flows.host_io` (`lab.host_io`): 16 never-written clusters read zeros plus the write through the
  host and on every leg. The negative control of P-29 (zero-on-allocate off): **not run**
  ([open_questions.md](../../open_questions.md) C8). At four slices (section 6, "The cases at
  four slices"): the new volume reads zeros through its stripe; the isolation writes go to every
  slice in turn, each found on the slice the stripe's map gives. Parity: P-28, P-29, P-32.
- **Difference:** (1): no write cache, an acknowledged write is durable; `main` commits on a flush
  or about once a second.

## R14. Striping across slices (dm-striped)

- **main:** dm-striped over the volume's thin volumes, in slice order; a discard is split per slice.
- **SPDK:** `dnv_stripe`, an own module: N members of equal size, unit 1 MiB (unit x N <= 4 MiB), no
  superblock, no examine; a member's NVMe status passes up unchanged (so Capacity Exceeded reaches
  the host); unmap and Write Zeroes go per member as whole ranges. Omitted at one slice.
- **RPCs** (the stripe's DESIGN.md section 10; CN, step 11 of the primary's converge, once the
  volume's lvol is in every slice's store):
  1. `dnv_stripe_get {name: <stripe>}` (only for a stripe the bdev listing holds: none at one
     slice). Absent:
  2. `dnv_stripe_create {name: <stripe>, members: [<lvs0>/<vol>, <lvs1>/<vol>, ...], unit:
     <the pool's unit>, uuid: DnvUuid("dnv-stripe", c, sp, td)}`, members in slice-index order.
     Present, `online`, with the record's members, unit and size and every member `present`:
     adopted, nothing sent. Any other: an error row naming the difference, nothing deleted (the
     stripe's DESIGN 15, point 13); in another state than `online`, a pending row.
  3. The gate's `dnv_gate_attach {name: <gate>, base: <stripe>}` (R15).
  4. Teardown (a volume delete, a release, the deposed teardown, the ladder's `no_thinpool`
     rung, a pool delete): `dnv_stripe_delete {name: <stripe>}` after the gate's release and
     before the lvols and the stores; -EBUSY while a gate claims it.
- **Confirm:** `dnv_stripe_create` answers the status object; `dnv_stripe_get[]` `state`
  `online`, `unit`, `size`, `members[].index`, `.bdev` (the alias given), `.state` `present`,
  `.errors`, `.unmaps`, `.write_zeroes`, `.last_error`; `bdev_get_bdevs` `product_name`
  `dnv_stripe`, `driver_specific.dnv_stripe`.
- **On failure:** a member removed: its IO fails and the stripe closes its descriptor, so the stack
  below can be torn down; the stripe stays with a hole, which the converge never adopts or heals.
  A refused create: an error row, the gate gets no base.
- **State:** exists (the module, its unit tests and its lane suite `stripe`; the lab's agent part,
  `lab/dnvlab/stripes.py`, and its unit tests, `lab/tests/unit/test_cn_m8.py`).
- **Lab:** the CN agent: `stripes.volume_stripe` (steps 11 and 11b), `stripes.delete` in
  `cn.CnAgent._teardown`, `_remove` (the sweep: gates, stripes, lvols, stores) and
  `_restack_begin`; the record's unit and size rules (`sizes.fit_stripe`,
  `sizes.check_volume_size`); the map the flows predict with (`stripes.locate`,
  `stripes.touched_clusters`, `stripes.freed_clusters`; the flows' `flows.locate_cluster`,
  `flows.volume_cluster`, `flows.slice_clusters`, `flows.discard_frees` over them). Lane cases
  (section 6, from "The cases at four slices"): the cases of `flows.py`, the failover cases, the
  snapshot cases, `lab.clone` and `lab.clone_takeover` at `--slices 4` (`scripts/vm-run.sh lab
  --slices=4`; the cases of `flows_m11.ONE_SLICE_FLOWS`, the leg-operation cases among them, run
  at one slice only), and `lab.stripe_no_space` (6.35). Parity: P-28, P-31, P-34, P-37, P-47.

## R15. ns-dev: a live-reloadable device under each namespace

- **main:** a dm-linear per namespace (the ns-dev) that nvmet exports; a table reload points it at
  the raid0, a dm-clone, a dm-error (parked, standby) or dm-flakey (read-only), while the namespace
  never changes.
- **SPDK:** one `dnv_gate` per exported namespace, the bdev the target exports, with its own size,
  block size and UUID: suspend (deadline and action) drains and releases the base; resume attaches
  the same or another base and replays in arrival order; modes; a lease check on every IO; hold on
  error. The lease check reads the pool's lease flag for the term on this node, which has three
  values (decision row 139, mirror design issue 20): 0, serving (the lease held and a mirror
  of the pool running on the node): IO passes; 1, lost (final; the gate takes any value but 0
  and 2 as lost): every IO fails with ANA Inaccessible (3/0x02), and the gate's poller fails
  every held IO within 10 ms; 2, not serving (the lease held, but no mirror of the pool running
  on the node: before the first starts, and from the moment the last one stops, freezes or is
  deleted): an IO bound for the base (admitted without queueing, replayed, or leaving the memory
  wait) fails with 3/0x02 as with no base, an IO the gate queues (a suspend, a hold) stays queued
  and is checked again at its replay, a base error is held as usual, and the poller does not
  fail the held IO. Under 2 the gate completes no IO successfully: a store left loaded over
  stopped mirrors cannot answer a read from memory through it.
- **RPCs (names from the gate's DESIGN.md section 8):**
  1. CN: `dnv_gate_create {name: <gate>, uuid, num_blocks, block_size: 4096, hold_on_error: true,
     hold_deadline_ms: 10000, queue_limit, lease_group: <pool>, lease_term: <t>}`.
  2. CN: `dnv_gate_attach {name: <gate>, base: <base>}`.
  3. CN, swap: `dnv_gate_suspend {name: <gate>, deadline_ms: 10000, action: "resume"}`, the offline
     step, then `dnv_gate_resume {name: <gate>, base: <new base>}`.
  4. CN, hold on error: on `state` `held`, `dnv_gate_resume {name: <gate>}` once the cause below is
     gone (for instance the mirror excluded a leg); else demote (R28).
- **Confirm:** create answers the name; attach `true`; suspend `{queued, drain_ms}`; resume
  `{replayed}`. `dnv_gate_get {name: <gate>}`: `state` (`no_base`, `active`, `held`, `suspending`,
  `suspended`, `resuming`, `releasing`, `deleting`), `mode.mode`, `mode.by`, `base.name`, `queued`,
  `in_flight`, `hold` (null, or
  `hold.reason`, `hold.deadline_in_ms`, `hold.error`), `lease.lost` (the flag reads 1 only; "not
  serving" does not show here, the mirrors' `lease.serving` does: R7), `counters.replayed`.
- **On failure:** attach or resume refused -EINVAL (smaller base, other block size): the gate stays
  as it was, queue kept. Suspend answers -ETIMEDOUT: the deadline action ran (resume on the old
  base, or the queue failed). -EBUSY: a transition is running; retry. While a gate holds IO, never
  remove its namespace or a host, nor change its ANA group (they wait for the held IO).
- **State:** exists.
- **Lab:** `cn.CnAgent` steps 4 and 12 in every case with a namespace (create with the lease,
  attach, mode; the release before a delete); `lab.status` parks one and the converge sets it back.
  The failover cases (6.14, 6.18): the release of a gate found suspended with the action resume
  (`dnv_gate_set_mode {fail_all}`, `dnv_gate_resume {name}`, then the fail-suspend, before the
  unload; `cn.CnAgent._release_gate`) in `flows_m5.planned_handover` (`lab.planned_handover`) part
  (c); a gate suspended under host IO in `lab.host_cut` (b) and (d). The swap of a base under a
  live namespace (decision row 74: the live migration is that swap, P-51):
  `flows_m10.live_migration` (`lab.live_migration`, 6.41, R25) moves the host's namespace, under
  the same NQN, nsid, uuid and nguid and the same host device, from the source pool's volume to
  the destination pool's, the host's IO following the park with nothing lost. The gate-level
  sequence of P-51 (a suspend with the action resume, a resume onto another base, a base of
  another size refused) is the gate's own lane suite: `host_suspend_swap` and `resume_geometry`
  (gate DESIGN 13); no lab case swaps the base of one gate. Parity: P-51.

## R16. Host export: NQN, namespace identity, cntlid ranges, ACL, ANA

- **main:** every cntlr exports the pool's subsystem under the same NQN with the same namespace
  identity (nsid, uuid, nguid, serial, model), a cntlid range per cntlr, an allowed host list, and
  three fixed ANA groups per port; a role change moves the namespace's group.
- **SPDK:** the NVMe-oF target. The same identity is given on every cntlr. ANA (decision row 87):
  one fixed ANA group per namespace (`anagrpid` = `<ns_idx>`), and a role change sets the
  listener's state for that group; moving a namespace to another group pauses the subsystem until
  the namespace's IO ends, which a holding gate never does. Namespaces are added before hosts
  connect (the volatile write cache bit is recomputed only with no controller connected).
- **RPCs (CN and standby):**
  1. `nvmf_create_subsystem {nqn: <nqn>, serial_number: <ss id, 16 hex digits>, model_number:
     "dnv", allow_any_host: false, ana_reporting: true, min_cntlid: 10000 + 5000 x slot,
     max_cntlid: min_cntlid + 4999, max_namespaces: 4}`.
  2. `nvmf_subsystem_add_ns {nqn: <nqn>, namespace: {bdev_name: <gate>, nsid: <ns_idx>, uuid,
     nguid, anagrpid: <ns_idx>}}`.
  3. `nvmf_subsystem_add_listener {nqn: <nqn>, listen_address: <listen>, ana_state:
     "inaccessible"}`.
  4. `nvmf_subsystem_add_host {nqn: <nqn>, host: <host nqn>}` per granted host.
  5. To serve (primary): `nvmf_subsystem_listener_set_ana_state {nqn: <nqn>, listen_address:
     <listen>, ana_state: "optimized", anagrpid: <ns_idx>}`.
- **Confirm:** `nvmf_get_subsystems {nqn: <nqn>}`: `serial_number`, `model_number`, `allow_any_host`
  false, `hosts[].nqn`, `min_cntlid`, `max_cntlid`, `namespaces[].nsid`, `bdev_name`, `uuid`,
  `nguid`, `anagrpid`. `nvmf_subsystem_get_listeners {nqn: <nqn>}`: `ana_states[].ana_group`,
  `ana_states[].ana_state`. `nvmf_subsystem_get_controllers {nqn: <nqn>}`: each `cntlid` within
  the range.
- **On failure:** an NQN already served by another pool in this process: create nothing under it and
  report the owner. A new serial under the same NQN: delete and create the subsystem again, the gate
  untouched (`nvmf_delete_subsystem`, then 1 to 5).
- **State:** exists.
- **Lab:** `cn.CnAgent` steps 4 and 14 on both cntlrs; `flows.model_problems` checks serial, model,
  cntlid range, `allow_any_host`, hosts, namespaces (`nsid`, `uuid`, `nguid`, `anagrpid`) and the
  listener's ANA state per role; `flows.host_io` (`lab.host_io`) reads the identity at the kernel
  host (one head, a path per cntlr, ANA state and group, cntlid, serial, model, write cache, IO
  sizes); `flows.volume_create_delete` (`lab.volume_create_delete`) makes the subsystem again under
  a new ss id. The failover cases (6.13, 6.17): `flows_m5.host_acl` (`lab.host_acl`): a
  subsystem with no host refuses both hosts through both CNs, a grant sends exactly
  `nvmf_subsystem_add_host` of that host on each CN, and two pools naming one NQN in one CN
  (`cn.nqn_owners`: the second builds nothing and names the owner, then builds once the first
  leaves); `flows_m5.standby` (`lab.standby`) checks a standby's exact create calls and the
  identity through both paths; every failover case reads the identity and ANA states again after
  the role change. Parity: P-42, P-43, P-44, P-47, P-48, P-50 (the cases of `flows.py`); P-45,
  P-49, and P-42 to P-44 and P-48 after a failover (the failover cases).
- **Difference:** (1): every path reports no write cache. (15): one fixed ANA group per namespace.

## R17. Host cut (nvmet debugfs)

- **main:** every converge ends the nvmet connection of each host taken off a subsystem's list, by
  writing `fatal` to its state file in nvmet's debugfs.
- **SPDK:** `nvmf_subsystem_remove_host` takes the host off the list and disconnects its
  controllers; it answers once no controller of that host is left (it waits for their IO).
- **RPCs:**
  1. CN and standby: check that the namespace's gate holds nothing (`dnv_gate_get` `queued` 0, and
     `state` not `held`, `suspending` or `suspended`), or resume it, or release it first
     (`dnv_gate_set_mode` `fail_all` then `dnv_gate_suspend` with a fail action, R28; the gate
     design has no detach).
  2. CN and standby: `nvmf_subsystem_remove_host {nqn: <nqn>, host: <host nqn>, timeout_ms}`.
- **Confirm:** the answer `true`; `nvmf_subsystem_get_controllers {nqn: <nqn>}` has no entry whose
  `hostnqn` is that host; `nvmf_get_subsystems` `hosts[].nqn` no longer lists it.
- **On failure:** a timeout: keep polling `nvmf_subsystem_get_controllers` until the host is gone;
  the call waits for the host's IO, so it never runs while a gate holds that IO.
- **State:** exists.
- **Lab:** `flows_m5.host_cut` (`lab.host_cut`), section 6.18: the kernel host
  (connected with `fast_io_fail_tmo` 5 and `ctrl_loss_tmo` 30) cut on both CNs, each sending
  exactly `nvmf_subsystem_remove_host {timeout_ms: 15000}`; its controllers leave live and its
  writes fail within `fast_io_fail_tmo` + 2 s while the SPDK host sees no failure and no pause; a
  cut while the primary's gate holds IO waits (the agent's pending row "removal of <host> waits:
  gates <gate> hold IO") and the standby removes it at once (the same pass of the primary then
  resumes the gate, and its next pass removes the host: section 5); an emptied list leaves no
  controller and refuses both hosts (the host process's own controller detached first, so that
  its probe reaches the CNs); with `restrict_per_listener` a reconnect during a hold is refused
  ("Host ID is already attached") until the old controller is gone, after a TCP reset of the
  host's connection (an `nvme reset` instead waits for the drain: Linux disables the controller
  first, which the target completes only once its IO has drained). Parity: P-46.

## R18. Create and delete a volume

- **main:** per slice `create_thin` in the pool; a raid0 over the thin volumes; the ns-dev and its
  dm-error; the nvmet namespace. Delete in the reverse order; the agent discards the volume before
  removing it.
- **SPDK:** per slice a thin lvol (R13); a stripe when there are several slices (R14); a gate (R15);
  a namespace (R16).
- **RPCs, create (CN; in the order of the agent's pass):**
  1. `dnv_gate_create {name: <gate>, num_blocks, uuid, block_size: 4096, hold_on_error: true,
     hold_deadline_ms: 10000, hold_sc: 2, queue_limit: 1024, lease_group: <pool>, lease_term:
     <t>}` (the standby's gate: no lease), or, for an existing gate whose lease is another,
     `dnv_gate_set_lease {name: <gate>, lease_group: <pool>, lease_term: <t>}`.
  2. `nvmf_subsystem_add_ns` (R16), before any host may connect.
  3. Per slice: `bdev_lvol_create {lvs_name: <lvs>, lvol_name: <vol>, size_in_mib, thin_provision:
     true}`; the agent records it as made and reports it.
  4. Slices > 1: `dnv_stripe_create` (R14).
  5. `dnv_gate_attach {name: <gate>, base: <base>}`, then ANA optimized for the namespace's group
     (R16; no lease wait on a primary that already serves its term).
- **RPCs, delete (CN and standby; hosts disconnected first):**
  1. Release the gate: `dnv_gate_set_mode {name: <gate>, mode: "fail_all", nvme_sct: 3, nvme_sc:
     2}`, then `dnv_gate_suspend {name: <gate>, deadline_ms: 5000, action: "fail", nvme_sct: 3,
     nvme_sc: 2}` (a standby's gate has no base: nothing to release).
  2. `nvmf_subsystem_remove_ns {nqn: <nqn>, nsid: <ns_idx>}`, only while the gate holds nothing.
  3. `dnv_gate_delete {name: <gate>}`.
  4. `dnv_stripe_delete` (R14), once no gate holds it (the sweep keeps a stripe a gate holds,
     the stripe's members and their stores).
  5. Per slice: `bdev_lvol_delete {name: <lvs>/<vol>}` (not in a store marked suspect, R22: a
     pending row until the store is loaded again); then the hidden-snapshot rule of R22 (the GC
     of hidden snapshots, in the same converge).
- **Confirm:** create: as R13, R15, R16. Delete: the lvol no longer in `bdev_lvol_get_lvols`;
  `bdev_lvol_get_lvstores` `free_clusters` back to its value before the volume; no bdev of the volume
  in `bdev_get_bdevs`; `nvmf_get_subsystems` `namespaces[]` without it.
- **On failure:** a step left half done is finished by the next converge, by names (R36). An lvol of
  the volume's name that holds data, or that is a clone or a snapshot (a clone with no cluster of
  its own still reads its parent's data), while the desired volume is not yet created: refuse,
  touch nothing, report it. The record refuses deleting a volume while a snapshot volume of it is
  not created (`main`'s rule). `bdev_lvol_delete` -EBUSY: an operation is in progress; retry;
  -EPERM: a snapshot with more than one clone.
- **State:** exists.
- **Lab:** `flows.export_volume`, `flows.delete_namespace`, `flows.delete_volume`
  (`lab.volume_create_delete`); every case deletes what it made (`flows.finish`). With snapshots
  (6.34): `lab.snapshot_delete_order` (the GC in the delete's converge, any order, the record's
  refusal). The stripe: the agent's part and its unit tests (R14); every case at `--slices 4`:
  the stripe deleted after the gate's release and before the lvols, nothing left on any node.
  The campaign (6.43): `campaign.delete_kill` kills the primary inside the `bdev_lvol_delete` of
  a 128 MiB volume with a block in each cluster; after the takeover the volume is gone. Parity:
  P-31, P-32, P-70.

## R19. Pool growth: append a data group; auto-grow on a mark

- **main:** the worker reads the thin pool's used blocks from the primary's status line on each pass
  and appends a data group when they pass the pool's mark; the primary reloads the slice's data
  concat with the new group, then the thin pool.
- **SPDK:** a new data mirror, appended to the concat, then `bdev_lvol_grow_lvstore` (the store
  ignores a resize of its base and grows only on this call), up to `max_growable_size`. A new mirror
  needs no first sync.
- **RPCs:**
  1. CN: poll `bdev_lvol_get_lvstores {lvs_name: <lvs>}`; act when used clusters (`total_data_clusters`
     - `free_clusters`) pass the mark (default 50%).
  2. DN: new sides and their exports, fenced for t (R1, R3). CN: attach them (R4).
  3. CN: `dnv_mirror_create {name: <dN>, ..., wipe: true}` (R6).
  4. CN: `dnv_concat_append {name: <concat>, member: <dN>}`.
  5. CN: `bdev_lvol_grow_lvstore {lvs_name: <lvs>}`.
- **Confirm:** append answers the status object with the new `size`; `dnv_concat_get` last
  `members[].state` `present`, its `offset` = the old size. `bdev_lvol_get_lvstores`:
  `total_data_clusters` grew by the member's `size` / `cluster_size`; `free_clusters` grew the same.
  The new mirror's `resync.active` false and `data_bitmap.wanted` false.
- **On failure:** append rolled back (-ENOMEM, -ENODEV): retry. The agent stops at the size it gave
  as `max_growable_size` (its metadata pages were sized for it) before any RPC; the store itself
  would grow up to its mask's room (R12). Grow refused: the slice is at its limit; the pool needs
  another slice. A member once
  appended is never removed: a failed grow is retried, not undone.
- **State:** exists.
- **Lab:** `flows.grow_slice` (`lab.growth` under journaled loads, `lab.no_space`): the new mirror
  needs no first sync (`resync.active` false, `counters.copied_regions` 0) and takes the new
  clusters. `flows.grow_reaction` (`lab.auto_grow`, section 6.11): the worker's auto-grow
  reaction, polling the primary's store (`cn.CnAgent.growth_wanted`) under journaled loads through
  the kernel host: one data group per crossing of the 50 % mark, at most one per pool per pass,
  none at the pool's limit (a row, no RPC). `bsinspect.py` after a dirty reload: `lab.takeover`
  (a) (R30, section 6.15). The campaign (6.43): `campaign.growth_kill` kills the primary right
  after the growth's first call is answered; after the takeover the store is larger and its
  concat one member more. Parity: P-38.

## R20. Pool growth: append a meta group

- **main:** auto-grow appends a meta group when the thin pool's used metadata blocks pass the mark;
  the primary reloads the meta concat and the pool.
- **SPDK:** **not built** (decision rows 15 and 137: a dirty load is kept short by the batched
  scan, R12, and the region stays fixed in size). The store's metadata region has a fixed size.
  The lab only warns. At the slice stores' ratio of 10 (section 1) the region also bounds how
  many snapshots a volume can have (R22, the snapshot ceiling).
- **RPCs:** CN: poll `bdev_lvol_get_lvstores {lvs_name: <lvs>}`.
- **Confirm:** `used_md_pages` against `total_md_pages`; the lab flags a pool past its mark.
- **On failure:** out of metadata pages, an operation that needs one fails with no space. A design
  for growth exists in outline (a reserved virtual metadata range in the concat;
  [open_questions.md](../../open_questions.md) C9).
- **State:** -.
- **Lab:** `flows.grow_reaction` (`lab.auto_grow`, section 6.11): `cn.growth_plan` gives a warning
  row for a store whose `used_md_pages` reach 80 % of `total_md_pages`, and the reaction grows
  nothing for it; the case checks that the warning stays silent below its mark and fires, alone,
  with the mark at the store's own use. Parity: P-39.
- **Difference:** (4).

## R21. Pool full

- **main:** dm-thin queues IO that needs a new block until a grow or its timeout.
- **SPDK:** a write that needs a new cluster in a full store completes at once with NVMe Capacity
  Exceeded (0/0x81); the gate and the stripe pass it up unchanged and never hold on it; an
  overwrite of an allocated cluster succeeds. The agent grows early (R19).
- **RPCs:** none on the IO path. CN: poll `bdev_lvol_get_lvstores` (R19).
- **Confirm:** `free_clusters` 0; the gate's `state` stays `active` (no hold for no-space); after a
  grow, `free_clusters` above 0.
- **On failure:** the slice cannot grow (R19): the host keeps getting Capacity Exceeded until space
  is freed (R34).
- **State:** exists.
- **Lab:** `flows.no_space` (`lab.no_space`): a full slice answers 0/0x81 at once at the host
  process and ENOSPC at the kernel host, the gate holds nothing, an overwrite succeeds, the kernel
  log shows no path error; after a growth the writes succeed. At four slices: `lab.no_space`
  fills every slice and wants 0/0x81 for a new cluster of each, then
  grows each; `flows_m8.stripe_no_space` (`lab.stripe_no_space`, 6.35) fills slice 2 of four alone:
  0/0x81 at once through the SPDK host and ENOSPC at the kernel host for a new cluster on it, and
  for a 128 KiB write across the unit end into member 3; the other members and an overwrite
  succeed; the stripe counts the errors on member 2 alone; the gate holds nothing; after a growth
  of slice 2 the writes succeed. Parity: P-37.
- **Difference:** (2).

## R22. Snapshot (all slices, origin suspended, torn flag)

- **main:** `create_snap` in every slice, the origin's thin volume suspended across each message; a
  snapshot whose slices were taken at two moments is marked torn.
- **SPDK:** per slice a hidden read-only lvol snapshot `cb-{v}` plus a thin clone `c3-{v}` of it
  (the snapshot volume, a `c3-` lvol as any volume), taken under one gate suspend across the
  volume's slices (decision row 26). After the snapshot the origin's lvol keeps its name and UUID
  and is a clone of the same hidden snapshot, so either visible volume can be deleted first. Over
  several slices the new volume is a stripe over the clones. A snapshot split by a crash is torn:
  its pieces are deleted and it is taken again at a later instant, never finished and never kept.
  A hidden snapshot goes once at most one clone is left (the GC). A volume still being filled
  cannot be snapshotted. A snapshot of a clone that still hydrates is recorded and its take waits,
  with a pending row, until the clone is detached (decision row 72; R23).
- **RPCs, create (CN; step 11b of the primary's converge, between the volumes and the gates):**
  1. The torn file `torn-{c}-{cn}-{sp}-{v}.json` `{state: "taking", origin, term, slices: []}`
     (synced; a record for people, read by no decision).
  2. `dnv_gate_suspend {name: <origin gate>, deadline_ms: 10000, action: "resume"}` per gate of
     the origin on this CN that is `active` (a gate with no base has no IO path: none needed, as
     at a takeover, before step 12 attaches the gates); then `dnv_gate_get {name}` (its
     `counters.suspends`). The gates of the origin are those of the namespaces that export it
     and any other gate of the target whose base is `c3-{o}`: a namespace the record dropped
     keeps its gate, and a host its path, until the sweep removes it later in the pass (or after
     its grace); over several slices a gate on the origin's stripe counts too. One barrier
     covers every slice. The agent records the barrier, and its own converge leaves the gate
     suspended meanwhile.
  3. Per slice: `bdev_lvol_snapshot {lvol_name: "<lvs>/c3-{o}", snapshot_name: "cb-{v}"}`; none
     later than 2 s before the deadline; the torn file's `slices` grows.
  4. `dnv_gate_get {name}` per gate: still `suspended`, `hold.reason` `"suspend"`, the same
     `counters.suspends` (the window held through every snapshot).
  5. `dnv_gate_resume {name}` (the old base, same name and UUID).
  6. Per slice: `bdev_lvol_clone {snapshot_name: "<lvs>/cb-{v}", clone_name: "c3-{v}"}`.
  7. The made note `snapshots[v] = t` (synced, one write); the report (every slice's created flag
     in one change); the torn file dropped. Then the snapshot volume's gate and namespace (R18);
     over several slices its stripe first.
- **RPCs, torn** (a snapshot volume not created, of which a piece exists in any slice at a pass's
  start, unless the same agent noted it made under this very term and every clone exists: then it
  is adopted): the torn file `{state: "torn", found}`; over several slices a stripe over
  v's clones, if one is listed, `dnv_stripe_delete` first; per slice `bdev_lvol_delete {name:
  "<lvs>/c3-{v}"}`, then `bdev_lvol_delete {name: "<lvs>/cb-{v}"}` (its one clone is the origin's
  lvol: merged, nothing copied); report torn (`Volume.torn` + 1); taken again in the same pass.
  Over several slices a take cut between two slices leaves pieces in some slices and none in
  others: torn by the same rule.
- **RPCs, delete:** R18's delete, then the GC in the same converge (the sweep runs it after its
  lvol deletes, and every pass runs it): `bdev_lvol_delete {name: "<lvs>/cb-{x}"}` for every `cb-`
  whose `driver_specific.lvol.clones` has at most one entry, to a fixed point; by name, never by
  `is_snapshot`. Kept: `cb-{x}` of a snapshot volume not created (the take and the torn rule own
  it), and of a created one whose `c3-{x}` is missing (an error row: it may be the only copy).
- **Confirm:** suspend `{queued, drain_ms}`; `dnv_gate_get[].state`, `.hold.reason`,
  `.counters.suspends`; resume `{replayed}`; snapshot and clone answer the new lvol's UUID;
  `bdev_get_bdevs[].driver_specific.lvol.clone`, `.base_snapshot`, `.clones[]` (absent with no
  clone), `.esnap_clone`; `bdev_lvol_get_lvols[].is_clone`, `.num_allocated_clusters`
  (`is_snapshot` is false for a hidden snapshot with no clone after a reload); F4
  `external_snapshot`; `bdev_lvol_get_lvstores[].free_clusters`, `.used_md_pages`,
  `.total_md_pages`.
- **On failure:** a suspend refused or past its deadline (-ETIMEDOUT), a snapshot error, a broken
  window: resume, delete what was made, no new try for 30 s. A clone error: delete, retry later.
  Pieces of an uncreated snapshot at a pass's start: torn, deleted, taken again; -EPERM on the
  hidden snapshot (something unknown hangs below it): an error row, nothing more for the volume
  or its origin in that pass. A snapshot, clone or delete that fails with anything but a refusal
  that writes nothing (-ENODEV, -EEXIST, -EINVAL, -EPERM, -EBUSY; `bdev_lvol_delete` answers
  its refusals as -32603 with the errno's text): the store is suspect, no snapshot, clone or lvol
  delete on it, the sweep's included, until it is loaded again (stock's failure paths of snapshot
  create, clone create and snapshot delete, decision row 18 and upstream draft 17: fork changes
  6 and 59 fix some, the rest stay as stock has them, [open_questions.md](../../open_questions.md)
  B1; the campaign's `md_error`, 6.43, injects such errors). Pending, no RPC: too few free
  metadata pages (`2 + 2 x ceil(C / 512) + 8`, C the volume's clusters per slice), an origin
  that is an esnap clone or whose chain ends in an external snapshot (F4), a gate of the origin
  neither `active` nor `no_base`, a level below `no_clone`, an origin that the record makes a
  clone not detached yet ("its origin is a clone that hydrates still: the take waits for its
  detach (P-71)"). A transfer's gate (R24) is not among the origin's namespace
  gates (it only reads), but the scan of gates by base finds it on the source's primary, so a
  take there suspends it with them; no case snapshots a volume under a transfer.
- **Snapshot ceiling** (decision row 138, with the slice stores' ratio of 10, section 1): accepted
  with no limit of its own; the guards are a take pending while the store's free metadata pages
  are short (`snapshots.md_room_problem`, above) and the store's warning at 80 % of its pages
  (R20). One metadata page maps 512 clusters (512 MiB) of a blob's range that
  holds any written data, and a blob has a root page (three for a 512 GiB volume). A snapshot is
  a hidden lvol snapshot plus a thin clone: 2 root pages at the take, then up to one page per
  512 MiB that the origin writes into again, and the same again if the snapshot volume is
  written. With P pages in the store and E = the volume's size / 512 MiB, about (P - E - 1) /
  (E + 2) snapshots can exist at once in the worst case, and half that, (P - E - 1) / (2E + 2),
  if the snapshots are written across their whole range too. For a pool whose slice may grow to
  512 GiB (four data groups of 128 GiB), snapshots never written / written too (the 512 GiB
  volume's figures count its three root pages):

  | Ratio | Pages | A 64 GiB volume | A 512 GiB volume |
  |---|---|---|---|
  | 100 | 528,332 | 4,063 / 2,047 | 512 / 256 |
  | 10 | 53,226 | 408 / 205 | 50 / 25 |

  Pages go by the range touched, not by the data written, and the region does not grow (R20).
- **Measured:** the host's pause, `drain_ms`, the window, per-slice snapshot and clone times (the
  agent's timeline events `snapshot_suspended` to `snapshot_made`, kept with every other snapshot
  event in each case's `flow.json` as `snapshot_events`), the takeover time with a torn delete
  and a take. The lane's figures ([MEASURED_VALUES.md](../MEASURED_VALUES.md) 1.3 and 4.5: a lane
  figure shows that a feature works, it is not performance): the window 10.3 to 11.5 ms and the
  gate's whole suspension 59 to 65 ms (`lab.snapshot`); a merge's `bdev_lvol_delete` 19 to 24 ms
  under a live gate, the load's longest pause 109 ms (`lab.snapshot_diverge`).
- **Difference:** a torn snapshot is deleted and taken again, not kept with a mark, so `main`'s
  accepted limit "a torn snapshot can read as whole" does not exist here, and `torn` in the record
  counts retakes; created means one instant (`main`'s means materialized); the snapshot's size is
  the origin's (`main` accepts a larger one, untested there); the host's pause covers the drain
  and one `bdev_lvol_snapshot` per slice, the clones come after the resume; failed tries are
  spaced (30 s) where `main` retries every second check round; a discard after a snapshot frees
  nothing ((14) of section 4).
- **State:** exists.
- **Lab:** step 11b is `snapshots.converge_pool` (the classifier `snapshots.snapshot_action`, the
  torn delete, the GC `snapshots.gc_store`, the take), the record's rules `model.Record.add_volume`
  and `remove_volume`, the barrier record `cn.CnAgent.barriers`; `flows_m7.create_snapshot`. Cases
  (section 6, 6.31 to 6.34): `lab.snapshot` (P-68 first half: the barrier oracle, a quiescent
  byte compare against the origin read right before the take), `lab.snapshot_diverge` (P-68
  second half), `lab.snapshot_torn` (P-69: kills at each stage of a take, an agent stopped in its
  window), `lab.snapshot_delete_order` (P-70, and the record's refusal). P-71: the take's guards
  (an origin that is an esnap clone, or whose chain ends in an external snapshot, or that is a
  clone not detached yet: `snapshots.take_blockers`) and their unit tests (`test_snapshots`,
  `test_clones`); the record accepts the snapshot of a clone that hydrates
  (`model.Record.add_volume`) and the agent defers its take until the report `clone_detached`;
  `flows_m10.clone_snapshot` (`lab.clone_snapshot`, 6.40) shows the pending row, no slice taken,
  and the take after the detach.
- **Rules of the take** (decision rows 91 and 89): (1) after a torn delete the snapshot volume
  stays in the record and the next pass (the same one, when every delete answered) takes it
  again, as `main` retries a failed try; the request does not fail. (2) A discard on a volume that
  has a snapshot frees no space and may keep reading old bytes until the origin or the snapshot
  volume is deleted: the difference (14) of section 4, no fork change.
- **What the cases show** (6.31 to 6.34): the resume after a snapshot reopens the origin's lvol
  (same name and UUID) and replays: the gate `active` after the take with `counters.suspends` one
  more, both hosts' loads clean (`lab.snapshot`); a merge (the delete of a hidden snapshot with
  one clone) under a live gate gives the host no error (`lab.snapshot_diverge`'s last step);
  `driver_specific.lvol.clones` lists lvol names and is absent with no clone (every case's tree
  checks); a snapshot moves the origin's cluster map to the hidden snapshot and leaves both clones
  holding none, F4 of both unchanged (`lab.snapshot`'s quiescent take); a clone's whole-cluster
  unmap of a cluster it holds frees nothing (`lab.snapshot_diverge`: `free_clusters` and the
  clone's own `num_allocated_clusters` unchanged; that it keeps the parent's bytes is allowed
  there, not asserted: an unmapped block may read anything); the window and the gate's whole
  suspension far below 10 s (`lab.snapshot`; the figures under **Measured**); `dnvtest_verify` of
  a cut journal copy on a lvol in the CN's process, and dnvtest's read-only open of a lvol a gate
  holds (`lab.snapshot`'s verifies and byte compare). At four slices: one gate suspend across the
  slices, a snapshot and a clone per slice, the snapshot volume a stripe over its clones (verified
  through it), the hidden snapshots read raw and decoded in volume order against it,
  `lab.snapshot_torn`'s K2 killed between slice 1 and slice 2.
- **Crashes inside a take or a merge:** `lab.snapshot_torn`'s K2 kills after `bdev_lvol_snapshot`
  answered. The campaign's `snapshot_kill` and `merge_kill` (6.43) kill inside the call (timed
  from the request, over legs that a delay bdev slows) and read the tree at the new primary's
  load: the hidden snapshot whole or absent, and the state inside the merge, are asserted; a
  hidden snapshot with a clone must read `is_snapshot` true, and one with no clone is recorded
  with what it reads, not asserted (no case reloads one otherwise: the GC deletes it by name in
  the pass that leaves it so; [open_questions.md](../../open_questions.md) C6). The load's
  recovery of a merge cut after the clone's metadata sync frees the snapshot's own clusters under
  the clone's (fork change 60; stock leaves them used and mapped by no blob, a leak). A crash
  between the merge's in-place rewrite of the clone's extent page and that sync:
  [open_questions.md](../../open_questions.md) A13.

## R23. Clone: pull from an NVMe-oF namespace (dm-clone, durable map, skip bitmap)

- **main:** the destination primary connects the source and builds a dm-clone onto a new, empty
  volume; the source's bitmap lets it skip never-written regions; the copy's metadata is on the
  clone meta group, so a new primary goes on from where the copy was.
- **SPDK:** per slice an esnap clone (`bdev_lvol_clone_bdev`) of the source's `bdev_nvme` bdev,
  through a member view (`dnv_stripe`) when the destination has several slices; served at once;
  the agent hydrates the source's has-data clusters in batches (`bdev_lvol_hydrate`), then, with
  every gate that reads the volume suspended, detaches the external parent
  (`bdev_lvol_detach_parent_bdev`); both RPCs are fork changes 52 and 53 (decision rows 24 and
  71). The lvol's allocated map is the durable progress record.
- **RPCs (destination pool's primary CN, [lab/dnvlab/clones.py](../../lab/dnvlab/clones.py), in
  the order the agent sends them):**
  1. Step 6b, after the legs and before any slice's mirrors start and store loads (so that at a
     takeover the esnap clones open, not degraded): per path of the source, one per cntlr of
     the source pool (each exports the transfer, R24): `bdev_nvme_attach_controller {name:
     <source ctrlr>, trtype: "tcp", adrfam: "ipv4", traddr, trsvcid, subnqn: <xfer nqn>,
     hostnqn: <cn_host>, hostaddr: <the CN's address>, multipath: "multipath",
     ctrlr_loss_timeout_sec: -1, reconnect_delay_sec: 1, fast_io_fail_timeout_sec: 1}`
     (`clones.SRC_CTRLR_OPTS`); its bdev is `<source bdev>`.
  2. Over N > 1 slices, per member index i: `dnv_stripe_view_create {name: <view i>, source:
     <source bdev>, count: N, index: i, unit: <the pool's stripe unit>, uuid: <view i's UUID>}`.
  3. Step 11, per slice whose lvol is not made: `bdev_lvol_clone_bdev {bdev: <source bdev> (one
     slice) or <view i>, lvs_name: <lvs>, clone_name: <vol>}`, reported made; then, as for any
     volume (R18), the stripe over the clones (N > 1), the gate and the namespace: the volume
     serves at once. An lvol of that name that is already an esnap clone
     (`driver_specific.lvol.esnap_clone`) is adopted; any other is an error row, nothing deleted.
  4. The worker, before it records the clone (`flows_m10.has_data`): on the source pool's
     primary, per source slice, `bdev_lvol_get_allocated_clusters {name: <lvs>/<vol>,
     start_cluster, max_ranges}` paged while `more` (R27), mapped through both pools' stripe maps
     to `{destination slice index: [[first cluster, count], ...]}`, the record's `has_data`,
     which the syncup carries. It is read only while every host-facing namespace of the source is
     parked, or the source has none (P-41); the agent's park drains the gate's writes in flight
     first (R31), so F4 sees every cluster they allocated. A clone recorded without it (a live
     migration's, R25) is made and served, and nothing is hydrated until the worker records it.
  5. After step 12, at the levels `readwrite` and `readonly`, a hydrator thread per pool, over a
     connection of its own whose calls time out at `clones.SRC_KATO_S` (10 s: the hydrate call is
     the source's keep-alive probe, step 5a), for every clone whose base is ready: per slice that
     still has a parent and has-data clusters left, `bdev_lvol_get_allocated_clusters {name:
     <lvs>/<vol>}` (every page), then `bdev_lvol_hydrate {name: <lvs>/<vol>, start_cluster,
     num_clusters}` over the first range the lvol does not map yet, at most `batch` clusters
     (4), with `pause_s` (0.05 s) between two calls; the map is read again before every call.
     Host writes on the hydrate's thread take turns with its steps (fork change 55; without it a
     hydrate holds back the writes queued behind it until its whole range is done).

     **5a.** A hydrate call with no answer within 10 s: if the lvol now maps a cluster of the call's
     range that it did not map before, the source is slow, not silent: the timeline event
     `source_slow`, no reset. Otherwise the source's path is silent (packets dropped, no reset:
     SPDK's initiator acts on no missed keep-alive, and the CN has no command timeout): the agent
     aborts its own process's TCP connections to every path of the source (its `conn_reset`; in the
     lab `ss -K` of the CN process's sockets, `faults.reset_process_conns`), records the event
     `source_reset`, and backs off 1 s; the IO in flight fails and the controller reconnects
     (decision row 73).
  6. The final check, per slice that still has a parent: `bdev_lvol_get_allocated_clusters
     {name: <lvs>/<vol>}`, every page (its first page's `external_snapshot` is the guard of step
     7): the ranges cover the slice's has-data set. Detach trusts its caller: an early one loses
     data silently. A slice without a parent (detached by a detach cut short, or by one whose
     report was lost) is done: its clusters were all mapped before, and a host discard since may
     have unmapped one.
  7. `dnv_gate_suspend {name: <gate>, deadline_ms: 10000, action: "resume"}` for every gate that
     can read the volume's lvols and is `active` or `held` (`clones.gates_reading`, decision row
     71: the gates of its namespaces and any other gate of the target whose base or closed base
     is one of its lvols or its stripe, as the snapshot's barrier finds them, R22; none for a
     clone with no namespace); per slice that still has a parent, first `dnv_gate_get` of every
     suspended gate (the guard window: a gate that reached its deadline and passes IO again stops
     the detach before this slice, the rest in a later pass), then `bdev_lvol_detach_parent_bdev
     {name: <lvs>/<vol>, parent: <external_snapshot>}`; `dnv_gate_resume {name: <gate>}` per
     suspended gate, also after a failed or stopped detach. The report `clone_detached` (the
     record's `set_clone_detached`) and the timeline event of that name.
  8. `dnv_stripe_view_delete {name: <view i>}` per view, then `bdev_nvme_detach_controller
     {name: <source ctrlr>}`.
- **Confirm:** the clone answers the lvol's UUID; `bdev_get_bdevs` `driver_specific.lvol.esnap_clone`
  true; `bdev_lvol_get_lvols` `is_esnap_clone` true, `is_degraded` false. Hydrate answers
  `{cluster_size, start_cluster, num_clusters, unallocated_clusters}`, `unallocated_clusters` 0
  for an esnap clone. Detach answers `true`. After it: `bdev_lvol_get_allocated_clusters`
  `external_snapshot` null and the same `ranges`; `bdev_lvol_get_lvols` `is_esnap_clone` and
  `is_degraded` false. `bdev_nvme_get_controllers {name: <source ctrlr>}`: a path per source
  cntlr, `trid.subnqn` the transfer's, `host.nqn` this cntlr's.
- **On failure:**
  - A hydrate or a map read refused or failed (-EBUSY, -EIO, -ENODEV, -ENOSPC, a lost
    connection): the hydrator backs off 1 s and reads the map again; the clusters done stay done.
    Space comes from the worker's growth (R19).
  - The source unreachable (its export cut, or its path silent and reset by step 5a): its
    controller stays registered (`ctrlr_loss_timeout_sec` -1; there is no re-attach verb, stripe
    DESIGN 15 point 14), reconnects every second, and fails IO 1 s after its last path went
    (`fast_io_fail_timeout_sec` 1). A hydrate call then fails and is tried again. A host read
    of a cluster not copied yet fails up to the destination's gate, which holds it (hold on
    error) for the pool's `hold_ms` (10 s): the agent's converge in that time resumes the gate
    and replays it; past the deadline the gate fails its queue with 3/0x02 (a path status) and
    goes `fail_all` (`mode.by` `hold_deadline`) until a converge sets its mode back. A read
    whose channel to the source cannot be made (the controller resetting) gets -ENOMEM from the
    blobstore (fork change 56; stock asserts in a debug build), which the lvol bdev answers as a
    NOMEM status: the bdev layer retries it every 10 ms, logging, until the channel can be made, so
    such a read waits inside the lvol bdev, not at the gate.
  - No probe without a hydrate call: while the hydration is held, at `no_clone`, before the
    clone's has-data clusters are known, or once nothing is left to copy, a silent source is not
    detected; host reads of clusters not copied then wait with no end (`timeout_us` 0;
    [open_questions.md](../../open_questions.md) B17). And a CN process stopped while a hydrate
    call hangs on a silent source, with no agent left to reset it, waits at its shutdown: the
    fork's unload retries until the call ends.
  - The final check finds a has-data cluster not mapped: an error row, no detach. A suspend
    refused: the gates already suspended are resumed, no detach. A detach refused, or stopped by
    the guard window: the gates resumed, the slices detached stay detached (the hydrator, the
    final check and the detach skip them), the next pass detaches the rest. A retry after a
    detach whose answer was lost: F4 names no external snapshot, so the slice counts as done.
  - A degraded clone (its source missing when its store loaded: no bdev): no base, a pending
    row, nothing hydrated; hydrate and detach answer -ENODEV for it (decision row 135). The lvol
    module opens it only when its external snapshot's bdev is examined, and a CN
    examines no new bdev (auto-examine off), so once the source's bdev (or view) is there the
    agent re-stacks the slice (`clones.degraded_back`: its gates suspended, the store unloaded
    and loaded again in the same pass), and the clone opens.
  - Takeover in mid-clone: the new primary does steps 1 and 2 before its stores load, with the
    views' UUIDs unchanged, so the esnap clones open, not degraded, and hydration goes on from
    the lvols' allocated maps.
  - A store unload or an lvol delete during a hydrate call answers -EBUSY (fork change 53), so
    the agent stops the hydrator and waits for its call in flight before every teardown and
    release, before a re-stack's unload, on a standby's converge, at `no_clone` (step 12b) and at
    every level without stores (`no_thinpool` and below), for every pool this CN no longer serves
    as primary (`clones.stop_others`, before the sweep), and before a new agent object takes the
    CN. The stop at a level without stores comes first in the primary's pass, so a level jump
    straight below `no_thinpool` (`no_redund` and lower) stops the hydrator too (a converge that
    ends at the legs or mirrors would otherwise leave a hydration in flight, and the sweep's
    unload refused until it ended). The views and the source's controller go after the stores
    (cn.CnAgent's teardown): detaching the source while an esnap clone is open would hang its
    unregister (the lvol module ignores a remove event on an esnap device). The sweep deletes
    views after the stores (-EBUSY while a clone holds one: kept) and keeps a `<source ctrlr>`
    while a view of its own pool on the CN or an esnap clone of its pool is listed.
- **State:** exists (`bdev_lvol_get_allocated_clusters`, `bdev_lvol_hydrate` and
  `bdev_lvol_detach_parent_bdev` are the fork's, changes 39 and 53; `bdev_lvol_clone_bdev` is
  stock; the member views are `dnv_stripe`'s).
- **Lab:** the agent's `clones.sources`, `make_lvol`, `Hydrator`, `converge`, `final_check`,
  `detach` and `teardown`, called from `cn.CnAgent` steps 6b, 11 and after 12, its teardowns and
  its sweep; the record's `add_clone`, `set_clone_has_data`, `set_clone_detached` and
  `is_clone_destination`; the worker's `flows_m10.has_data`, `start_clone` and `wait_detached`;
  the client's `bdev_lvol_hydrate` and `bdev_lvol_detach_parent_bdev`
  ([lab/dnvlab/rpc.py](../../lab/dnvlab/rpc.py)).
  Cases (section 6, 6.37 to 6.41): `lab.clone` (served at once, the fill over the has-data
  clusters, writes and discards before and during it, the detach, the command size limit),
  `lab.clone_takeover` (decision row 24's third check: a takeover in mid-clone),
  `lab.clone_source` (the source cut and back, its path silent and reset, its pool's handover),
  `lab.clone_snapshot` (P-71) and `lab.live_migration` (R25); `clone` and `clone_takeover` also
  at four slices, through member views. The clone's safety rules each have a mutant (decision
  row 129): the lab's `DNV_LAB_MUTANT=clone_no_final_check`
  (the detach without the final check; an environment switch of the agent's process, not a
  build), caught by `test_clones.FinalCheck` on the build host; the stripe's
  `DNV_MUTANT_STRIPE_VIEW_MEMBER` (a view that maps another member, the build
  `stripe_view_member` of `make mutants`), caught by the stripe suite's `view_clone`; a hydrate
  that does not look at its cluster again after waiting, a patched scratch copy of the fork built
  by [scripts/mutant-hydrate-race.sh](../../scripts/mutant-hydrate-race.sh) (`make
  mutant-hydrate-race`), caught by the unit test `blob_esnap_hydrate_races_write` (expected:
  CAUGHT, the test failing in its five configurations). The campaign (6.43):
  `campaign.clone_kill` kills the destination's primary a quarter into the copy, under a load on
  the clone's own clusters (the clone not degraded, no cluster mapped at the kill hydrated again:
  P-74), and `campaign.md_error` fails a clone create's metadata write (the create answers an
  error: fork change 59). Parity: P-73, P-74, P-75, P-78, P-41, P-47.
- **Difference:** (18): a host discard of a cluster the clone has not copied yet is not
  remembered; the cluster reads the source's bytes once hydrated.

## R24. Transfer: export a volume to another pool

- **main:** the source primary exports the volume's raid0 through a dm-linear in a subsystem
  `XferNqn` with its own namespace identity, admitting only the destination CN; the origin is parked
  (or a snapshot is used).
- **SPDK:** a second subsystem under the transfer's own NQN, serial and namespace identity, on
  every cntlr of the source pool, its namespace on a second gate (`<xfer gate>`) in fail-writes
  mode, attached read-only to the volume's base on the primary. The source must not change while
  a clone reads it: the worker parks the origin's namespaces, or transfers a volume no host
  writes (a snapshot volume, or one without a namespace).
- **RPCs (source CN, every cntlr; the host side of step 4, `cn.CnAgent._host_side`, for a
  subsystem whose syncup carries `transfer`):**
  1. The worker: the record's transfer (`model.Record.add_transfer`: refused for a volume not
     created in every slice, or one that is a clone not detached yet; at most 4 subsystems per
     pool, 8 hosts), its hosts the destination cntlrs' host NQNs; then every CN converges. It
     parks the origin (R31) before it reads the source's F4 (R23 step 4), not before the export;
     the record then refuses the origin's unpark while the transfer exists (P-41).
  2. `nvmf_create_subsystem {nqn: <xfer nqn>, serial_number: <xfer>, model_number: "dnv",
     allow_any_host: false, ana_reporting: true, max_namespaces: 4, min_cntlid, max_cntlid}` (the
     cntlr's range).
  3. `dnv_gate_create {name: <xfer gate>, uuid: <xfer gate>'s UUID, num_blocks, block_size: 4096,
     hold_on_error: true, hold_deadline_ms: 10000, lease_group: <pool>, lease_term: <t>}` (the
     lease on the primary only), then at once `dnv_gate_set_mode {name: <xfer gate>, mode:
     "fail_writes"}`: a read-only attach refuses mode `pass`, so the mode comes before any base.
  4. `nvmf_subsystem_add_ns {nqn: <xfer nqn>, namespace: {bdev_name: <xfer gate>, nsid: 1, uuid,
     nguid, anagrpid: 1}}` (`XferNsIdentity`); `nvmf_subsystem_add_listener {ana_state:
     "inaccessible"}`; `nvmf_subsystem_add_host {nqn: <xfer nqn>, host: <cn_host>}` per
     destination cntlr.
  5. Primary, step 12: `dnv_gate_attach {name: <xfer gate>, base: <base>, read_only: true}`;
     step 14: `nvmf_subsystem_listener_set_ana_state {anagrpid: 1, ana_state: "optimized"}`. The
     mode stays `fail_writes` at every level, `fail_all` when the namespace is parked. A standby
     keeps the gate with no base and the listener inaccessible.
  6. When the clone is detached, the worker removes the transfer (`model.Record.remove_transfer`,
     refused while a clone of it is not detached: its source would go under it) and the CNs
     drop it as any namespace and subsystem a syncup drops (R18, R36): where the gate has a base,
     its release (`dnv_gate_set_mode {mode: "fail_all"}`, `dnv_gate_suspend {deadline_ms: 5000,
     action: "fail"}`); `nvmf_subsystem_remove_ns`, `dnv_gate_delete`, `nvmf_delete_subsystem`.
     No ANA state is set on the way out (the subsystem goes with its listener).
- **Confirm:** `dnv_gate_get {name: <xfer gate>}`: `uuid` the gate's own, `mode.mode` `fail_writes`;
  on the primary `state` `active` and `base.read_only` true, on a standby `no_base`.
  `nvmf_get_subsystems {nqn: <xfer nqn>}`: `serial_number`, `min_cntlid`/`max_cntlid` of the
  cntlr's slot, `hosts[].nqn` the destination's only, `namespaces[].nsid` 1 and `uuid`, `nguid`
  the transfer's (not the origin's). (`flows.model_problems`, `status.gate_problems`.)
- **On failure:** the read-only attach refused (geometry): the gate stays with no base, a pending
  row. A failover of the source pool: the new primary, whose standby side built the subsystem,
  gate, namespace, listener and hosts already, attaches its gate read-only and sets its listener
  optimized; the destination's source controller has a path to each source cntlr (R23 step 1).
  The gate's bdev UUID is not the namespace's identity, as a host-facing gate's is: a CN that is
  the destination's primary and the source pool's standby holds the source's `bdev_nvme` bdev,
  whose UUID is that identity, and two bdevs cannot share one UUID (the second register would
  fail, and the destination would never see its source). Limits of the record and of the
  transfer's namespace: [open_questions.md](../../open_questions.md) B16.
- **State:** exists.
- **Lab:** the host side of `cn.CnAgent` (`_namespace`, `_attach_gates`) and the names
  `names.xfer_gate`, `xfer_gate_uuid`, `xfer_nqn`, `xfer_ns_identity`, `gate_of`; the record's
  `add_transfer`, `remove_transfer`, `transfers`; the worker's `flows_m10.start_transfer` and
  `end_transfer`. Case `lab.transfer` (6.36); every clone case starts with a transfer. Parity:
  P-72.

## R25. Cross-pool live migration (transfer + clone, same NQN and identity)

- **main:** transfer plus clone, with the destination pool exporting the source's NQN, nsid, uuid
  and nguid and disjoint cntlid slots, so hosts see one multipath namespace with paths into both
  pools and move with no change.
- **SPDK:** R24 plus R23; the destination's subsystem takes the source's NQN and serial and its
  namespace the source's nsid, uuid and nguid; the destination's cntlrs have cntlid slots
  disjoint from the source's. The destination's namespace stays parked until the source's is
  parked, so no two pools' paths are optimized at once.
- **RPCs (as `flows_m10.live_migration` runs them):**
  1. Source CN: R24, while the origin still serves.
  2. The record: the destination pool made with its cntlrs' slots after the source's
     (`model.Record.create_pool {slot_base}`), its subsystem with the source's NQN and serial
     (`add_subsystem {same_as}`), the clone without its has-data clusters, its namespace with the
     source's nsid, uuid and nguid, parked (`add_namespace {identity, parked}`). Destination CN:
     R23 steps 1 to 3, and `nvmf_create_subsystem {nqn: <source nqn>, serial_number: <source
     serial>, min_cntlid, max_cntlid}` (disjoint), `nvmf_subsystem_add_ns {namespace: {nsid,
     uuid, nguid}}` of the source, the gate `fail_all`, the listener inaccessible.
  3. The hosts connect to the destination's path too: one head with a path into each pool.
  4. Source CN: park the origin (R31). The worker: R23 step 4 (F4 of the source, allowed once
     it is parked) and `set_clone_has_data`. Destination CN: unpark (R31: the gate `pass`, the
     listener optimized): the host's IO moves to the destination's path with no host action.
  5. Destination CN: R23 steps 5 to 8. Source CN: R24 step 6.
- **Confirm:** `nvmf_get_subsystems` on both pools: the same `nqn`, `serial_number`,
  `namespaces[].nsid`, `uuid`, `nguid`; `min_cntlid`/`max_cntlid` disjoint. The kernel host: one
  head, the source's uuid and nguid, a path per pool (the kernel adds the second path to the head
  after its namespace scan, which runs after the connect returns: wait for it), each path's
  cntlid in its cntlr's range. The source's listener `ana_states[].ana_state` `inaccessible`
  after the park; the host's IO goes on through the destination's path after the unpark.
- **On failure:** abort before any host write through the destination: unpark the origin, delete
  the destination's volume; lossless. No flow or case runs the abort
  ([open_questions.md](../../open_questions.md) C7). The lab's agent builds nothing
  under an NQN another pool's cntlr on the same CN process uses (`cn.nqn_owners`, P-49), so the
  two pools' cntlrs are on different CN processes.
- **State:** exists.
- **Lab:** `flows_m10.live_migration` (`lab.live_migration`, 6.41; one slice); the record's
  `create_pool {slot_base}`, `add_subsystem {same_as}`, `add_namespace {identity, parked}`,
  `set_clone_has_data`; the flows' `check_one_head`. Parity: P-77, P-43, P-49, P-51; P-76 is
  `lab.clone_source` (b).

## R26. Leg migration between DNs (DN-side dm-clone, ANA flip)

- **main:** the destination DN builds a dm-clone over its new side, pulling from the source side's
  export, the copy skipping regions the thin pool never wrote; at the cutover an ANA flip moves the
  leg's single multipath namespace to the new path; discards stop at the pool meanwhile.
- **SPDK:** `dnv_mirror_replace_leg`: the copy runs through the CN, every copy is kept throughout,
  and there are no two-path legs. Discards keep passing down.
- **RPCs:** as R8 with a healthy old leg: new side on the destination DN (R1, R3), attach (R4),
  `dnv_mirror_replace_leg {name: <dN>, old: <leg uuid>, new: <new leg>n1, deadline_s: 600,
  wipe: true}`, the
  data bitmap when asked (R27), then the old side's export and lvol removed (R3, R1). Cancel: the
  worker makes the new leg leaving; the agent's `dnv_mirror_fail_leg {name: <dN>, leg: <new leg>}`
  fails it and the replace drops it (its slot empty), the old leg stays; a
  `dnv_mirror_remove_leg` of the filling leg is refused -EBUSY ("filling; fail it first").
- **Confirm:** as R8; the bytes cross-check: DN-side `bdev_get_iostat {name: <side>}`
  `bytes_written` of the new leg less `counters.copied_regions` x 8 MiB is within 2 MiB of a
  survivor's from the fill's start (the host writes both get), the start bracketed by the
  survivor's readings right before and right after the agent's RPC, the end by its readings around
  the new leg's last one.
- **On failure:** the destination DN dies mid-copy: the new leg is failed and dropped, IO goes on;
  the DN back, the replace again (a new token, the copy from the start). The serving leg goes
  silent: it is failed at the deadline and the copy goes on from another healthy leg. A replacement
  side holding a valid superblock (DN clusters of a deleted side reused): the agent passes `wipe` on
  every replace, as on every create and add (`dnv_mirror_replace_leg {..., wipe: true}`; decision
  rows 84 and 133 of [DECISIONS.md](../DECISIONS.md); mirror DESIGN_ISSUES 22), so the mirror zeroes
  both superblock slots of the new leg before its copy; without `wipe` the replace is refused
  -EEXIST, as an add is. `lab.data_leg_replace` part e shows a stale superblock overwritten and the
  leg filled and healthy.
- **State:** exists.
- **Lab:** `legflows.replace_leg`, `legflows.cancel_leg`, the agent's replace (`legs.plan`); the
  leg-operation cases `flows_m6.md_leg_replace` (`lab.md_leg_replace`: a
  replace cancelled at its first region; a replace to dn4 whose copy source goes silent (cut by
  nftables) at its first region; the new leg alone serving across an unclean restart, its
  metadata image checked by `bsinspect.py`) and `flows_m6.data_leg_replace`
  (`lab.data_leg_replace`: the destination killed mid-copy and the replace again; discards and new
  writes during the copy; the skip in full with controls; a replacement side holding another
  array's superblock, wiped by the replace; the new leg alone serving). The consistency campaign
  (6.43): `campaign.replace_kill` kills the primary at the first poll that sees a replace's copy
  of data group 0's last leg onto dn4 (8 MiB/s); after the takeover the replace finishes (R8).
  Parity: P-19 to P-23, P-35.
- **Difference:** (5).

## R27. Bitmap reads (`GetThinDeviceBm`, `GetLegBm`)

- **main:** `thin_dump --metadata-snap` after suspending every thin device: a thin device's map (a
  clone source's bitmap) and a leg's map (pushed so a copy skips unwritten regions); a meta leg reads
  all written.
- **SPDK:** two fork RPCs. `bdev_lvol_get_lvstore_used_clusters` (F3 in the lab's checks): every
  cluster the store uses, metadata included, plus clusters claimed in memory whose metadata is not
  on disk yet; the agent maps it through the concat to each mirror's regions.
  `bdev_lvol_get_allocated_clusters` (F4): the clusters an lvol or an ancestor snapshot holds. The
  metadata mirror always gets all ones.
- **RPCs, data bitmap of a mirror (CN):**
  1. Poll `dnv_mirror_get {name: <dN>}` until `data_bitmap.wanted` is true; note `data_bitmap.token`
     (after a start, use token 0 without waiting, to narrow the resync).
  2. Only then: `bdev_lvol_get_lvstore_used_clusters {lvs_name: <lvs>, start_cluster, max_ranges}`,
     again with `start_cluster` = `next_cluster` while `more` is true.
  3. Map: cluster i covers concat bytes i x `cluster_size` to (i + 1) x `cluster_size`; the member
     whose `offset` / `size` (`dnv_concat_get`) hold them; region = (byte - `offset`) /
     `region_size`. Bit i of the bitmap is byte i / 8, bit i % 8 (least significant first), base64.
  4. `dnv_mirror_set_data_regions {name: <dN>, token, region_count, bitmap}`; in pieces with
     `offset` (bytes into the bitmap) and `more` when it does not fit one 256 KiB request.
- **RPCs, has-data bitmap of an lvol:** `bdev_lvol_get_allocated_clusters {name: <lvs>/<vol>,
  start_cluster, max_ranges}`, paged the same way; for a clone source, only while its gate is parked
  or in fail-writes mode, or for a snapshot.
- **Confirm:** used clusters: `cluster_size`, `num_clusters`, `used_clusters`, `ranges`
  (`[first, count]`), `next_cluster`, `more`. Allocated clusters: `uuid`, `alias`, `cluster_size`,
  `num_clusters`, `allocated_clusters`, `external_snapshot`, `is_degraded`, `ranges`,
  `next_cluster`, `more`.
  Mirror: `data_bitmap.given` true and `wanted` false after the answer.
- **On failure:** `set_data_regions` -ESTALE (an old token): read the status and the store again.
  Allocated clusters -EBUSY (a snapshot, clone, delete or resize in progress): retry. -ENODEV: the
  store or lvol is not listed (being loaded or unloaded): wait for that answer.
- **State:** exists.
- **Lab:** `bitmap.SliceProvider` and a `bitmap.Responder` per mirror (its request records hold
  the answered region set and F3 as read for it), `cn.CnAgent` step 10 (token 0),
  `legs.refresh_bitmaps` (token 0 from a fresh F3 read, before a scrub); `flows.data_bitmap`
  (`lab.data_bitmap`): F3 and F4 exact for known writes, the regions by the lab's map and by brute
  force, token 0 after a restart under a new term, a leg added by the agent whose request is
  answered with its token and exactly those regions copied, the legs compared byte-exact. Every
  fill that takes a bitmap is checked by `oracle.fill_problems` (the answer is the map of F3 as
  read after the request, copied = its size); the F3 read during a held allocation is
  `flows_m6.data_leg_replace` part a (`lab.data_leg_replace`), held under the **metadata** legs,
  not the data legs: the allocation waits on its metadata write (the cluster claimed, its extent
  page not durable); a delay on data legs holds only the user write, after the metadata is
  durable, and a delay bdev delays no Write Zeroes, so it would not hold the zero-on-allocate
  either (`vbdev_delay.c:425-429`). Parity: P-40, P-19, P-41. The clone source's bitmap:
  `flows_m10.has_data`, the worker's F4 of a clone's source on the
  source pool's primary, every slice paged, mapped through both pools' stripe maps to the
  destination's slices (R23 step 4); it refuses (the case fails) while a host-facing namespace of
  the source is not parked, a rule of the worker, not of the agent (whose park drains the
  gate's writes in flight first, R31). `lab.transfer` shows the refusal for a served origin and
  the read let through once it is parked; `lab.clone` reads it for a volume with no namespace
  (exactly the 15 clusters written), `lab.live_migration` after the origin's park.

## R28. Failover: demote, fence round, promote; fence watch; term

- **main:** the old primary is demoted (namespaces inaccessible, ns-devs onto dm-error, arrays and
  pools stopped, legs kept); every side is fenced, the fence-last leg last; the new primary
  assembles under md's rules, builds and moves to optimized. A primary that reads its own fence
  moves its namespaces inaccessible (fence watch); a term keeps a re-promoted primary from serving
  a stale pool.
- **SPDK:** the mirror's term (a start refuses a term older than the legs'), lease (a deposed primary
  whose legs are all fenced loses it within one lease, and every mirror of the group freezes) and
  freeze; the DN fence (R3); the abandon unload, which writes nothing; the gate's lease check (ANA
  Inaccessible once the lease is lost, and for IO bound for the base while no mirror of the pool
  runs on the node: the flag's "not serving", R15); ANA per listener; the mirror's `clean_start`,
  the evidence on which a new primary opens without the lease wait (below). The node's state file
  holds the term.
- **RPCs, planned handover:**
  1. Old primary: `nvmf_subsystem_listener_set_ana_state {..., ana_state: "inaccessible"}` per
     namespace group.
  2. Old primary, per gate, the release (the gate design has no detach, gate DESIGN 15 point 4):
     `dnv_gate_set_mode {name: <gate>, mode: "fail_all", nvme_sct: 3, nvme_sc: 2}`, then
     `dnv_gate_suspend {name: <gate>, deadline_ms: 5000, action: "fail", nvme_sct: 3, nvme_sc: 2}`
     (new IO fails by the mode, nothing queues; the IO in flight drains and the base is closed;
     after the deadline the gate is `no_base` and fails IO with ANA Inaccessible).
  3. Old primary: over several slices `dnv_stripe_delete {name: <stripe>}` per volume, once
     its gate has closed its base; then `bdev_lvol_unload_lvstore {lvs_name: <lvs>}` per slice
     (clean), once every gate of the slice has closed its base and every stripe is gone.
  4. Old primary: `dnv_concat_delete {name: <concat>}`; `dnv_mirror_stop {name}` per mirror (each
     writes the orderly stop to its legs, so that the next start is clean; once the last mirror of
     the pool has left `running`, the node's lease flag for the term reads "not serving");
     `bdev_nvme_detach_controller {name: <leg>}` per leg.
  5. DNs: fence for the new term (R3).
  6. New primary: bring-up (R12) with clean starts and a clean load; `dnv_gate_set_lease`, then
     `dnv_gate_attach` (a gate still `suspended` from an earlier release on this node, before its
     deadline: `dnv_gate_resume {name, base}`), then `dnv_gate_set_mode {mode: "pass"}` if a
     release left it `fail_all`; then the agent's step 13 (decision row 139 of
     [DECISIONS.md](../DECISIONS.md)): in a pass whose fence confirmed every leg of the pool,
     `dnv_mirror_get` of every mirror of every slice, and if each one runs under t and reports
     `clean_start` true,
     ANA optimized at once (the timeline's `lease_skipped`, with the mirrors and the legs);
     otherwise ANA optimized one lease and the margin after the last fence confirmation
     (`lease_waited`, its `evidence` saying why the wait was not skipped). The lease is the pool
     record's, fixed when the pool was made (section 1).
- **RPCs, takeover from a dead primary:** a new term t; R12 bring-up with unclean starts (the old
  primary never stopped its mirrors in order: no evidence, so the lease wait of step 6) and a
  dirty load (R30); gates and the wait as in step 6. A DN down at the takeover holds the
  term back only while it holds a leg given to a start (a leg the newest superblocks call
  healthy, or the start is refused): the lease wait needs the confirmations of the legs given to
  a start or create of the term, and counts from the pass's latest confirmation; the DN's legs,
  back later, are attached and re-added (R7; section 5, working choice 20 of the leg
  cases).
- **RPCs, deposed primary (alive, fenced):**
  1. `dnv_mirror_freeze {lease_group: <pool>, term: <t old>}` (or the lease was lost already).
  2. ANA inaccessible per namespace group; per gate the release of handover step 2; over several
     slices `dnv_stripe_delete` per volume (one a gate still holds stays: the abandoned
     unload ends anyway, the stripe letting its members go, and writes nothing).
  3. `bdev_lvol_unload_lvstore {lvs_name: <lvs>, abandon: true}`, repeated until `true` or -EIO.
  4. `dnv_concat_delete`; `dnv_mirror_delete {name}` per mirror; `bdev_nvme_detach_controller`.
- **The lease wait skipped on evidence** (decision row 139; `cn.start_evidence`, the agent's step
  13). The wait guards against a deposed primary that is
  still alive and answers host commands that need no leg IO (a read of an unallocated cluster
  returns zeros from memory), which the DN fence does not stop, until its lease flag is set
  (section 1, the freeze bound). A clean start under the new term shows that the mirror's
  instance before it stopped in order (every start writes a superblock with the orderly stop
  cleared to every healthy leg, or fails) and that nothing started that mirror again before this
  start; and with no mirror of the pool running on the old primary its gates fail every IO bound
  for a base, whatever its agent did (the flag's "not serving", R15: the guard in the data
  plane). So the wait is skipped only when every mirror of every slice of the pool runs under the
  term and reports `clean_start` true, read from the mirrors' status at that moment, after a
  fence pass that confirmed every leg; the status keeps it for the instance's life, so a later
  pass and a restarted agent decide alike. Anything else waits: a pool's first bring-up (its
  mirrors are created, not started), a takeover (unclean starts), a takeover by a restarted
  primary, a forced start, a leg not fenced in the pass. The store's clean flag is no evidence
  (it is cleared only at the first metadata write after a load, so a killed primary that wrote no
  metadata leaves it clean), nor is the old primary's report of its release.
- **What a clean start does not show.** It shows only that the instance just before it stopped in
  order, and that instance need not be the deposed primary's. Two paths defeat the evidence: two
  hops (a new primary hands the pool on to a third node while it still waits, its release stops
  every mirror in order, and the third starts clean while the deposed primary can still answer
  zeros), and a stop and start in order under a term not yet served. No lab or kit flow takes
  either, and neither is closed: the paths, the candidate closes and the recommendation are
  [open_questions.md](../../open_questions.md) A1.
- **Confirm:** handover: `dnv_gate_set_mode` answers `true`; `dnv_gate_suspend` answers
  `{queued, drain_ms}` (or -ETIMEDOUT: the drain outlived the deadline, the release goes on); gate
  `state` `suspended`, then `no_base` after the deadline; on the new primary
  `dnv_gate_set_lease` answers `lost` false before the attach; unload `true`; each
  `dnv_mirror_stop` `true` (orderly: the next start is clean, `resync.active` false; a stop that
  ends without the orderly-stop flag makes the next start unclean, and the handover then waits);
  each `dnv_mirror_start` of the new primary answers `clean_start` true, and its `dnv_mirror_get`
  keeps it, with `term` = t, `lease.held` true and `lease.serving` true; its timeline
  `lease_skipped` and no `lease_waited`; `nvmf_subsystem_get_listeners`
  `ana_states[].ana_state` `optimized` on the new primary, `inaccessible` on the old. Takeover:
  `clean_start` false, `lease_waited` and no `lease_skipped`, optimized no earlier than one lease
  and the margin after the last fence confirmation. Deposed: `dnv_mirror_get` `state` `frozen`,
  `lease.held` false; `dnv_gate_get` `lease.lost` true; unload `true` or -EIO; DN
  `bdev_get_iostat` of each side shows no write after the fence confirmation.
- **On failure:** a fence not confirmed: attach nothing over that DN; its mirrors wait and the
  namespaces stay inaccessible (the host's IO waits). A start refused -EAGAIN: wait for the named
  legs, or R9. Unload -EBUSY/-ENOMEM: retry (with `abandon`, the store already writes nothing). A
  re-promoted node first tears down whatever an earlier term left, and refuses a desired state with
  a lower term than its file's.
- **State:** exists.
- **Lab:** `cn.CnAgent.release`, `cn.CnAgent.depose` and `cn.CnAgent.check`; the worker's steps
  `failover.handover`, `failover.takeover`, `failover.cut`, `failover.watch` and
  `failover.readd_out_legs` ([lab/dnvlab/failover.py](../../lab/dnvlab/failover.py)); the
  failover cases (sections 6.14 to 6.16) `flows_m5.planned_handover` (`lab.planned_handover`: the
  release's exact RPCs, clean starts and load, no lease wait (skipped on the clean starts) and
  the pause), `flows_m5.takeover`
  (`lab.takeover`: kill -9 under the fresh-cluster writer, the dirty load, the takeover time; a
  fence held at one DN; three pools and one CN cut off by packet drops) and
  `flows_m5.deposed_primary` (`lab.deposed_primary`: the "writes nothing to a leg" proofs, a hung
  primary, a stale stack torn down first). Each failover runs under the host check
  (`hostcheck.HostCheck`: both hosts' journaled loads verified twice; no failed IO at the kernel
  host, and none at the host process but as its ANA transition timeout explains them,
  `hostcheck.anatt_explains`; no kernel I/O error line, IO-queue command timeout or no-space
  line) and its pause guard (`flows_m5.pause_guard`: the kernel host's longest IO and the host
  process's longest time without a successful IO below the host IO timeout plus the time the case
  itself holds the failover). Every promotion checks, per pool, the lease step by the rule the
  new primary's own mirrors call for, read apart from the agent's bookkeeping
  (`failover.mirror_statuses`, `skip_expected`), in the fence pass the agent decided in (the last
  one before its `lease_skipped` or `lease_waited`, `failover.decision_pass`): when every mirror
  started clean under the term and that pass confirmed every leg, `lease_skipped`, no
  `lease_waited`, and the listener optimized no earlier than the last fence confirmation, by the
  timeline and by the DNs' own confirmation times (`lease_skip_problems`,
  `open_after_fence_problems`); otherwise the wait (one lease plus the 3 s margin after the last
  fence confirmation, read from the agent's timeline and again from the DNs' own confirmation
  times against the RPC that set the listener optimized), and a `lease_skipped` is a problem that
  names the mirrors (`lease_problems`). A caller states the rule it expects (`expect`):
  `failover.handover` the skip; `failover.takeover` (by default) and the deposed, stale-stack,
  forced and same-cntlr promotions the wait. Then the attaches of the pool's legs after the
  fence; the timings go to `flow.json` (`failover.timing`: each step after the fault, `total_s`).
  The hazard itself (decision row 142): the kit's case `x_stale_read`, in its matrix `failover`
  only ([perf/README.md](../../perf/README.md)), runs the lab's `hazard.run_part`
  ([lab/dnvlab/hazard.py](../../lab/dnvlab/hazard.py)): reads of one never-written block through
  the old primary's own gate, 20 ms apart, against one O_DIRECT write of that block through the
  new primary once its path is optimized, and the check that no read started after the write
  completed returns zeros; four parts, each on a fresh pool: 1, an unclean takeover with the old
  primary cut off but alive (a 15 s lease), the wait kept; 1n, the same with a new primary whose
  agent's margin is minus the lease, so that it opens at once: the check must report a stale
  read; 2, a clean handover, the wait skipped, the old gate without a base; 3, every mirror
  stopped under a live gate on the old primary: its gate fails the read from the last stop on
  ("not serving", R15) and the new primary skips the wait. Part 3 holds only if the old gate is
  still live after the stops, `active`, in mode `pass`, its base there and not being removed, its
  lease set and not lost, so that the failures show the flag's "not serving" and nothing else
  (`hazard.gate_after_problems`). The kit's `x_failover` also holds each handover row to the
  skip and each takeover row to the wait
  (`extended.lease_problems`). Expected: the matrix `failover` passes (the regression runs it on
  the release stage), every part of `x_stale_read` holding and part 1n reporting its stale reads.
  `lab.data_bitmap` restarts the primary's process and brings the pool up under the next term,
  without the failover checks. At four slices: the release's and the deposed teardown's exact
  RPCs delete every volume's stripe after the gates and before the stores; every promotion is
  held to the build's order (every slice's store, then the stripes, then the gates:
  `failover.build_order_problems`). Parity: P-05, P-56 to P-64.
  A pool that serves no namespace (decision row 75) has no listener to set optimized, so the
  promotion checks above cannot judge its takeover. Its readiness signal is
  the term served: the agent's timeline event `lease_waited` for the new term, written right
  after the term file's `served` mark (step 13), which an agent reads without a listener.
  `flows_m10.takeover_unserved`, in `lab.transfer` (6.36), kills the primary of such a pool and
  holds that event to the rule the promotion checks hold `ana_optimized` to (one lease and the
  margin after the last complete fence pass, by the agent's timeline and by the DNs' confirmation
  times), then compares every group's legs raw (`oracle.compare_legs`). A takeover of a clone's
  destination in mid-clone (`lab.clone_takeover`, 6.38) and a handover of a clone's source pool
  (`lab.clone_source` (b), 6.39; of a transfer's in `lab.transfer`) run the promotion checks as
  above.
  `flows_m11.single_path` (`lab.single_path` (a), 6.42): the lane's kernel host on one
  path, to the primary only; the primary cut from the lab and the standby promoted; a write in
  flight through that path waits through the deposed teardown, still in flight 8 s later, and
  completes, without an error, once the host has a path to the new primary. Parity: P-59. The
  campaign (6.43) kills, stops or cuts the primary under load in most of its scenarios.
- **Difference:** (8), (12): restarting a node's `dnv_tgt` fails over every pool on it. (15): a
  role change sets the listener's state for each namespace's own ANA group. (17): a host on a
  single path to a deposed primary waits until it has a path to the new primary.

## R29. Standby: connected legs, parked namespaces

- **main:** a standby keeps the NVMe connections to every leg and the leg devices, each volume's
  dm-error and each namespace's ns-dev on it, and the host-facing objects with every namespace
  inaccessible; no md, pools, thin volumes or raid0s.
- **SPDK:** the standby holds only the host-facing subsystem (same NQN and identity, its own cntlid
  range) and one gate per namespace with no base, same UUID and size as on the primary; listener
  inaccessible. It connects no leg: a DN admits only the current term's primary. Legs are attached
  at takeover, and the takeover time is measured.
- **RPCs (standby):**
  1. `dnv_gate_create {name: <gate>, uuid, num_blocks, block_size: 4096}` (no base).
  2. R16 steps 1 to 4, with `ana_state: "inaccessible"`.
- **Confirm:** `dnv_gate_get`: `state` `no_base`, `base` null. `bdev_nvme_get_controllers`,
  `dnv_mirror_get`, `dnv_concat_get` and `bdev_lvol_get_lvstores` empty.
  `nvmf_subsystem_get_listeners` `ana_states[].ana_state` `inaccessible`. On the DNs,
  `nvmf_subsystem_get_controllers` lists no `hostnqn` of the standby.
- **On failure:** a gate created with another size or UUID than the primary's: the host disables the
  path; delete and create it again.
- **State:** exists.
- **Lab:** `flows_m5.standby` (`lab.standby`), section 6.13: the standby's exact
  calls (`nvmf_create_subsystem`, `dnv_gate_create` without a lease, `nvmf_subsystem_add_ns`,
  `nvmf_subsystem_add_listener` inaccessible, the hosts), its gate `no_base` with no lease and the
  primary's size and UUID, a read through it answered ANA Inaccessible (3/0x02), no DN admitting its
  host; a standby added to a pool that serves (`model.Record.add_cntlr`) joining the head without a
  pause; its process killed and started again. `lab.pool_create_delete` checks that the
  standby holds no stack object and that no DN admits its host. Parity: P-10, P-42 to P-44.
- **Difference:** (9).

## R30. `thin_check` on a pool that needs it

- **main:** a commit over a broken array leaves the pool `needs_check`; the primary runs
  `thin_check` before it loads it, and damaged metadata is refused.
- **SPDK:** a store not unloaded cleanly is recovered at load by reading every metadata page, with
  strict checks (the fork): damaged metadata is refused with -EILSEQ, and the store is unloaded
  before the answer. `force_recover` makes a load recover (scan) a store even when its clean flag is
  set. Every lvol store load that recovers takes the batched scan (fork changes 61 and 62,
  upstream reviews 29524 and 29525; decision row 137; `recovery_qd` 16, no switch): the region
  in chunks of up to 256 pages with up to 16 reads in flight, then the
  chains of the blobs found, the masks rebuilt serially; a failed read or invalid metadata fails
  the load, a memory shortage falls back to the serial scan.
- **RPCs (CN):**
  1. `bdev_lvol_load_lvstore {bdev_name: <concat>}`; with `force_recover: true` when the agent
     distrusts a clean flag (for example after a forced mirror start).
- **Confirm:** the answer `uuid`, `name`, `lvols_found` = `lvols_opened`. Its time grows with the
  metadata size: in the AWS figures, measured with the serial scan at ratio 100, the dirty load is
  the largest part of a takeover ([MEASURED_VALUES.md](../MEASURED_VALUES.md) 2.1 and 2.4). The
  CN's process log has one `Performing recovery on blobstore: ... recovery_qd=16` line per dirty
  load, followed by `Starting batched blobstore recovery: md_len=...` and `Batched blobstore
  recovery completed: roots=...`, and no `Falling back to serial blobstore recovery` line; some
  fall-backs log nothing, so the batched lines must be there
  ([open_questions.md](../../open_questions.md) B10).
- **On failure:** -EILSEQ: nothing is served; the pool goes to a person. -EBUSY: a load or create is
  in progress: wait for its answer. The store's inspector (`bsinspect.py`) reads the metadata
  offline.
- **State:** exists.
- **Lab:** `flows_m5.takeover` (`lab.takeover`) part (a), section 6.15: between the
  kill and the promotion the metadata mirror's resync source leg (its superblocks) is imaged and
  `bsinspect.py` checks it (`super` signature and CRC with `clean=0`, `md0`, `chain` per volume);
  the new primary's load is the only dirty one ("Performing recovery on blobstore" once) and
  answers `lvols_found` = `lvols_opened`; nothing is made again. `lab.data_bitmap` loads the
  store dirty after a kill -9, without `bsinspect.py`. Every takeover scenario of the campaign
  ends in a dirty load and `bsinspect.py` on every slice's store (6.43). A damaged page refused:
  **not run**; no case and no campaign scenario (decision row 128) damages a metadata page
  ([open_questions.md](../../open_questions.md) C6). Parity: P-67.

## R31. Park a namespace

- **main:** the ns-dev is reloaded onto the volume's dm-error and the namespace moved to the
  inaccessible ANA group; the host keeps its device and its IO waits.
- **SPDK:** the listener's ANA state for the namespace's group to inaccessible, then the gate in
  fail-all mode with ANA Inaccessible.
- **RPCs (CN):**
  1. `nvmf_subsystem_listener_set_ana_state {nqn: <nqn>, listen_address: <listen>, ana_state:
     "inaccessible", anagrpid: <ns_idx>}`.
  2. `dnv_gate_set_mode {name: <gate>, mode: "fail_all", nvme_sct: 3, nvme_sc: 2}`.

     **2a.** On the primary, when the gate is `active` or `held` with a base:
     `dnv_gate_suspend {name: <gate>, deadline_ms: 10000, action: "resume"}`, then `dnv_gate_resume
     {name: <gate>}`. The mode change answers once every channel has the new mode, without waiting
     for the writes already past it; the suspend's drain waits for them, so a park reported done has
     every cluster they allocated mapped (P-41: a clone's has-data read follows a park). The row
     says `drained (<drain_ms> ms)`.
  3. Unpark: `dnv_gate_set_mode {name: <gate>, mode: "pass"}`, then ANA `optimized`. The record
     refuses the unpark of a namespace whose volume a transfer exports (R24).
- **Confirm:** `dnv_gate_get` `mode.mode` `fail_all` (then `pass`); `nvmf_subsystem_get_listeners`
  `ana_states[].ana_state` for the group.
- **On failure:** `set_mode` -ENODEV: no such gate (the converge creates it). A park is never a
  namespace removal.
- **State:** exists.
- **Lab:** `flows_m5.park` (`lab.park`), section 6.19: a namespace parked
  (`model.Record.set_parked`; the agent sets the group inaccessible, then the gate fail_all, before
  any attach) for the host IO timeout plus 5 s while another namespace of the subsystem goes on
  without a pause: its head stays, its IO waits at the host and completes after the unpark (mode
  `pass`, then `optimized`), no I/O error line; parked across a handover; parked wins over
  read-only. Parity: P-52.
- **Difference:** (15): the namespace stays in its own ANA group, whose state changes; it does not
  move to another group.

## R32. Read-only level (dm-flakey)

- **main:** each ns-dev is reloaded onto a dm-flakey table that fails writes, on the CN only.
- **SPDK:** the gate's fail-writes mode: reads pass, writes, unmaps and Write Zeroes fail with the
  given status.
- **RPCs (CN):** `dnv_gate_set_mode {name: <gate>, mode: "fail_writes"}` (status optional; default
  0/0x06 Internal Device Error, a working choice of gate DESIGN 15 point 1); back:
  `{mode: "pass"}`.
- **Confirm:** `dnv_gate_get` `mode.mode` `fail_writes`.
- **On failure:** `pass` is refused while the base is attached read-only (a transfer gate, R24):
  expected, it stays fail-writes.
- **State:** exists.
- **Lab:** `flows_m5.read_only` (`lab.read_only`), section 6.20: at `readonly`
  the primary sends exactly `dnv_gate_set_mode {mode: "fail_writes"}` (the standby and the DNs
  nothing); reads through both hosts return the journals' data; a write, an unmap and a Write
  Zeroes through the SPDK host fail with 0/0x06 and the kernel host's with EIO; the legs' write
  counters and bytes do not change; across a handover the new primary sets `fail_writes` before its
  listener opens. Parity: P-53.

## R33. Level ladder (tear the stack down layer by layer)

- **main:** the pool's level tears down one more layer per step (read-only, clones, thin pools,
  groups, migrations, side exports); lowering it builds them back.
- **SPDK:** ordered teardown by RPC, one rung at a time; climbing back is the converge (R36).
- **RPCs, rungs from the top (CN unless named):**
  1. Read-only: R32.
  2. No clone: R23 step 8 (views and source dropped; an unfinished clone stays degraded).
     In the agent (`clones.active_level`), from `no_clone` down the hydrator stops and nothing
     is hydrated or detached: at `no_clone` (step 12b), at every level without stores
     (`no_thinpool` and below), and on a jump straight to `no_redund` or lower (R23, On
     failure); the gates take `fail_writes`, as at `readonly`; a
     clone's views and source controller stay until rung 3 has unloaded the stores and go
     right after them (detaching the source while an esnap clone is open would hang its
     unregister), so a clone not finished is not degraded at this rung; a transfer's export
     (R24) stays, read-only as always.
  3. No store: the gate release of R28 handover step 2 per gate; over several slices
     `dnv_stripe_delete` per volume; `bdev_lvol_unload_lvstore` per slice; `dnv_concat_delete`.
  4. No mirrors: `dnv_mirror_stop` per mirror.
  5. No leg attach: `bdev_nvme_detach_controller` per leg.
  6. No DN export: DN `nvmf_delete_subsystem {nqn: <leg_nqn>}` per leg.
  7. Disabled: nothing of the pool on any node but its sides (and, for a pool delete, DN
     `bdev_lvol_delete` of each side).
- **Confirm:** at each rung `bdev_get_bdevs`, `nvmf_get_subsystems` and `bdev_nvme_get_controllers`
  show exactly the expected set; climbing back, the store loads clean (`bdev_lvol_load_lvstore`
  answer) and every mirror starts clean.
- **On failure:** a step that cannot finish (a DN partitioned, a bdev claimed by something else) is
  reported and retried by the next pass; the CN side finishes regardless of a DN that is away.
- **State:** exists.
- **Lab:** `flows_m5.teardown_ladder` (`lab.teardown_ladder`), section 6.21:
  `readwrite` to `no_thinpool` and back under the host check (the hosts wait, the store loads
  clean); every rung down to `disable` and back with each node's objects exact
  (`flows_m5.ladder_expect`: going down the CNs converge first, going up the DNs first); teardown
  under IO, with a stopped DN (only its legs' fences fail, its legs come back out with a saved map
  and are re-added) and with a leg bdev claimed by a passthru made by hand (the mirror's start
  refused naming it until it goes; a detach takes it with the leg). At four slices: a concat, a
  store and an lvol per slice, and a stripe per volume until the `no_thinpool` rung deletes it.
  Parity: P-54, P-55.
  `flows_m11.single_path` (`lab.single_path` (b), 6.42): the lane's kernel host on one path
  to the primary; the pool set to `no_thinpool` with a write in flight: the write is still in
  flight 8 s later and completes, without an error, once the level is back at `readwrite`.
- **Difference:** (16) of section 4: at the teardown levels a host waits.

## R34. Discard and Write Zeroes from the host

- **main:** host discards free whole blocks in the thin pool and pass down to the legs (not while a
  leg has two sides); dm-striped splits them per slice; Write Zeroes passes through the dm targets.
- **SPDK:** the gate, stripe, concat and mirror pass unmap and Write Zeroes down as the same
  commands; a thin lvol with no parent frees whole clusters on unmap (a clone of a snapshot frees
  none). With a snapshot, the origin and the snapshot volume are both clones of the hidden
  snapshot below them: a discard on either frees nothing, and a discarded range may keep reading
  its old bytes, until one of them is deleted and the GC merges the hidden snapshot away
  (the difference (14), section 4; R22). No RPC: the agent only watches. During a clone a
  discard of a cluster the clone has not copied yet frees nothing and is not remembered: the
  hydration copies the cluster later and it reads the source's bytes (the difference (18),
  R23); a write after the discard is never undone (P-78).
- **RPCs:** none. CN reads `bdev_lvol_get_lvstores`, `bdev_lvol_get_allocated_clusters`.
- **Confirm:** `free_clusters` up by the whole clusters a discard covered;
  `bdev_lvol_get_allocated_clusters` `allocated_clusters` down by the same (and
  `bdev_lvol_get_lvstore_used_clusters` `used_clusters`); `dnv_concat_get` `members[].unmaps`,
  `members[].write_zeroes`; `dnv_mirror_get` `counters.unmaps`, `counters.write_zeroes` (a host's
  Write Zeroes raises it and leaves `counters.writes` unchanged); `bdev_get_iostat`
  `num_unmap_ops` on the legs.
- **On failure:** none to handle. Whether a deleted volume's clusters reach the DN as unmaps is
  observed, not relied on.
- **State:** exists.
- **Lab:** `flows.discard` (`lab.discard`): F3, F4 and `free_clusters` after an aligned 4 MiB
  discard (4 clusters freed) and a 512 KiB one (none), `fstrim` after a file, a deleted 64 MiB
  volume, the unmap counters recorded; `flows.host_io` (`lab.host_io`): `blkdiscard -z` reaches the
  data mirrors as Write Zeroes and reads back zeros. With a snapshot (6.32):
  `lab.snapshot_diverge` asserts that a whole-cluster discard on the origin of a cluster it holds a
  copy of changes neither `free_clusters` nor the origin's own `num_allocated_clusters` (F4, which
  counts the hidden snapshot's clusters too, is recorded), so that a change of (14) is noticed.
  At four slices (`flows.discard_plan`): four clusters written in every slice, then an aligned
  discard of 4 x 1 MiB frees one cluster per slice, one unit short frees on slices 0 to 2 only,
  an aligned 1 MiB frees one cluster on one slice, a 512 KiB one nothing (F3, F4 and
  `free_clusters` of every slice's store, as the stripe's map predicts);
  `fstrim` and the deleted volume per slice. Parity: P-33, P-34, P-36. During a clone (6.37):
  `lab.clone` discards a cluster not copied yet and then writes it (the write stays,
  P-78), and discards another alone (it reads the source's bytes after the copy, (18)).
- **Difference:** (14): with a snapshot, a discard frees nothing. (18): during a clone, a discard
  of a cluster not copied yet is not remembered.

## R35. Status read from the kernel

- **main:** `dmsetup status` lines, md sysfs, nvmet configfs, parsed by the agents into their
  reports.
- **SPDK:** one JSON status call per module; the agent's "pool sound" check reads them.

  | Object | Call | Fields that say "sound" |
  |---|---|---|
  | mirror | `dnv_mirror_get` | `state` `running`; every member `legs[].state` `healthy`; `resync.active` false; no `fill`; `lease.held` true |
  | concat | `dnv_concat_get` | `state` `online`; every `members[].state` `present`; `operation` null |
  | store | `bdev_lvol_get_lvstores` | `free_clusters` above 0 (the growth mark is R19's); `used_md_pages` below its mark (80%); `md_size` = member 0's `size` |
  | lvols | `bdev_lvol_get_lvols` | each volume present, `is_degraded` false |
  | gate | `dnv_gate_get` | `state` `active`, `mode.mode` `pass`, `queued` 0, `hold` null, `lease.lost` false |
  | stripe (several slices) | `dnv_stripe_get` | `state` `online`; `members[].bdev` the volume's lvols in slice order, each `state` `present`; `unit` and `size` the record's; the gate's `base` the stripe |
  | legs | `bdev_nvme_get_controllers` | `ctrlrs[].state` `enabled` |
  | export | `nvmf_get_subsystems`, `nvmf_subsystem_get_listeners` | identity as desired; `ana_states[]` per role |
  | DN | `bdev_lvol_get_lvstores`, `nvmf_subsystem_get_controllers` | sides present; only the current primary's `hostnqn` |

- **RPCs:** the calls above, read only.
- **Confirm:** the table.
- **On failure:** each unsound field leads to its row: a leg (R5, R7, R8), the store (R19, R20), a
  gate hold (R15), a lost lease (R28).
- **State:** exists.
- **Lab:** `status.pool_sound` at the end of every case (`flows.finish`), with
  `flows.model_problems` against the record; `flows.status` (`lab.status`) reads every status call
  on every node and breaks one item at a time (a parked gate, a listener's ANA state, a stray host
  on a leg export, a failed leg, a full store): the predicate names each, and the converge or a
  re-add repairs it. At four slices the model holds a stripe per volume, online with the
  record's members, unit and size, the primary's gates on it, and a sixth break deletes the
  volume's stripe under its suspended gate: the predicate names the stripe missing and the
  gate's base not the stripe, and the converge makes the stripe again.
  Parity: P-79.
- **Difference:** (11).

## R36. Idempotent converge and sweep by deterministic names

- **main:** each agent converges its node to the desired state (probe, build what is missing, sweep
  what is not wanted) by names it can decode, leaving foreign objects alone; a restart changes
  nothing; a stale request is refused.
- **SPDK:** the same in the lab, per node role, over the status calls; names are deterministic and
  decodable; SPDK keeps no creation time, so the lab records when it first saw an orphan in the
  node's files (`seen.json`) and sweeps it after the grace; what a syncup change dropped goes at
  once.
- **RPCs:**
  1. Probe, read only: `bdev_get_bdevs`, `bdev_lvol_get_lvstores`, `bdev_lvol_get_lvols`,
     `dnv_mirror_get`, `dnv_concat_get`, `dnv_gate_get`, `bdev_nvme_get_controllers`,
     `nvmf_get_subsystems` (DN: the same less the CN modules).
  2. Build what is missing, in the order of R1, R3 (DN) and R12, R18, R16 (CN).
  3. Resume what is half done: a gate left suspended (`dnv_gate_resume`), a mirror stopped
     (`dnv_mirror_start`).
  4. Sweep dnv-named orphans past the grace, in the order of R33; never touch a name that does not
     decode.
- **Confirm:** after a restart with nothing changed, the converge issued only read methods; the
  probe after a build shows the desired set.
- **On failure:** a desired state with a term below the node's file is refused and changes nothing.
  A step that fails is retried at the next pass; the error names the object.
- **State:** exists.
- **Lab:** `dn.DnAgent.converge` and `cn.CnAgent.converge`; `flows.converge_idempotent`
  (`lab.converge_idempotent`): a second converge, one of new revisions with nothing changed, and one
  by new agents over the same files issue only read methods on every node (each agent's client
  refuses any other) under host loads; lower revisions and a lower term are refused and change
  nothing. `flows.dn_role` (`lab.dn_role`), the DN's sweep: a leg subsystem and a side lvol made
  by hand that no side file names go only once first seen more than the grace ago; a foreign
  subsystem, another cluster's leg subsystem, an NQN in dnv's namespace that decodes to nothing
  and a foreign lvol in the DN's store are left. `flows.converge_sweep` (`lab.converge_sweep`,
  section 6.12): leg exports left half made finished by the DN converge; the CN's sweep of
  hand-made orphans past the grace, nothing it cannot attribute touched; a gate suspended by hand,
  a slice left half torn down and a mirror stopped under its concat, each resumed by the next
  converge under host loads; the lab stopped for three minutes under the hosts' writers, then new
  agents reading only. Parity: P-65, P-66, P-80, P-81.

---

## 4. Deliberate differences from `main`

Accepted in row 25 of [DECISIONS.md](../DECISIONS.md), with rows 89 (14), 87 (15), 88 (16) and
(17), and 136 (18). Each is recorded in the rows named, with no lane test of `main`'s behaviour.

| # | Difference | Rows |
|---|---|---|
| (1) | No write cache; an acknowledged write is durable (`main`: volatile cache, commit on flush or about once a second) | R13, R16 |
| (2) | A full pool fails writes with Capacity Exceeded (`main` queues) | R21 |
| (3) | Volumes expose 4096-byte blocks (`main`: 512-byte disks) | R1 |
| (4) | The store's metadata does not grow | R20 |
| (5) | A leg moves by `replace_leg`, the copy through the CN; no two-path legs | R26 |
| (6) | No retired legs and no bad-block ranges in the data plane | R8, R10 |
| (7) | The mirror's deadline, status and scrub replace the health-block probe | R5 |
| (8) | The fence is a stored term plus host removal on the DN, and term plus lease in the mirror | R3, R28 |
| (9) | A standby connects legs only at takeover; takeover time is measured | R29 |
| (10) | Only the store's metadata region and the mirror's superblock area are zeroed | R2 |
| (11) | Status is SPDK-shaped JSON, not `dmsetup` or md strings | R35 |
| (12) | Restarting a node's `dnv_tgt` fails over every pool on it | R28 |
| (13) | Mirrors have 1 to 3 legs (`main`: 2) | R6 |
| (14) | While a volume has a hidden snapshot below it (the origin and its snapshot volume both exist), a host discard on either frees no cluster and a discarded range may keep reading its old bytes; dm-thin unmaps the block from the discarding volume. Space comes back when one of the two is deleted | R34, R22 |
| (15) | One fixed ANA group per namespace (`anagrpid` = the namespace's index), and a role change sets the listener's state for that group (`main`: three fixed ANA groups per port, a role change moves the namespace's group). Changing a namespace's group needs a subsystem pause, which waits for held IO | R16, R28, R31 |
| (16) | At the levels `no_thinpool` down to `no_side` a host waits (the gates without a base, the listener inaccessible: a path status) until the pool is back; `main` keeps the namespaces on dm-error and the host gets IO errors. Shown for both hosts by `lab.teardown_ladder` (a) and for a Linux host on a single path by `lab.single_path` (b), at `no_thinpool` | R33 |
| (17) | A host with a single path to a deposed primary waits (ANA Inaccessible, then no usable path) until it has a path to the new primary, and its write completes there; `main`'s host fails the write with a target error. Shown for a Linux host by `lab.single_path` (a) and for the lab's SPDK host process by `lab.deposed_primary` (e); an SPDK-based host fails the write at its ANA transition timeout (10 s) | R28 |
| (18) | During a clone, a host discard of a cluster the clone has not copied yet frees nothing and is not remembered: the hydration copies the cluster later, and it reads the source's bytes (`main`'s dm-clone marks a whole discarded region as copied: it then reads the destination's blocks, not the source's). A write after the discard is never undone (P-78, `main`'s known defect). No fork change | R23, R34 |

(14) needs no fork change: no small addition can mark a clone's cluster "deallocated, reads
zeros" without a format change. `lab.snapshot_diverge` asserts it (R34). (18) needs no fork
change either; `lab.clone` asserts it (6.37: a cluster discarded before its copy reads the
source's bytes after the detach).

**How (16) and (17) are shown.** No gate mode is added for them. A gate with no base, or whose
lease is lost, fails IO with ANA Inaccessible, a path status, so a multipath host queues where
`main`'s host gets an IO error:

- (16): `lab.teardown_ladder` (a), both hosts: at the levels `no_thinpool` down to `no_side` no
  host IO fails.
- (17): `lab.deposed_primary` (e), the lab's SPDK host process only: its retries meet ANA
  Inaccessible, then no usable path; the write completes on the new primary and never fails. Its
  listener is inaccessible for about 2 s of the wait; had that lasted the host process's ANA
  transition timeout (10 s), it would fail the write (section 6).
- Both, for a Linux host on a single path: `lab.single_path` (6.42) connects the lane's kernel
  host to the pool's primary on one path; a write in flight through it waits, still in flight
  after 8 s, and completes without an error (a) at a deposed primary, once the host has a path to
  the new primary, and (b) at `no_thinpool`, once the pool is back at `readwrite`.

A host setting, not a data-plane difference: a host cut from a subsystem's list keeps
its IO queued up to its `ctrl_loss_tmo` unless it sets `fast_io_fail_tmo` (the target refuses its
reconnects without DNR); `lab.host_cut` connects the cut host with `fast_io_fail_tmo` 5 to match
`main`'s "its next write fails" (R17).

## 5. Lab names, working choices and implementation notes

Where a design leaves a point open, the lab's CN agent, its worker and its cases make a working
choice. The lists below describe each as what the code does, with its reason; an item keeps its
number in its list, so that it can be cited ("working choice 3 of the leg cases"). The notes after
the lists say what some rows rest on. The points still open are entries of
[open_questions.md](../../open_questions.md); an item that has one points to it.

- **Lab names**: every row names its flow and its lane case, and section 6 describes each case.
  The suite `lab` runs 42 cases at one slice, `lab.<case>` (6.1 to 6.42), and 28 of them at four
  slices: the cases of `flows.py`, `flows_m5.py` and `flows_m7.py`, `lab.stripe_no_space`,
  `lab.clone` and `lab.clone_takeover` (the leg-operation cases, `lab.transfer`,
  `lab.clone_source`, `lab.clone_snapshot`, `lab.live_migration` and `lab.single_path` run at one
  slice only). The suite `campaign` runs thirteen scenarios, `campaign.<scenario>` (6.43). No Lab
  field says **planned**. Four checks of the parity list are **not run**: `bsinspect.py` of a new
  store's metadata region (P-03 (b), R2), the negative control with zero-on-allocate off (P-29,
  R13), and `bsinspect.py` with the IO statistics of the metadata mirror (P-30, R12)
  ([open_questions.md](../../open_questions.md) C8); and the damaged metadata page (P-67, R30),
  left out of the campaign with the campaign's other exclusions (6.43, "Not in the campaign";
  open_questions.md C6).
- **Working choices of the leg cases** (the CN agent's leg operations and the leg-operation cases
  of `flows_m6.py`):
  1. `wipe` on `dnv_mirror_replace_leg` (rows 84 and 133 of [DECISIONS.md](../DECISIONS.md)):
     the mirror's replace takes the optional `wipe` of add (mirror design issue 22; without it, a
     replacement side holding a valid superblock is refused -EEXIST) and the agent passes it on
     every replace (R26), which `lab.data_leg_replace` (e) shows; the lab's flows still prefill a
     new side's head before its export, for the controls of the raw compare.
  2. dn4's core: `0x8` (core 3, free of reactors) with `--cn-cores 1`, `0x40` (shared with dn3)
     with `--cn-cores 2`.
  3. A leg another lineage wrote is removed and added again with `wipe` by the agent at once
     (CONTRACTS 5 item 8), with a row ("another lineage") and the event `lineage_wiped`, not after a
     person's confirmation (R7; decision row 90), with one exception: when that leg's superblock
     carries a forced-start record, the agent waits for a person's confirmation (the lineage
     rule's working choices 1 to 4 below).
  4. The lab's loss guard on forced starts is kept as the worker's rule (R9); the Go worker would
     need the same (it reads the legs' superblocks).
  5. A forced start takes a fresh term by a promote, so the whole pool comes up again (R9).
  6. A converge's row for a fill in progress, or for an RPC that started one, is ok (the agent did
     its part; the worker follows the fill in the status), so that the checks of a converge's rows
     in the flows of `flows.py` and `flows_m5.py` pass while every converge re-adds the out legs it
     can reach; a row that waits for something outside (an unreachable leg, a busy slot) is
     pending, as the leg step's table in [lab/dnvlab/legs.py](../../lab/dnvlab/legs.py) has it.
  7. A leaving leg is removed at 3 used slots before the joining leg is added only while that
     joining leg has no slot yet; once it fills, the order is "add, then remove" (the leaving rows
     of the leg step's table; the narrow form keeps a 2-leg repair with its third slot filling
     from removing the old leg early). A leg removed is reported gone at the next pass, as the
     table's leaving row has it.
  8. The bytes cross-check of a fill (R26) counts a survivor's `bytes_written` from the fill's
     start, which the worker brackets by two readings, right before and right after the agent's RPC
     that starts the fill (a test hook of the CN agent before the RPC, `before_<event>`, and the
     timeline event's own hook after it), and the fill's end by the survivor's readings around the
     new leg's last one: the bound is 2 MiB around that window, whose own width (the host's writes
     during the RPC, a few milliseconds) is recorded. The window starts with the fill, and the agent
     issues the RPC inside a converge round, between the worker's polls: a count bridged by the
     worker's polls (the survivor's writes up to the first poll that saw the fill, as the upper
     side) would hold far more slack than the bound. A fill the agent starts again (its fill failed:
     the leg out with its missed map, or a joining leg's slot dropped; a later pass starts it again)
     is measured from its last start: before each later start the worker also reads the mirror's
     counters and the new leg's `bytes_written`; the fill's counts, bounds and bytes are those since
     its last start; each later start found the slot its RPC expects (a re-add: out; a replace:
     none; an add after the agent's remove: none, removed or empty); and, for a fill no fault was
     declared to hit, each earlier start copied at most what it missed right before it (one region
     more) or what an answer marked, and the worker made, earlier in the case, a fault that can
     leave the CN's controller of the new leg's DN resetting (`legflows.DN_FAULT_EVENTS`: a kill, a
     SIGSTOP or SIGCONT, a cut or a listener's removal, a restart, a delay set; not an injected
     error), so that a restart anywhere else still fails the case. What the leg missed when watched
     and the passes' bound take the watch's whole count. A fill starts again when the leg step
     re-adds a leg in the window in which `bdev_nvme` reads `enabled` during a reconnect, which
     `lab.leg_deadline` (e) can meet ([open_questions.md](../../open_questions.md) B8).
  9. `leg_deadline` (c), every leg cut for 1 s: the asserted bound on the longest pause is below
     the pool's leg deadline (the property P-15's short cut is about; 2 s by default, decision
     row 140), and about 0.9 s at least. Loopback TCP retransmits at 0.2, 0.6 and 1.4 s, so a 1 s
     cut stalls about 1.5 s, about 0.5 s below the 2 s deadline (6.24): little headroom,
     open_questions.md A6.
  10. P-17's foreign bytes go through `host.write_probe` (an existing O_DIRECT write), not a new
      `KernelHost.write_bytes`.
  11. P-25 for the metadata mirror: the agent starts a slice's mirrors in order and stops at the
      first one refused, so with the metadata mirror refused at the next term the data mirror
      does not run either; the "a running mirror" guard is proven on the forced mirror itself once
      it runs (both cases), and on the other mirror where it runs (`lab.data_forced_start`).
  12. The AllocWriter is paused across takeovers and the in-sync leg's death (a single write would
      time out across the outage); the SPDK host's journaled load runs through them.
  13. The AllocWriter runs only in bounded bursts out of its case's budget (64 clusters,
      `data_leg_replace` 48): 16 clusters (8 s) where a fault on a metadata leg
      waits for the next metadata write and the leg must then miss regions (`md_leg_fail_readd`
      (a) to (c), `data_leg_fail_readd` (a) and (d), `leg_deadline` (c) and (e), the forced starts'
      (a)), 8 into a metadata fill (`md_leg_replace` (b), `leg_repair`), the rest of its budget in
      `data_leg_replace` (d) (P-19). A resume the budget cannot cover is a set-up failure; the
      writer pauses itself at its quota and is never started twice. A catch-up phase waits until
      the out leg reports a missed region before its re-add (`md_leg_fail_readd` (a), (b), the
      forced starts' (a)).
  14. A data fill's control regions (regions outside the fill's bitmap, whose new leg must keep
      its old pattern) are chosen with the AllocWriter paused (F3 then is F3 at the compare) and
      from the highest free regions down (the store takes the lowest free cluster), after
      `data_leg_replace`'s preferred regions 15 and 20.
  15. `data_leg_replace` (a) asserts as a set-up condition that c*'s region held no used cluster
      before the held write, and the AllocWriter's verify checks c*'s cluster of v4 as another's
      write (its block, zeros elsewhere); `scrub` (c) does the same for its write into v4.
  16. The forced starts' (b) assert the agent's RPC order: every successful `dnv_mirror_add_leg` of
      C before the first successful `dnv_mirror_remove_leg` of B1 (R8's "add, then remove").
  17. The agent's start (`legs.start`): a member leg refused while joining legs were given is
      started once more without every joining leg (a joining side holding another array's
      superblock can win the start's reference-leg tie and make the member look foreign); refused
      again, it is an error row.
  18. The agent's remove and add of a leg another lineage wrote (choice 3): an add refused -ENOSPC
      or -EBUSY right after the remove is pending, not an error (the mirror answers a remove before
      the slot is empty), and the next pass adds; the event `lineage_wiped` is then recorded at the
      remove.
  19. A fill watch over several legs of one mirror (`_new_alone`'s compare re-adds) checks the
      compared or copied count against every answer it saw (each answer served at least one fill),
      not the last answer times the legs.
  20. The lease wait of a new term (the CN agent's step 13) needs the fence confirmations of the
      legs given to a start or create of the term only, so that a takeover with a DN down is
      served, but counts from the pass's latest confirmation of any leg, not from the given legs'
      latest: with every leg confirmed it is the rule the failover cases' promotion checks hold a
      promotion to (`failover.lease_wait_problems`), so no pass opens earlier than that rule
      allows. It joins the deferred opens (a pool that must wait opens after every pool of the
      pass is built) (R28).
  21. A case's own topology is its World's needs (a flow's `world_needs`, as `lab.takeover` uses
      them; the leg cases' from `flows_m6.M6_WORLD`: `dn4` on or off, whatever `--dn4` says); a
      need that is no lab option is refused.
  22. The host process's iostat goes through the client's `bdev_get_iostat` (`{names: [...]}`;
      SPDK v26.09 refuses `{name}`), and a firewall restore that leaves the table fails the case
      at once, as in `lab.takeover` (d).
  23. A leg case's SPDK host load fails no IO, but in the phases that keep every path
      inaccessible longer than the CNs' ANATT, a takeover by the same cntlr
      (`md_leg_fail_readd` (c), `data_leg_fail_readd` (d), `md_leg_replace` (c),
      `data_leg_replace` (f)) and the forced starts' part (b), where it may fail IO at the host
      process's ANA transition timeout only (`legflows.Loads.start(outage=True)`), judged by the
      failover cases' rule (`hostcheck.spdk_failure_problems`) with one addition: its error
      completions may hold ABORTED - SQ DELETION, the status of the commands in flight on a
      killed CN's qpairs, which `bdev_nvme` retries as a path error while any path may become
      available (section 6, the leg-operation cases). The kernel host may fail nothing,
      and the failover cases' host check keeps its rule. Those promotions run the failover cases'
      promotion checks (`failover.promotion_checks`: the lease wait from the agent's timeline and
      from the DNs' own confirmations, every attach after its DN's confirmation) with the agent's
      timeline judged by choice 20's rule (the first `ana_optimized` one lease and the margin
      after the last fence pass of any kind), and a takeover's phase the failover cases' guard on
      the host process's pause (the host IO timeout, plus the inspection a takeover holds).
  24. The "pool sound" predicate (R35) names a DN that is not running ("not running (its leg
      exports not read)") instead of failing on its socket, so that a takeover served with a DN
      down can be checked.
  25. A catch-up's count (P-11): the regions its slot showed missed right before the re-add (the
      worker's reading in the agent's hook), at most one more (a region a write first touched
      between that reading and the RPC), and exactly its fill's total: tighter than a bound by
      what it missed below and by the region count above.
  26. A fill's answer is checked against F3 as the worker reads it (`legflows.FillWatch`: before
      the agent's RPC, or at the watch's start, and after the fill): it holds every region F3
      mapped before and none F3 does not map after (allocation only grows inside these fills);
      the responder's own record of its read must also map to its answer. A data mirror's
      compare re-add must skip an interior hole as a copy must, and its compared regions are
      must-equal in the raw compare, as a copy's are.
  27. `lab.scrub`'s different bytes on one leg (P-16's (b)) come from an error bdev's
      `corrupt_data` on one write, which in SPDK v26.09 does not flip a byte of that write: the
      error bdev writes its corrupted copy at byte 0 of the bdev it wraps
      (`module/bdev/error/vbdev_error.c`, `vbdev_error_submit_request`:
      `spdk_bdev_write(..., corruption_buf, 0, corruption_buf_size, ...)`), so the leg misses the
      write (its blocks keep their old bytes) and its superblock slot A gets the corrupted copy.
      The lab keeps the injection (one leg still differs from the others in one region) and
      checks both effects: slot A holds no valid superblock (for a host write, exactly the host's
      block with the byte flipped), the leg's newest superblock is still the mirror's (an even
      generation lives in slot A: the stray would take it), and after the repair every leg holds
      the other legs' copy. SPDK's error bdev is a test tool and is not changed; the defect is
      reported in upstream draft 06 (decision rows 78 and 116; open_questions.md B7).
  28. A DN cut (`faults_m6.drop_dn`: `leg_deadline` (c) to (e), `md_leg_replace` (b)) drops the
      DN's leg listener by its address and port (`faults.listener_rules`), as the failover cases'
      cuts do, not every packet of the port on the shared network stack.
- **Working choices of the snapshot cases** (the CN agent's snapshots, `snapshots.py`, and the
  snapshot cases of `flows_m7.py`; also in [lab/README.md](../../lab/README.md)):
  1. A torn snapshot's volume stays in the record: the agent deletes the torn pieces (decision
     row 26) and takes the snapshot again, in the same pass when every delete answered, at a later
     instant (`main`'s "a try that fails is sent again"); `Volume.torn` counts the retakes (R22;
     decision row 91). The other reading would remove the volume from the record and fail the
     request.
  2. A discard on a volume that has a hidden snapshot below it frees no cluster and may keep
     reading its old bytes: the difference (14) of section 4 (decision row 89), with no fork
     change; `lab.snapshot_diverge` asserts it (R34, R22).
  3. The snapshot barrier is known to the converge: a take records it (`cn.CnAgent.barriers`) and
     step 12 leaves a gate in it suspended (the bullet "A converge resumes a suspended gate"
     below). It lives in the CN agent's memory only (decision row 92): a new agent object resumes
     the gate as any other, and the torn rule then finds the take torn or not.
  4. The snapshot events (the take's stages, the torn deletes, the aborts, the GC:
     `snapshot_suspended`, `snapshot_taken`, `snapshot_checked`, `snapshot_resumed`,
     `snapshot_clone`, `snapshot_made`, `snapshot_torn`, `snapshot_abort`, `snapshot_gc`) are in
     the CN agent's timeline, not in the RPC log (decision row 93: the shape for the Go port).
     Every snapshot case keeps every CN agent's snapshot events in its `flow.json`
     (`snapshot_events`, by CN; `flows_m7.Events`), read again before an agent object is replaced
     (`lab.snapshot_torn`'s K5 in the same process and K2'), so that a stopped agent's events are
     kept too, and at the end (also when the case fails).
  5. Step 11b runs after step 11 and before step 12, so a take in a takeover's pass comes before
     the gates attach and before the pass's deferred lease waits (step 13; the cut at the kill
     holds); the snapshot cases' handovers and takeovers (`failover.handover`,
     `failover.takeover`) run the failover cases' promotion checks per pool, the snapshot events
     in the same timeline; the snapshot cases need no World of their own (no addresses, no dn4).
     Their loads may fail no IO at either host, the SPDK host's included (in `lab.snapshot_torn`
     its load runs across each kill and takeover by the other CN, where the failover cases' rule
     fails none either), stricter than the failover cases' host check. Every load's longest
     pause is bounded: by the snapshot deadline for a load across a take, a merge or nothing else
     (every load of `lab.snapshot` and `lab.snapshot_diverge`, the merge's, `lab.snapshot_torn`'s
     K5 in the same process), by the deadline plus the converge for an agent stopped in its
     window (K2'), and, for a load across a takeover (`lab.snapshot_torn`'s K1, K2, K4 and K5
     with a kill), by the failover cases' takeover pause guard (`flows_m5.pause_guard`: T_io,
     30 s, plus the case's own time from the kill to the takeover): such a pause holds the lease
     wait and is longer than the deadline by its nature. A static check
     (`lab/tests/unit/test_calls.py`, `RECEIVERS`) holds the method calls of `snapshots.py`,
     `stripes.py` and `flows_m7.py` on the other modules' objects to their signatures.
  6. Every snapshot case serves a volume to both hosts, `lab.snapshot_delete_order` an unwritten
     16 MiB one beside the volumes it writes on the primary CN: the promotion checks
     (`failover.promotion_checks`) time a promotion's lease wait by the listener going
     optimized (the agent's `ana_optimized` event and the first `nvmf_subsystem_listener_set_
     ana_state` optimized record), and a pool with no namespace has no listener group to
     optimize, so a handover of it would fail them ("never went optimized"; 6.34). A takeover of
     a pool that serves no namespace is checked by the readiness signal of a term served, in
     `lab.transfer` (6.36; decision row 75): the signal in R28 and working choice 12 of clone and
     transfer.
- **Working choices for several slices** (the CN agent, the record and the flows at several
  slices; also in [lab/README.md](../../lab/README.md), and the stripe module's own in section 15
  of the stripe's DESIGN.md):
  1. Every pool keeps a stripe unit in the record, as `main`'s pools keep their stripe size:
     `main`'s `FitStripe` of 1 MiB at creation (`sizes.fit_stripe`: 1 MiB up to 4 slices, 512 KiB
     at 5 to 8, 128 KiB at 17 to 32); a pool has 1 to 32 slices. The syncup carries it
     (`stripe_unit`) only over several slices, so a one-slice syncup carries no unit; a saved
     record without a unit loads with 1 MiB. The agent never picks a unit: a syncup of several
     slices without one is an error row and no stripe (R14).
  2. A volume over N > 1 slices is a whole number of N x max(unit, cluster) (the stripe's DESIGN
     11), which with 1 MiB clusters is a whole number of N MiB; at one slice a whole MiB.
  3. Adoption compares what the stripe's DESIGN 11 lists: the members in slice order, the unit,
     the size, every member `present`, and the state `online`. The UUID is not compared (a stripe
     of the lab's name with the record's geometry shows the same blocks); a stripe in another
     state (a delete running) is a pending row, not an error. A stripe is reported to no record and
     noted in no made file: it holds nothing on disk, and every primary makes it again with the
     same name and UUID.
  4. The sweep deletes a stripe only once no gate holds it, on it or suspended with the action
     resume on it as its closed base (that gate's deadline would reopen it); it keeps an lvol that
     a listed stripe holds as a present member, and a store with such an lvol, as pending rows:
     the fork deletes a claimed lvol (the stripe's DESIGN 15, point 12), so the order is the
     protection.
  5. A teardown deletes the pool's stripes after the gates' release and before the stores. A
     release (orderly) stops at a stripe that will not go, as at a gate; the deposed teardown goes
     on with its abandoned unloads, which end anyway (the stripe lets its members go) and write
     nothing, and then counts as not done: the stripe, its members closed, is part of the pool's
     old stack (choice 3 never adopts nor heals it), so the next converge under a new term, or as
     a standby, runs the deposed teardown again (the gate's release, the stripe's delete) before
     it builds anything, and nothing is built under the new term meanwhile; once the pool is
     gone, the sweep deletes it. The sweep alone would not do: it keeps a stripe a syncup still
     wants, so the same cntlr promoted again under a new term would never serve the volume (at
     one slice the abandoned unload takes the gate's base, the lvol, and the bring-up attaches the
     new one).
  6. A slice re-stacked in place (the re-stack, `lab.converge_sweep` (e)) deletes the pool's
     stripes over that slice after the gates' suspend and before the store's unload, and makes them
     again over the reloaded lvols in the same pass, with the same name and UUID; the gates'
     resume reopens them (by name; the gate checks the UUID). A stripe kept across the unload would
     keep a closed member, which the converge never heals (choice 3). A stripe that will not go
     keeps the store loaded, and the re-stack is called off as when the store will not unload
     (gates released, listener inaccessible: a takeover).
  7. A torn snapshot volume's delete takes a stripe over its clones first, if one is listed (the
     agent makes one only for a created snapshot volume; one made by hand would otherwise lose its
     members); a gate on the origin's stripe is a gate of the origin for the barrier and the
     take's preconditions (R22).
  8. The probe lists stripes from the bdev listing (product name `dnv_stripe`, or a name that
     decodes as a lab stripe) and reads `dnv_stripe_get {name}` per stripe it needs: a target with
     no stripe costs no call, so a one-slice pool gets no stripe RPC at all.
  9. The agent's timeline has `stripe_created` (per stripe) and `stripes_deleted` (a
     teardown); a takeover's order (every store, then the stripes, then the gates) reads from
     `store_loaded`, `stripe_created` and `gates_attached`. The takeover keeps the order per
     pool (all of a pool's slices, its stripes, its gates, then the pool's deferred lease wait),
     not every pool's stores before any pool's stripes, so the promotion checks and the deferred
     opens are the same at every slice count. Whether to converge the pools in parallel, or to
     fence every pool before building any: [open_questions.md](../../open_questions.md) A7.
  10. A four-slice world keeps the lab's defaults (checked by estimate; the suite's four-slice
      run, `lab.takeover` (d)'s three pools included, runs within them): per CN 24 `bdev_nvme`
      controllers at 3 legs per pool (72 in
      `lab.takeover` (d)'s three pools), each with about half a MiB of DMA memory for its queue
      pairs (the send PDUs, `spdk-26.09/lib/nvme/nvme_tcp.c` `nvme_tcp_alloc_reqs`, and the request
      pool), against a CN's 1024 MB whose large pools (65535 bdev IOs, the iobuf's 8192 small and
      1024 large buffers, the TCP transport's 511 shared buffers) do not grow with the slices; per
      DN about 1.6 MiB per leg controller at the target (in-capsule buffers and PDUs of two queue
      pairs, `spdk-26.09/lib/nvmf/tcp.c`); per DN disk 4 x (9 + 257) MiB = 1064 MiB per four-slice
      pool with one data group, 3192 MiB for takeover (d)'s three pools of the 4 GiB image (its
      store's metadata about 17 MiB; `--pools 4` would not fit). The lane's processes keep 5120 MB
      of its 4096 x 2 MiB hugepages (5888 with dn4). Should a process run out, the World's needs
      (a flow's `world_needs`) give the four-slice world its own `--cn-mem-mb` or
      `--dn-disk-gib`.

  The flows at several slices (the cases of `flows.py`, `flows_m5.py` and `flows_m7.py` at
  `--slices 4`, and `lab.stripe_no_space`; section 6) add these:

  11. The flows run at 1, 2 or 4 slices (`flows.FLOW_SLICES`; `flows.start_world` refuses any
      other count): their volume sizes are whole multiples of 4 MiB, and their predictions take
      the stripe unit as one cluster, which `FitStripe` keeps up to four slices. The regression
      runs 1 and 4 (`scripts/regression.sh`); 2 is not run.
  12. The leg-operation cases, `lab.transfer`, `lab.clone_source`, `lab.clone_snapshot`,
      `lab.live_migration` and `lab.single_path` run at one slice only
      (`flows_m11.ONE_SLICE_FLOWS`). At `--slices` above 1, `run_lab.py` fails each at once,
      before any process starts, naming the reason; `scripts/vm-run.sh` (its `LAB_ONE_SLICE`,
      kept equal to `flows_m11.ONE_SLICE_FLOWS` by a unit test) leaves them out of a lab run's
      expected cases, gives a run without `--only` the `--only` of every other case, and refuses
      a run whose `--only` names one. A silent skip in the runner would let a run report fewer
      cases than it was asked for without failing.
  13. `lab.stripe_no_space` runs at four slices whatever `--slices` says (its `world_needs`), so
      the one-slice run of the suite runs it too, and a four-slice run runs it again.
  14. Where a flow read or wrote an lvol on the CN at one slice (`lab.status`'s full store,
      `lab.snapshot_delete_order`'s IO, the quiescent take's reads, the verifies of a snapshot
      against its cut), it uses the volume's stripe over several slices (`flows.volume_bdev`): a
      member lvol is claimed by its stripe, and a write open of it would be refused.
  15. The hidden snapshots of a snapshot volume over several slices have no single bdev: the
      snapshot checks read them raw on the primary and decode each block by the volume LBA the
      stripe's map gives it (`flows_m7.hidden_image`, as the stripe's own lane cases decode
      members). `lab.snapshot`'s verify of `cb-{v}` against the cut becomes: the decoded image of
      the hidden snapshots equals what the snapshot volume's stripe reads, its clones holding no
      cluster of their own, and the stripe verifies against the cut. Its quiescent take compares
      that image, as at one slice `cb-{v}` itself, with the origin as read right before the take.
  16. Each slice is checked where a one-slice run checks the one slice: the stores' counts, F3, F4,
      the trees and the space per slice store; lvol counts summed over the slices where a case
      counts a volume (`snapshot_diverge`'s copied clusters, its discard). The flows that fill or
      grow a slice fill the slice of their check (`lab.growth`, `lab.status`: slice 0;
      `lab.no_space`: every slice; `lab.stripe_no_space`: slice 2) by one block into each volume
      cluster the map puts on it; their volumes are N times as large, so that each slice's lvol is
      as large as at one slice.
  17. `lab.discard` at N slices runs P-34's checks of the stripe (four clusters per slice, then an
      aligned N x 1 MiB, one unit short, an aligned 1 MiB, a 512 KiB discard); at one slice the
      one-slice checks (8 clusters, 4 MiB, 512 KiB). `lab.host_io`'s isolation writes step N - 1
      clusters (prime to N: every slice in turn), its control cluster per slice. `lab.auto_grow`
      over N slices runs its loads over the same member clusters of every slice: each phase grows
      every slice once (the reaction grows one slice of a pool per pass: N passes, so the phase's
      bound is N x 90 s) and the last is refused for each.
  18. A teardown's exact RPCs (a release, the deposed teardown) count a `dnv_stripe_delete` per
      stripe of the pool, whatever it answers; the fence watch's end (`failover.no_stack`) still
      names only the layers that write to a leg, so it does not wait for a stripe a gate held at
      the deposed teardown (choice 5), which goes at the CN's next converge as a standby or under
      a new term; the model check at the case's end finds one left.
  19. Every promotion over several slices is held to the build's order by the agent's timeline
      (`failover.build_order_problems`, in `failover.promotion_checks`): one `store_loaded` per
      slice, then a `stripe_created` for the volume of each of the pool's namespaces, then the
      first `gates_attached`. `lab.snapshot_torn`'s K2 kills at slice 1's snapshot (the take cut
      between slice 1 and slice 2); its other kills are where they are at one slice (K4 after the
      last slice's clone).

  The CN agent's calls at several slices:

  20. Over several slices the CN agent calls the DN's fence once per DN holding legs of the
      pool and pass, for the DN's first provisioned leg, and every leg on that DN takes the
      DN's answer: its confirmation time, or its failure (an error row per leg, none attached).
      At one slice the calls stay one per leg ([open_questions.md](../../open_questions.md) A9:
      whether one slice should be fenced once per DN too). The DN's fence
      (`dn.DnAgent.fence`) fences every leg subsystem of the pool it lists in one call, and
      answers a later call of the same term that changes nothing with the time of its
      confirmation (its own record of it, which `failover.confirms_by_port` reads, moves only
      when a call acts), so the legs' confirmation times, the rows, the `fence_confirmed` event
      and the lease wait are those of the calls per leg. A call per leg costs each DN a listing
      of the pool's leg subsystems and a controller read of each, per leg: quadratic in the
      legs per DN (8 per DN and pool at four slices), about 10 s a pass on the lane for a pool
      with nothing to do, enough to overrun `lab.auto_grow`'s bound of 4 x 90 s at four slices
      and to fill much of `lab.takeover` (d)'s pause with fence calls. Within a pass a DN whose
      fence fails is not called again for its other legs (calls per leg would retry it once per
      leg, each up to the fence's 120 s bound).
  21. The World's CN agents run with the agent's `parallel` option (`cn.new_agent`). For a pool
      of several slices only, it overlaps the calls of the steps that have one per DN, per leg
      or per slice: the fences at the pool's DNs (a thread each, over each DN agent's own
      client), the leg attaches, and steps 7 to 10 of the slices (mirrors, concat, store,
      token-0 bitmaps). The stripes and the gates wait for every slice, so choice 19's order
      holds. Each helper thread calls the CN's target over a twin of the agent's client
      (`rpc.RecordingClient.twinned`: a connection of its own, the same RPC log), which releases
      the step's lock only while a call waits for its answer and is recorded (the record's `ms`
      and its place in the log are taken before the lock is taken back, so neither counts the
      wait for another helper's code): the agent's own code (rows, the probe's cache, the
      node's files, reports, events and their hooks) runs one helper at a time, and only the
      RPCs overlap. A pass in which a slice re-stacks runs the slices one
      after the other (a re-stack suspends the pool's gates and deletes its stripes). Within
      a parallel step every job runs even when one fails, and the first failure is raised after
      them (a refused write in the read-only mode first). The aim is the takeover's pause:
      `lab.takeover` (d) promotes two pools of 24 legs each in one converge, and the second
      pool's pause, longer than the guard with the calls one after the other, is held to the
      30 s guard, the kernel host's IO timeout (open_questions.md A8: the guard does not grow with
      the slice count). At one slice the option does nothing: no thread, no twin, the calls in
      the order they have without it.
- **Fast-failover working choices** (the code's own beside decision rows 137 to 143, the lease
  skip on evidence and the timers among them; also in [lab/README.md](../../lab/README.md)):
  1. The agent reads the evidence fresh: one `dnv_mirror_get` per mirror of every slice, only in a
     pass where the term is not served yet, every slice is up and the pass's fence confirmed
     every leg; never the start's cached answer. Once the term is served nothing more is read.
  2. One pure function, `cn.start_evidence`, serves the agent and the checks. It names each mirror
     that is no evidence: not there, not running, at another term, forced (named apart), or
     `clean_start` not exactly true (created or unclean); a pool with no mirror is no evidence.
     `lease_skipped` carries the term, the mirrors and the legs confirmed; `lease_waited` carries
     `evidence`, the reasons the wait was not skipped.
  3. The promotion checks judge the step by its own fence pass (`failover.decision_pass`: the last
     `fence_confirmed` before the first `lease_skipped` or `lease_waited`, or before the first
     `ana_optimized` without either). A pass in which no leg confirms emits no event: it cannot
     decide step 13 (a skip needs every leg confirmed, a wait a last confirmation).
  4. `failover.promotion_checks` takes the rule a caller expects (`expect`: `skip`, `wait`, or
     none, by the mirrors); `failover.takeover` expects the wait unless told otherwise, and every
     direct caller states its rule. A planned handover's budgeted pause is the bring-up alone
     (`failover.budget`). `flows_m5.start_answers_clean` wants `clean_start` true too.
  5. The lab's pretend CN target models a start's cleanness per leg superblock: a stop writes the
     orderly flag to the healthy legs and refuses a frozen mirror; a delete, a freeze or a lost
     process writes nothing, so the next start is unclean; a create is never clean; it is
     stricter than the module (every given leg, not only the healthy ones).
  6. The leg cases' bounds follow the pool's timers, not literals (`legflows.deadline_out_s`,
     `idle_out_s`, `out_bound_s`; `flows_m6.p40_hold_us`, `lease_loss_bound_s`); the silence
     window of `lab.deposed_primary` (one lease, the leg deadline and 3 s) and `lab.takeover`
     (d)'s reset of the host process's connections 10 s after the cut (its keep-alive) are not
     the lease or the deadline and are fixed. P-40's hold is the deadline less 0.5 s, so whether
     the answer comes before the held write completes is recorded, not asserted, and less likely
     to be seen (6.26; [open_questions.md](../../open_questions.md) A6).
  7. The leg cases' pool keeps metadata ratio 100 (`flows_m6.M6_RATIO`), so that its metadata
     mirror keeps its four regions; ratio 10 would leave one 8 MiB region and test less
     (open_questions.md A2).
  8. The mirror and the gate: the gate takes any flag value but 0 and 2 as lost; one lock guards
     every lease object's count of running mirrors with the flag's moves between 0 and 2, both
     compare-and-swap, never from 1. A freeze by name of the only running mirror of a group
     moves the flag to 2, so a gate above it fails IO with 3/0x02 at once, where with the flag at
     0 the frozen mirror would fail it with 0/0x06; nothing in the tree depends on the 0/0x06
     answer (the lab freezes by group): open_questions.md A4.
  9. The hazard case (R28): block B is the first block of the volume's middle cluster (past the
     verify region, never written before the part's write); the reads go 20 ms apart, each with
     a 30 s timeout, until one lease and the margin after the write; parts 1 and 1n run at a
     15 s lease; the kit's case connects the kernel host to the new primary only, and counts its
     store loads: one dirty load per slice store in parts 1, 1n and 3 (each part's store is
     fresh and never unloaded), none in part 2 (the release unloads it clean), each by the
     batched scan. Part 1n rests on timing: open_questions.md A5.
- **Working choices of clone and transfer** (the points the stripe's design leaves to the clone
  and transfer code, and that code's own, each the conservative option; also in
  [lab/README.md](../../lab/README.md)):
  1. **The clone's source reader.** The destination's `bdev_nvme` controller of the source
     (`clones.SRC_CTRLR_OPTS`) has `ctrlr_loss_timeout_sec` -1, so it stays registered through an
     outage of the source and its bdev, the clone's external snapshot, never goes (no re-attach
     verb: stripe DESIGN 15 point 14); `reconnect_delay_sec` 1; and `fast_io_fail_timeout_sec`
     1, so its IO fails 1 s after its last path went: a hydrate call then fails and is tried
     again, and a host read of a cluster not copied yet fails up to the destination's gate, which
     holds it for the pool's `hold_ms` (10 s; a converge in that time replays it, past it the
     queue fails with 3/0x02 and the gate goes `fail_all` until a converge sets its mode back).
     A read whose channel to the source cannot be made while the controller resets waits in the
     lvol bdev instead (-ENOMEM, fork change 56, retried by the bdev layer every 10 ms). The
     CN's global options (`timeout_us` 0, `bdev_retry_count` 0) apply to it as to the legs.
  2. **A silent source** (decision row 73; R23 step 5a). SPDK's initiator acts on no
     missed keep-alive and the CN has no command timeout, so the agent's hydrate call is the
     keep-alive probe: its connection times out at `clones.SRC_KATO_S` (10 s, SPDK's keep-alive
     timeout). With no answer and nothing of the call's range mapped meanwhile, the agent aborts
     its own process's connections to every path of the source (`conn_reset`; `ss -K` in the
     lab) and records `source_reset`; with some of it mapped (a slow source, a large batch, a slow
     destination leg) it records `source_slow` and resets nothing. No probe runs while no hydrate
     call does: the hydration held, the level `no_clone` or below, has-data clusters not known
     yet, nothing left to copy (R23, On failure; open_questions.md B17). `lab.clone_source` (c)
     runs it.
  3. **The levels.** The hydrator stops at `no_clone` and at every level without stores, a jump
     straight to `no_redund` or lower included, so that the sweep's unload is never refused while
     a hydrate call is in flight. A clone's views and source controller stay until the stores
     unload (`no_thinpool`) and go right after them, in every teardown (detaching the source
     first would hang its unregister); a transfer's export stays (R33).
  4. **The transfer's export on every cntlr of the source pool** (R24), as a host-facing
     namespace: on a standby its gate has no base and its listener is inaccessible; the
     destination's source controller has a path to each source cntlr, so a failover of the source
     pool moves it by ANA (R23 step 1).
  5. **The transfer's gate has a bdev UUID of its own**, `names.xfer_gate_uuid` =
     `DnvUuid("dnv-xfer-gate", cluster, pool, transfer)`, not the namespace's identity as a
     host-facing gate has: a CN that is the destination's primary and the source pool's standby
     holds the source's `bdev_nvme` bdev, whose UUID is that identity (its NGUID), and two bdevs
     cannot share one UUID. The host sees the namespace's identity either way.
  6. **The hydration** (R23 steps 5 to 7): one thread per pool on the primary, over a connection
     of its own; per call at most `batch` clusters (4 by default, `--hydrate-batch`, 1 to 1024),
     `pause_s` between calls (0.05 s, `--hydrate-pause-s`), 1 s after a refused or failed call;
     the lvol's allocated map read again before every call, so no progress of its own is kept.
     A batch must take far less than the probe's 10 s, or every call ends as `source_slow`. It
     is stopped, and its call in flight waited for, before a teardown, a release, a re-stack's
     unload, a standby's converge, for the pools the CN no longer serves as primary, before a new
     agent object and at the World's end. The cases `clone` (its race rounds),
     `clone_takeover` and `clone_source` run 1 cluster per call with a 0.3 s pause (1.5 s
     across `clone_source`'s handover), set on the agents by the case.
  7. **The detach** (R23 steps 6 and 7): the final check, then a 10 s suspend of every gate that
     can read the lvols (its namespaces' and any other gate on its lvols or stripe, row 71), a
     check before each slice that every one is still suspended (the guard window; a gate past
     its deadline stops the detach, the rest in a later pass), the slices already without a
     parent skipped. A transfer of a volume that still hydrates is refused by the record and a
     snapshot of it waits for the detach, so no other gate reads the lvols.
  8. **A degraded clone** (its source missing when its store loaded, row 135; open_questions.md
     B16) is no base: a
     pending row, no gate attach, no hydration and no detach. Once its source's bdev (or view)
     is there, the agent re-stacks the slice (`clones.degraded_back`) and the store's load in
     the same pass opens it: a CN examines no new bdev, and an examine of the source would read
     a host's data.
  9. **The topology of the same-NQN case** (`lab.live_migration`): the source pool `p1` with one
     cntlr on `cn_a` (slot 0: cntlids 10000 to 14999), the destination `p2` with one cntlr on
     `cn_b` and `slot_base` 1 (15000 to 19999). The agent builds nothing under an NQN that
     another pool's cntlr on the same CN process holds (`cn.nqn_owners`, P-49), and cntlid slots
     are numbered per pool, so the two pools sit on two CN processes with disjoint ranges. The
     destination's namespace is created parked and unparked after the source's park, so that no
     two pools' paths are optimized at once. The other clone cases run both pools on both CNs,
     `p1`'s primary on `cn_a` and `p2`'s on `cn_b` (two NQNs).
  10. **The cuts of `lab.clone_source`**: (a) the removal of the transfer's listener on the source
      pool's primary (`nvmf_subsystem_remove_listener`, an explicit disconnect), given back by the
      source primary's next converge; (c) every packet of that listener dropped (nftables, a
      silent path), for longer than the probe's 10 s.
  11. **`lab.clone_takeover`'s load stops before the kill**, while the hydration runs on up to
      the kill. The load's journal holds what the old primary acknowledged, which the new one
      must still read after its hydration and detach; the SPDK host's IO failures at its ANA
      transition timeout across a takeover are the failover cases' to judge (their host check),
      not this case's.
  12. **The readiness signal without a listener** (decision row 75; R28): a term is served when the
      agent marks its term file `served` (step 13, after the lease wait, or at its skip on
      evidence) and logs `lease_waited` (or `lease_skipped`) for it; an agent can read that mark,
      or the event, for a pool with no namespace, where no listener goes optimized.
      `lab.transfer` takes over such a pool (a `kill -9` takeover, whose starts are unclean and
      whose agent waits) and holds `lease_waited` to
      the rule the promotion checks hold `ana_optimized` to, then compares its legs raw.
  13. **P-41 is the worker's rule**, with the agent's drain. `flows_m10.has_data` refuses the
      source's F4 while a host-facing namespace of the source is not parked; a volume with no
      namespace answers. A gate in fail-writes mode (the level `readonly`) is not accepted as
      quiet, which is stricter than PARITY's check text. The agent's park drains the gate's
      writes in flight (R31 step 2a), and the record refuses the origin's unpark while its
      transfer exists.
  14. **A clone whose has-data clusters are not known yet** (a live migration's destination,
      before the source is parked) is made and served; its hydrator has nothing to do and a
      pending row says so until the worker records them (`set_clone_has_data`).
  15. **A snapshot of a hydrating volume** (P-71; row 72) is recorded and waits: the agent's take
      has a pending row naming P-71 until the clone's detach is reported, then takes it.
  16. **What the record protects.** It refuses a transfer of a volume that still hydrates, the
      removal of a transfer while a clone of it is not detached, and the unpark of an origin
      while its transfer exists. It does not refuse, while a clone of the transfer is not
      detached: the removal of the transfer's namespace alone (`remove_namespace`), the delete
      of the source pool, nor a cntlr added later to either pool (`add_cntlr` takes the lowest
      free slot, not after a migration's `slot_base`; the clone's `paths` and the transfer's
      `hosts` are fixed when they are recorded, so a new cntlr has no path to the source and is
      not admitted). The lab's flows do none of these (open_questions.md B16).
  17. **The sweep's kinds** (R36): `views` after the stores and before the controllers (a view
      that a clone holds answers -EBUSY and is kept); a transfer's gate (`c8`) is a gate; a
      clone's source (`c7`) is a controller, kept while a view of its own pool on the CN or an
      esnap clone in a loaded store of its pool is listed.
- **Working choices of the lineage rule, the single-path case and the campaign** (the lineage
  rule of decision row 90, `lab.single_path` and the suite `campaign`, and their code's own; also
  in [lab/README.md](../../lab/README.md)):
  1. **The lineage rule** (R7 step 5; working choice 3 of the leg cases). Before it removes a leg
     whose re-add was refused -ESTALE and adds it again with `wipe`, the agent reads the leg's two
     superblock slots (`legs.forced_record`: in the lab `dnvtest_read_raw` and `sbdecode.leg_pick`;
     the Go port reads the leg itself). A forced-start record (a forced term above 0) that no
     confirmation names holds the leg: a pending row that names the record's term and generation,
     the event `lineage_held` (once per hold, not on every pass), nothing removed or written. A
     superblock it cannot read (an RPC error or timeout, a short read, no slot that decodes) holds
     the leg too, with a pending row that says so, and the next pass reads it again: the rule fails
     closed. A readable superblock with no record is taken back at once, and so is a leg refused for
     another reason the agent answers by a remove and an add (-EINVAL "no usable superblock",
     -ENOTSUP, -EPERM, -ENOENT): its superblock is not read.
  2. **The confirmation** (`Record.confirm_lineage_wipe(pool, group, [(leg, forced term, forced
     generation)])`), by the mechanism a forced start's confirmation uses: the person names the
     record the pending row and the event `lineage_held` showed; the group's syncup carries it
     (`lineage_ok`) to the pool's current term only, so one of an older term is dropped; the
     agent wipes the leg only while its superblock holds that record (another record holds it
     again); each leg's entry is used once (the agent's report `lineage_wiped` drops it), and a
     second confirmation in the same term adds its legs to the first's. The record refuses a
     confirmation that names no leg, a leg not of the group, or a forced term of 0 or below.
     `lab.md_forced_start` and `lab.data_forced_start` (c) hold C, confirm the record of its
     `lineage_held` event and check the confirmation used up (6.29, 6.30).
  3. **The hold is only a pending row.** Nothing else in the lab knows that the leg is held: a
     replace or a leave of the held leg, or its DN's side delete once the record drops the leg,
     still destroys its data with no confirmation. In the lab only tests do these; `main`'s
     worker repairs by itself, so a port needs the hold in the worker's repair as well
     ([open_questions.md](../../open_questions.md) B15).
  4. **The rule's scope, and its limit** (the mirror is not changed). The rule's test is that the
     leg's superblock carries a forced-start record. The mirror copies a forced-start record into
     every later superblock it writes, those of legs added with `wipe` included (`sbw_derive()` in
     [mirror/module/dnv_mirror_owner.c](../../mirror/module/dnv_mirror_owner.c)), so the test is
     broad: after any forced start of a group, every later -ESTALE re-add of a leg of that group
     waits for a person. It is also narrow: a leg that another forced start wrote, back after the
     pool took a newer term while it was away, holds a key older than the mirror's durable one, so
     the mirror does not refuse its re-add (`mop_probed()` in
     [mirror/module/dnv_mirror_fill.c](../../mirror/module/dnv_mirror_fill.c)); it runs a full
     compare and overwrites that lineage's writes, and no one is asked. What tells a foreign leg is
     a record that differs from the mirror's own, which `dnv_mirror_get` does not report (only
     `forced`, a boolean). Whether to keep the rule with this limit, or have the mirror report its
     own record and refuse a leg that holds another: open_questions.md A12.
  5. **`lab.single_path` holds each write 8 s** with no usable path (`flows_m11.WAIT_S`) before
     it gives the host the new primary's path (a) or the level back (b): the wait is shown for
     that long.
  6. **The campaign's kills inside an RPC** (`delete_kill`, `snapshot_kill`, `merge_kill`) are
     drawn per run in a window and recorded in `flow.json`; `--kill-after S` fixes the time, a
     reproducer. A run without it draws: varied timings are the campaign's point.
  7. **The campaign's failed metadata write** (scenario 7, `md_error`): the campaign places no
     error bdev over the metadata mirror, under the concat, which would need a stack built for
     the campaign only. It arms one write failure under every metadata leg at once instead (the
     legs' DN-side error wrappers): a write that fails on every healthy leg fails upward through the
     mirror (mirror DESIGN 5.2; harness module test 2), so the store meets the same failed
     metadata write, and the CN agent builds no stack of the campaign's own. Only the first
     metadata write after each arming fails (SPDK's error bdev has no skip count); each arming
     is made at its operation's request (`bdev_lvol_snapshot`, `bdev_lvol_clone`, the merge's
     `bdev_lvol_delete`), with the host's load stopped so that a copy on write does not take it,
     or under an allocation storm.
  8. **The cluster owners on a clean image** (scenarios 4 to 7): after a planned handover (the
     old primary's clean unload), not a maps-only check of a live image: `owners.read_maps`
     lists the blobs from the on-disk used-blobid mask, which a dirty image leaves stale.
     `md_error` counts the space (F3's used clusters equal to the metadata clusters plus every
     lvol's) only after its last dirty load, which reclaims a failed insert's kept claim (fork
     change 58); before it, the snapshot checks run without the count.
- **Gate RPCs** (R15, R18, R22, R24, R28, R29, R31 to R33, R35): from the gate's DESIGN.md section
  8; the module is authoritative.
- **Stripe, member view, hydrate and detach RPCs** (R14, R23, R25): the stripe's and the view's
  are fixed by the stripe's DESIGN.md section 10; the hydrate and detach RPCs are
  `bdev_lvol_hydrate` and `bdev_lvol_detach_parent_bdev` (fork changes 52 and 53). The lab uses
  the stripe's three calls and the views' three; R23 to R25 give the calls as the agent sends
  them.
- **ANA policy** (R16, R28, R31): one fixed ANA group per namespace and listener-state changes,
  where `main` has three fixed groups: the difference (15) of section 4 (decision row 87).
- **The CN's `dup_host_policy`** (section 2): `restrict_per_listener`, the CN's setting in every
  case (decision row 108): it closes a window below the gate where a held write's old copy could
  land after a newer write of the reconnected host; its cost is a reconnect refused while the old
  controller drains, which `lab.host_cut` (d) shows after a TCP reset; a Linux `nvme reset` never
  meets it, since the host disables the controller first and the target completes that only after
  the drain. `--cn-dup-host allow` starts the CNs with SPDK's default for an evidence run.
- **Working choices of `lab.converge_sweep` and `lab.auto_grow`** (decision row 108): the lab
  stays stopped 180 s under the hosts' writers (`--stop-s`, 6.12), the shortest reading of the
  parity checklist's "several minutes" (P-65); the growth reaction refuses a slice at its pool's
  limit of data groups (the size its metadata was sized for) with a pending row and no RPC
  (6.11), and grows at most one slice per pool per pass, as `main`'s reactions do.
- **A converge resumes a suspended gate** (R15, R28): the agent's `_attach_gates` (step 12)
  resumes any gate it finds `suspended` on a primary (it takes the suspend for its own
  re-stack's), later in the same pass than the host step. `lab.host_cut` (b) shows it: the
  pass that keeps a cut host while a test's suspend holds IO also ends that hold, and the next
  pass removes the host. A snapshot take's suspend is told from the others: a take records its
  barrier (`cn.CnAgent.barriers`: the gate, the deadline, the suspend counter read after the
  suspend), and step 12 leaves a gate in such a barrier suspended with a pending row; any other
  suspend is resumed, and so is a barrier whose agent object is gone (an agent crash with its
  process alive: the new agent resumes it, `lab.snapshot_torn`'s K2').
- **Write Zeroes and the write-silence meter** (R3, R28): `bdev_get_iostat` has no Write Zeroes
  counter in SPDK 26.09; the deposed-primary proofs see a Write Zeroes only through leg bytes
  (`lab/dnvlab/inspect.py`).
- **SPDK initiators and the planned handover's pause** (R28, R33): SPDK's `bdev_nvme` fails IO
  once every path of a namespace has been ANA Inaccessible for the target's ANATT, 10 s, a
  constant of SPDK's target (section 6, "The SPDK host's ANA transition timeout"); Linux hosts
  wait. The lab's host process is such a host, and its failures there are judged as that and
  nothing else (`hostcheck.anatt_explains`). It bears on the clone's source reader too (a CN
  reading a clone's source namespace through `bdev_nvme`). A handover whose mirrors all start
  clean opens without the lease wait (decision row 139; R28), its pause the bring-up alone,
  below ANATT: about 1.1 s by arithmetic from the phases measured on AWS, not a measurement
  ([docs/MEASURED_VALUES.md](../MEASURED_VALUES.md) 2.2). A handover that cannot show the
  evidence, a takeover and a takeover by the same cntlr wait, at the lease of 4 s and the margin
  of 3 s about 7 s after the last fence confirmation: on the lane about 8 s of inaccessible paths
  for a handover that waits (the wait and the time from the release to the confirmation,
  `hostcheck.anatt_explains`; the bring-up after the fence runs inside the wait), under ANATT
  unless that time runs some 2 s longer or the bring-up after the fence takes more than about
  9 s; for a takeover by the same cntlr the wait plus the restart, nearer ANATT. A phase that
  keeps every path inaccessible longer than ANATT fails an SPDK-based host's IO in its last
  seconds ([open_questions.md](../../open_questions.md) D1). What a clean start does not show
  (R28) is open: open_questions.md A1. The clone's source controller fails IO 1 s after its last
  path went (working choice 1 of clone and transfer), and `lab.clone_source` (b) hands the source
  pool over in mid-clone, hydrate calls crossing it (6.39).
- **SPDK's initiator on a silent path** (R28; P-64; section 6, "SPDK's initiator and a path that
  goes silent"): it acts on no missed keep-alive, and its command timeout fails the IO in flight
  (a reset with DNR). The lab's host process gets its connections reset by the worker at its
  keep-alive timeout in `lab.takeover` (d). The clone's source reader on a CN keeps the lab's
  answer, with no SPDK change (decision row 73): the hydrate call is the keep-alive probe, and
  one with no answer in 10 s resets the CN's connections to the source and is tried again (R23
  step 5a, working choice 2 of clone and transfer); the destination's gate holds the host reads
  that fail meanwhile, for its `hold_ms` only (10 s); `lab.clone_source` (c) makes the source's
  path silent. Any other SPDK-based reader of a dnv namespace has no answer
  ([open_questions.md](../../open_questions.md) D6; no probe while no hydrate call runs: B17).
- **The lvol bdev at shutdown** (fork changes 47 to 49): a CN's shutdown whose stores' unload
  fails (-EIO) over frozen mirrors, as a cut CN's does in `lab.takeover` (d), would read the lvol
  bdev's freed name; fork change 47 (`bdev/lvol: no destruct error for a failed unload at
  shutdown`) completes the destruct with 0. Two more paths are closed in the fork: a close that
  fails at shutdown (but for -ENOMEM) does not fail the bdev's destruct, which SPDK's
  `spdk_bdev_finish` would take for a failed unregister and answer by removing the bdev from its
  list a second time (`lib/bdev/bdev.c`, `bdev_finish_unregister_bdevs_iter`; 48), and a
  `bdev_lvol_delete` that arrives once the module's fini started (the RPC server answers until
  the subsystems' fini is over) is refused with -ESHUTDOWN, since its close could unload the
  store and free the lvol the delete goes on with (49). Left: an unregister whose callback holds
  the lvol and that ends in the shutdown unload of the store still uses the lvol that unload
  freed, for a delete already in flight when the fini starts (`_vbdev_lvol_destroy_cb`, which
  after the unload, failed or not, reads the freed lvol and calls `spdk_lvol_destroy()` on it)
  and for `_create_lvol_disk`'s unregister when the bdev's alias cannot be added
  (`_create_lvol_disk_destroy_cb`, `_create_lvol_disk_unload_cb`). A full fix leaves the unload
  to those callers, which changes who unloads a store at shutdown. Upstream has the same code.
  These paths stay unfixed and are reported in upstream draft 14 (decision rows 83 and 116); an
  agent can avoid them by unloading its stores before it stops the process
  ([open_questions.md](../../open_questions.md) B6).

## 6. The lab's cases

One subsection per case of the lane suite `lab` (the case `lab.<flow>`): what it does, what it
checks, and where `main`'s kernel data plane behaves differently. The rows' sections above hold
the RPC parameters and status fields; here the calls are named in the order the agents send them
(the non-read calls of actor `agent` in `<case>/rpc-<node>.jsonl`), with the placeholders of
section 0. The cases are grouped by the module that holds them:

- 6.1 to 6.12, the stack and its converge: `flows.<flow>` of
  [lab/dnvlab/flows.py](../../lab/dnvlab/flows.py);
- 6.13 to 6.21, the failover cases: `flows_m5.<flow>` of
  [lab/dnvlab/flows_m5.py](../../lab/dnvlab/flows_m5.py), after a part of their own (their
  world, and findings about SPDK's initiator and its sockets);
- 6.22 to 6.30, the leg-operation cases: `flows_m6.<flow>` of
  [lab/dnvlab/flows_m6.py](../../lab/dnvlab/flows_m6.py), after a part of their own (their world
  and oracle, and a finding about the SPDK host);
- 6.31 to 6.34, the snapshot cases: `flows_m7.<flow>` of
  [lab/dnvlab/flows_m7.py](../../lab/dnvlab/flows_m7.py), after a part of their own (their world
  and the barrier oracle);
- after 6.34, the cases at four slices: what changes when the stack, failover and snapshot cases
  run at four slices, and 6.35 `lab.stripe_no_space`
  ([lab/dnvlab/flows_m8.py](../../lab/dnvlab/flows_m8.py));
- 6.36 to 6.41, clone and transfer: `flows_m10.<flow>` of
  [lab/dnvlab/flows_m10.py](../../lab/dnvlab/flows_m10.py), after a part of their own (their
  world);
- 6.42 `lab.single_path` ([lab/dnvlab/flows_m11.py](../../lab/dnvlab/flows_m11.py)) and 6.43 the
  consistency campaign, the suite `campaign` of its own
  ([lab/dnvlab/campaign.py](../../lab/dnvlab/campaign.py)).

**Timers and sizes.** Every case runs at the lab's defaults (section 1): a lease of 4 s, a leg
deadline of 2 s, a margin of 3 s, metadata ratio 10 (at the lab suite's 256 MiB data groups the
store has 2,044 metadata pages, as at ratio 100); the leg-operation cases make their pool at
ratio 100 (`flows_m6.M6_RATIO`, [open_questions.md](../../open_questions.md) A2). Every dirty load
takes the batched scan (R12, R30). A promotion whose mirrors all start clean after a complete
fence pass opens without the lease wait (R28): the promotion check of a planned handover expects
the skip, that of every other promotion the wait. The leg-operation cases' bounds follow the
pool's lease and deadline (6.24, 6.26, 6.29). A case's result is pass or fail: the lane is shared
and runs the debug build (ASan, UBSan), so its times show that a feature works, not how fast. The
lane's measured times, with the settings they were taken at, are in
[docs/MEASURED_VALUES.md](../MEASURED_VALUES.md) (sections 1.3 and 4).

**The world of every case** ([lab/dnvlab/world.py](../../lab/dnvlab/world.py)): on the WSL2 lane
(README section 10), five `dnv_tgt` processes started with the calls of section 2 (`cn_a`, the
pool's primary cntlr; `cn_b`, its standby; `dn1` to `dn3`), a sixth as the SPDK host (its
`bdev_nvme` reaches both CNs and carries the journaled loads), and the lane's own kernel NVMe/TCP
initiator with native multipath, which every case that serves a volume connects through both CNs:
one head device with a path per cntlr, ANA optimized at the primary and inaccessible at the
standby. A pool has one slice: a metadata mirror of 8 MiB (`md_size`, ratio 10, room for four
data groups) and one data mirror of 256 MiB (64 MiB in `lab.no_space`), each with a leg on every DN
(three legs), cluster 1 MiB, region 8 MiB, lease 4 s, leg deadline 2 s. DN disks are 4 GiB sparse
image files (AIO, `fallocate`).

**The end of every case** (`flows.finish`): every module's status against the record
(`flows.model_problems`) and the "pool sound" predicate (R35); the hosts off (the kernel host
disconnects only the NQNs it connected, `nvme disconnect -n`; the host process detaches its
controllers); every namespace, volume, subsystem and pool deleted; then no object of the case's
cluster on any node and every DN store all free (P-31). A pool delete is, on the primary,
`bdev_lvol_unload_lvstore {abandon: true}`, `dnv_concat_delete`, `dnv_mirror_delete` per mirror,
`bdev_nvme_detach_controller` per leg, and on each DN `nvmf_delete_subsystem` then
`bdev_lvol_delete` per side: the reverse of the bring-up, at once, because a deleted pool's data
need not survive (the CN's sweep acts at once on what a syncup change dropped, R36).

### 6.1 `lab.dn_role`

- **Rows:** R1, R3, R36 (the DN's sweep). Parity: P-01, P-02, P-80 (the DN's part).
- **What it does:**
  1. A probe DN agent that no record names, on `dn3`'s process, refuses a disk three times before
     anything is made on it: its SyncupDn says 512-byte blocks without the disk option `blk4k`
     (no bdev made); an AIO bdev made by hand at 512 bytes with a SyncupDn saying 4096 (no store
     made); its SyncupDn says 4096-byte blocks under the option `blk4k` (no bdev and no adapter
     made). Each time one error row naming disk, file and size, and no write sent; the image's
     first 64 KiB unchanged.
  2. Pool `p1` made (6.2). The primary's process is killed (`kill -9`) before any DN goes away: a
     live mirror excludes a leg that stays silent, and a leg's re-add is the leg-operation
     cases' (6.22 on).
  3. `dn3` killed and started again with its node files. Its converge, from the files alone:
     `bdev_aio_create`, `bdev_lvol_load_lvstore` (the same side lvols, same UUIDs; nothing
     created), then per leg `nvmf_create_subsystem`, `nvmf_subsystem_add_ns`,
     `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host <cn_host>`. A connect with the
     standby cntlr's host NQN, and one with the SPDK host's, is refused; no controller is listed.
  4. The same with its node files deleted: before the worker's syncups come again its converge
     reports one `missing` row and sends no write; after them, the same calls and the same sides.
  5. A higher term before the primary's fence: the worker promotes the same cntlr to term 2 with
     its process still down. Each DN writes `{term: 2, host, confirmed: false}` and sends
     `nvmf_subsystem_remove_host` per leg; a connect with that very host NQN is refused. The
     primary's process starts again; its fence makes each DN wait for the controllers listed then
     and send `nvmf_subsystem_add_host` per leg before it confirms; then the primary sends
     `bdev_nvme_attach_controller` x6, `dnv_mirror_start` x2 (unclean), `dnv_concat_create`,
     `bdev_lvol_load_lvstore`, `dnv_mirror_set_data_regions` with token 0 (the metadata mirror 1
     of 1 region, the data mirror 0 of 32: nothing was written), waits for the resync, and opens
     one lease and the margin after its last fence confirmation (unclean starts are no evidence
     for a skip, R28); the pool is sound.
  6. The DN's sweep with a 3 s grace: a leg subsystem and a side lvol of this cluster that no file
     names are `pending` at the first converge and gone after the grace; a foreign subsystem,
     another cluster's leg subsystem, `nqn.2024-01.io.dnv:5:zz` (in dnv's namespace, decodes to
     nothing) and a foreign lvol in the DN's store are left.

  The block-size adapter's suite runs the same case over DN disks of 512-byte blocks with the
  option `blk4k` under every DN's store (its case `lab_dn_role`).
- **Differs from `main`:** `main`'s DN disk is dnv's own format with sides as dm-linear over
  extents, on 512-byte disks; here an lvol store with thick lvols on 4096-byte blocks (a disk of
  512-byte blocks only through the adapter `dnv_blk4k`; difference (3)), and the store's metadata
  is the on-disk table a restart reads. `main` fences a side with a per-CN dm-error; here a stored
  term and host removal (difference (8)). SPDK keeps no export across a restart, so every DN
  restart rebuilds its exports from the store and its node files and admits only the stored
  term's host. SPDK keeps no creation time, so the sweep's grace runs from when the agent first
  saw an orphan (`seen.json`).

### 6.2 `lab.pool_create_delete`

- **Rows:** R1, R2, R3, R4, R6, R11, R12. Parity: P-01, P-03, P-04, P-07, P-30, P-31.
- **What it does:**
  1. DNs, sides not yet provisioned: `bdev_aio_create`, `bdev_lvol_load_lvstore` (a new disk:
     -EILSEQ), `bdev_lvol_create_lvstore`, then a thick `bdev_lvol_create` per side (a 9 MiB
     metadata side and a 257 MiB data side on each DN: the mirror's data offset plus its data).
  2. Test tools on the DNs: each side's first 16 blocks, and each data side's last 16, get the
     DN's pattern; then a valid superblock of another array at term 1000 in both slots of every
     side (a `dnv_mirror` made with `wipe` over the side alone and stopped in order).
  3. The sides provisioned. Each DN takes term 1 and the primary's host from its syncups (no
     record, no other host, no controller) and exports each leg: `nvmf_create_subsystem`,
     `nvmf_subsystem_add_ns`, `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host <cn_host>`.
  4. The primary: the fence (every leg confirmed), `bdev_nvme_attach_controller` x6,
     `dnv_mirror_create {wipe: true}` for the metadata group then the data group,
     `dnv_concat_create [<md>, <d0>]`, `bdev_lvol_create_lvstore {md_size: 8 MiB}`, then one lease
     and the margin after the last fence confirmation before anything is served (a first
     bring-up is no evidence for a skip, R28). The standby makes nothing: no subsystem yet.
  5. The delete (the end of every case).
- **Checked:** each leg's two superblock slots hold the new array's superblock at term 1 or
  zeros (the stale array gone from both), and each data side's last blocks, never allocated,
  still hold the pattern (the positive control); a connect to a leg export with another host NQN
  is refused by the DN, from the host process and from the kernel host; the standby holds no
  stack object and no DN admits its host; the store has 256 of 256 data clusters free and F3
  lists the 8 metadata clusters; after the delete every DN store is all free again.
- **Differs from `main`:** `main` zeroes a new side's head with `blkdiscard --zeroout` and records
  that before it exports the side; here nothing on the DN is zeroed: the store zeroes its
  metadata region and the mirror both superblock slots of every leg it creates with `wipe`
  (difference (10)). `main`'s md creates an array only over legs without a superblock and
  assembles otherwise; the lab creates every new group with `wipe`, so a stale superblock, even of
  a higher term, is overwritten and never assembled. `main` has two dm-linear concats (meta and
  data) under a dm thin-pool; here one concat `[<md>, <d0>]` under one lvol store whose metadata
  region is member 0. `main` exports a side once per CN; here one subsystem per leg admits only
  the primary's host (difference (8)). Mirrors have three legs (difference (13)).

### 6.3 `lab.volume_create_delete`

- **Rows:** R13, R16, R18. Parity: P-28, P-31, P-32, P-50.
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
  5. P-32: an lvol made by hand under the name of a volume not yet made, holding a cluster: the
     converge refuses it by name and deletes nothing; deleted by hand, the next converge makes the
     volume.
  6. P-50: the record gives the subsystem a new id under the same NQN; each cntlr sends
     `nvmf_delete_subsystem` and makes it again with the new serial (namespace, listener, hosts),
     its gates untouched; the kernel host reconnects and reads its block.
  7. The delete. Namespace: primary `dnv_gate_set_mode fail_all`, `dnv_gate_suspend` with a fail
     action, `nvmf_subsystem_remove_ns`, `dnv_gate_delete`; standby `nvmf_subsystem_remove_ns`,
     `dnv_gate_delete`; the head goes from the kernel host. Volume: `bdev_lvol_delete`; the store
     is back to its counts before the volume. Subsystem: `nvmf_delete_subsystem` on each cntlr.
- **Differs from `main`:** `main` makes a dm-thin volume per slice, a raid0 over them, an ns-dev
  (a dm device with a dm-error table under it) and an nvmet namespace; here a thin lvol and a gate
  (no stripe at one slice). Volumes report no volatile write cache (difference (1)) and 4096-byte
  blocks (difference (3)). `main`'s agent discards a volume before it removes it; here the lvol
  delete frees its clusters.

### 6.4 `lab.host_io`

- **Rows:** R4, R6, R13, R16, R34. Parity: P-29, P-36, P-42 to P-44, P-47, P-48.
- **What it does:** a pool whose data sides hold each DN's pattern in their first 32 clusters
  before they are provisioned, and a 192 MiB volume served to both hosts (6.3).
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
- **Differs from `main`:** dm-thin zeroes around a partial write of a new block; here
  zero-on-allocate writes zeros over a whole new cluster with one Write Zeroes before its mapping
  exists, so old leg content never shows (R13). The host sees 4096-byte blocks and no volatile
  cache (differences (1), (3)). Write Zeroes passes as a command through gate, lvol, concat and
  mirror, as it passes through `main`'s dm targets.

### 6.5 `lab.growth`

- **Rows:** R19. Parity: P-38.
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
- **Differs from `main`:** `main`'s worker reads the thin pool's used blocks from the primary's
  status line and appends a data group past the pool's mark; the primary reloads the data concat,
  then the thin pool. Here the concat grows in place (`dnv_concat_append`) and the store on the
  agent's call. The auto-grow on a mark is `lab.auto_grow` (6.11).

### 6.6 `lab.data_bitmap`

- **Rows:** R6, R27. Parity: P-32, P-40.
- **What it does:** a pool with two legs per mirror (on `dn1`, `dn2`), two 64 MiB volumes served
  to the kernel host, one block written in each of 9 chosen volume clusters.
  1. F3 and F4 exact: F3's used clusters are the metadata clusters plus every lvol's allocated
     ones; each volume's F4 is exactly its written clusters; the data mirror's regions holding a
     used cluster, by the lab's mapping and by brute force, agree.
  2. Token 0 after a mirror start: the primary's process killed and started again, the cntlr
     promoted to term 2; its converge fences, attaches, sends `dnv_mirror_start` x2,
     `dnv_concat_create`, `bdev_lvol_load_lvstore`, and `dnv_mirror_set_data_regions` with token 0
     to each mirror it started (the metadata mirror all regions, the data mirror exactly the
     regions with used clusters); the resync ends; every written block reads back; nothing is
     created again (no `bdev_lvol_create`, `bdev_lvol_create_lvstore` or `dnv_mirror_create`).
  3. A request: a third leg on `dn3`, its side prefilled with a pattern, joins the data mirror in
     the record (role joining), and the CN agent's converge adds it (`dnv_mirror_add_leg {wipe:
     true}`; `flows_m6.data_bitmap_add_leg`). The mirror asks for a data bitmap; the responder
     reads F3 only then and answers with the request's token (the status shows a token only while
     it is wanted); the fill is a copy of exactly those regions. The legs are compared byte-exact
     over the whole data area (`oracle.compare_legs`: dnvtest's pattern decoder does not apply to
     lvol data): every cluster F3 lists and every cluster of the copied regions equal on the three
     legs, a region outside them holding the new side's prefill on it alone (the control).
- **Differs from `main`:** `main` reads `thin_dump --metadata-snap` after suspending every thin
  device, and pushes a leg's map to the copy; here two fork RPCs read the store's used clusters
  and an lvol's allocated clusters live, the agent maps clusters through the concat to mirror
  regions, and the mirror asks for the map itself, with a token, once every write issued before
  the new leg joined has ended. The metadata mirror gets all ones, as `main`'s meta legs read all
  written.

### 6.7 `lab.discard`

- **Rows:** R34. Parity: P-31, P-33, P-34.
- **What it does:** a 128 MiB volume served to the kernel host.
  1. 8 fresh clusters written (one block each): F3 +8, the store's free count -8, F4 = 0 to 7.
  2. An aligned 4 MiB `blkdiscard`: 4 clusters freed (F3, F4, free count); a 512 KiB one: none.
     The journal verifies.
  3. `fstrim`: a fresh volume with `mkfs.ext4`, a 16 MiB file written and removed, `fstrim`: the
     volume's F4 drops by at least 14 clusters.
  4. A volume holding 64 MiB deleted: the store's counts back to before it.
- **Recorded, not asserted** (whether a deleted volume's clusters reach the DN as unmaps, P-33):
  the unmap and Write Zeroes counters of the mirrors, the concat's members and the leg bdevs, and
  each DN side's `bdev_get_iostat`; the ext4 volume's F4 after `mkfs`, with the file and after
  `fstrim`.
- **Differs from `main`:** dm-thin frees whole blocks and passes discards down to the legs (not
  while a leg has two sides); here a thin lvol frees whole clusters on unmap, and gate, concat and
  mirror pass unmaps down as unmaps; there are no two-sided legs (difference (5)). `main`'s agent
  discards a volume before its delete; here the delete frees the clusters.

### 6.8 `lab.no_space`

- **Rows:** R21, R19. Parity: P-37.
- **What it does:** a pool with a 64 MiB data mirror and a 256 MiB volume, served to both hosts; the
  store filled through the host process (one block per free cluster). Then a write into a new
  cluster through the host process, an overwrite of an allocated block, and a write into another
  new cluster through the kernel host; then a growth (6.5) and the same writes again.
- **Checked:** the host process's write completes at once with NVMe status 0/0x81 (Capacity
  Exceeded) in under 5 s, below the gate's 10 s hold; the gate stays active and holds nothing
  (its `counters.holds` unchanged); the overwrite succeeds; the kernel host's write fails with
  ENOSPC, and the kernel log since the step shows no path or I/O error line (its no-space lines
  are `I/O Cmd(0x1) ... (sct 0x0 / sc 0x81)` and `critical space allocation error`); after the
  growth both writes succeed.
- **Differs from `main`:** dm-thin queues IO that needs a new block until a grow or its timeout;
  here a full store fails the write at once with Capacity Exceeded and nothing queues (difference
  (2)). The gate's hold-on-error never holds a no-space error.

### 6.9 `lab.status`

- **Rows:** R35. Parity: P-79.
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
- **Differs from `main`:** `main`'s agents parse `dmsetup status` lines, md's sysfs and nvmet's
  configfs; here one JSON status call per module (difference (11)), and the same predicate reads
  them on every node.

### 6.10 `lab.converge_idempotent`

- **Rows:** R36. Parity: P-66.
- **What it does:** a pool with a 64 MiB volume, a journaled load in the host process on its first
  half and one through the kernel host on its second half, both running throughout. Four passes
  over every node with each agent's client refusing any method that is not a read: a second
  converge with the same syncups; one after new revisions with nothing changed; one by new agents
  over the same node files; one after the refusals below. Every row of every pass is ok and every
  node's RPC log shows reads only. Refused, and nothing changed in the
  node's files: side syncups of a lower revision at a DN; cntlr syncups of a lower revision and of
  a lower term at each CN. Both loads clean and verified.
- **Differs from `main`:** the same converge-by-name model as `main`'s agents. SPDK holds no
  state across a process restart, so "a restart changes nothing" is checked with new agents over
  the same files and the same processes; a process restart is a failover (difference (12); the
  failover cases, 6.13 on).

### 6.11 `lab.auto_grow`

- **Rows:** R19, R20 (the warning). Parity: P-38, P-39.
- **What it does:** a pool of small data groups (64 MiB) whose limit is three data groups (its
  metadata sized for three), a 192 MiB volume served to the kernel host, and the worker's
  auto-grow reaction (`flows.grow_reaction`) in passes every 0.5 s: per primary CN,
  `bdev_lvol_get_lvstores` (the agent's `growth_wanted`: used data clusters against the mark,
  50 %, and `used_md_pages` against `total_md_pages`, 80 %); a slice past the mark gets one data
  group through the growth of 6.5 (DN sides and exports, then on the primary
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
- **Checked:** each growth as R19 confirms it: the concat's new last member present at the old
  size, `total_data_clusters` up by exactly its clusters, the new mirror running, never resynced,
  no region copied, no data bitmap wanted; exactly one growth per crossing (the passes go on
  for 3 s after it, and until the load's whole range is allocated, without another); every load
  clean and verified; the kernel log since the loads began shows no path or I/O error line. P-39:
  below its mark the metadata warning never fires; with the mark set at the store's own use
  (`used_md_pages` 3 of 2044) the reaction gives one warning row naming the store, grows
  nothing and sends nothing.
- **Differs from `main`:** the same reaction (`main`'s worker reads the used blocks from the
  primary's thin-pool status line and appends a data group past the pool's mark, one reaction per
  pool per pass); the growth itself is 6.5's. `main` also appends a meta group past a metadata
  mark; here the metadata region has a fixed size (difference (4)), so the lab only warns, and a
  slice stops at the limit its metadata was sized for.

### 6.12 `lab.converge_sweep`

- **Rows:** R36. Parity: P-65, P-66, P-80 (the CN's part), P-81.
- **What it does:** a pool and a 128 MiB volume, a journaled load in the host process (queue depth
  2) on its first half and one through the kernel host (2 threads) on its second half, both from
  the export to the case's end.
  1. Half-done exports (P-81, the DN's part): before the sides are provisioned, the export of
     one leg on `dn1` is left as a DN agent dying after `nvmf_create_subsystem` leaves it, and one
     on `dn2` after `nvmf_subsystem_add_ns`; the provisioning converge sends exactly what each
     lacks (`nvmf_subsystem_add_ns`, `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host`;
     `nvmf_subsystem_add_listener`, `nvmf_subsystem_add_host`) and nothing is made again.
  2. The CN's sweep (P-80) on the primary, with a 3 s grace: made by hand, a gate of an unknown
     namespace, a thin lvol `c3-{td}` of an unknown volume in the served store, and a host-facing
     subsystem of model `dnv` with a 16-hex-digit serial are `pending` at the first converge and
     removed past the grace (`dnv_gate_delete`, `bdev_lvol_delete`, `nvmf_delete_subsystem`); a
     malloc bdev, a subsystem of model `lab`, one of model `dnv` whose serial is no id, another
     cluster's gate, a gate whose dnv name does not decode and a foreign lvol in the store are
     left.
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
  6. The lab stopped (P-65, P-66): every agent idle and every bitmap responder stopped for
     180 s (`--stop-s`) under the two loads: no RPC reaches any CN or DN, the loads go on
     without a failed IO; then new agents over the same node files: their first converge on
     every node sends reads only, and the pool is sound.
- **Checked** as well: both loads clean and verified (no write lost, no read back in time),
  the kernel log since the loads began shows no path or I/O error line.
- **Differs from `main`:** `main`'s agents find suspended dm devices and resume them, and remove
  dnv-named leftovers past an age read from configfs; here a gate's suspend, a stopped mirror
  and a missing concat or store are the half-done states, and SPDK keeps no creation time, so the
  age is the agent's first sighting (`seen.json`). `main` stops the control plane (etcd) for its
  cut-off test; the lab has no separate control plane, so its agents and responders stop instead.
  `main`'s tests have no counterpart of a mirror stopped under its concat; the lab re-stacks the
  slice in place under suspended gates.

### The failover cases: what they share

**The world.** That of 6.1 to 6.12 (above), with the CNs' `dup_host_policy`
(`restrict_per_listener`, as in every case) read back from each CN with `framework_get_config`,
and the timer rule checked before any process starts (`failover.check_timers`, section 1): D 2 s
< L 4 s, D + 0.1 s < 11 L / 16, H 10 s (at most 19 s), every suspend deadline in [1 ms, 20 s],
L + H 14 s < the host's IO timeout, the gate's 20 s age cap < the IO timeout, margin 3 s at least
0.5 s, at least D and at least L / 16 + 0.5 s; the lane's `nvme_core` reads `io_timeout` 30 s and
`max_retries` 5. A pool `p1` (one slice, 3-leg mirrors) whose first cntlr, on `cn_a`, is primary
at term 1 and `cn_b` standby; one 192 MiB volume served to both hosts. Every failover runs under
the host check (`hostcheck.HostCheck`): the SPDK host's journaled load on [0, 96 MiB), the kernel
host's on [96, 144 MiB), both running from before the fault until both make progress again after
it, both journals verified twice (after the recovery and after every mirror's resync), the kernel
log since a mark judged (no I/O error line, no command of an IO queue timed out at a target, no
no-space line, no unexplained line; a readahead read failed on a path device is a path line, since
no application sees it fail: `host.readahead_on_path`), no write of the fresh-cluster writer
failed (the writer keeps its device open, so that udev does not probe it again after each write),
the paths' ANA states sampled, write cache "write through" on the head and every path. Each
failover part then asserts its pause guard (`flows_m5.pause_guard`): the kernel host's longest IO
and the host process's longest time without a successful IO below the host IO timeout (30 s) plus
the time the case itself holds the failover (an inspection, a held fence, a silence window and its
snapshots, a park, a level held; recorded as `pause_guard_s` with each part). `lab.takeover`'s
world gives every process a loopback address of its own (127.0.0.11 for `cn_a`, .12 for `cn_b`,
.21 to .23 for the DNs: the flow's `world_needs`, the option `--addrs`), so that its part (d) can
cut one CN from the DNs alone; those processes start with socket zero copy off (below). The lab
waits for each controller the host process detached to go before it stops that process
(`host.SpdkHost.close`), against a stock race in the process's shutdown
([open_questions.md](../../open_questions.md) A17).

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
without the lease wait (R28), so its pause is the bring-up alone. The host check accepts such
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
dnv namespace (a clone's source, read by a CN's `bdev_nvme`, R23) sees IO errors in any phase
that keeps every path of the namespace inaccessible for longer than 10 s
([open_questions.md](../../open_questions.md) D1).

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
one it fails the IO in flight (a clone's source reader: R23; the others:
[open_questions.md](../../open_questions.md) D6).

**Socket zero copy on the lab's own loopback addresses (a finding).** SPDK's posix sockets send
with `MSG_ZEROCOPY` on the target side (`enable_zerocopy_send_server` defaults to true) unless the
socket is on a loopback interface, and `spdk_net_is_loopback` (`spdk-26.09/lib/util/net.c`) decides
that by finding the socket's own address among the interfaces' addresses: 127.0.0.1 is `lo`'s, but
127.0.0.11, .21 and the others are routed to `lo` without being assigned to it, so they count as
not loopback. With zero copy on, a read at queue depth 1 from a CN to a DN takes about 44 ms on
the lane while the DN's AIO disk answers in 0.5 ms, so a dirty load of the 2,044 metadata pages
by the serial scan, one page at a time, takes about 90 s; with zero copy off, under 2 s (every
lvol store load takes the batched scan, R30). The lab therefore starts every process with zero
copy off whenever it uses `--addrs` (`sock_impl_set_options` at start-up,
`world.SOCK_NO_ZCOPY`: what SPDK chooses by itself for 127.0.0.1). The kernel mechanism behind
the 44 ms is not established (40 ms is Linux's least delayed-ACK time), nor whether reads at
queue depth 1 stall the same way over a real NIC, where SPDK turns zero copy on by design
([open_questions.md](../../open_questions.md) D5).

### 6.13 `lab.standby`

- **Rows:** R29, R16. Parity: P-10, P-42 to P-44, P-48.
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
  4. Under the host check, the standby's process killed (`kill -9`) and started again: the same
     six calls, its path back inaccessible, a second converge reads only.
- **Checked** as well: with the standby added (3) and with its process killed and started again
  (4), the host process's longest pause and the kernel host's longest IO stay under 1 s (the
  host process's load status is read every 100 ms).
- **Differs from `main`:** `main`'s standby keeps the leg connections, the leg devices and each
  volume's dm-error; here it holds only the subsystem and a gate per namespace with no base, and
  no DN admits it (difference (9)).

### 6.14 `lab.planned_handover`

- **Rows:** R28 (planned handover), R15. Parity: P-48, P-56.
- **What it does:** three handovers under the host check, `cn_a` to `cn_b` (term 2), back
  (term 3), and to `cn_b` again (term 4) after the worker has suspended `cn_a`'s gate for 10 s
  with the action resume (a snapshot barrier's suspend) under the loads.
  1. The old primary's `release()` (`_teardown(orderly=True)`): exactly
     `nvmf_subsystem_listener_set_ana_state` inaccessible (group 1), `dnv_gate_set_mode
     fail_all` 3/0x02, `dnv_gate_suspend {deadline_ms: 5000, action: "fail"}`,
     `bdev_lvol_unload_lvstore` (clean, answered `true`), `dnv_concat_delete`,
     `dnv_mirror_stop` x2 (each `true`), `bdev_nvme_detach_controller` x6. In the third, before
     the suspend: `dnv_gate_resume {name}` of the gate found suspended with the action resume,
     after the mode; right after the release the gate has no base and its `hold.action` is
     `fail`, and until past the worker's suspend deadline it never opens a base again (the pool
     is judged sound after that deadline).
  2. The DNs fenced for the new term (the old host removed, the new one admitted).
  3. The new primary: `dnv_gate_set_lease`, `bdev_nvme_attach_controller` x6 (each after its
     DN's confirmation), `dnv_mirror_start` x2 (clean: `resync.active` false), `dnv_concat_create`,
     `bdev_lvol_load_lvstore` (clean: no "Performing recovery"),
     `dnv_mirror_set_data_regions` x2 (token 0), `dnv_gate_attach` (in the second and third, then
     `dnv_gate_set_mode pass`: an earlier release had left that gate `fail_all`), then no lease
     wait: every mirror reports a clean start after a fence pass that confirmed every leg, so the
     promotion check wants `lease_skipped`, no `lease_waited`, and the listener optimized no
     earlier than the last fence confirmation (R28); `nvmf_subsystem_listener_set_ana_state`
     optimized.
  4. The old primary converged as a standby (nothing written); every DN admits only the new
     host; the new gate's lease is the new term's, not lost; the pool sound; the identity at the
     kernel host the same, the paths' ANA states swapped.
- **Checked** as well: the kernel host fails no IO; the pause guard is the host IO timeout (30 s),
  in the third plus the time the worker's suspend held IO before the release; clean starts, so
  no resync after any handover.
- **Differs from `main`:** `main`'s old primary keeps its legs connected as a standby and its
  ns-devs on dm-error; here it detaches everything below the gates (difference (9)). A handover
  whose mirrors all start clean, as here, opens without the lease wait (R28, decision row 139 of
  [docs/DECISIONS.md](../DECISIONS.md)): the hosts' pause is the release and the bring-up.

### 6.15 `lab.takeover`

- **Rows:** R28 (takeover), R30, R3. Parity: P-06, P-57, P-58, P-63, P-64, P-67.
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
     The fresh-cluster writer's writes are all acknowledged and read back, its other blocks zeros
     (P-58). The killed CN started again comes back a standby.
  2. (b) The new primary killed, the old one promoted (term 3) with the worker fencing first; in
     the fence's shadow `dn2` is killed (after the worker's fence confirmations) and started
     again, converging from its own files (no syncup): each of its leg exports lists only the new
     host and refuses the old one. Then the new primary's converge (its fence finds the
     confirmations held).
  3. (c) The primary killed and the standby promoted (term 4) with its fence of `dn3` held by
     the test for 15 s: each pass has an error row per `dn3` leg's fence and nothing else but
     pending rows, every `dnv_mirror_start` it sends (the attached legs only) refused -EAGAIN
     "healthy legs missing", none with `force`, no concat, no store, the gate without base, the
     listener inaccessible, the hosts waiting. Unheld, the next pass fences, attaches, starts,
     loads dirty and opens one lease and the margin after `dn3`'s confirmation.
  4. (d) Three pools and one CN cut (P-64), in the case's world with an address per process: two
     more pools made, each served to both hosts, with primaries on both CNs (`p2` on the other CN,
     `p3` on the cut one), each under a host check of its own (`p1`'s goes on from (a) to (c)).
     Every packet of the primary of `p1` dropped (nftables: its listener, its address and port,
     both ways, and its address to each DN's port, both ways); the two pools it served promoted
     to the other CN, each its own term and lease group, and converged there in one converge
     (fence, attach, unclean starts, dirty load for both pools, then each pool's lease wait from
     its own confirmations, earliest first: the agent opens the pools that wait after building
     every pool of the pass, one pool after the other, [open_questions.md](../../open_questions.md)
     A7); at the host process's keep-alive timeout (10 s) the worker resets the host process's own
     connections to the cut listener (SPDK's initiator acts on no missed keep-alive: the finding
     above). Checks: each moved pool's promotion (its lease wait, from the agent's timeline and
     from the DNs' confirmations, and its legs' attaches after the fence) and its pause guard
     (the takeover's, 30 s); every host check clean (no host IO
     error, the journals verified twice); the pool the other CN served paused under 1 s at both
     hosts, with its mirrors running, its lease held and no leg out. Then the drops restored (the
     table checked gone): the cut CN's fence watch freezes the two lease groups, tears the two
     stacks down (abandon unload) and its gates release at their deadline (`no_base`); the host
     process's connects still backing off are reset and its paths to the cut CN must be back
     within 30 s; the CN converges back as their standby.
- **Checked** as well: each part's pause guard is the host IO timeout (30 s) plus what the part
  itself holds (the inspection in (a), the DN's restart in (b), the 15 s hold in (c)). A dead
  primary's path is disconnected for the host process, so its ANATT does not fail the IO there.
- **Differs from `main`:** `main`'s standby has the legs connected already; here the new primary
  connects them at the takeover (difference (9)), which adds the attaches to the bring-up before
  the lease wait. A kill on the lane is seen at once (an RST on 127.0.0.1); a dead machine is seen
  only by keep-alive, so the lane's takeover times are lower bounds.

### 6.16 `lab.deposed_primary`

- **Rows:** R28 (deposed primary, fence watch, term), R3. Parity: P-05, P-59 to P-62.
- **What it does:** under the host check throughout.
  1. (a) Fenced while serving. The primary cut from the lab (no syncup, no converge, its bitmap
     responders stopped; its process runs on and serves), the standby promoted (term 2), and the
     worker fences DN by DN, reading at each DN's confirmation the DN-side write counters of its
     sides (`bdev_get_iostat`: writes, unmaps, copies) and the hash of their superblock areas.
     Until one lease, the leg deadline and 3 s after the last confirmation, sampled every 0.5 s:
     no counter moves, and the old primary's mirrors go `frozen` with `lease.held` false and its
     gate's `lease.lost` true (the gate holds the IO that fails meanwhile, hold on error, and
     fails it at the lease loss or at the hold's deadline, whichever comes first). The new
     primary's converge, its counters and hashes read again at its `fence_confirmed` event
     (before its first attach): unchanged. The out legs (the old primary excludes the legs of the
     DNs fenced first, as it should) re-added by the worker (`dnv_mirror_readd_leg`, the agent's
     leg step). The old primary's fence watch (`check()`) then sends exactly the deposed
     teardown: `dnv_mirror_freeze`, the listener inaccessible per group, the gates' release
     (`dnv_gate_suspend` with the fail action; their mode is `fail_all` already),
     `bdev_lvol_unload_lvstore {abandon: true}`, `dnv_concat_delete`, `dnv_mirror_delete` x2 (no
     stop), `bdev_nvme_detach_controller` x6.
  2. (e, inside a) A single-path host: a second volume in a subsystem of its own, served only to
     the host process through the old primary's listener; a write in flight on it from the last
     confirmation on: it neither completes nor fails while the old primary is deposed (its ANA
     Inaccessible completions counted; the listener optimized through the silence window, and
     inaccessible from the old primary's teardown on, for 2 s before the next step), and once a
     path through the new primary is added it completes there; the block reads its seed. The host
     process's ANATT (10 s from the listener going inaccessible) bounds how long such a write
     can wait; the part stays inside it.
  3. (b) Deposed while every leg still admits it: the other CN promoted (term 3) and the old
     primary's syncup pushed first, so its converge finds a stack of an older term and runs the
     deposed teardown before any DN changes. A test hook at its `frozen` event (right after
     `dnv_mirror_freeze`): every mirror `frozen`; after the leg deadline and 0.5 s, the snapshot
     S0 (the DN-side counters, the hashes of each leg's superblock area, metadata, 32 sampled
     used clusters and the store's 8 next free clusters, and its own leg bdevs' counters); then
     2.5 s more with its listener still optimized under both loads, during which the SPDK host
     gets ANA Inaccessible completions from it (the frozen node refuses their IO at its gates) and
     no counter moves. Then its teardown goes on: the same deposed calls, and the counters and
     hashes equal to S0 after its last detach (its own leg bdevs' at the `detaching` event).
     The positive control: every data side's write counter rises under the load up to the
     freeze.
  4. (c) A hung primary: `SIGSTOP`, the standby promoted (term 4), the worker's fence (the DNs'
     targets drop the stopped node's controllers themselves), `SIGCONT` at once; the same silence
     window as (a), the old primary frozen once it runs again, its fence watch's teardown. The
     host process's path to the hung node stops being current at its freeze, not by a keep-alive
     (the finding "SPDK's initiator and a path that goes silent", above).
  5. (d) A stale stack: a handover to the other CN (term 5); that CN cut while serving and the
     first promoted (term 6), the cut CN keeping its term-5 stack frozen (its fence watch not
     run); a planned handover back to it (term 7): its converge finds "built under term 5" and
     mirrors at term 5 (`_old_stack`) and runs the deposed teardown before its term-7 fence and
     first attach. Then the same with its node files lost (term 9): "no term file". In each round
     the legs the cut primary wrote while the other fenced DN by DN are out, and are re-added.
- **Checked** as well: each part's pause guard is the host IO timeout (30 s) plus the time from
  the fault to the new primary's converge (the worker's fence and the silence window in (a), the
  freeze, the snapshots and the held window in (b), the stop, the fence and the silence window in
  (c)); in (d) each failover's guard is the IO timeout.
- **Differs from `main`:** `main` reloads the old primary's side devices onto dm-error at each
  DN; here the DN's fence removes the old host (difference (8)), and the old primary, once its
  lease is lost, freezes and fails its hosts' IO with ANA Inaccessible. A single-path host waits
  where `main`'s host fails the write (difference (17)): shown here for the host process, whose
  listener on the old primary is inaccessible for about 2 s of its wait (at its ANA transition
  timeout, 10 s, it would fail the write too), and for a Linux host on one path by
  `lab.single_path` (a) (6.42).

### 6.17 `lab.host_acl`

- **Rows:** R16. Parity: P-45, P-49.
- **What it does:**
  1. (a) A subsystem with an empty host list: a connect of the kernel host and of the host
     process refused through both CNs (the kernel's `nvme connect` "could not add new
     controller", the host process's attach -EIO). The kernel host granted: each CN sends exactly
     `nvmf_subsystem_add_host` of that host; it connects through both (one head, optimized and
     inaccessible), while the host process is still refused; then granted too, its write lands.
  2. (b) A second pool (both CNs, `cn_a` primary) whose subsystem names the first pool's NQN
     (set in the record by hand: the record refuses it, `main`'s control plane may hold it): on
     each CN its converge builds nothing under the NQN and gives the error row "NQN <nqn> is pool
     p1's: nothing built under it"; the first pool's data reads back. Once the hosts have left the
     NQN and the first pool's namespace and subsystem are gone, the next converge builds the second
     pool's subsystem under the NQN with its serial; the kernel host reads its volume as zeros.
- **Differs from `main`:** none in behaviour: nvmet's allowed-hosts list and SPDK's are the same
  ACL; a refused host gets Connect Invalid Host.

### 6.18 `lab.host_cut`

- **Rows:** R17, R15, R16. Parity: P-46.
- **What it does:** the kernel host connected with `fast_io_fail_tmo` 5 and `ctrl_loss_tmo` 30,
  the host process on the same namespace; both loads under the host check.
  1. (a) The kernel host cut: on each CN exactly `nvmf_subsystem_remove_host {timeout_ms:
     15000}`, no controller of it left; its controllers leave `live`, their reconnects refused;
     its first write fails within `fast_io_fail_tmo` and 2 s (the kernel's "failfast expired",
     then "no available path - failing I/O" per IO); the host process sees no failure and no
     pause (under 1 s). Granted again, it reconnects and its next load runs clean.
  2. (b) A cut while the primary's gate holds IO (the worker's suspend with the action resume):
     the primary's pass reports "removal of <host> waits: gates <gate> hold IO" and sends no
     `nvmf_subsystem_remove_host`; the standby removes it at once. The same pass then resumes
     the gate (the converge resumes any gate it finds suspended on a primary but one of its own
     snapshot barriers, section 5), and the next pass removes the host; the host process sees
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
- **Differs from `main`:** `main` ends a cut host's connection through nvmet's debugfs; here
  `nvmf_subsystem_remove_host` does, and waits for the host's IO, so the agent never sends it
  while a gate holds IO. A cut host's IO waits unless it sets `fast_io_fail_tmo` (section 4).

### 6.19 `lab.park`

- **Rows:** R31, R28. Parity: P-52.
- **What it does:** two 64 MiB namespaces in one subsystem, v1 (ANA group 1) under the kernel
  host's load and v2 (group 2) under the host process's.
  1. (a) v1 parked for the host's IO timeout plus 5 s (35 s): the primary sends exactly
     `nvmf_subsystem_listener_set_ana_state` inaccessible (group 1), `dnv_gate_set_mode
     fail_all` 3/0x02, then the drain of the v1 gate's writes in flight, `dnv_gate_suspend
     {deadline_ms: 10000, action: "resume"}` and `dnv_gate_resume` (R31, P-41); the standby
     nothing.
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
- **Differs from `main`:** the same pause: `main` moves the namespace to its inaccessible group
  and the ns-dev onto dm-error; here the group goes inaccessible and the gate fails what was
  already past the target with ANA Inaccessible. One fixed ANA group per namespace (difference
  (15), section 5).

### 6.20 `lab.read_only`

- **Rows:** R32. Parity: P-53.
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
- **Differs from `main`:** `main` reloads each ns-dev onto dm-flakey; here the gate's mode. The
  host sees the same: reads served, writes failed.

### 6.21 `lab.teardown_ladder`

- **Rows:** R33, R28. Parity: P-54, P-55.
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
     (`SIGSTOP`) while the mirrors stop (`no_thinpool` to `no_redund`): the primary's only error
     rows are the fences of that DN's legs, a call to the stopped DN times out (the test's call,
     2 s); once it runs again the primary's leg controllers to it reconnect (waited for: they
     leave `reconnect_is_delayed`), and climbing back the mirrors find its legs out with a saved
     map, re-added by a catch-up. A passthru made by hand over a leg bdev (`labhold`): the
     mirror's start refused twice naming that leg, then started once it is gone; made again on
     the way down, the leg's detach takes it with the leg.
- **Differs from `main`:** at `no_thinpool` to `no_side` the host waits, where `main`'s namespaces
  stay on dm-error and the host gets IO errors (difference (16)); for a Linux host on one path
  too, `lab.single_path` (b) (6.42).

### The leg-operation cases: what they share

Each of the nine cases runs in phases, (a), (b), ...: a fault or an operation on a leg under the
loads, then the oracle of every operation (below). They run at one slice only (the cases at four
slices, after 6.34).

**The world.** The failover cases' start (`failover.start_world`: the timer rule, the CNs with
`restrict_per_listener`), and a topology per case (`flows_m6.M6_WORLD`, the flow's World needs):
the seven 3-leg cases add `dn4` (port 4424, 768 MB; core 3, `0x8`, or dn3's core `0x40` with
`--cn-cores 2`: section 5, working choice 2 of the leg cases), a DN that holds no leg until a
replace or a repair moves one there, and make `p1` on `dn1` to `dn3`; `md_forced_start` and
`data_forced_start` make `p1` with 2-leg mirrors on `dn1` (A) and `dn2` (B), `dn3` the repair
target, no `dn4`. Every pool of these cases has `max_data_groups` 31 at metadata ratio 100
(`flows_m6.MAX_DG`, `flows_m6.M6_RATIO`), whatever the lab's default (ratio 10, section 1;
[open_questions.md](../../open_questions.md) A2), so its metadata mirror is 32 MiB (4 regions;
`md_len` 8188 pages) and its data mirror 256 MiB (32 regions; sides 33 and 257 MiB). Each case
starts from the same "hole layout": `v1` (64 MiB) written by the SPDK host's journaled load until
its 64 clusters are allocated, `v2` (64 MiB) one block per cluster on the primary, `v3` (32 MiB)
one block per cluster with its seeds kept, `v2` deleted; F3 then lists 128 used clusters,
`[[0, 96], [160, 32]]` (32 of metadata, `v1`'s, `v3`'s), so the data mirror's regions 0 to 7 and
16 to 19 hold data and 8 to 15 (an interior hole) and 20 to 31 none. `v4` (64 MiB) is the
AllocWriter's: one 4 KiB write into each next cluster, 2 per second, in bounded bursts where a
phase needs metadata writes (section 5, working choice 13 of the leg cases); its clusters land in
the hole.

**The oracle of every operation** (`legflows.op_check`,
[lab/dnvlab/oracle.py](../../lab/dnvlab/oracle.py)): the loads stopped and checked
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
regions copied times 8 MiB within 2 MiB of a survivor's from the fill's start, which the worker
brackets by readings right before and right after the agent's RPC: section 5, working choice 8 of
the leg cases); every gate active
with nothing queued and no hold since the phase began; the record's legs following the mirrors
(members exactly the healthy slots, UUIDs equal, no joining or leaving leg left). A takeover's
promotion passes the failover cases' promotion checks (`failover.promotion_checks`, expecting the
lease wait) by the leg-operation cases' lease-wait rule (section 5, working choices 20 and 23 of
the leg cases).

**The SPDK host's ANA transition timeout in these cases.** A takeover by the same cntlr
(`legflows.takeover_same`: `kill -9` of the primary's process, started again, promoted to a new
term) brings the host process's path back soon after the process is started again, to a listener
that stays inaccessible for the lease wait, while the standby's path is inaccessible too: once
every path has been inaccessible for the ANATT (10 s; the failover cases' part, before 6.13),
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

### 6.22 `lab.md_leg_fail_readd`

- **Rows:** R7, R5, R4. Parity: P-08, P-11 (a metadata leg).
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
     REMOVE (`bdev` null) with its missed map kept; 40 s after the removal `dn2`'s converge adds
     the listener back, the primary's converge attaches the controller again and re-adds `md2`
     (the probe path, its superblock an older key of the array): `catchup` again.
  3. (c) `md2` failed by an injection and held (`Leg.hold`); `kill -9` of `cn_a`, started again
     and promoted (term 2): every mirror starts unclean with `md2` given and `out`
     (`missed_regions` `unknown`), the store loads dirty, token 0, the lease wait (the promotion
     checked as above); `md2` released: a compare re-add over every metadata region, which
     writes only the pieces that differ.
- **Differs from `main`:** `main` takes a returning member back by mdadm's re-add over its bitmap;
  here the agent's `dnv_mirror_readd_leg` copies the regions the mirror missed (catch-up), or, after
  an unclean start, compares every region the data bitmap marks (difference (6)).

### 6.23 `lab.data_leg_fail_readd`

- **Rows:** R7, R6, R5. Parity: P-11, P-14, P-17.
- **What it does:** an error bdev under `d02`'s side; the kernel host connected (a 16 MiB volume
  `vk`).
  1. (a) Under the SPDK host's load and a kernel synced writer (1 thread, 4 KiB, O_DIRECT, 100 %
     writes): `dn1` killed, started again 5 s later from its files (its store's dirty load, its
     sides, its exports admitting only the stored host); `bdev_nvme` reconnects by itself (the
     leg bdevs never go away) and the agent re-adds `md1` and `d01` (`catchup` both); the kernel
     writer's longest write at most 2 s (a kill is seen at once).
  2. (b) A write failure under `d02` (no allocation needed): `out` `write_error` 0/0x06, `catchup`.
  3. (c) P-17's foreign bytes through the kernel host (O_DIRECT, `host.write_probe`): at `v3`'s
     byte 0 the 8 KiB of `md1`'s superblock slots, at its last cluster the first block of the
     metadata mirror's data area (the store's super block). This part and (d)'s P-17 checks need
     the kernel host (skipped with `--no-kernel-host`).
  4. (d) `dn1` killed and kept down, then the takeover by the same cntlr (term 2): the fences of
     `dn1`'s legs error rows (allowed), the mirrors start from `md2`, `md3` and `d02`, `d03`
     (their superblocks mark `dn1`'s legs out), the pool is served one lease and the margin after
     the confirmations of the legs given to the starts (section 5, working choice 20 of the leg
     cases) with `dn1` down (listener optimized, gates active; the lease wait checked from the
     agent's timeline and from `dn2`'s and `dn3`'s own confirmations, every attach after its DN's
     confirmation). P-17: every mirror at its own array UUID and term 2, the host reads its 8 KiB
     and 4 KiB back as written, `nvme list-subsys` lists no leg NQN. `dn1` back: the self-fence,
     the attaches, compare re-adds of `md1` and `d01` (the data compare skipping the empty
     regions, the compared ones byte-equal on every leg after it).
- **Differs from `main`:** `main`'s assembly needs every leg's superblock to name the array
  (dnv's names; udev rules keep the host's signatures off); here a mirror starts only from the leg
  bdevs the agent names, whose superblocks are at the legs' heads, outside the volume's reach.

### 6.24 `lab.leg_deadline`

- **Rows:** R5. Parity: P-12, P-13, P-14, P-15 (the 1 s cut).
- **What it does:** a delay bdev under `d02`'s side (`bdev_delay_create`, made by `dn2`'s
  agent); the kernel host connected. The bounds follow the pool's lease L and leg deadline D (4 s
  and 2 s by default, section 1; `legflows.deadline_out_s`, `legflows.idle_out_s`; section 5,
  fast-failover working choice 6), each with 1 s of slack for the polls.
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
     2 s default: [open_questions.md](../../open_questions.md) A6).
  4. (d) Idle for 3 s, then `dn2` cut: `md2` and `d02` go `out` within L/4 + D + 3 s (6 s by
     default), for `probe` or `deadline` (the lease probe's read stuck to the leg deadline); the
     newest superblock of `md1` and `md3` (and `d01`, `d03`), read raw, marks `dn2`'s slot out at
     the mirror's durable generation; the cut restored, both re-added.
  5. (e) `dn3` cut for 10 s under the SPDK load, the AllocWriter and the kernel synced writer:
     `md3`, `d03` go `out` (`deadline` or `probe`), no failed write at either host, the kernel
     writer's longest write at most 8 s; restored, re-added.
- **Differs from `main`:** `main` probes a health block on each leg and fails an md member early
  after two failed probes; here the mirror's own deadline and lease probe fail a leg (difference
  (7)). On loopback a dropped packet is retransmitted after 0.2, 0.6 and 1.4 s. The 2 s and longer
  cuts of P-15 are not run ([open_questions.md](../../open_questions.md) C6; the campaign's
  `dn_cut` cuts every DN from the primary past the lease, 6.43).

### 6.25 `lab.md_leg_replace`

- **Rows:** R8, R26. Parity: P-18 (metadata), P-20, P-21, P-23.
- **What it does:**
  1. (a) The pool's rate 4 MiB/s (`dnv_mirror_set_options {rate_mib_s}`, the agent's step 7c); a
     new leg `Y1` on `dn4` joining with `replaces` `md3` (its side prefilled, exported, attached):
     the agent's `dnv_mirror_replace_leg {name: <md>, old: <md3>, new: <Y1>n1, deadline_s: 600}`;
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
- **Differs from `main`:** `main` moves a leg by a dm-clone on the destination DN and an ANA flip;
  here the copy runs through the CN and every copy is kept throughout (difference (5)); a cancel is
  a fail of the filling leg.

### 6.26 `lab.data_leg_replace`

- **Rows:** R8, R26, R27, R34. Parity: P-19, P-22, P-35, P-40.
- **What it does:** delay bdevs under the three metadata legs' sides.
  1. (a) A new leg `Y` on `dn4` joining with `replaces` `d03`, held and attached: the test's
     `dnv_mirror_add_leg` of it is refused -ENOSPC ("already has 3 legs (use replace)"). The rate
     8 MiB/s; every metadata write delayed by the pool's leg deadline less 0.5 s
     (`flows_m6.p40_hold_us`: 1.5 s at the 2 s default), so that no metadata leg fails; a host
     process write into `v4`'s last cluster: 0.5 s later it is still pending and F3 lists one new
     cluster, `c*` (claimed in memory, its metadata not durable: P-40), the first of the hole
     (region 8), whose region held no used cluster before. `Y` released: the agent's replace; the
     mirror asks for a data bitmap and the responder reads F3 then (`c*`'s region in the answer).
     Whether the answer came before the held write completed is recorded, not asserted
     ([open_questions.md](../../open_questions.md) A6).
  2. (b) At `Y`'s second region `dn4` killed: the replace drops `Y`, `d03` stays `healthy`; `dn4`
     back 5 s later, the replace again, a new token, the copy from the start (mode copy).
  3. (c) During that copy: `v3`'s clusters 24 to 27 discarded, then 24 and 25 written again: `v3`
     allocates 32, 28, then 30 clusters; the data mirror's `unmaps` rise; 26, 27 read zeros, 24,
     25 their new seeds.
  4. (d) The skip, with the AllocWriter writing the rest of its budget (48 clusters of `v4` in
     all, so that region 15 stays empty) into the hole during and after the copy: first writes
     into regions the copy skipped, byte-equal on every leg after it (zero-on-allocate wrote
     their whole clusters); `v4` reads zeros past them. The controls are regions 15 and 20, still
     holding `Y`'s prefill (section 5, working choice 14 of the leg cases).
  5. (e) A second new leg `Y3` on `dn4`, another array's superblock planted on its side before its
     export, replacing `d02`: the agent's replace passes `wipe` (its timeline's `leg_replace`
     event says so), the mirror zeroes both superblock slots and copies over the data bitmap
     (mode copy), `d02` goes; `Y3`'s superblock then names the data mirror's array; the raw
     compare of every leg.
  6. (f) The new leg alone: `d01`, `Y3` failed and held, `Y` the data mirror's only healthy leg;
     the takeover; `d01`, `Y3` re-added by compare.
- **Differs from `main`:** `main`'s destination dm-clone pulls the regions the thin pool wrote;
  here the mirror asks the agent for the store's used clusters (F3) when the copy starts, and a
  cluster claimed later is zeroed on every leg before it is mapped. A replacement side that holds
  a valid superblock is wiped by the replace (`wipe`: section 5, working choice 1 of the leg
  cases).

### 6.27 `lab.leg_repair`

- **Rows:** R8. Parity: P-18 (both mirrors, at 3 legs).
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
- **Differs from `main`:** `main` keeps the bad leg as a retired leg; here it is removed and its
  side deleted (difference (6)).

### 6.28 `lab.scrub`

- **Rows:** R10. Parity: P-16.
- **What it does:** error bdevs under `md2`'s and `d02`'s sides; `d01` is the data mirror's slot 0
  (the repair source).
  1. (a) Clean scrubs (the agent's token-0 refresh from F3 first, `dnv_mirror_scrub {action:
     start}`): the metadata mirror `scrub.total` 4, the data mirror the regions of F3 (12), 0
     mismatches each.
  2. (b) Loads stopped; one write of `v3` (block 9 of its first cluster, data region 16) made to
     differ on `d02` only by the error bdev (`error_type` `corrupt_data`, `corrupt_offset` 100,
     `corrupt_value` 255), which in SPDK v26.09 writes its corrupted copy at the side's byte 0
     (section 5, working choice 27 of the leg cases; [open_questions.md](../../open_questions.md)
     B7): `d02` misses the write (its block keeps the previous seed) and its superblock slot A
     holds exactly the host's block with byte 100 flipped, slot B still the newest superblock,
     the mirror's; the raw compare finds one differing cluster, on `d02` alone; the scrub finds 1
     mismatch in its region and changes nothing (the compare again the same);
     `dnv_mirror_scrub {action: repair, regions: [R]}` from slot 0 (`d01`) makes every leg hold
     the other legs' copy of the cluster; a scrub again 0; the host reads the written seed back
     five times.
  3. (c) The same for a metadata page (`md1` the metadata mirror's slot 0): a write into a fresh
     cluster of `v4`, its allocation's metadata write missed by `md2` (its slot A no superblock
     after it, slot B the mirror's).
  4. (d) Under the SPDK load, a read failure injected under `d02` and a scrub: `d02` goes `out`
     `read_error`, the scrub ends over the other legs with 0 mismatches, no host error, `d02`
     re-added (`catchup`); the data mirror's `counters.read_retries` (reads sent again to another
     leg after a leg's error) before and after recorded.
- **Differs from `main`:** md rewrites an unreadable sector from the other member and records a
  bad-block range when that fails; here a read error fails the leg, which the agent re-adds, and
  there are no bad-block ranges (difference (6)).

### 6.29 `lab.md_forced_start` and 6.30 `lab.data_forced_start`

- **Rows:** R9, R6, R8 ("add, then remove"), R7 (another lineage). Parity: P-09, P-24, P-25, P-26.
- **What it does:** one flow (`flows_m6.forced_start_case`), T the metadata mirror (6.29) or the
  data mirror (6.30), U the other; 2-leg mirrors, A on `dn1`, B on `dn2`.
  1. (a) The start rule: at `no_redund` (an orderly stop) a start of T from A alone is refused
     -EAGAIN naming B's UUID; both start clean; B failed under the load and its missed map saved
     by the next orderly stop; B alone is refused naming A; both start clean with B `out` and its
     saved map, and B catches up from it.
  2. (b) B failed and held, the rate set, a repair of B onto `dn3` (C joining, B leaving); at C's
     first region `dn1` (A, T's last healthy leg) killed: T's IO fails up to the gates (held), T
     loses its lease, and `cn_a`'s fence watch runs the deposed teardown within the pool's lease,
     its leg deadline and 33 s (`flows_m6.lease_loss_bound_s`: 39 s at the defaults of section 1);
     the promotion (term 2): T's start refused -EIO for C (wiped, never a member), again without
     it -EAGAIN naming A, no listener optimized at term 2, every attach after its DN's
     confirmation; the lab refuses a forced start of U while it runs (6.30), of C (joining) and of
     B alone (it was out while A was healthy: a loss); the mirror refuses a forced start from B at
     its own term (-ESTALE, -116) and one from C (-EIO); `dn1` back, the person's confirmation of
     A and B: a fresh term (3) by a promote, the old stack torn down, T's `dnv_mirror_start {legs:
     [A, B], force: true}` starts with a warning and `forced` true, then the agent adds C (`wipe`,
     a copy) and only then removes B ("add, then remove": every successful add of C before the
     first successful remove of B); term 3's promotion check expects the lease wait (a forced start
     is no evidence, R28); a forced start of T while it runs refused by the lab. The host
     process's IO may fail at its ANA transition timeout from the teardown to the forced start
     (above).
  3. (c) Another lineage: C failed and held, its controller detached (the slot closed), its export
     deleted; on `dn3` a forced start of a mirror over C's side alone at term 1000, then deleted; C
     exported again and released: `dnv_mirror_readd_leg` is refused -ESTALE (-116, "written by a
     newer term"). C's superblock carries the forced start's record, so the agent holds C (a
     pending row naming the record, "its superblock carries a forced-start record (term 1000,
     generation N): its wipe waits for a person's confirmation of that record", the event
     `lineage_held`, C not taken back; section 5, working choices 1 and 2 of the lineage rule);
     the case confirms that record (`Record.confirm_lineage_wipe`), and only then the agent
     removes C and adds it with `wipe` (the event `lineage_wiped`), a copy; the confirmation is
     used up; neither of C's superblock slots holds term 1000 after.
- **Differs from `main`:** `main`'s forced start is mdadm's forced assembly after zeroing the other
  leg's superblock, on an operator's mark; here a person's confirmation in the record takes a fresh
  term and the mirror's `force` skips the start rule; a leg of another lineage is removed and added
  again with `wipe` at once (section 5, working choice 3 of the leg cases), but not when its
  superblock carries a forced-start record: then after a person's confirmation of that record.

### The snapshot cases: what they share

**The world.** The failover cases' start (`flows_m5.setup`: the timer rule, the CNs with
`restrict_per_listener`, `p1` of one slice with 3-leg mirrors on `dn1` to `dn3`, `cn_a` primary
at term 1 and `cn_b` standby, a volume `v1` served to the host process and the kernel host
through both CNs), no World of its own; every agent's snapshot deadline 10 s and retry time 30 s
(`flows_m7.tune`; the options `--snapshot-deadline-ms` and `--snapshot-retry-s`). A snapshot is
asked for as a client would (`flows_m7.create_snapshot`: `Record.add_volume` with `snapshot_of`,
the live CNs' converges until it reads created in every slice, every row ok). The loads may fail
no IO at either host, and every load's longest pause is bounded (section 5, working choice 5 of
the snapshot cases). Every case ends with the pool's snapshot checks
(`flows_m7.snapshot_problems`: no hidden snapshot with at most one clone, every `c3-` clone over a
`cb-`, no torn file on the primary, no store marked suspect, F3's used clusters equal to the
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
whose namespace the record dropped is in the barrier too (R22); no case makes one. Every case
keeps the agents' snapshot events in its `flow.json` (`snapshot_events`; section 5, working
choice 4 of the snapshot cases).

### 6.31 `lab.snapshot`

- **Rows:** R22, R15. Parity: P-68 (first half).
- **What it does:** `v1` 96 MiB; the host process's journaled load on its first half (queue depth
  16, 70 % writes, 5 % Write Zeroes, 5 % unmaps) and the kernel host's on its second (4 threads),
  for 10 s, then the snapshot `s1` under both. The primary's step 11b: the torn file (`taking`);
  `dnv_gate_suspend {name: <v1's gate>, deadline_ms: 10000, action: "resume"}`, `dnv_gate_get`;
  `bdev_lvol_snapshot {lvol_name: <lvs>/c3-{v1}, snapshot_name: cb-{s1}}`; `dnv_gate_get` (the
  window: `suspended`, `hold.reason` `suspend`, the counter unchanged); `dnv_gate_resume`;
  `bdev_lvol_clone {snapshot_name: <lvs>/cb-{s1}, clone_name: c3-{s1}}`; the made note, the
  report, the torn file dropped. Then 20 s more of copy-on-write on `v1` under the loads. Then,
  with no IO: `c3-{v1}` read whole on the primary (`dnvtest_io read`, decoded runs; the raw bytes
  of every block that decodes as garbage and of 16 random 64 KiB windows), its
  `num_allocated_clusters` and F4; the quiescent snapshot `s2`; `c3-{v1}`, `c3-{s2}` and `cb-{s2}`
  read the same way.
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
- **Differs from `main`:** `main` suspends the origin's thin volume around each slice's
  `create_snap`; here one gate suspend holds every slice's `bdev_lvol_snapshot` and the clones come
  after the resume, and "created" means one instant (R22, Difference).

### 6.32 `lab.snapshot_diverge`

- **Rows:** R22, R34, R28. Parity: P-68 (second half).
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
  `num_allocated_clusters` unchanged ((14), asserted so that a change is seen; F4, which counts
  `cb-{v}`'s clusters too, recorded), `v1` verified. The cluster owners after a clean unload: a
  handover whose check runs between the release and the promotion (`owners.check_pool`: the
  metadata mirror's leg imaged and parsed with `bsinspect.py`'s parsers; no cluster mapped by two
  blobs, the used-cluster mask the union of the maps and the metadata).
  Last, `v` deleted (its namespace first, its bdev and head gone from the hosts) while a load runs
  on `v1`: in the converge of the delete the sweep deletes `c3-{v}` and the GC `cb-{v}`, merged
  into `c3-{v1}` under its live gate; `cb-{v}` gone, `c3-{v1}` no longer a clone, the load clean
  with its longest pause below the deadline, `v1` verified, F3 adding up. Every verify must find
  no seed of one volume in the other.
- **Differs from `main`:** a discard on a volume with a snapshot frees nothing ((14)); dm-thin's
  snapshot is an independent thin device, here the two volumes share a hidden parent until one of
  them is deleted.

### 6.33 `lab.snapshot_torn`

- **Rows:** R22, R28. Parity: P-69.
- **What it does:** `v1` 96 MiB, a journaled load of the host process on its first half in every
  step (it survives every kill); each step a new snapshot volume, a test hook in the taking agent
  (`CnAgent.hooks`), for a kill a takeover by the other CN (`failover.takeover` with the hook's
  kill as its fault; the failover cases' promotion checks) and the killed CN started again as the
  standby. Each step ends with the load stopped and clean (no IO failed: a dead primary's path is
  disconnected for the host process, never timed out by its ANATT, as in 6.15), `v1` clean
  against its journal, the snapshot volume created and clean against the cut at the kill (or at
  its barrier), the pool's snapshot checks, and the volume deleted (its hidden snapshot merged
  away in the same converge). After a kill the new primary's take has no barrier (no gate in its
  `snapshot_made` event) and the load's longest pause is within the failover cases' takeover
  pause guard (T_io, 30 s, plus the case's own time from the kill to the takeover).
  1. K1: `kill -9` of the primary at `snapshot_suspended` (its gate suspended, nothing made): the
     new primary finds nothing of `k1` and takes it with no barrier (its gate `no_base`: step 11b
     comes before step 12 attaches the gates); `torn` 0 and no `snapshot_torn` event.
  2. K2: killed at `snapshot_taken` (after `bdev_lvol_snapshot` answered, before the clone, the
     gate still suspended): the new primary's torn file reads `torn` with `found {<slice>: [cb]}`
     at its `snapshot_torn` event, before any delete; its calls `bdev_lvol_load_lvstore`,
     `bdev_lvol_delete` (`cb-{k2}`, merged into `c3-{v1}`), `bdev_lvol_snapshot`,
     `bdev_lvol_clone` in that order; `torn` 1; the dead primary's torn file `taking` with
     `slices` [its slice].
  3. K4: killed at the last slice's `snapshot_clone` (every clone made, no made note): the new
     primary deletes `c3-{k4}` first, then `cb-{k4}`; `torn` 1; taken again.
  4. K5, the same process: the agent stopped at `snapshot_made` (the made note written, no
     report; its take under the barrier of the volume's gate, its load's longest pause below the
     deadline); a new agent object over the same node files and term adopts it, with no
     `bdev_lvol_*` call; `torn` 0.
  5. K5 with a kill at `snapshot_made`: the next primary (another term) finds both pieces and no
     note of its term: torn, `torn` 1, taken again.
  6. K2', the agent stopped at `snapshot_taken`, its process alive: the gate stays `suspended`;
     a new agent object (which holds no barrier: section 5, working choice 3 of the snapshot
     cases) deletes `cb-{k2p}` (torn) and leaves the take pending while the gate is suspended (a
     pending row of its first pass naming the gate), resumes the gate in step 12 of that pass and
     takes the snapshot under a barrier of its own in the next (its calls on the gate: resume,
     suspend, resume; the gate in its `snapshot_made` event); `torn` 1; the load's longest pause
     below the deadline plus the new agent's converge.
- **Differs from `main`:** `main` finishes a torn snapshot in a later pass and marks it torn for
  good; here it is deleted and taken again at a later instant, never finished (R22; section 5,
  working choice 1 of the snapshot cases). The kills between slices are the four-slice run's
  (K2, below).

### 6.34 `lab.snapshot_delete_order`

- **Rows:** R22, R18. Parity: P-70.
- **What it does:** volumes of 96 MiB written and read on the primary through dnvtest in its process
  (journaled, `flows_m7.CnIo`; not exported), beside the served `v1` (16 MiB, never written: the
  promotion checks time a lease wait by the listener going optimized, which a pool with no
  namespace never does; section 5, working choice 6 of the snapshot cases); the baseline is the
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
- **Differs from `main`:** dm-thin's snapshots are independent thin devices, so `main` has no
  delete order to keep; here the hidden snapshot is merged into its last clone, nothing copied, in
  the converge of the delete.

### The cases at four slices: what changes

`scripts/vm-run.sh lab --slices=4` runs 28 cases of the suite with the same names, every pool
over four slices, unit 1 MiB: the cases of 6.1 to 6.21 and 6.31 to 6.34, 6.35, and `lab.clone`
and `lab.clone_takeover` (6.37, 6.38 say what changes for them). The leg-operation cases,
`lab.transfer`, `lab.clone_source`, `lab.clone_snapshot`, `lab.live_migration` and
`lab.single_path` run at one slice only (`flows_m11.ONE_SLICE_FLOWS`; section 5, working choice
12 for several slices). `lab.stripe_no_space` runs at four slices whatever `--slices` says, so the
one-slice run of the suite runs it too. Each volume is a thin lvol per slice under one
`dnv_stripe` (`dnv-{c}-{cn}-c4-{sp}-{td}`, R14), the gate's base. At one slice the cases are what
6.1 to 6.34 say; at four, the checks of the one slice are each slice's, predicted only by
the stripe's map (the stripe's DESIGN.md 2.2 and 2.3: volume cluster x is member cluster x / 4 of
slice x mod 4), as the stripe's DESIGN.md section 13.4 lists them:

- **Every case**: the model (`flows.model_problems`) and "pool sound" want one stripe per volume
  made in every slice, on the primary only, `online`, members the volume's lvols in slice order,
  each `present`, the pool's unit and the volume's size, and the primary's gates on it; the end
  deletes the stripe after the gate's release and before the lvols; nothing is left on any node
  (P-31). Every slice has its metadata and data mirrors (24 leg controllers per CN at 3 legs).
- `lab.volume_create_delete`: the new volume read whole through the stripe reads zeros (P-28);
  P-32's hand-made lvol holding data sits in slice 0's store: refused by name, the other slices
  build, no stripe is made until the lvol goes; every slice's store gets its clusters back.
- `lab.host_io`: the 16 isolation writes go to every slice in turn; each allocates exactly one
  store cluster, in the slice the map gives (F3 of every slice's store before and after), found
  on every leg of that slice at the leg LBA its concat and mirror give, zeros around it; a
  prefilled cluster never allocated keeps each DN's pattern, per slice. The 4 MiB IO is one row of
  the stripe; the host's `optimal_io_size` and `max_sectors_kb` stay within 4 MiB (P-47): the
  target takes the namespace's boundary from the gate, which declares none. Write Zeroes reaches
  the data mirrors of the slices as a command.
- `lab.growth`: slice 0 filled (one block into each volume cluster on it) and grown under a load
  over every slice; load B's new clusters of slice 0 land on its new mirror, which needs no first
  sync; the other slices' data groups, concats and store sizes unchanged.
- `lab.data_bitmap`: F3, F4 and the data mirror's regions per slice, against the clusters the map
  gives each slice; token 0 after the restart for every slice's mirrors; the leg add of (c) on
  slice 0's data mirror.
- `lab.discard` (P-34, unit 1 MiB): four clusters written in every slice; an aligned discard of
  4 x 1 MiB frees one cluster per slice; one unit short (3 MiB) frees on slices 0 to 2 only; an
  aligned 1 MiB frees one cluster of slice 0; a 512 KiB discard frees nothing (F3, F4 and
  `free_clusters` per slice); `fstrim` frees at least the file's whole clusters over the four
  lvols; the deleted 64 MiB volume gives each slice its 16 clusters back.
- `lab.no_space`: every slice filled; 0/0x81 at once for a new cluster of each slice through the
  SPDK host and ENOSPC through the kernel host; the gate holds nothing; after a growth of each
  slice the writes succeed.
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
  stripe reads (section 5, working choice 15 for several slices); trees, space and cluster owners
  per slice; `snapshot_torn`'s K2 kills the primary between slice 1 and slice 2, and the next
  primary deletes both hidden snapshots.

The four-slice world keeps the lab's defaults, `lab.takeover` (d)'s three pools included (section
5, working choice 10 for several slices).

### 6.35 `lab.stripe_no_space`

- **Rows:** R21, R14. Parity: P-37. It shows that Capacity Exceeded from one full slice reaches
  the host (the stripe's DESIGN.md 13.4).
- **What it does** (`flows_m8.stripe_no_space`): pool `p1` of four slices whatever `--slices` says
  (its `world_needs`), data groups of 64 MiB, unit 1 MiB; a volume of 1 GiB (each slice's lvol
  256 MiB) served to both hosts.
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
  4. Slice 2 grown by a data group: the other slices' data groups, concats and store sizes
     unchanged; the same new-cluster writes through both hosts and the write across the unit end
     succeed.
- **Differs from `main`:** dm-thin queues IO that needs a new block on a full pool until a grow or
  its timeout (difference (2)); here the full slice answers at once, and the stripe passes its
  member's status up unchanged.

### Clone and transfer: what the cases share

**The world** (`flows_m10.setup`). The failover cases' start (`failover.start_world`: the timer
rule, the CNs with `restrict_per_listener`) and two pools of one slice (`--slices`; `clone` and
`clone_takeover` also run at four), each with 3-leg mirrors on `dn1` to `dn3`: the source `p1`
with its primary on `cn_a` and the destination `p2` with its primary on `cn_b`, each with a cntlr
on both CNs (`live_migration`: one cntlr each, working choice 9 of clone and transfer); the host
process (not in `clone_snapshot`) and, in `clone` and `live_migration`, the kernel host. Every CN
agent hydrates at the options (`--hydrate-batch` 4, `--hydrate-pause-s` 0.05), except where a
case sets its own: 1 cluster per call and a 0.3 s pause in `clone_takeover` and `clone_source`
throughout, and in `clone` for its race rounds (working choice 6 of clone and transfer): at the
options the whole has-data set is copied within one poll of a case, so that `clone_takeover`'s
clone could be detached before its kill. The source volume `v1` of 64 MiB has block 7 of each of
15 clusters written with a seed on the source's primary through its lvol (or stripe), before any
transfer: clusters 0 to 3, 5, 8, 13,
21, 34, 50 to 53, 60 and 63 (the has-data set); 4, 6, 7, 9, 11, 30 and 62 are never written (the
holes). Clusters 48 to 55 are the journaled loads' region, and no case reads its pattern there,
also the cases that run no load. A case holds the hydration where it acts on clusters not copied
yet (`flows_m10.hold`: the agents' paused set, a test's switch), and its converges allow the
hydrator's pending row and a source path not reachable yet (`flows_m10.allow_clone`). After the
detach (`flows_m10.wait_detached`: converge rounds until the agent's report) every case but
`clone_snapshot` checks the destination's lvols (`check_detached`: no slice an esnap clone or
degraded or naming an external snapshot; every has-data cluster allocated; nothing allocated but
those, the host's writes and the load's region) and reads every pattern block outside the load's
region; `clone` and `clone_takeover` also compare the destination's legs raw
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

### 6.36 `lab.transfer`

- **Rows:** R24, R27, R31, R28 (a takeover of a pool with no namespace, decision row 75).
  Parity: P-72, P-41.
- **What it does** (`flows_m10.transfer`, one slice): `v1` (the 15 pattern blocks), then a
  namespace of it in `p1`'s subsystem; `v2` (three pattern blocks, clusters 0, 7 and 33) with no
  namespace. P-41: F4 of `v1` (`flows_m10.has_data`) is refused while its namespace passes
  writes; the namespace is parked (the agent's drain, R31 step 2a). Both volumes are transferred
  to `p2`'s cntlrs (`start_transfer`); the transfer of `v1` has neither the origin's NQN nor its
  identity; F4 of `v1` is let through. Every cntlr of `p1` sends, per transfer,
  `nvmf_create_subsystem {nqn: <xfer nqn>, serial_number: <xfer>, model_number: "dnv",
  min_cntlid, max_cntlid}`, `dnv_gate_create {name: <xfer gate>, uuid: <xfer gate>'s}` (the lease
  on the primary), `dnv_gate_set_mode {mode: "fail_writes"}`, `nvmf_subsystem_add_ns {nsid: 1,
  anagrpid: 1, uuid, nguid}`, `nvmf_subsystem_add_listener {ana_state: "inaccessible"}`,
  `nvmf_subsystem_add_host` for each of `p2`'s two host NQNs; the primary then `dnv_gate_attach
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
  checks hold `ana_optimized` to (R28; working choice 12 of clone and transfer), every group's
  legs are compared raw, and `cn_b` comes back as a standby (and rebuilds its side of `p1`'s two
  exports). Then a planned handover of `p1` to `cn_b` (the "failover of the source pool" of P-72
  is this handover, not a kill): the new primary attaches its transfer gates read-only and opens
  their listeners, and the checks and reads above pass again. Last, both transfers are removed:
  per CN, where the gate has a base, its release (`fail_all`, a suspend with the action fail),
  then `nvmf_subsystem_remove_ns`, `dnv_gate_delete`, `nvmf_delete_subsystem`; no transfer
  subsystem is left.
- **Differs from `main`:** `main` exports the origin's raid0 through a dm-linear
  (`CnXferFinalName`) and admits the destination CN's host NQN (`CnHostNqn`, one per CN); here a
  gate in fail-writes mode, attached read-only, and the destination cntlrs' host NQNs (kind 6,
  one per cntlr); the transfer's nsid is 1 (`main`: the origin's `ns_idx`), and its gate's bdev
  UUID is not the namespace identity (a constraint of one SPDK process: on a CN that is the
  destination's primary and the source pool's standby, the source's `bdev_nvme` bdev carries
  that identity; working choice 5 of clone and transfer; unseen by a host). The source is
  quiesced by the worker's park before its F4 is read (P-41), not by the transfer itself (R24
  step 1); `main`'s agent refuses the read in the same way.

### 6.37 `lab.clone`

- **Rows:** R23, R24, R34, R16. Parity: P-73, P-78, P-47, P-41. Difference (18).
- **What it does** (`flows_m10.clone`; also at four slices): the transfer of `v1`, which has no
  namespace; F4 of `v1` on `p1`'s primary (`flows_m10.has_data`), exactly the 15 has-data
  clusters, mapped to `p2`'s slices; the hydration held; the clone `c1` recorded with them and
  served to the host process. `p2`'s primary sends `bdev_nvme_attach_controller {name: <source
  ctrlr>, subnqn: <xfer nqn>, hostnqn: <cn_host>, multipath: "multipath",
  ctrlr_loss_timeout_sec: -1, reconnect_delay_sec: 1, fast_io_fail_timeout_sec: 1}` once per
  source cntlr, at four slices `dnv_stripe_view_create` per member, `bdev_lvol_clone_bdev` per
  slice, then (four slices) the stripe, the subsystem, the gate, the namespace. Checks before any
  hydrate: every slice's lvol an esnap clone, not degraded, holding no cluster; every pattern
  block reads the source's seed through the host process (served at once). While the hydration
  is held: host writes of block 7 of clusters 3 (has data) and 10 (a hole); a whole-cluster
  discard, then a write, of clusters 21 and 34 (has data, not copied: P-78); a discard alone of
  cluster 13 (has data, not copied: (18)). P-47 during the copy, through the kernel host: its
  identity checks (the head's uuid, nguid, size, a path per cntlr with its serial, model, cntlid
  and ANA state, "write through", the head's `max_sectors_kb` and `optimal_io_size` at most 4
  MiB), a 4 MiB O_DIRECT write into holes (clusters 40 to 43) and its read, and a 4 MiB read
  across clusters 0 to 3, which only the source holds but cluster 3's write. Then a journaled
  load of the host process on clusters 48 to 55, the hydration let go at 1 cluster per call
  with a 0.3 s pause, and P-78's race rounds for up to 10 s: per round a whole-cluster discard,
  a write and a read back of clusters 1, 2, 5, 8 and 60 (has data), each read its write; at
  least two rounds, and hydrate calls during them (the rounds overlap the copy). The case waits
  for the detach (the agent: the hydrate calls, the final check, the gate's suspend, the detach,
  the resume, the report, the source's controller detached); the load stopped, clean, verified;
  `check_detached`; the destination's legs compared raw. After it: every pattern block reads the
  source's seed or the host's last write; every write kept (P-78); cluster 13 reads the source's
  seed ((18)); clusters 4, 6, 7, 9, 11, 30 and 62 read zeros, whole; the 4 MiB read again
  through the kernel host. Last, the transfer is removed: the clone still reads cluster 0's seed
  (after the detach the source can go).
- **Differs from `main`:** `main` builds a dm-clone whose discards of a region not copied mark it
  copied (and can undo a later write, P-78); here a discard of a cluster not copied is not
  remembered ((18)) and a later write stays. `main`'s copy is in regions of the clone's metadata;
  here the progress is the lvols' allocated maps and the copy is in clusters, a batch per call.

### 6.38 `lab.clone_takeover`

- **Rows:** R23, R28. Parity: P-74 (the third check of decision row 24: a takeover in
  mid-clone).
- **What it does** (`flows_m10.clone_takeover`; also at four slices; 1 cluster per call, 0.3 s
  pause): `c1` served with the hydration held, a journaled load of the host process on clusters
  48 to 55; the hydration let go until a quarter (2) of the 11 has-data clusters outside the
  load's region is allocated; the load stopped, clean, right before the kill (working choice 11
  of clone and transfer) while the hydration runs on; at least 2 has-data clusters left at the
  kill; kill -9 of `p2`'s primary `cn_b` (a hydrate call may be in flight), the hydration held
  for the new primary, the takeover by `cn_a` under the promotion checks (a takeover: the lease
  wait expected). The new primary attaches the source (and at four slices makes the views with
  the same UUIDs) before its stores load: every slice's lvol an esnap clone, not degraded. The
  hydration let go, the detach waited for, the load verified; `cn_b` back as a standby (after
  the detach: it has no source to build). P-74 from the new primary's own calls (its RPC log
  since the takeover): none of its `bdev_lvol_hydrate` calls covers a cluster that was mapped at
  the kill, and it makes at least one. `check_detached`; the destination's legs compared raw;
  every pattern block reads the source's seed.
- **Differs from `main`:** `main`'s new primary loads the dm-clone's metadata from the clone meta
  group and goes on from its map; here it re-opens the esnap clones over the re-attached source
  and goes on from the lvols' allocated maps, which the dirty load of the store restores.

### 6.39 `lab.clone_source`

- **Rows:** R23, R24, R28. Parity: P-75 (a) and (c), P-76 (b). Decision row 73 (c).
- **What it does** (`flows_m10.clone_source`, one slice; 1 cluster per call, 0.3 s pause): `c1`
  served to the host process with the hydration held. (a) The transfer's listener removed on the
  source's primary (working choice 10 of clone and transfer), the hydration let go; four reads of
  block 7 of clusters 0, 1, 2 and 5 (has data, not copied) sent through the host process at
  once; 4 s later: the hydrator's calls have failed (while the source's controller resets, no
  channel to the source can be made: -ENOMEM, fork change 56) and it waits (`state` `waiting`),
  at most one cluster was hydrated during the cut, no read is answered (a read waits in the lvol
  bdev while no channel to the source can be made, or in the destination's gate: working choice
  1 of clone and transfer). The source primary's converge adds the listener back; the
  destination primary's converges (which resume a gate that holds reads; a gate still held after
  its replay is allowed) until every read is answered, all good, within 30 s; the hydrator calls
  again; the four clusters read the source's seed. (c) The silent source
  (`flows_m10.silent_source`): with the hydration running and at least two has-data clusters
  left, every packet of the source primary's listener dropped (nftables); reads of the last two
  clusters left sent; a cluster hydrated already reads at once (within 5 s) with the source's
  seed; the agent's `source_reset` comes 10 s after the drops (`clones.SRC_KATO_S`), not before,
  and resets every path; 2 s later no held read is answered; the drops end; the destination's
  converges (which resume the gate that holds the reads and replay them) until every read is
  answered, all good; the hydration goes on; the two clusters read the source's seed. (b) At
  least two has-data clusters left; the hydrator at a 1.5 s pause, so that its calls cross the
  handover; a planned handover of `p1` (the source) once a call has run; clusters still left when
  it ends; a cluster hydrated after it, through the new source primary. The detach waited for;
  `check_detached`; every pattern block reads the source's seed.
- **Differs from `main`:** `main` reloads the dm-clone onto the source's new device when it comes
  back; here the source's controller stays registered through the outage
  (`ctrlr_loss_timeout_sec` -1) and reconnects, a silent path is reset by the agent at the
  keep-alive timeout, the destination's gate holds the host reads that fail meanwhile for its
  `hold_ms` (the agent's converge replays them), and the hydrator retries.

### 6.40 `lab.clone_snapshot`

- **Rows:** R22, R23. Parity: P-71.
- **What it does** (`flows_m10.clone_snapshot`, one slice, no host process): `c1` made with the
  hydration held and not exported (no gate); the snapshot `s1` of `c1` recorded
  (`model.Record.add_volume {snapshot_of}`). `p2`'s primary gives `s1` a pending row ("no take:
  its origin is a clone that hydrates still: the take waits for its detach (P-71)") and takes
  nothing: no slice of `s1` created. The hydration let go; the detach (no gate to suspend;
  converge rounds that allow the snapshot's P-71 row); converge rounds until `s1` is created in
  every slice (the take after the detach: `bdev_lvol_snapshot` of `c3-{c1}` as `cb-{s1}`, then
  `bdev_lvol_clone` `c3-{s1}`); `s1` read on the CN reads the source's seed in every pattern
  block. No `check_detached` here.
- **Differs from `main`:** `main` refuses the snapshot while the volume is a clone's destination
  that has not left; here it is recorded and taken after the detach (decision row 72), so the
  request does not fail.

### 6.41 `lab.live_migration`

- **Rows:** R25, R23, R24, R16, R31, R15. Parity: P-77, P-43, P-49, P-51.
- **What it does** (`flows_m10.live_migration`, one slice; working choice 9 of clone and
  transfer): `p1` with one cntlr on `cn_a` (slot 0: cntlids 10000 to 14999), `p2` with one on
  `cn_b` (slot 1: 15000 to 19999). `v1` written with its pattern on the CN, then exported in
  `p1`'s subsystem; the host process and the kernel host attached through `cn_a`; a journaled
  load of the host process on clusters 48 to 55. The transfer of `v1` while it serves (R25 step
  1); `p2`'s subsystem under `p1`'s NQN and serial, the clone `v1` without its has-data clusters,
  its namespace with `p1`'s nsid, uuid and nguid, parked (step 2); both hosts given `cn_b`'s
  path: the kernel host's one head (waited for up to 15 s to show both paths) has the source's
  uuid and nguid and a path into each pool, each path's cntlid in its cntlr's range, the two
  ranges disjoint (P-77, P-43). Step 3: `p1`'s namespace parked (drained; the converge allows the
  clone's pending row); F4 of `v1`, now allowed, recorded as the clone's has-data clusters;
  `p2`'s namespace unparked: the hosts' IO moves to `cn_b` with no host action. Step 4: the
  hydration and the detach; the host's load does more than 100 IOs through the destination after
  the unpark; the load stopped, clean, verified (it runs across the park and the move);
  `check_detached`; every pattern block reads the source's seed through the host process's one
  controller under the NQN, which the destination's path alone serves.
- **Differs from `main`:** as `main` (same NQN, nsid, uuid and nguid, disjoint cntlid slots); the
  destination's namespace is parked until the source's is, so the host never has two optimized
  paths into two pools; the two pools' cntlrs are on different CN processes (`cn.nqn_owners`,
  P-49); `main`'s abort (unpark the origin, delete the destination before any host write through
  it) is not run ([open_questions.md](../../open_questions.md) C7).

### The single-path case and the consistency campaign

`lab.single_path` is a case of the suite `lab`, at one slice only (`flows_m11.ONE_SLICE_FLOWS`,
`LAB_ONE_SLICE` of `scripts/vm-run.sh`); the campaign is a suite of its own, `campaign` (6.43).

### 6.42 `lab.single_path`

- **Rows:** R28, R33. Parity: P-59, P-54. Differences (16), (17).
- **What it does** (`flows_m11.single_path`, one slice): the failover cases' start
  (`failover.start_world`, the kernel host), a pool `p1` and a volume `v1` of 32 MiB served on
  both cntlrs; the lane's kernel host connected through the primary's listener only (one path,
  one head). (a) A journaled write; the primary cut from the lab (`failover.cut`: its process
  runs, no syncup reaches it) and the standby promoted; a one-block journaled write started in a
  thread of its own; the cut primary's deposed teardown watched to its end (its lease lost, its
  listener inaccessible, its gates without a base); 8 s later (`flows_m11.WAIT_S`) the write is
  still in flight, neither done nor failed; the host connected through the new primary's
  listener; the write completes within 60 s, without an error. The old primary back as a
  standby. (b) The host connected through the new primary's listener only; the pool set to
  `no_thinpool` (the gates released, the listener inaccessible) with a write started; 8 s later
  still in flight; the level back to `readwrite`; the write completes without an error. Then the
  journal verified over the whole volume (no acknowledged write lost, no read that goes back in
  time), and `flows.finish`. Each write's time from its start to its completion is the case's
  8 s hold and the path's or the level's return.
- **Differs from `main`:** `main`'s host on a single path gets an IO error in both: from the old
  primary at its fence (P-59) and from the namespaces on dm-error at the teardown levels; here it
  waits, the differences (16) and (17). The wait is shown for the 8 s the case holds it (working
  choice 5 of the lineage rule, the single-path case and the campaign).

### 6.43 The consistency campaign (`campaign.<scenario>`)

- **Rows:** R28 and R30 (the takeovers and their dirty loads), R3 (`primary_stop`), R22
  (`snapshot_kill`, `merge_kill`, `md_error`), R23 (`clone_kill`, `md_error`), R7 and R5
  (`dn_kill`, `dn_cut`, `leg_error`), R18 (`delete_kill`), R8 and R26 (`replace_kill`), R19
  (`growth_kill`), R6 (`md_error`). Parity: P-58 (`primary_kill`), P-67's first part (every
  takeover's dirty load and `bsinspect.py`); the crash states of a snapshot create and of a merge
  (`snapshot_kill`, `merge_kill`; what a hidden snapshot with no clone reads at the load is
  recorded, not asserted: [open_questions.md](../../open_questions.md) C6); the kill of every
  process at once in place of a power cut (decision row 107).
- **The suite** (`scripts/vm-run.sh campaign`; [lab/campaign/run_campaign.py](../../lab/campaign/run_campaign.py),
  a `dnv_lane.Suite('campaign')` over the lab's package): one case per scenario, each in a World
  of its own, printing `DNV-RESULT campaign.<scenario>`; `--repeat` is the iteration count,
  `--only` picks scenarios; the lab's options, and `--kill-after S` (working choice 6 of the
  lineage rule, the single-path case and the campaign).
- **The world** (`campaign.setup`): the failover cases' start (no kernel host), the pool `p1` of
  one slice (`--slices`) with 3-leg mirrors, a volume `v1` of 128 MiB served to the host process;
  the steady load, a journaled `dnvtest` load on its first half (16,384 blocks) with
  `assume_zero` (a block it never wrote must read zeros), and the path sampler; where a scenario
  wants metadata writes, the allocation writer (`legflows.AllocWriter`: one block into each next
  cluster of the second half, at most 48); where it needs one, a delay or an error wrapper under
  every leg's side. `replace_kill` adds `dn4`, `dn_cut` gives each process its own loopback
  address, and `clone_kill` runs in the clone cases' world (before 6.36: two pools; the oracle on
  the clone's destination `p2`).
- **The oracle** (`campaign.end`, every scenario): after the scenario's recovery mark, a
  successful write of the steady load and, when it runs, of the allocation writer; every load
  stopped and its journal verified (no acknowledged write lost, no read that goes back in time),
  its failed IO by the scenario's rule: `none` (`dn_kill`, `leg_error`: the mirror hides a
  leg's fault), `anatt` (after a takeover: only the SPDK host's failures at its ANA transition
  timeout, the failover cases' rule over the path samples, `hostcheck.spdk_failure_problems`) or
  `fails` (`all_kill`, `md_error`: the fault fails IO; a block whose write failed is
  indeterminate until its next successful write, the mirror's accepted cost, and never an
  acknowledged one); the allocation writer's verify (an acknowledged cluster reads its block; a
  failed one its block or zeros, only where failures are allowed); every leg healthy, the pool
  quiet (`oracle.quiesce`), a raw compare of every group's legs and their superblocks against the
  mirror's status (the leg-operation cases' oracle); `bsinspect.py` on every slice's store
  metadata as a metadata leg holds it; the pool sound on every node; for scenarios 4 to 7 the
  cluster owners (`owners.check_slices`) on the clean image a planned handover leaves: no cluster
  mapped twice, the used mask the union of the maps and the metadata clusters (working choice 8
  of the lineage rule, the single-path case and the campaign). A takeover's dirty load is judged
  by the takeover itself (its converge rows, the promotion checks `failover.promotion_checks`).
  Every fault is asserted to have happened: a planned kill or SIGSTOP of a process that is not
  running fails the scenario (the harness's process checks,
  [mirror/test/harness/README.md](../../mirror/test/harness/README.md)), and each scenario checks
  its own fault's effect (below). A kill inside an RPC (`InFlightKill`: `snapshot_kill`,
  `merge_kill`, `delete_kill`) is drawn per run in a window after the request (`KILL_AFTER`:
  0.08 to 1.0 s for a snapshot or a merge, over leg writes slowed to 400 ms; 5 % to 45 % of the
  calibration delete's time for a delete), and the RPC's record must show no answer before it.
- **The scenarios**, thirteen, most important first (decision row 128; `campaign.SCENARIOS`,
  `LANE_CASES[campaign]` of `scripts/vm-run.sh`):

  | # | Scenario | Under | Fault, and the scenario's own checks |
  |---|---|---|---|
  | 1 | `primary_kill` | steady writes and an allocation storm | kill -9 of the CN primary, a takeover with the promotion checks (`failover.takeover`) |
  | 2 | `all_kill` | the same | every CN and DN killed at once; all restarted and the same cntlr promoted again (a new term: unclean mirror starts, a dirty load), its promotion checks by the leg-operation cases' rule (`complete=False`) |
  | 3 | `primary_stop` | steady writes | SIGSTOP of the primary, the standby promoted, SIGCONT: the deposed CN's own leg write counters, from the leg deadline after SIGCONT to its teardown's detach, do not move; its gates released |
  | 4 | `snapshot_kill` | a snapshot create, leg writes slowed to 400 ms | kill -9 inside `bdev_lvol_snapshot`, timed from the request and before its answer (`InFlightKill`); at the new primary's load the hidden snapshot whole (`is_snapshot`, the origin its clone) or absent, every hidden snapshot with a clone `is_snapshot` true and one with no clone recorded with what it reads; the torn rule then takes it again |
  | 5 | `merge_kill` | the delete of snapshot `s1` of a chain `s1`, `s2` (`cb-s1` merged into `cb-s2`), leg writes slowed | kill -9 inside that `bdev_lvol_delete`; at the load `cb-s1` gone (`cb-s2` with no base) or still `cb-s2`'s base; the merge then finishes and `s2` reads as before |
  | 6 | `clone_kill` | a clone in mid-hydration (1 cluster per call), a journaled load on its own clusters through the kill | kill -9 of the destination's primary a quarter into the copy: the clone not degraded, no cluster mapped at the kill hydrated again (P-74), the detach, the pattern read back; the oracle on the destination pool |
  | 7 | `md_error` | an allocation storm, snapshots, a clone, a merge | one failed metadata write under every metadata leg at once (working choice 7 of the lineage rule, the single-path case and the campaign), timed to an allocation, a snapshot create, a clone create and a merge's delete: each failure seen (the metadata mirror's `failed_up`) with the operation it hit (the snapshot, the clone and the merge's delete answer an error); a takeover after each failed operation, a last one with pending rows only; the space counted after that last dirty load |
  | 8 | `dn_kill` | steady writes | kill -9 of a DN, back after the leg deadline and 2 s, its legs re-added |
  | 9 | `dn_cut` | steady writes | every packet between the primary and each DN dropped for one lease and 5 s: every mirror of the cut primary lost its lease or froze (asserted); the lease losses and the legs out counted; the standby promoted |
  | 10 | `delete_kill` | the delete of a 128 MiB volume with a block in each cluster | kill -9 inside its `bdev_lvol_delete`, drawn within the time a delete of the same shape took just before (a delete writes only Write Zeroes and Unmaps, which a delay bdev does not slow); the volume gone after the takeover (what the delete left, the sweep removes after its grace for orphans, `--grace-s`, 30 s) |
  | 11 | `replace_kill` | a replace of data group 0's last leg onto `dn4` at 8 MiB/s | kill -9 of the primary at the first poll that sees the copy (asserted); the takeover; the replace finishes |
  | 12 | `growth_kill` | a data group appended to slice 0 | kill -9 right after the growth's first call is answered; after the takeover the store larger and its concat one member more |
  | 13 | `leg_error` | steady writes and allocations | an error bdev fails every write of a metadata leg, then of a data leg: each goes out and is re-added |

  The expected result: 13 of 13 scenarios PASS, no sanitizer report or assert line in any
  process's log. Two fork changes are on the campaign's paths: `md_error`'s failed clone create,
  whose new blob is not made (fork change 59; stock asserts in a debug build), and in
  `merge_kill` a kill late in the delete, after the clone's metadata sync (fork change 60: the
  load frees the snapshot's own clusters; a kill late in the window, such as `--kill-after 0.95`,
  can land there).
- **Not in the campaign** ([open_questions.md](../../open_questions.md) C6): a delay bdev as a
  fault (the campaign uses one only to time a kill), packet drops between a host and a CN,
  SIGSTOP of a DN, faults during a planned handover or a gate swap, a damaged metadata page
  (P-67), the long leg cuts and the soak-like faults of P-13 and P-15, any soak.
