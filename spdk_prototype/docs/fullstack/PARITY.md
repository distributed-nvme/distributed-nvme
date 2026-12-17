<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Parity checklist: what `main`'s tests prove about the kernel data plane, and the lab check for each

This checklist compares the prototype with `main` at `cd4e841b` (the commit
[dnv_main_digest.md](../background/dnv_main_digest.md) describes) on SPDK v26.09 (the tree
`scripts/bootstrap.sh` makes). For each behaviour that `main`'s tests and documents prove about the
data plane, an entry gives the check the SPDK stack must pass and, in its **lab** field, the flow
and the lane case that make the check, or **not run** where no case makes it (section 0).

The flows are those of [lab/dnvlab/flows.py](../../lab/dnvlab/flows.py), twelve cases from
`lab.dn_role` to `lab.converge_sweep`, and of the other flow modules, whose cases belong to the same
lane suite `lab` ([FEATURE_MAP.md](FEATURE_MAP.md) section 6 describes each case; its subsection
numbers are given in parentheses, 6.1 to 6.12 for the cases of `flows.py`):

- the failover cases, [lab/dnvlab/flows_m5.py](../../lab/dnvlab/flows_m5.py) (6.13 to 6.21);
- the leg-operation cases, [lab/dnvlab/flows_m6.py](../../lab/dnvlab/flows_m6.py): the lab fields
  of P-08 to P-26 (but P-10), P-35 and P-40 (6.22 to 6.30);
- the snapshot cases, [lab/dnvlab/flows_m7.py](../../lab/dnvlab/flows_m7.py): section 9, P-68 to
  P-71 (6.31 to 6.34);
- the stripe: at four slices (`--slices 4`) the cases of `flows.py`, the failover cases and the
  snapshot cases make the checks of P-28, P-29, P-31, P-32, P-34, P-36 to P-38, P-40, P-47, P-54,
  P-57, P-58, P-61, P-62, P-64 and P-67 to P-70 over every slice, and `lab.clone` and
  `lab.clone_takeover` run there too; `lab.stripe_no_space`
  ([lab/dnvlab/flows_m8.py](../../lab/dnvlab/flows_m8.py)) makes P-37's one full slice of four
  (FEATURE_MAP.md section 6, the cases at four slices, and 6.35);
- clone and transfer, [lab/dnvlab/flows_m10.py](../../lab/dnvlab/flows_m10.py) with the CN agent's
  clones ([lab/dnvlab/clones.py](../../lab/dnvlab/clones.py)): P-41 and P-71 to P-78, and parts of
  P-43, P-47, P-49 and P-51 (6.36 to 6.41);
- `lab.single_path` ([lab/dnvlab/flows_m11.py](../../lab/dnvlab/flows_m11.py)): P-54 and P-59, the
  differences (16) and (17) (6.42);
- the consistency campaign, the suite `campaign` with its thirteen scenarios `campaign.<scenario>`
  ([lab/dnvlab/campaign.py](../../lab/dnvlab/campaign.py)): P-58 and P-67's first part (6.43).

The CN agent's lineage rule (decision row 90) is part of P-26.

The checks follow the defaults of section 0, a lease of 4 s, a leg deadline of 2 s and a margin of
3 s (decision row 140), which set the bounds of P-11 to P-15, P-40 and P-61. A planned handover
opens without the lease wait when every mirror of the pool started clean after a fence pass that
confirmed every leg (decision row 139; P-56). The hazard that the lease wait guards is checked by
the kit's case `x_stale_read`, of its matrix `failover` ([FEATURE_MAP.md](FEATURE_MAP.md) R28;
decision row 142).

Some checks have no case, and their lab fields read **not run**: the long leg cuts and the
soak-like faults of P-13 and P-15 and P-67's damaged metadata page, which the campaign does not
inject ([open_questions.md](../../open_questions.md) C6); P-03 (b), P-29's negative control and
P-30's `bsinspect.py` and IO statistics ([open_questions.md](../../open_questions.md) C8).

The decisions of the full-stack prototype are rows 12 to 32 of [DECISIONS.md](../DECISIONS.md);
its features are the rows of [FEATURE_MAP.md](FEATURE_MAP.md), indexed in section 1 below.

Paths below without a root are on `main`: `e2e` = `doc/llm/e2e_integtest.md`, `cnit` =
`doc/llm/cnagent_integtest.md`, `dnit` = `doc/llm/dnagent_integtest.md`, `arch` = `doc/llm/architecture.md`,
`scope` = `doc/human/scope.md`, `ops` = `doc/human/operations.md`. A number after a colon is a line.

## 0. How to read this

- **Scope.** Only what `main`'s tests and documents prove about the data plane: the devices, their IO
  behaviour, what a host sees, what survives a fault. The control plane's own logic (etcd, revisions,
  reaction thresholds, repair stages, cdc, gateway validation, upgrade, backup and restore) is left out;
  where a data-plane fact hides inside a control-plane test, it is kept.
- **One entry per behaviour**, `P-nn`, grouped by area (sections 2 to 11). Each gives:
  - **main**: `main`'s own name for it, and where its test proves it;
  - **kernel**: how `main`'s kernel stack does it, in one line;
  - **row**: the feature map's row (index of section 1). An entry checks the row on the full stack; a
    module's own suites (concat, gate) are not repeated here;
  - **check**: what a lab lane test does and what it must observe. "Journaled load" = the `dnvtest` journal
    and `checker.py` (no acknowledged write lost, no read back in time), run in a process that survives the
    fault (the lab's host process). "fio stamp" = fio with verify headers through the lane's kernel NVMe/TCP
    host, as `main` does. "Raw leg read" = `dnvtest` raw leg read, or a read of the DN side lvol on the DN.
  - **lab**: the flow (of [lab/dnvlab/flows.py](../../lab/dnvlab/flows.py) or of another flow module
    above) and its lane case `lab.<flow>`, or the campaign's `campaign.<scenario>`, that make the
    check, and what the case checks; **not run** marks a check, or a part of one, that no case makes.
    The case names are those of [lab/README.md](../../lab/README.md).
  - **difference (n)** marks the deliberate difference (n) from `main`, listed in FEATURE_MAP.md
    section 4 (decision row 25); **anti** marks a known defect of `main` that the SPDK stack must not
    repeat.
- **F3** and **F4** are the lab's names for the fork's RPCs `bdev_lvol_get_lvstore_used_clusters` (every
  cluster the store uses, metadata included) and `bdev_lvol_get_allocated_clusters` (the clusters an lvol
  or an ancestor snapshot holds) (FEATURE_MAP.md R27).
- Defaults used in checks: cluster 1 MiB, mirror region 8 MiB, leg deadline 2 s, lease 4 s, lease margin
  3 s (decision row 140), gate hold 10 s (at most 19 s; the gate fails a held IO 20 s after it arrived),
  4096-byte blocks, 3 legs in redundancy tests (decision row 19). Lane layout: CN A, CN B, three DNs and
  the host process, ports 4420/4430 and 4421-4423, and with `--dn4` and in the 3-leg leg-operation cases
  a fourth DN, dn4, port 4424 ([lab/README.md](../../lab/README.md)).

## 1. Feature-map rows (index used below)

| R | `main` feature | State |
|---|---|---|
| R1 | DN disk format, sides as dm-linear over extents | exists |
| R2 | Zeroing a new side before export | exists |
| R3 | Per-CN side export, dm-error fence | exists |
| R4 | CN reaches legs (kernel NVMe host) | exists |
| R5 | Leg health probe (health block) | exists |
| R6 | Redundancy (md RAID1, 2 legs, bitmap) | exists |
| R7 | Resync after a crash, re-add of a returning leg | exists |
| R8 | Repair (replace a failed leg) | exists |
| R9 | Forced start | exists |
| R10 | md check (scrub) | exists |
| R11 | Concat of groups under a thin pool | exists |
| R12 | Thin pool per slice, metadata and data on separate devices | exists |
| R13 | Thin volumes; unwritten space reads zeros | exists |
| R14 | Striping across slices | exists |
| R15 | ns-dev: a live-reloadable device under each namespace | exists |
| R16 | Host export: NQN, namespace identity, cntlid ranges, ACL, ANA | exists |
| R17 | Host cut (nvmet debugfs) | exists |
| R18 | Create and delete a volume | exists |
| R19 | Pool growth: append a data group; auto-grow on a mark | exists |
| R20 | Pool growth: append a meta group | not built |
| R21 | Pool full | exists |
| R22 | Snapshot | exists |
| R23 | Clone: pull from an NVMe-oF namespace | exists |
| R24 | Transfer | exists |
| R25 | Cross-pool live migration | exists |
| R26 | Leg migration between DNs | exists |
| R27 | Bitmap reads (`GetThinDeviceBm`, `GetLegBm`) | exists |
| R28 | Failover: demote, fence round, promote; fence watch; term | exists |
| R29 | Standby: connected legs, parked namespaces | exists |
| R30 | `thin_check` on a pool that needs it | exists |
| R31 | Park a namespace | exists |
| R32 | Read-only level (dm-flakey) | exists |
| R33 | Level ladder | exists |
| R34 | Discard and Write Zeroes from the host | exists |
| R35 | Status read from the kernel | exists |
| R36 | Idempotent converge and sweep by deterministic names | exists |

State says whether the RPCs a row uses are in the tree, as in the feature map's index; R20 is not
built (the difference (4); P-39).

## 2. Disk node, sides, fence

**P-01 DN disk and sides; space comes back.**
- main: `dnit` zeroing (disk counts, DN18) and teardown; `e2e` "The ending every case shares" (every DN's
  free extents equal its total, no dnv device left) and smoke ("deleting it gives every extent back").
- kernel: dnv disk format (header, two volume-table slots, extent area); a side is a dm-linear over extent
  runs (`arch`:505-737).
- row: R1.
- check: DN converge on a 4096-byte AIO disk makes one lvol store and one thick lvol per side, sized mirror
  data offset + data size (FEATURE_MAP.md section 1). `bdev_lvol_get_lvstores` free clusters = total - sum
  of side clusters; after every side is dropped, free = total and no side lvol or leg subsystem is left.
  Restart the DN's `dnv_tgt` with the lab's node files deleted: the converge rebuilds the same sides (same
  lvol UUIDs) from the store, not from the files (`arch` D13: the on-disk table is authoritative).
- lab: `flows.pool_create_delete` (`lab.pool_create_delete`): one store per disk, one thick side per leg
  of the right size, the store's free clusters = total - sides, all free again after the delete
  (`flows.model_problems`, `status.nothing_left`); every case ends with every DN store all free.
  `flows.dn_role` (`lab.dn_role`): a DN killed (kill -9) and started again with its node files, and again
  with them deleted (it converges only once the worker's syncups come again): the same side lvols (same
  UUIDs) come back from the store, no store or lvol is made again.

**P-02 Disk block size gate.**
- main: `dnit` blocksize (512-byte disk only; a 4096-byte disk refused, nothing written).
- kernel: `GetDnSize` refuses any other logical block size; no format written.
- row: R1. Difference (3) (inverted: 4096 only).
- check: give the DN a disk bdev of 512-byte blocks: the lab refuses it, names disk and size, creates no
  lvol store (the bdev's first blocks still read as before).
- lab: `flows.dn_role` (`lab.dn_role`): a SyncupDn that says 512-byte blocks, and an AIO bdev of the
  disk's name made by hand at 512-byte blocks: one error row naming disk, file and size, no bdev made, no
  store, and the file's first bytes unchanged.

**P-03 Zeroing before export; old bytes never reach a host.**
- main: `dnit` zeroing (a meta side zeroed whole, a data side over its meta region and first data block,
  pattern kept after); `e2e` setup (same, read on the DN); `arch` Side provisioning protocol; [D15].
- kernel: `blkdiscard --zeroout` of `zero_bytes`, progress on disk, `provisioned` gate before any export.
- row: R2. Difference (10) (only the store's metadata region and the mirror's superblock area are zeroed).
- check: before the CN builds, fill each side lvol with a DN-specific pattern that includes a valid-looking
  stale mirror superblock image at the leg head. (a) `dnv_mirror_create` writes fresh superblocks; a start
  never adopts the stale image (raw read of slot A/B shows the new array UUID and term). (b) `bsinspect.py`
  on the store after create: the metadata region beyond the used pages reads zeros. (c) A raw leg read of a
  never-allocated cluster still shows the DN pattern (positive control) while the host reads zeros there
  (P-28).
- lab: `flows.pool_create_delete` (`lab.pool_create_delete`): (a) with the DN's dnvtest pattern over each
  side's first blocks instead of a stale superblock image: after the create both slots hold this array's
  superblock at the pool's term, or zeros; (c) the last blocks of every data side still hold the pattern,
  and a new volume reads zeros (`lab.volume_create_delete`); over the pattern, each side's head holds a
  valid superblock of another array at a higher term (a `dnv_mirror` made with `wipe` over the side alone
  on its DN and stopped in order, `flows.plant_stale_superblocks`), which the create replaces. (b)
  `bsinspect.py`: **not run** ([open_questions.md](../../open_questions.md) C8).

**P-04 One export per leg, admitting exactly one host.**
- main: `dnit` sides (every export admits exactly its own CN's host NQN; primary optimized, standby
  non-optimized and failing reads); `cnit` smoke.
- kernel: per (leg, CN) an nvmet subsystem `SideToCnNqn` over a per-CN dm-linear; ANA by role.
- row: R3.
- check: one subsystem per leg on the DN, `allow_any_host` false, the allowed list = the current term's
  primary host NQN only. A connect with any other host NQN is refused. `nvmf_get_subsystems` shows the
  namespace's uuid/nguid = `DnNsIdentity(cluster, sp, leg)`, nsid 1, serial = leg id `%016x`, model `dnv`,
  cntlid range 10000-14999 (slot 0; section 13).
- lab: `flows.pool_create_delete` (`lab.pool_create_delete`): the export's identity and host list
  (`flows.model_problems`, `status.pool_sound`); a connect with the host process's NQN and one with the
  kernel host's are refused and leave no controller.

**P-05 Fence before the new primary's path opens; a leg never has two writers.**
- main: `dnit` sides and DN10; `e2e` cutoff, last stage (the sides fence the old primary; nothing written
  after the first failed write); `arch` Failover "sides" steps 1-4 and [D12]/[D16].
- kernel: reload the old CN's dm-linear onto dm-error; open the new CN's only once every other is proven on
  its dm-error.
- row: R3, R28.
- check: old primary writing through its legs under a journaled load. Fence for term t+1 as FEATURE_MAP.md
  R3 has it: the DN's fence file holds t+1 (synced) before anything else; `nvmf_subsystem_remove_host` of
  every other host; the new host added and the fence confirmed only when `nvmf_subsystem_get_controllers`
  lists no controller of the old host. Expected: `bdev_get_iostat` of the side lvol shows no write after
  the confirmation time; the new primary connects only after it; the journal shows no lost acknowledged
  write.
- lab: `flows_m5.deposed_primary` (`lab.deposed_primary`) (a): the worker fences DN by DN while the old
  primary serves; each DN's side counters (writes, unmaps, copies) and superblock-area hashes, read at its
  confirmation, are unchanged at the new primary's `fence_confirmed` event, before its first attach; every
  promotion checks each attach against its DN's confirmation (`failover.attach_problems`); both journals
  verify. `bdev_get_iostat` has no Write Zeroes counter: a Write Zeroes shows only in hashed bytes.

**P-06 The fence holds across a DN restart and a reconnect (G1, G2).**
- main: `dnit` restart (persistence; a stale request refused); `mirror/design/CONTRACTS.md` 3 items 3-4.
- kernel: the side request in the local store decides which dm-linear sits on the side device.
- row: R3.
- check: after a fence for t, kill -9 and restart the DN's `dnv_tgt`: the converge admits only the stored
  term's host (the old host's connect is refused). With `dup_host_policy=restrict_per_listener`, a reconnect
  of the same host while its old controller still drains IO is refused (delay bdev under the side holding a
  write).
- lab: `flows_m5.takeover` (`lab.takeover`) (b): a DN killed and started again inside the worker's fence
  converges from its own files: each leg export admits only the new host and refuses the old one. The
  reconnect refused while the old controller drains is shown on a CN's host-facing listener
  (`lab.host_cut` (d), a TCP reset while a gate holds a write), not with a delay bdev under a side.

**P-07 Leg connections with fixed settings.**
- main: `cnit` smoke (the CN's leg paths hold the IO queue cap), pause (the request's fast IO fail timeout
  on every leg controller); `dnagent.md` SH20.
- kernel: `nvme connect` with `CnHostNqn`, a host id derived from it, fast IO fail timeout.
- row: R4.
- check: `bdev_nvme_get_controllers` on the primary: one controller per leg, host NQN = the cntlr's host NQN
  (kind 6, section 13.2), the CONTRACTS 4 settings (`bdev_retry_count` 0, `ctrlr_loss_timeout_sec` 30,
  `reconnect_delay_sec` 1, `timeout_us` 0, `action_on_timeout` none).
- lab: `lab.pool_create_delete`: one controller per leg, its `trid.subnqn`, address and `host.nqn` = the
  cntlr's host NQN (`flows.model_problems`); the process-wide settings by `cn.start_problems` at every CN
  start. The per-controller timeouts are given at attach and not read back.

**P-08 A leg's export goes away and comes back.**
- main: `cnit` redund (port link removed: reconnect refused, controller deleted; link back: the re-sent
  request connects it; a member failed later is put back).
- kernel: nvmet refuses the reconnect with DNR, the kernel deletes the controller; the converge reconnects.
- row: R4, R7.
- check: remove the leg subsystem's listener on the DN for longer than `ctrlr_loss_timeout_sec` (30 s)
  under load: the leg bdev is removed, the mirror marks the leg out with a missed map, host IO goes on
  with no error. Listener back: the lab's next converge re-attaches the controller and runs
  `dnv_mirror_readd_leg`; bytes written to the returning leg are at most the missed regions x 8 MiB plus
  the superblock area; raw compare of the legs is equal.
- lab: `flows_m6.md_leg_fail_readd` part b (`lab.md_leg_fail_readd`): md2's listener removed for 40 s, the
  controller gone between 31 s and the re-attach, the slot closed with its missed map, then re-attached
  and caught up by the probe path (the regions its slot showed missed right before the re-add, at most one
  more; the returning side's bytes less the regions copied within 2 MiB of a survivor's from the fill's
  start); the raw compare of every leg.

## 3. Redundancy, health, resync

**P-09 md's start rule: a lone stale leg is refused, a survivor starts.**
- main: `cnit` redund, first stage (clean two-leg array: one leg refused, both start clean with nothing to
  rebuild; after a failure the failed leg alone is refused and the survivor starts degraded); [D16].
- kernel: mdadm's degraded-assembly gate.
- row: R6 (the mirror harness checks it too; here on the full stack).
- check: a 2-leg data mirror under a live store, orderly stop: start with leg A alone is refused (-11,
  "healthy legs missing" naming B); with both, a clean start and no resync. Fail B under a write, stop:
  start with B alone refused; with A alone starts, B out.
- lab: `flows_m6.forced_start_case` part a (`lab.md_forced_start`, `lab.data_forced_start`): after an
  orderly stop A alone refused -EAGAIN naming B's UUID, both start clean; B failed under the load,
  stopped, B alone refused naming A; both start clean with B out and its saved map, and B catches up
  from it.

**P-10 A standby holds no array.**
- main: `cnit` redund (standby keeps legs connected, assembles no array, ns-dev on dm-error, namespace
  inaccessible); `arch` Standby cntlr.
- kernel: standby keeps leg connections and leg wrappers, no md, pools, thin volumes or raid0s.
- row: R29. Difference (9) (the standby connects no leg).
- check: on the standby's `dnv_tgt`: no `bdev_nvme` controller, no mirror, concat or lvol store; one gate
  per namespace with no base; host path ANA inaccessible. On the DNs, no controller of the standby's host.
- lab: `flows_m5.standby` (`lab.standby`): the standby's exact calls, no controller, mirror, concat or
  store, its gate `no_base` with no lease, a read through it ANA Inaccessible, no DN listing or admitting
  its host, its path inaccessible; also for a standby added to a serving pool and after its process was
  killed and started again. `lab.pool_create_delete` checks the standby of a new pool: no
  controller, mirror, concat or store, and no DN admits its cntlr's host.

**P-11 A leg lost under IO: writes go on; the returning leg gets only what it missed.**
- main: `cnit` redund (legs into one DN cut under a host write: the data row degraded, the write completes
  on the survivor; the put-back of a member is a re-add whose sectors are a small part of the array); `e2e`
  copy (destination guest reset; md takes the member back by its bitmap, copying nothing).
- kernel: md write-intent bitmap, re-add.
- row: R7.
- check: drop every packet of one DN both ways (nftables `inet dnvtest`) under a journaled load: writes
  complete within the leg deadline (2 s) plus reset time, none fail; the mirror shows the leg out. DN back:
  `dnv_mirror_readd_leg`; DN-side `bdev_get_iostat` bytes written to the returning side during the
  catch-up <= missed regions x 8 MiB + superblock area; raw compare of all legs equal; journal verify
  passes.
- lab: `flows_m6.md_leg_fail_readd` (a) and `flows_m6.data_leg_fail_readd` (a, b): an error injected
  under one side, and a DN killed and back within 5 s, under the journaled load; no failed write;
  catch-up re-adds checked by `oracle.fill_problems` (the regions the slot showed missed right before
  the re-add, at most one more (a write between the reading and the RPC), and the
  fill's own total: P-11's "only what it missed"; the returning side's DN-side bytes less the regions
  copied within 2 MiB of a survivor's from the fill's start, read right before and after the agent's
  RPC); the raw compare of every leg. The drop of a DN's packets is `lab.leg_deadline` (d, e).

**P-12 A leg dies while idle; the survivor's superblock records it.**
- main: `cnit` redund (no IO: once the leg's probe failed twice, the re-sent request fails the member in md
  once, so the survivor's superblock counts itself alone; the early fail).
- kernel: the health-block probe plus the cn agent's early fail of the md member.
- row: R5. Difference (7).
- check: no host IO; cut one leg. Within a quarter lease (1 s) plus the leg deadline (2 s) plus a margin,
  the mirror's status shows the leg out (its lease probe read failed), and a raw read of the survivors'
  superblock slots shows a newer generation marking it out. A later start offering the cut leg alone is
  refused.
- lab: `flows_m6.leg_deadline` part d (`lab.leg_deadline`): loads stopped, 3 s idle, dn2 cut; both its
  legs out (`probe` or `deadline`) within a quarter lease, the leg deadline and 3 s
  (`legflows.idle_out_s`: 1 + 2 + 3 s at the defaults); md1's and md3's (d01's, d03's) newest
  superblock, read raw, marks dn2's slot out at the mirror's durable generation; re-added after the
  cut.

**P-13 A slow leg stays healthy; a stuck leg is failed.**
- main: `cnit` redund (netem delay: the probe's write half at least the delay, every row OK, counters move);
  `ops` "A slow leg" (nothing reacts); `e2e` soak (a delay below the check timeout, a small loss and a token
  bucket on a leg: nothing reacts).
- kernel: health-block probe timing; md never fails a slow member.
- row: R5.
- check: delay one DN's port by 1 s (below the 2 s deadline): no leg failed, writes slower, journal clean.
  Delay by 5 s: the leg's IO hits the deadline, the leg is reset and failed, IO goes on on the other legs
  with no host error.
- lab: `flows_m6.leg_deadline` parts a, b (`lab.leg_deadline`): a delay bdev under d02's side (made by the
  DN agent); 1 s writes for 10 s: no leg failed, d02's `resets` and `failure` unchanged, the host
  process's longest write from 1 s to below the leg deadline ([1, 2) s); 5 s writes: d02 `out`
  `deadline` within the leg deadline + 1.5 s (`legflows.deadline_out_s`: 3.5 s), one more reset, the
  longest host write at most 8 s; re-added. Only the 1 s and 5 s delays are run. The soak-like faults (a
  delay below the check timeout, a small loss and a token bucket on a leg, held for a soak): **not run**;
  the campaign's thirteen scenarios (decision row 128) do not inject them
  ([open_questions.md](../../open_questions.md) C6).

**P-14 A DN that dies under writes gives a pause, not an error.**
- main: `cnit` pause (DN cut both ways under synced 4 KiB overwrites: no write fails; the longest write
  under the teardown bound plus the timeout plus a margin); `arch` Known limits, a disk node that dies.
- kernel: nvme fast IO fail timeout, md fails the member.
- row: R5, R6.
- check: synced 4 KiB overwrites through the kernel host; drop every packet of DN1: no failed write; record
  the longest write; expect at most leg deadline + reset + margin (about 3 s at the 2 s deadline). DN back:
  P-11's re-add.
- lab: `flows_m6.leg_deadline` part e (`lab.leg_deadline`): the kernel host's synced 4 KiB writer and the
  SPDK host's load; dn3's port dropped for 10 s: no failed write in either host, the kernel writer's
  longest write at most 8 s, md3 and d03 `out` `deadline`; re-added.
  `lab.data_leg_fail_readd` (a): a DN killed (seen at once), the kernel writer's longest write at most 2 s.

**P-15 Every leg of a group cut for seconds.**
- main: `cnit` groupcut and `e2e` react group cut (3 s: no failed write, a write held about the cut's
  length, every acknowledged block reads back, pool writable; 8, 20, 60 s: md breaks the array, the pool
  goes read-only with needs_check, a failover brings it back; measured).
- kernel: md marks the array broken once every member failed under IO; dm-thin's commit fails.
- row: R6, R28.
- check: under a writer of new clusters, cut all legs of the data mirror from the primary only. A cut below
  the leg deadline, 1 s: no failed write, a write held about the cut's length, every acknowledged block
  reads back, store writable. On loopback TCP retransmits after 0.2, 0.6, 1.4 and 3.0 s, so a 1 s cut
  stalls about 1.5 s, about 0.5 s below the 2 s deadline, and a 2 s cut stalls about 3 s, past it: the
  2 s cut is one of the long ones. 2, 8, 20, 60 s: assert only no acknowledged write lost (journal) and
  `bsinspect.py` clean after recovery; record what the host saw, the mirror's state (it never fails its
  last healthy leg: decision row 96), lease loss at the pool's lease (4 s) and the freeze, the gate's
  hold and status, and the time to recover by takeover with a dirty load.
- lab: `flows_m6.leg_deadline` part c (`lab.leg_deadline`): every leg of both mirrors cut for 1.0 s under
  the SPDK load and the AllocWriter: no leg failed, no failure recorded, no host error, the longest pause
  below the pool's leg deadline (1 to 2 s expected: about 1.5 s, which leaves about 0.5 s of room at the
  2 s deadline; [open_questions.md](../../open_questions.md) A6), every acknowledged write reads back.
  The 2 s cut and the long cuts of 8, 20 and 60 s of one group's legs, with what they record: **not
  run**; the campaign does not inject them ([open_questions.md](../../open_questions.md) C6). The
  nearest case is `campaign.dn_cut` ([FEATURE_MAP.md](FEATURE_MAP.md) 6.43): every DN cut from the
  primary for one lease and 5 s under the steady load, every mirror's lease lost (asserted), then a
  takeover with a dirty load, the journal, a raw compare of the legs and `bsinspect.py` clean.

**P-16 Scrub.**
- main: `cnit` redund, md check stage (sectors that fail reads but take writes: rewritten, no failure;
  sectors that fail both: a bad-block range, the leg row still OK); `arch` The md check.
- kernel: md's check rewrites a bad sector from the other member; a failed rewrite records a range.
- row: R10. Difference (6) (no bad-block ranges).
- check: (a) scrub of a clean mirror: 0 mismatches. (b) Write different bytes into one leg's region by hand
  on the DN: scrub counts one mismatch, records the region, changes nothing; `repair` of that region makes
  the legs equal. (c) An error bdev under one side failing reads in a range: scrub fails that leg (missed
  map), the host sees nothing; re-add heals.
- lab: `flows_m6.scrub` (`lab.scrub`): (a) clean scrubs, `scrub.total` the regions of F3; (b) instead of
  bytes written by hand, an error bdev's `corrupt_data` on one write of one data leg, which in SPDK v26.09
  makes the leg miss that write (the corrupted copy goes to the side's byte 0, over superblock slot A,
  checked: [open_questions.md](../../open_questions.md) B7): the raw compare and the scrub find it in one
  region, the scrub changes nothing, `repair` makes every leg hold the other legs' copy, a scrub again 0;
  (c) the same for a metadata page; (d) a read failure injected under one side during a scrub: the leg
  out `read_error`, the scrub ends over the others with 0 mismatches, no host error, the leg re-added.

**P-17 Bytes a host writes never confuse the stack.**
- main: `cnit` redund foreign stage (a host's md 1.2, LVM, bcache and ext4 signatures at the array's start,
  an md 1.0 superblock at the legs' end: nothing assembles them; the promote still assembles dnv's arrays).
- kernel: udev rules keep the system's rules off dnv devices; dnv's assembly names its members.
- row: R6.
- check: the host writes a copy of a mirror superblock and of a blobstore super block into its volume, at
  cluster 0 and at the last cluster, then a takeover: every mirror starts from the real superblocks at the
  leg heads, the store loads, the host's bytes read back as written. Also: the lane kernel holds no
  controller of any leg NQN (`nvme list-subsys`).
- lab: `flows_m6.data_leg_fail_readd` parts c, d (`lab.data_leg_fail_readd`): through the kernel host,
  md1's superblock slots at v3's byte 0 and the store's super block at its last cluster; a takeover with
  dn1 down: every mirror started from its real superblocks (array UUID, term), the store loaded, the
  host's bytes read back as written, `nvme list-subsys` lists no leg NQN. Skipped, and saying so, with
  `--no-kernel-host`.

## 4. Repair, leg move, forced start

**P-18 Repair with a fresh leg on another DN under writes.**
- main: `e2e` copy (an operator's repair while md copies: the stamped writer loses no write; the finish
  puts the new leg in the bad leg's place); `e2e` react (dn agent killed and its port removed: the
  worker's repair with a fresh leg, finished; data unchanged, no failed IO).
- kernel: md adds the new leg to the running array and copies onto it.
- row: R8.
- check: kill -9 the DN of leg B under a journaled load; the lab makes a side on a DN that holds no leg of
  that mirror and runs `dnv_mirror_replace_leg` B -> C (or `add_leg` C then `remove_leg` B) with the data
  bitmap; the journal shows no loss; raw compare of the healthy legs equal; status shows the full leg count
  healthy. Do it for a data mirror and for the metadata mirror. Needs a DN with no leg of the mirror:
  with 3-leg mirrors and 3 DNs that is a fourth DN, the lab's dn4.
- lab: `flows_m6.leg_repair` (`lab.leg_repair`): dn3 killed under the load; a new leg of each mirror on
  dn4 (an add at 3 legs -ENOSPC); the agent removes the dead leg first, then adds, both mirrors at once;
  the metadata copy 4 regions, the data copy exactly the answered regions with an interior hole skipped
  and a control; dn3 back drops its old sides. The 2-leg "add, then remove" order: `lab.md_forced_start`,
  `lab.data_forced_start` (b).

**P-19 The copy skips what the pool never wrote.**
- main: `e2e` copy (the worker's bitmap pieces must leave regions to copy, else the case fails); `dnit`
  migr_bitmap (skipped regions keep the destination's old bytes; a must-copy head matches the source);
  `arch` Bitmap push protocol.
- kernel: dm-clone's discard of never-written regions on the destination DN.
- row: R8, R26, R27.
- check: a pool with about 20% of its clusters used; replace a data leg with a side pre-filled with a
  pattern: bytes written to the new leg <= (regions the data bitmap marks + superblock area) x 8 MiB; a
  skipped region on the new leg still holds the pattern (positive control that the skip happened); the host
  still reads zeros from every unallocated cluster; a later first write into a skipped region leaves all
  legs equal there (zero-on-allocate writes the whole cluster).
- lab: `flows_m6.data_leg_replace` part d (`lab.data_leg_replace`), and every add and replace of a data
  leg in the leg-operation cases (`oracle.fill_problems`): the answer holds every region F3 mapped before
  the request and none F3 does not map after the fill (the worker's own reads of F3); copied = its size,
  below the region count with an interior hole (a data compare re-add skips one too); DN-side bytes of the
  new leg less the copy within 2 MiB of a survivor's from the fill's start, read right before and after
  the agent's RPC (the oracle's cross-check, instead of a bound on the new leg alone, which ignores the
  host writes it gets); regions 15 and 20 (no used cluster) still hold the new leg's prefill seed; the
  AllocWriter's first writes into skipped regions during and after the copy byte-equal on every leg; its
  volume reads zeros past its written clusters.

**P-20 A leg moves to another DN while serving.**
- main: `e2e` copy, first migration (cutover, finish under the same leg id, the stamp read back through the
  moved leg alone); `dnit` migr_full; `arch` Migration.
- kernel: dm-clone on the destination DN; one multipath namespace with two paths; an ANA flip at cutover.
- row: R26. Difference (5) (the copy runs through the CN; no two-sided legs).
- check: `replace_leg` of a data leg and of the metadata leg onto a new DN under a fio stamp writer: no
  write fails; raw compare of old-surviving and new legs equal; then remove every other leg from the mirror
  for a moment (or compare raw at the stamp's mapped offsets) to read the stamp from the new leg alone; the
  store loads after a takeover (`bsinspect.py` clean).
- lab: `flows_m6.md_leg_replace` (b, c) and `flows_m6.data_leg_replace` (f): replaces onto dn4 under the
  loads; then the other legs failed and held so that the new leg is the only healthy one, an unclean
  restart (its metadata image checked by `bsinspect.py` between the kill and the promotion), the store
  loaded and every acknowledged write read back from it alone; the others re-added by compare.

**P-21 A leg move cancelled after it started.**
- main: `e2e` copy, second migration (a forced cancel after the cutover: the primary uses the old side
  alone, the leg copied again, md's check finds no difference, every pattern reads back).
- kernel: forced cancel; recopy mark; md copies the leg whole.
- row: R26.
- check: start `replace_leg`, then cancel it (remove the filling leg): the old legs stay healthy, no write
  fails, the journal is clean, a scrub finds 0 mismatches.
- lab: `flows_m6.md_leg_replace` part a (`lab.md_leg_replace`): at 4 MiB/s, at the new leg's first region
  a remove of it is refused -EBUSY ("filling; fail it first"); the worker cancels it (leaving), the agent
  fails it and the replace drops it; the old leg healthy throughout, the new side gone from dn4, a scrub 0
  mismatches.

**P-22 The destination dies in the middle of the copy.**
- main: `e2e` copy, third migration (the destination's guest reset mid-copy: it serves again, writes
  flushed before the reset read back, md takes the member back by its bitmap).
- kernel: dm-clone metadata on the destination's disk; md re-add.
- row: R26.
- check: kill -9 the DN of the filling leg mid-replace: the mirror fails the filling leg, host IO goes on
  with no error; DN back: the lab re-adds or wipe-adds and the copy completes; raw compare equal; journal
  clean.
- lab: `flows_m6.data_leg_replace` part b (`lab.data_leg_replace`): at 8 MiB/s, dn4 killed at the new
  leg's second region: the replace drops it, d03 healthy; dn4 back after 5 s, the replace again with a new
  token, the copy from the start, exactly the answered regions.

**P-23 The serving DN of a moving leg goes silent.**
- main: `e2e` react, migrating leg (the destination drops all traffic after the cutover: the primary cuts
  its path, md fails the member, a write loop goes on with no failure, the worker repairs the leg).
- kernel: the cn agent's cut of a migrating leg's path; md fails the member.
- row: R26.
- check: during `replace_leg` (A, B healthy, C filling), silence A: A fails at the deadline, the copy goes
  on from B, a write loop sees no failure. Measure, not assert, the case where the only healthy leg goes
  silent (the mirror never fails its last healthy leg).
- lab: `flows_m6.md_leg_replace` part b (`lab.md_leg_replace`): the copy's source md1 (slot 0) cut by
  nftables at the first region: md1 failed `deadline`, the copy goes on from md2, no failed write; the new
  leg healthy, md3 removed (its own superblock marks it removed), md1 and d01 re-added once the cut ends.

**P-24 Forced start from the leg that holds the data.**
- main: `e2e` react, forced starts; `cnit` repair (the in-sync leg dies while md copies onto a new leg: a
  mark naming the half-copied leg is refused; one naming the dead leg, once back, starts the array from it,
  the other leg is zeroed and copied whole; the host reads its data unchanged).
- kernel: mdadm's forced assembly from a named leg after zeroing the other's superblock.
- row: R9.
- check: 2-leg mirror; `add_leg` C with a low rate cap; kill the healthy source mid-copy and stop the
  primary. A start with C is refused; a forced start naming only C is refused (no given leg is healthy in
  the newest superblock, mirror DESIGN 7.4); with the source back, a forced start (a fresh term, larger than
  every term on the legs) naming it starts, unclean, resyncs; C re-added gets a full compare; the host
  reads its data unchanged.
- lab: `flows_m6.forced_start_case` part b (`lab.md_forced_start`, `lab.data_forced_start`): 2-leg
  mirrors; B failed, a repair onto dn3 (C joining, B leaving); dn1 (A) killed at C's first region; the
  lease lost and the deposed teardown; at the next term the start without A is refused (C -EIO, then
  -EAGAIN naming A); A back, a forced start from A and B with a fresh term: `forced` true, a warning; C
  added with `wipe` and copied, then B removed ("add, then remove"); every acknowledged write reads back.
  The host process (SPDK's initiator) fails IO at its ANA transition timeout while the pool is unserved
  with every path inaccessible for longer than 10 s, judged as exactly that (FEATURE_MAP.md section 6, the
  leg-operation cases); the kernel host is not connected here. The fresh term's promotion passes the
  failover cases' promotion checks with the wait required (one lease and the margin from the agent's
  timeline and from the DNs' own confirmations, no lease skip), every attach after its DN's confirmation.

**P-25 Forced start guards.**
- main: `e2e` react ("a forced start made while the array still runs is refused").
- kernel: the gateway's and agent's refusal.
- row: R9.
- check: the lab refuses a forced start of a running mirror; the mirror refuses a forced start with a term
  equal to the legs' newest (-116).
- lab: `flows_m6.forced_start_case` part b: the lab refuses a confirmation for a running mirror (the
  forced mirror once it runs; the other mirror where it runs at the earlier term), for a joining leg, and
  for a set that would lose acknowledged writes (B, behind a dead A); the mirror refuses a forced start at
  B's own term (-116) and one from a leg with no superblock (-EIO); nothing registered after either.

**P-26 A leg of another lineage is not taken back silently.**
- main: `cnit` repair (a take-back of a retired leg whose superblock carries another identity is refused;
  md adds nothing).
- kernel: the cn agent compares md identities before an add.
- row: R7, R8.
- check: after a forced start, a leg left out returns: `readd_leg` is refused (-116); the lab removes it and
  adds it with `wipe`; the copy writes about the whole data bitmap; raw compare equal. The leg must have
  lost its controller: a leg that stayed attached is re-added by the mirror's short path with no
  superblock probe (decision row 95), so the lineage check runs only for a closed leg (which is what a
  fence does to an old primary).
- lab: `flows_m6.forced_start_case` part c (`lab.md_forced_start`, `lab.data_forced_start`): C failed and
  held, its controller detached (the slot closed), its export deleted; a forced start at term 1000 over
  C's side alone on its DN, then deleted; C exported again and released: the re-add refused -116. By the
  lineage rule (decision row 90), C's superblock carries the forced start's record, so the agent holds C
  (a pending row naming the record's term and generation, the event `lineage_held`, C not taken back)
  until the case confirms that record (`Record.confirm_lineage_wipe`); then it removes C and adds it
  with `wipe` (a row "another lineage", the event `lineage_wiped`) and C is copied; the confirmation is
  used up, and neither of C's slots holds term 1000 after. A superblock the agent cannot read holds the
  leg too. The rule's limits ([open_questions.md](../../open_questions.md) B15 and A12): the hold is only
  a pending row, and a leg of another forced start whose key is older than the mirror's is not refused
  by the mirror, so it is taken back by a compare with no one asked.

**P-27 Retired legs, bad-block lists, restore from an older copy.** Not ported (difference (6)). `main`
proves them in `cnit` repair and `e2e` react; the mirror keeps no retired copy and no bad-block list.
`FEATURE_MAP.md` lists it as a difference; no lab test.

## 5. Store, volumes, thin behaviour

**P-28 A new volume reads zeros.**
- main: `e2e` setup ("host0 reads the thin device whole as zeros").
- kernel: dm-thin returns zeros for unmapped blocks.
- row: R13 (also at 4 slices).
- check: create a volume, connect, read it whole: every byte zero.
- lab: `flows.volume_create_delete` (`lab.volume_create_delete`): the new 64 MiB volume read whole through
  the kernel host (the host process with `--no-kernel-host`). At 4 slices: the same read, through the
  volume's stripe over its four lvols.

**P-29 Tenant isolation: a partial first write never shows old bytes.**
- main: `cnit` isolation (4 KiB written inside 16 never-written blocks over legs pre-filled with per-DN
  patterns: each whole block reads zeros plus the write on the host and on both legs; an unreached block
  still holds each leg's pattern); `scope` 3 (the promise).
- kernel: dm-thin zeroes a new block before a partial write.
- row: R13.
- check: pre-fill every data side with its DN's pattern before the pool exists; O_DIRECT 4 KiB writes at
  distinct offsets inside 16 never-written clusters; each 1 MiB cluster reads zeros plus the write through
  the host, and the same on every leg by raw read at the mapped offset (concat + mirror data offset); an
  untouched cluster on each leg still holds its pattern. Run once with zero-on-allocate off (a negative
  control): the check must fail.
- lab: `flows.host_io` (`lab.host_io`): the first 32 clusters of every data side prefilled with its DN's
  pattern; 16 never-written clusters written once each (one 4 KiB block); each cluster read through the host
  and raw on every leg's DN side at the offset found from F3 before and after the write, the concat layout
  and the mirror's data offset; a prefilled cluster never allocated still holds its pattern on every leg.
  At 4 slices: the writes go to every slice in turn, each new store cluster in the slice the stripe's map
  gives (F3 of every slice's store), read on that slice's legs; a control per slice. The negative
  control: **not run** ([open_questions.md](../../open_questions.md) C8).

**P-30 Metadata stays on its own device.**
- main: implicit in `arch` Primary cntlr step 3 (pool meta and pool data are separate dm-linear concats).
- kernel: dm thin-pool with separate metadata and data devices.
- row: R12.
- check: on the full stack after an allocation storm and a snapshot: `bsinspect.py` places every metadata
  page inside concat member 0 and the first data cluster at `md_size / cluster`; `bdev_get_iostat` shows the
  data mirrors' writes only in their own ranges and the metadata mirror receiving the metadata writes.
- lab: `flows.model_problems` (every case): `md_size` = member 0's size, the members' offsets and sizes,
  `total_data_clusters`, `total_md_pages`; `lab.growth`: the new data mirror takes the new clusters.
  `bsinspect.py` and the IO statistics: **not run** ([open_questions.md](../../open_questions.md) C8).

**P-31 Create and delete leave nothing behind.**
- main: `e2e` smoke, ending (only setup's objects before the delete; a namespace deleted under live
  controllers loses its head disk; the subsystem goes with no live controller; no dnv dm device, md array or
  nvmet subsystem left; every DN's extents back).
- kernel: ordered teardown of nvmet, dm and md objects.
- row: R18 (also with a stripe).
- check: build pool, volume, namespace; delete in order (host disconnects first): no bdev, subsystem, lvol
  store or controller with the dnv prefix remains on any node; DN stores at full free count; a namespace
  deleted while a host is connected removes the host's head disk.
- lab: every case (`flows.finish`, `status.nothing_left`); `flows.volume_create_delete`
  (`lab.volume_create_delete`): the namespace deleted with the kernel host connected loses its head disk,
  the store gets the volume's clusters back. With a stripe: every case run at `--slices 4`, the stripe
  deleted after the gate's release and before the lvols, nothing left on any node, every slice's store
  back.

**P-32 An existing volume id is attached, never re-created; a stranger is never adopted.**
- main: `cnit` thinbm (a teardown and a converge with every td created attach the existing ids with no
  create, snapshot or delete message), torn (a new volume over a thin id that already holds data reads
  `RES_REASON_THIN_ID_NOT_ADOPTED`, nothing built over it; once removed, the re-send builds it).
- kernel: `created` flag; `create_thin` only while not created; a header read of the pool.
- row: R18.
- check: the lab's desired volume carries `created`. With created true after a restart: the lab opens the
  existing lvols and sends no `bdev_lvol_create`. With created false while an lvol of that name exists in a
  slice's store and holds allocated clusters (made by hand): that slice's volume reports an error naming the
  lvol, nothing is deleted or written, the other slices build; after removing it by hand, the converge
  builds it.
- lab: `flows.volume_create_delete` (`lab.volume_create_delete`): the not-created volume over a hand-made
  lvol holding data is refused by name and untouched, then made once the lvol is deleted by hand;
  `flows.data_bitmap` (`lab.data_bitmap`): after a kill -9 and a takeover by the same CN the agent sends
  no `bdev_lvol_create`, `bdev_lvol_create_lvstore` or `dnv_mirror_create`. At 4 slices: the hand-made
  lvol in slice 0's store is refused by name while the other slices build and no stripe is made over it;
  once it is deleted the converge builds it and the stripe.

**P-33 A deleted volume's space reaches the DN.**
- main: `cnit` discard (dropping the volume discards it chunk by chunk before removal; the pool's used
  blocks return to baseline; the DN side device counts the discards).
- kernel: the cn agent's discard of a thin volume before its delete; passdown to the legs.
- row: R34.
- check: write 64 MiB, delete the volume: the store's used clusters return to baseline (assert). Whether
  unmaps reach the legs and the DN side lvol (`bdev_get_iostat` unmap counters) is recorded, not asserted:
  the agent does not rely on it ([FEATURE_MAP.md](FEATURE_MAP.md) R34; the lab's DN disks are AIO files
  with `fallocate`, so an unmap that reaches a side punches a hole in its image).
- lab: `flows.discard` (`lab.discard`): a volume holding 64 MiB deleted, the store's used clusters back to
  the count before it (asserted); the sides' unmap counters recorded.

**P-34 A discard frees whole clusters only, per slice.**
- main: `cnit` discard (8 MiB written: used +8; aligned 4 MiB discard: -4; 512 KiB: -0; at 2 and 8 slices
  the discard split by the stripe frees what whole blocks it covers); `e2e` ops (ext4 + `fstrim`: used bytes
  drop by the files' whole blocks where stripe = block); `ops` Stripes and discards.
- kernel: dm-thin frees whole blocks; dm-striped splits a discard per slice.
- row: R34 (one slice and the stripe).
- check: one slice: 8 MiB written -> used clusters +8; aligned 4 MiB unmap -> -4; 512 KiB -> -0; ext4,
  files written and removed, `fstrim` -> free clusters up by at least the files' whole clusters. At 2 and
  4 slices, unit 1 MiB: an aligned discard of slices x 1 MiB frees one cluster per slice; one unit short
  frees on all slices but the last; an aligned 1 MiB frees one cluster on one slice.
- lab: `flows.discard` (`lab.discard`): 8 fresh clusters (one block each) +8, aligned 4 MiB -4, 512 KiB -0
  (F3, F4 and the store's free count), ext4 with a 16 MiB file removed and `fstrim` (F4 of that volume
  drops by at least 14 clusters). The stripe, at 4 slices (2 slices: **not run**): four clusters per
  slice, then an aligned 4 x 1 MiB discard frees one cluster per slice, one unit short frees on slices 0
  to 2 only, an aligned 1 MiB one cluster on one slice, 512 KiB nothing (F3, F4 and the free count of
  every slice's store, as the stripe's map predicts); `fstrim` over the four lvols.

**P-35 Discards pass down; a moving leg stays correct.**
- main: `e2e` copy (while a leg has two sides the pool reads `no_discard_passdown` and a host discard
  stops at the pool, the destination's dm-clone counts no more; after, `discard_passdown` again); `arch`
  Migration, Host discards stop at the pool.
- kernel: thin-pool feature `no_discard_passdown` during a migration.
- row: R34. Difference (5).
- check: unmap passes concat -> mirror -> `bdev_nvme` -> DN side lvol (unmap counters on each, recorded).
  During `replace_leg`, unmap clusters in regions not yet copied, then write some of them: after the copy,
  raw compare equal and the host reads zeros for discarded clusters and its data for written ones.
- lab: `flows_m6.data_leg_replace` part c (`lab.data_leg_replace`): during the second copy, v3's clusters
  24 to 27 (the last answered region, copied last) discarded through the host process, 24 and 25 written
  again: v3's allocated clusters 32, 28, 30; the data mirror's `unmaps` rose; the host reads zeros from
  26, 27 and the new seeds from 24, 25; the region byte-equal on every leg.

**P-36 Write Zeroes is passed, not emulated.**
- main: no test of its own (Write Zeroes is the kernel's: `blkdiscard -z`).
- kernel: dm targets pass REQ_OP_WRITE_ZEROES.
- row: R34.
- check: `blkdiscard -z` of a range through the host: zeros read back; the data mirrors count Write Zeroes,
  not writes of zero buffers (`dnv_mirror_get` `counters.write_zeroes` up, `counters.writes` unchanged; the
  legs' `bdev_get_iostat` recorded).
- lab: `flows.host_io` (`lab.host_io`): `blkdiscard -z` of 4 MiB through the kernel host (the host process's
  `write_zeroes` with `--no-kernel-host`) reads back zeros; the data mirrors' `counters.write_zeroes` rise
  and their `counters.writes` do not. At 4 slices: the same, over every slice's data mirrors.

**P-37 A full pool fails new allocations at once.**
- main: `arch` Running without the control plane and `scope` (IO that needs a new block queues and fails
  only when dm-thin's wait ends); `e2e` ending (no pool out of data space).
- kernel: dm-thin queues on no space until a grow or its timeout.
- row: R21 (also one full slice of four). Difference (2).
- check: fill the store; the next write to a new cluster completes with NVMe Capacity Exceeded (host
  kernel log), an overwrite of an allocated cluster succeeds, nothing queues; after a grow, new writes
  succeed. At four slices, one full slice of four -> the host gets Capacity Exceeded (the stripe passes
  the status).
- lab: `flows.no_space` (`lab.no_space`): a 64 MiB slice filled; 0/0x81 at the host process within 5 s,
  ENOSPC at the kernel host, the gate `active` with no hold and `counters.holds` unchanged, an overwrite
  succeeds, no path or IO error in the kernel log; after a growth both writes succeed. One full slice of
  four: `flows_m8.stripe_no_space` (`lab.stripe_no_space`): slice 2 filled alone; a new cluster on it
  answers 0/0x81 at once at the host process and ENOSPC at the kernel host, a 128 KiB write across the
  unit end from member 2 into member 3 answers 0/0x81, new clusters of the other members and an overwrite
  succeed, the stripe counts the errors on member 2 alone (`last_error` 0/0x81), the gate holds nothing;
  after a growth of slice 2 the writes succeed. `lab.no_space` at 4 slices fills every slice and wants
  0/0x81 for each.

**P-38 Growth: one data group per crossing of the mark.**
- main: `e2e` react auto-grow (strided writes past the mark: exactly one data group, the pool grows on the
  device); `e2e` ops (a meta and a data grow); `arch` GrowSlice.
- kernel: append a group to the slice's concat, reload the thin pool.
- row: R19.
- check: strided writes until used clusters pass the mark (default 50%): the lab adds exactly one data
  mirror (new sides, region 8 MiB), `dnv_concat_append`, `bdev_lvol_grow_lvstore`; total clusters grow by
  member size / 1 MiB; the new mirror needs no first sync; under a journaled load no write fails;
  `bsinspect.py` clean after a dirty reload.
- lab: `flows.growth` (`lab.growth`): the append under journaled loads (new sides, mirror,
  `dnv_concat_append`, `bdev_lvol_grow_lvstore`, total clusters up by the member's size; no first sync;
  the new clusters land on the new mirror). `flows.auto_grow` (`lab.auto_grow`): loads through the kernel
  host cross the mark twice and the worker's reaction adds exactly one data mirror each time (concat
  member at the old size, total clusters up by its size, no first sync), then a third crossing at the
  pool's limit adds nothing and sends nothing; no write fails. `bsinspect.py` after a dirty load:
  `lab.takeover` (a) (P-67). At 4 slices: `lab.growth` fills and grows slice 0 under loads over every
  slice, its new clusters on its new mirror, the other slices unchanged; `lab.auto_grow` grows every slice
  once per crossing, each refused at the limit.

**P-39 Metadata growth.** Not built (decision row 15; R20; difference (4)). The lab check is the warning
only: the store's status shows used metadata pages, and the lab flags a pool past a mark. Lab:
`flows.grow_reaction` (`lab.auto_grow`; [FEATURE_MAP.md](FEATURE_MAP.md) 6.11): `cn.growth_plan`
gives a warning row for a store whose `used_md_pages` reach 80 % of `total_md_pages`; below its mark the
warning never fires, and with the mark set at the store's own use the reaction gives one warning row
naming the store, grows nothing and sends nothing. At 4 slices: with the mark at the lowest slice
store's use, one warning row for each slice store at or past it, nothing grown.

**P-40 Bitmap reads are exact.**
- main: `cnit` thinbm (the read of written blocks is exact over known writes; a meta leg reads all written;
  a read started while dm-thin holds a write back waits for it and names one more block); `e2e` ops (the
  snapshot's bitmap is clear at the block setup wrote); `arch` Bitmap reads, raid0 bitmap math.
- kernel: `thin_dump --metadata-snap`, after suspending every thin device to drain.
- row: R27.
- check: write a known cluster set into a volume and its snapshot chain: F4 returns exactly the clusters
  the lvol or an ancestor holds; F3 returns the metadata clusters plus every blob's clusters; the lab's
  per-mirror data bitmap marks exactly the regions that overlap them; the metadata mirror's is all ones.
  With a delay bdev under the **metadata** legs holding a first write to a new cluster, an F3 read during
  the hold includes that cluster (not under the data legs: the allocation waits on its metadata write, the
  cluster claimed in memory with its extent page not durable; a delay under the data legs holds only the
  user write, after the metadata is durable, and a delay bdev delays no Write Zeroes, so it would not hold
  the zero-on-allocate either).
- lab: `flows.data_bitmap` (`lab.data_bitmap`): F4 of two volumes = their written clusters, F3 = the
  metadata clusters plus the lvols' allocated clusters, the data mirror's regions by the lab's map equal
  the brute force; the token-0 bitmap after a start marks exactly those regions (every region of the
  metadata mirror). The snapshot chain: `lab.snapshot` (P-68), where F4 of the origin and of the snapshot
  volume, both clones of one hidden snapshot, is the origin's clusters before the take. The held
  allocation: `flows_m6.data_leg_replace` part a (`lab.data_leg_replace`): metadata writes held by delay
  bdevs under the metadata legs for the leg deadline less 0.5 s (`flows_m6.p40_hold_us`: 1.5 s at the 2 s
  default), a first write into v4 pending at 0.5 s while F3 lists its new cluster c*; c*'s region in the
  replace's answer, c* byte-equal on every leg after the copy; whether the answer came before the write
  completed ("sharp") recorded, not asserted, and less likely with a hold this short
  ([open_questions.md](../../open_questions.md) A6). At 4 slices: `lab.data_bitmap` checks F3, F4 and the
  regions per slice against the clusters the stripe's map gives it, and token 0 for every slice's mirrors.

**P-41 A clone source's bitmap is read only while the source is quiet.**
- main: `e2e` ops and `cnit` thinbm (the read is refused for a volume a namespace serves, answered once it
  is parked); `arch` Bitmap reads.
- kernel: the cn agent refuses while the namespace device maps the volume.
- row: R27.
- check: the lab refuses an F4 read for a clone source whose gate passes writes; it answers once the gate is
  parked or in fail-writes mode, or for a snapshot.
- lab: `flows_m10.has_data` (the worker's F4 of a clone's source, on the source pool's primary): it
  refuses, failing the step, while a host-facing namespace of the source is not parked; a volume without a
  namespace answers. The agent's park drains the gate's writes in flight before it is reported
  ([FEATURE_MAP.md](FEATURE_MAP.md) R31 step 2a), and the record refuses the origin's unpark while its
  transfer exists. `lab.transfer` ([FEATURE_MAP.md](FEATURE_MAP.md) 6.36) shows the refusal for a served
  origin and the read let through once it is parked; `lab.clone` reads it for a volume without a namespace
  (exactly the 15 clusters written), `lab.live_migration` after the origin's park (6.37, 6.41). Narrower
  than the check: a gate in fail-writes mode alone (the level `readonly`) is not taken as quiet, and a
  snapshot volume counts only as a volume without a namespace (a lab snapshot volume is writable).

## 6. Host export, identity, admission

**P-42 One NQN and one namespace identity from every cntlr: one multipath device.**
- main: `e2e` setup; `cnit` smoke (identity in every clean round); `arch` Host view, [D2].
- kernel: every cntlr exports the same NQN, nsid, uuid, nguid, serial and model.
- row: R16.
- check: host connected to primary and standby: `nvme list-subsys` shows one subsystem with two controllers
  and one head device; the namespace's uuid and nguid equal the record's; serial = ss id `%016x` and model
  `dnv` on both.
- lab: `flows.host_io` (`lab.host_io`): one head with a path per cntlr, its uuid and nguid, each path's
  serial and model. After a failover: every failover case reads the identity again through both paths
  (`flows_m5.identity`).

**P-43 cntlid slots.**
- main: `e2e` setup (the slots read back), ops (slots grown, refused where a cntlr's would go); `arch` cntlid
  slots.
- kernel: `attr_cntlid_min` / `attr_cntlid_max` per subsystem from the cntlr's slot.
- row: R16 (disjoint slots across two pools: R25).
- check: each cntlr's subsystem has min = 10000 + 5000 x slot, max = min + 4999 (`nvmf_get_subsystems`);
  each host controller's cntlid lies in its cntlr's range; the two cntlrs' ranges are disjoint.
- lab: `flows.model_problems` (each cntlr's range) and `flows.host_io` (each path's cntlid in its cntlr's
  range). Disjoint across pools: `flows_m10.live_migration` (`lab.live_migration`,
  [FEATURE_MAP.md](FEATURE_MAP.md) 6.41): the destination pool's cntlr in slot 1 (`create_pool
  {slot_base}`; the record refuses two pools that share an NQN and a slot), the source's in slot 0; the
  kernel host's one head has a path into each pool, each path's cntlid in its cntlr's range, the two ranges
  disjoint.

**P-44 ANA: optimized through the primary, inaccessible through the standby.**
- main: `e2e` setup; `cnit` redund.
- kernel: three fixed ANA groups per port; a role change moves the namespace's group.
- row: R16, R29.
- check: the host's per-path `ana_state` reads optimized via the primary and inaccessible via the standby;
  after a failover, the reverse. (The lab moves the listener's state for the namespace's fixed ANA group;
  section 13.2.)
- lab: `flows.host_io` (`lab.host_io`); `flows.status` (`lab.status`): the kernel host sees the listener go
  inaccessible and come back. After a failover: the paths' states swap (`lab.planned_handover`,
  `lab.takeover`, the host check's path samples).

**P-45 Admission: an empty list admits no host; a grant admits exactly that host.**
- main: `cnit` smoke.
- kernel: nvmet allowed hosts, `attr_allow_any_host` 0.
- row: R16.
- check: a subsystem created with no host refuses the host's connect; after `nvmf_subsystem_add_host` it
  admits that host NQN and still refuses another.
- lab: the leg exports in `lab.pool_create_delete`; the host-facing list: `flows_m5.host_acl`
  (`lab.host_acl`) (a): an empty list refuses the kernel host and the host process through both CNs; a
  grant sends exactly `nvmf_subsystem_add_host` of that host on each CN, which then connects while the
  other is still refused.

**P-46 A host taken off the list loses its connection; others are untouched.**
- main: `cnit` smoke (two hosts write; dropping the first ends its connection, its next synced write fails,
  its reconnect is refused; the second host's writes go on, none failing and none as long as a reconnect;
  the emptied list admits none) and redund (the same on primary and standby at once); `ops` Change a
  volume's hosts.
- kernel: write `fatal` to the connection's nvmet debugfs state file.
- row: R17.
- check: two hosts writing through the primary and the standby; `nvmf_subsystem_remove_host` for host 1 on
  both: host 1's controllers leave `nvmf_subsystem_get_controllers`, its next write fails, its reconnect is
  refused; host 2 has no failed write and no write longer than a reconnect; with the list emptied, no
  controller remains and every connect is refused.
- lab: `flows_m5.host_cut` (`lab.host_cut`): (a) the kernel host cut on both CNs (exactly
  `nvmf_subsystem_remove_host`, no controller left, its writes fail after its `fast_io_fail_tmo`, its
  reconnects refused), the host process with no failed IO and no pause; (b) a cut while a gate holds IO
  waits for it; (c) an emptied list leaves no controller and refuses both hosts.

**P-47 A host never sends a command larger than the target takes.**
- main: `e2e` Purpose, "A host's commands stay within what a controller node takes" (optimal IO size and
  largest request of the namespace head and every path device within `MaxNvmeTcpCmdBytes`, 4 MiB, at every
  slice count, for a clone's namespace too).
- kernel: the pool's stripe x slice count bounded; dm-clone's optimal IO bounded.
- row: no row (nearest R14, R16).
- check: on the host, `queue/optimal_io_size` and `queue/max_sectors_kb` of the head and each path device
  are <= 4 MiB at 1 and 4 slices and for a clone's namespace; a 4 MiB O_DIRECT write and read succeed.
- lab: `flows.host_io` (`lab.host_io`): the head's `max_sectors_kb` and `optimal_io_size` at most 4 MiB, a 4
  MiB O_DIRECT write and read. A clone: `flows_m10.clone` (`lab.clone`,
  [FEATURE_MAP.md](FEATURE_MAP.md) 6.37, also at four slices): the kernel host connected to a clone's
  namespace during the copy, the same head checks, a 4 MiB O_DIRECT write into holes and its read, a 4
  MiB read across clusters only the source holds; the 4 MiB read again after the detach. At four
  slices: the same checks
  with the volume on its stripe (unit 1 MiB): the stripe's unit does not reach the host, since the target
  takes the namespace's boundary from the gate, which declares none; the 4 MiB IO is one row of four units.

**P-48 Every path reads the same write cache in every role.**
- main: `arch` The write cache a path reads; `e2e` react (the new primary's leg paths and host0's path read
  "write back" though read while they led to a standby).
- kernel: dm-error tables that name a device so that a stand-in reports the serving device's cache.
- row: no row (nearest R16, R28). Difference (1) (no volatile cache anywhere).
- check: the host's `queue/write_cache` reads "write through" on every path, primary and standby, before
  and after a failover and while parked; the gate reports no write cache over an AIO or malloc base.
- lab: `flows.host_io` (`lab.host_io`): "write through" on the head and on both paths (primary and standby).
  After a failover and while parked: the host check reads "write through" on the head and every path
  before and after every fault of the failover cases (`hostcheck.write_cache_problems`).

**P-49 Two pools on one CN naming one NQN.**
- main: `cnit` sharednqn (pool B builds nothing under the NQN pool A built and reads an error naming A; A
  keeps serving its data; once A leaves, B builds its own namespace).
- kernel: one nvmet subsystem per NQN per kernel.
- row: R16 (`lab.host_acl` (b), on the lab's rule `cn.nqn_owners`), R25 (one NQN from two pools on two
  CN processes, `lab.live_migration`).
- check: two pools with cntlrs in one `dnv_tgt` naming one NQN: the second creates nothing under it and
  reports an error naming the first; the host keeps reading the first pool's pattern; after the first pool's
  cntlr leaves, the second builds and the host reads the second's volume.
- lab: `flows_m5.host_acl` (`lab.host_acl`) (b) with the CN agent's rule `cn.nqn_owners`: the second
  pool builds nothing under the NQN and names the first; the first's data reads back; once the first
  leaves, the second builds its subsystem (its serial) and the host reads zeros.
  `lab.live_migration` ([FEATURE_MAP.md](FEATURE_MAP.md) 6.41) exports one NQN, serial and namespace
  identity from two pools on purpose (`add_subsystem {same_as}`), their cntlrs on two CN processes
  (`cn_a`, `cn_b`), so the rule above does not stop it; one head at the host, a path into each pool.

**P-50 A subsystem made again under its NQN.**
- main: `cnit` ssagain (new `ss_id` and serial, a new namespace at the same index over the same volume: the
  kernel subsystem is replaced, the host connects again and reads its pattern).
- kernel: nvmet takes no new serial once a host has identified the subsystem, so it is replaced.
- row: R16.
- check: a desired state with a new ss id and serial under the same NQN: the lab deletes and creates the
  subsystem (new serial in `nvmf_get_subsystems`), the gate untouched; the host reconnects and reads its
  pattern.
- lab: `flows.volume_create_delete` (`lab.volume_create_delete`): every cntlr deletes and makes the
  subsystem again with the new serial and sends no gate call; the host reads its block again.

## 7. Gate, park, read-only, levels, teardown

**P-51 Another volume under a live namespace.**
- main: `e2e` ops (repoint to a new volume, which reads zeros; to the snapshot, whose pattern reads and whose
  first MiB takes zeros; back to the volume, which still holds its pattern, so the write went to the snapshot
  alone); `arch` Subsystems, namespaces, UpdateNamespaceDev; `ops` Park a namespace.
- kernel: a dm reload of the namespace's own ns-dev; nvmet's `device_path` never changes.
- row: R15, R25 (the swap is the live migration's, decision row 74).
- check: exactly `main`'s sequence through gate suspend (deadline, resume-old) and resume with another base;
  the namespace and the host's device stay; a base of another size is refused by the attach.
- lab: `flows_m10.live_migration` (`lab.live_migration`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.41)
  moves the host's namespace (the same NQN, nsid, uuid and nguid, the same head) from the source pool's
  volume to the destination pool's, the host's journaled load across the move verified clean. The
  gate-level sequence of the check (suspend with the action resume, resume onto another base, a base of
  another size refused) is the gate's own lane suite (`gate.host_suspend_swap`, `gate.resume_geometry`);
  no lab case swaps the base of one gate.

**P-52 Park: the namespace stays, IO waits.**
- main: `e2e` ops (park: ANA inaccessible on the host, the device kept; resume: data intact); `arch`
  Namespace suspend semantics.
- kernel: ns-dev reloaded onto the td's dm-error, namespace moved to the inaccessible group.
- row: R31.
- check: park: the host's path reads inaccessible, its head device remains, a write issued meanwhile blocks
  and does not fail; the gate is in fail-all with ANA Inaccessible; resume: the write completes, the data
  digest holds, the host kernel log has no IO error.
- lab: `flows_m5.park` (`lab.park`): parked for the host IO timeout plus 5 s (35 s), the head stays, both
  paths inaccessible, the load blocked without a failure, the gate `fail_all` 3/0x02 on its base; unparked,
  the IO completes, no kernel I/O error line, the journal verifies; parked across a handover; parked wins
  over read-only.

**P-53 Read-only: reads served, writes fail, media unchanged.**
- main: `cnit` redund (read-only fails writes through dm-flakey); `e2e` ops (the read-only rung reads the
  data and keeps a write off the media); `arch` SpLevel, [D11].
- kernel: ns-dev reloaded onto dm-flakey `error_writes`, on the CN only.
- row: R32.
- check: gate fail-writes: host reads succeed, a write fails with an IO error; raw compare of the legs before
  and after shows no change in data regions; back to read-write, writes succeed.
- lab: `flows_m5.read_only` (`lab.read_only`): reads through both hosts return the journals' data; a
  write, an unmap and a Write Zeroes fail (0/0x06 at the host process, EIO at the kernel host); the sides'
  write counters and the hashes of their heads, metadata and used clusters unchanged; back to read-write,
  writes succeed; the same across a handover.

**P-54 The level ladder.**
- main: `e2e` ops (down to disabled and back, each rung showing exactly the suppressed rows missing);
  `arch` SpLevel; `cnagent.md` CN19, `dnagent.md` DN11.
- kernel: each level tears down one more layer; lowering rebuilds.
- row: R33.
- check: the lab's rungs (read-only, no clone, no store, no mirrors, no leg attach, no DN export, disabled):
  at each, the node's bdevs and subsystems are exactly the expected set; climbing back yields the earlier
  sets, the data digest holds and the store loads clean.
- lab: `flows_m5.teardown_ladder` (`lab.teardown_ladder`) (b): each rung down to `disable` and back
  exact on every node (`flows_m5.ladder_expect`), the journals verify, no dirty load, every mirror start
  clean; (a) `no_thinpool` under the host check is a pause (the host waits: difference (16)).
  At four slices: a concat, a store and an lvol per slice at each rung, and a
  stripe per volume until `no_thinpool` deletes it.
  `flows_m11.single_path` (`lab.single_path`) (b): the lane's kernel host on one path to the
  primary; a write in flight at `no_thinpool` is still in flight 8 s later and completes without an error
  once the level is back at `readwrite`. The host's wait where `main`'s host gets an IO error is the
  accepted difference (16) (decision row 88).

**P-55 Teardown finishes under IO, dead paths and a held device.**
- main: `cnit` teardown (sides already gone, paths long dead, IO in flight where no write succeeds after the
  sides go and the parks complete, a partitioned DN, a leg device held open from outside: reported, retried,
  cleared); `dnit` teardown; `arch` Teardown by sweep.
- kernel: park before every layer; the sweep retries what cannot go.
- row: R33, R36.
- check: delete a pool with host writes in flight: the gate's suspend ends with its fail action, no write
  succeeds after the legs go, no bdev is left. With a DN partitioned: the CN side finishes; the DN's sides
  go when it returns. With a leg bdev claimed by a hand-made passthru: the lab reports it and retries; once
  released it goes.
- lab: `flows_m5.teardown_ladder` (`lab.teardown_ladder`) (c): `readwrite` straight to `no_side` under
  the host check (no host IO fails, the sides flat after the last detach); a DN stopped while the mirrors
  stop (only its legs' fences fail; its legs come back out with a saved map and are re-added); a passthru
  made by hand over a leg bdev refuses the mirror's start naming the leg until it goes, and goes with the
  leg's detach. A pool delete with host writes in flight: every case's end (`flows.finish`) after its loads
  stopped.

## 8. Failover

**P-56 Planned handover: a pause.**
- main: `arch` Failover (old primary: ANA inaccessible first, ns-devs onto dm-error, arrays stopped; new:
  assemble, build, optimized); `e2e` copy (a primary disabled mid-clone, the stamped writer loses no write).
- kernel: demotion, fence round, promotion through ANA and dm reloads.
- row: R28.
- check: the planned handover of FEATURE_MAP.md R28 under a journaled load and a multipath host on both
  cntlrs: no IO error in the host log, the longest write recorded; journal clean; the old store unloads
  clean and the mirrors stop orderly (saved maps), the new primary loads clean with no resync.
- lab: `flows_m5.planned_handover` (`lab.planned_handover`): three handovers under the host check (no
  kernel host IO error, journals clean twice), the release's exact calls (unload and stops answered
  `true`), clean starts (`resync.active` false, `clean_start` true) and a clean load on the new primary,
  no lease wait (decision row 139: the agent's `lease_skipped`, the listener optimized no earlier
  than the last fence confirmation; FEATURE_MAP.md R28; what a clean start does not prove:
  [open_questions.md](../../open_questions.md) A1), the pause recorded. Without the wait the pause is
  the release and the bring-up. A handover whose starts are not all clean waits one lease and the
  margin (7 s) after the last fence confirmation, which by arithmetic stays below the SPDK host's ANA
  transition timeout (10 s, FEATURE_MAP.md section 6), past which the host process would fail IO.

**P-57 Takeover from a dead primary: no acknowledged write lost.**
- main: `e2e` react, loss of the primary's machine (the stamped writer loses no write; writes wait on the
  head and go on through the new primary); `e2e` many (packet cut).
- kernel: md's start rules and dm-thin's commit; the host's multipath queue.
- row: R28.
- check: kill -9 CN A's `dnv_tgt` under a journaled load and a fio stamp writer; the lab promotes B with a
  new term, fences, starts the mirrors unclean, loads the store dirty, waits one lease and the margin,
  opens the gates: no host write fails, every acknowledged write reads back, takeover time recorded.
- lab: `flows_m5.takeover` (`lab.takeover`) (a), (b), (c): kill -9 under both journaled loads, no host
  IO fails, journals clean after the takeover and after the resync, the takeover time recorded. No fio
  stamp: the kernel host's journaled load plays it.
  At four slices: the same, every promotion building the four stores, then the
  stripes, then attaching the gates (`failover.build_order_problems`).

**P-58 A completed write to a new cluster survives the primary's death (anti).**
- main: `e2e` react, second reset (4 KiB writes to new blocks each followed by fsync: the writes whose fsync
  completed read back; a write whose fsync was in flight is logged, lost in 14 of 17 runs); `scope` 5.1 "A
  host's fsync completes after the primary died with its writes".
- kernel: dm-thin commits a new mapping on a flush or about once a second.
- row: R28 (the consistency campaign repeats it). Difference (1).
- check: several jobs of 4 KiB O_DIRECT writes one cluster apart to never-written clusters; kill -9 the
  primary while they run: every write the host saw complete reads back from the new primary (assert; `main`
  only logs), each block told by its header from the zeros of an unwritten cluster.
- lab: `flows_m5.takeover` (`lab.takeover`) (a): the fresh-cluster writer (`hostcheck.FreshWriter`, four
  jobs, paced) killed half way: every acknowledged write reads back, every other block of its clusters
  reads zeros (asserted).
  At four slices: the same writer, its clusters spread over the four slices by
  the stripe.
  The campaign repeats it ([FEATURE_MAP.md](FEATURE_MAP.md) 6.43): `campaign.primary_kill` kills
  the primary while the allocation writer (`legflows.AllocWriter`: one block into each next new cluster)
  and the steady load run; after the takeover every write the writer saw acknowledged reads back, a
  failed one reads its block or zeros only where the scenario allows failed IO (the SPDK host's ANA
  transition timeout), and a write after the recovery must succeed. `all_kill` does the same across a
  kill of every process (its failed writes allowed: every path goes); `snapshot_kill`, `merge_kill`,
  `growth_kill` and `md_error` hold the same writer to the same check.

**P-59 An old primary still serving at the fence.**
- main: `e2e` cutoff, last stage (a plain path to the old primary, one synced write in flight: fio stops on
  a write error within the hold and the fence round; every write before the failed one verifies; the failed
  block reads zeros or its own bytes; nothing after it landed).
- kernel: DN fence; md fails the write on fenced legs; DNR errors from nvmet.
- row: R28.
- check: host 1 on the old primary only, fio with one synchronous write in flight and saved verify state;
  stop the lab on A (A's `dnv_tgt` keeps serving), promote B, fence: fio stops on an error within the lease
  plus the fence time; every block before the failed offset verifies; the failed block is zeros or its own
  bytes; the range after it reads zeros. Record the NVMe status the host got (expected: ANA Inaccessible from
  the gate after the lease is lost, a path error; `main` gives a target error).
- lab: `flows_m5.deposed_primary` (`lab.deposed_primary`) (e): a single-path controller of the host
  process on the old primary (a volume of its own): its write neither completes nor fails while the old
  primary is deposed (ANA Inaccessible round trips counted), and completes once a path to the new primary
  is added; `main`'s host fails the write here. The limit of that part: the old primary's listener
  stays optimized through the silence window and goes inaccessible at its teardown, 2 s before the new
  path is added; the host process fails IO once every path has been inaccessible for its ANA
  transition timeout (10 s, FEATURE_MAP section 6), so a later new path would see the write fail.
  A Linux host on a single path (it waits on ANA Inaccessible): `flows_m11.single_path`
  (`lab.single_path`) (a): the lane's kernel host on
  one path to the primary; the primary cut from the lab and the standby promoted; a write in flight
  through that path waits through the deposed teardown, is still in flight 8 s later, and completes
  without an error once the host has a path to the new primary; the journal verifies. The host's
  wait is the accepted difference (17) (decision row 88): the check's "fio stops on an error" is
  `main`'s behaviour and is not the SPDK stack's.

**P-60 A primary cut off from the control plane fails over as a pause.**
- main: `e2e` cutoff (the stopped agent's kernel objects keep serving; the old primary leaves the discovery
  records; nvme-stas drops the path before the fence; not one write fails).
- kernel: the cdc and nvme-stas drop the old path; IO queues for the new primary.
- row: R28.
- check: stop the lab on A while A serves; a multipath host connected to A and B writes in a loop; fail over
  to B: not one write fails, the writes resume once B is optimized. There is no cdc in the prototype: here the
  gate's ANA Inaccessible path status after the lease loss is what moves the host's IO (record when the
  first write landed via B).
- lab: `flows_m5.deposed_primary` (`lab.deposed_primary`) (a), (c): the primary cut from the lab while
  it serves (and hung by SIGSTOP in (c)): not one write of either host fails; when the first write landed
  through the new primary is recorded from the path samples.

**P-61 A deposed primary writes nothing to a leg.**
- main: `cnagent.md` CN34 (fence watch: a primary that reads its own fence moves its namespaces
  inaccessible); `arch` Failover.
- kernel: the agent reads its leg paths' ANA state.
- row: R28.
- check: partition A from the lab only; fence A's legs for B: within one lease (4 s)
  A's mirrors lose the lease and freeze; A's gates fail IO with ANA Inaccessible; DN-side iostat shows no
  write from A's host after the confirmation; when the lab on A returns it freezes, unloads with abandon
  and deletes the mirrors, and the DNs see no write from A during it.
- lab: `flows_m5.deposed_primary` (`lab.deposed_primary`) (a), (b): frozen within one lease and the leg
  deadline of the last confirmation, the gate's lease lost; DN-side counters flat from each confirmation;
  deposed while every leg still admits it, the counters and leg bytes flat from the freeze to its last
  detach; its teardown's exact calls (freeze, abandoned unload, mirror deletes, no stop).
  At four slices: the deposed teardown deletes its stripes after the gates'
  release (its exact RPCs), and the silence is read on every slice's legs.

**P-62 A re-promoted primary never serves a stale stack (anti).**
- main: `cnagent.md` CN35 (term); `scope` 5.1 "An old primary can keep a thin pool from before a failover in
  a few rare cases" (a lost term file keeps the old pool).
- kernel: the cntlr's term in the local store; teardown of an earlier term's stack.
- row: R28.
- check: A (t1) -> B (t2, new writes) -> A (t3): A's lab removes whatever t1 left before it builds, and the
  host reads B's writes through A. Repeat with A's node file deleted and A's t1 stack still present: the lab
  must not serve the old stack (it tears it down, or refuses to build until it is gone).
- lab: `flows_m5.deposed_primary` (`lab.deposed_primary`) (d): a stale stack of an earlier term, then
  one with the node's files lost ("no term file"), torn down by the deposed teardown before any call of
  the new term; the host reads the newer writes through the re-promoted node.
  At four slices: the stale stack's stripe deletes come before the first attach too.

**P-63 A promotion that outruns the fence.**
- main: `cnit` redund, late flip (the promotion before the sides flip assembles nothing, the namespace stays
  inaccessible and the host's IO waits; once the sides flip, the re-send assembles, moves optimized, and the
  newer leg wins, the stale member kicked).
- kernel: md refuses members that are not available; namespace kept inaccessible.
- row: R28.
- check: hold one DN's fence confirmation; the new primary attaches nothing over that DN, its gates have no
  base and its namespaces stay inaccessible; host writes wait and none fail. Release: the stack builds, ANA
  optimized, the data is the newest copy (mirror key), the stale leg resynced.
- lab: `flows_m5.takeover` (`lab.takeover`) (c): the new primary's fence of one DN held for 15 s: its
  legs are not attached, every mirror start is refused (healthy legs missing; never forced), no concat or
  store, the gate without base, the listener inaccessible, the hosts wait; released, the stack comes up.

**P-64 One CN holding many primaries.**
- main: `e2e` many (dropping every packet of the CN with the most primaries: every such pool fails over
  exactly once, no other pool at all, no write fails; the same with its agent stopped).
- kernel: per-pool stacks in one kernel.
- row: R28. Difference (12).
- check: N one-slice pools, primaries spread on A and B; drop all of A's packets: each pool whose primary was
  A fails over once, no other pool moves, multipath hosts see no failed write; only A's pools' lease groups
  freeze (one lease group per pool). A restart of the lab alone moves nothing; a restart of A's `dnv_tgt`
  fails over every pool on A (difference (12); record the time).
- lab: `flows_m5.takeover` (`lab.takeover`) (d), in every run (the case's world gives every process a
  loopback address of its own): three pools, primaries on both CNs; every packet of one CN dropped (its
  listener, address and port, its address to each DN's port): the two pools it served fail over once
  each to the other CN (each its own term and lease group, each promotion checked on its own: the lease
  wait and the attaches after the fence), each within the takeover's pause guard (30 s) at both hosts,
  the pool the other CN served pauses under 1 s at both hosts with its mirrors running, its lease held
  and no leg out, no host IO fails (kernel host and host process, each pool under a host check of its
  own); the drops restored, the cut CN freezes only those two lease groups and tears their stacks down.
  The CN that takes several pools over fences and builds them all, one pool after the other, before
  the lease waits, each pool waiting one lease and the margin from its own confirmations
  ([open_questions.md](../../open_questions.md) A7). The host process's paths to the cut CN are reset
  by the worker at its keep-alive timeout (SPDK's initiator acts on no missed keep-alive: FEATURE_MAP
  section 6). Not checked here: the
  same with the lab stopped, and a restart of the CN's `dnv_tgt` (`lab.converge_sweep` and
  `lab.takeover` (a) cover each alone, not with several pools).
  At four slices: three pools of four slices each (72 leg controllers on the
  surviving CN).

**P-65 The data plane runs without the control plane.**
- main: `e2e` cutoff (etcd stopped: not one write fails, the cdc serves its last records); `arch` Running
  without the control plane.
- kernel: no dnv process in the IO path.
- row: no row (nearest R36).
- check: stop every lab process for several minutes under a host writer: no write fails; restart the lab:
  its first converge on each node changes nothing (P-66).
- lab: `flows.converge_sweep` (`lab.converge_sweep`): every lab agent idle and every bitmap responder
  stopped for `--stop-s` (180 s) under journaled loads through the kernel host and the host process: no RPC
  reaches a CN or DN, no IO fails; new agents over the same node files then converge with reads only.

**P-66 A restart of the agent changes nothing; a stale request is refused.**
- main: `e2e` react, planned restart (no failover, no replacement, data unchanged); `cnit` restart and `dnit`
  restart (reloaded state equals the snapshot; equal re-sends issue no mutating command; a lower revision is
  refused as stale).
- kernel: the local store; idempotent converge.
- row: R36 (the term part: R28).
- check: restart the lab on every node while a host reads: the RPC log of the first converge holds only read
  methods (`bdev_get_bdevs`, `*_get*`, `nvmf_get_subsystems`); a desired state with a term below the node
  file's is refused and changes nothing.
- lab: `flows.converge_idempotent` (`lab.converge_idempotent`): under host loads, a second converge, one
  with new revisions and nothing changed, and one by new agents over the same files (the lab's restart) send
  only read methods on every node (each agent client refuses any other); a lower revision (DN and CN) and a
  lower term (CN) are refused and leave the node's files as they were.

**P-67 A store that needs a check before load.**
- main: `cnit` thinrepair (a commit over a broken array leaves needs_check; the primary runs `thin_check`
  before it loads; damaged metadata is refused, the pool not loaded), groupcut (needs_check after a long cut;
  the failover loads it after the check).
- kernel: `thin_check` before a needs-check pool is loaded.
- row: R30.
- check: kill -9 the primary under an allocation storm: the takeover's dirty load passes and `bsinspect.py` is
  clean. Then, on an unloaded store, damage one metadata page by hand on the legs: the strict dirty load
  refuses it and nothing is served; a load with `force_recover` runs the same strict scan and refuses it
  too.
- lab: `flows_m5.takeover` (`lab.takeover`) (a): between the kill and the promotion the metadata
  mirror's resync source is imaged and `bsinspect.py` checks it (`super` signature and CRC with `clean`
  0, `md0`, `chain` of the volume); the new primary's load is the only dirty one and answers
  `lvols_found` = `lvols_opened`.
  At four slices: every slice's metadata image before the promotion, and one
  dirty load per slice.
  The first part is also the campaign's ([FEATURE_MAP.md](FEATURE_MAP.md) 6.43): every scenario with a
  takeover ends in a dirty load the takeover judges, and the oracle runs `bsinspect.py` on every slice's
  store metadata afterwards (`campaign.primary_kill`: a kill under an allocation storm).
  The damaged page refused: **not run**; no lab case and no campaign scenario (decision row 128)
  damages a metadata page ([open_questions.md](../../open_questions.md) C6).

## 9. Snapshots

**P-68 A snapshot holds the origin at one moment, and the two diverge.**
- main: `ops` Snapshots (one pause of the origin's IO); `cnit` thinbm (the snapshot's message inside the
  origin's quiesce, it holds the origin's blocks and no later write), the stages snapio and isolation that
  `ops` names.
- kernel: `create_snap` per slice, the origin's thin volume suspended across each message.
- row: R22.
- check: under a journaled load: gate suspend with a deadline, per slice `bdev_lvol_snapshot` then
  `bdev_lvol_clone`, resume. The snapshot volume holds exactly the writes acknowledged before the suspend;
  later writes to the origin do not reach it; writes to the snapshot volume do not reach the origin; the
  host's pause stays below the deadline.
- lab: `flows_m7.snapshot` (`lab.snapshot`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.31): under the SPDK host's and
  the kernel host's journaled loads, the journals cut at the barrier (their size when the agent's
  suspend answered); `dnvtest_verify` of the snapshot volume's lvol and of its hidden snapshot against
  each cut, again after 20 s of copy-on-write on the origin; the origin and the snapshot volume clones of
  one hidden snapshot; the gate's suspend counter + 1; the order suspend, snapshot, get, resume, clone;
  both hosts' longest pause below the 10 s deadline, the kernel log clean; a quiescent snapshot
  byte-identical to the origin as read right before its take (decoded runs, raw bytes: after the take
  the origin, the snapshot volume and the hidden snapshot all read through the hidden snapshot, so the
  read before it is the reference), the origin's clusters moved to the hidden snapshot (F4 of both
  clones the origin's before), no cluster taken, 2 to 4 metadata pages; the legs equal.
  `flows_m7.snapshot_diverge` (`lab.snapshot_diverge`, 6.32): a snapshot taken under the origin's load,
  exported as a second namespace; single-block writes in clusters both still share with the
  hidden snapshot (each copies its cluster on each volume, asserted by `num_allocated_clusters`), then
  loads on both; each verifies against its own journal (a seed of the other is "unexpected"), also after
  a handover and a takeover back; every load's longest pause below the deadline; F3 used = metadata +
  every lvol's clusters; a whole-cluster discard of a cluster the origin holds frees nothing ((14),
  FEATURE_MAP section 4);
  the cluster owners after a clean unload; then the snapshot volume deleted under a load on the origin
  (the hidden snapshot merged into the origin under its live gate): the load clean, its longest pause
  below the deadline, the origin clean against its journal.
  At four slices: one gate suspend across the four slices, a snapshot and a clone
  per slice; the snapshot volume, a stripe over its clones, verified against the cuts through the stripe;
  the hidden snapshots read raw, decoded in volume order and held to what the stripe reads; the quiescent
  take compares that image too.

**P-69 A torn snapshot is found and deleted.**
- main: `cnit` torn (a snapshot made in one slice, then the primary stops: the next converge makes the other
  slice and reports it torn; the mark survives a restart in the local store); `scope` 5.1 "A torn snapshot can
  read as whole".
- kernel: per-slice messages; a torn mark file.
- row: R22 (decision row 26: deleted, not kept).
- check: kill -9 the primary between slice 0's and slice 1's snapshot; at takeover the lab finds the snapshot
  in some slices only, records it torn in its node file before acting, and deletes it in every slice; the
  origin is intact.
- lab: `flows_m7.snapshot_torn` (`lab.snapshot_torn`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.33; at one
  slice, and the kill between slices at four, below) under the SPDK host's journaled load kills the primary
  after the suspend (no false torn), between snapshot and clone (the torn file says "torn" before the
  first delete, the hidden snapshot is merged into the origin, `torn` 1, taken again; the dead primary's
  file says "taking" with its slice), after the clones (the clone deleted first) and after the made note
  (the same agent adopts it; another primary takes it again), and stops an agent inside its window with
  its process alive (the new agent deletes and leaves the take pending, the gate resumes, the next pass
  takes under a barrier of its own). After each the origin verifies against its journal and the new
  snapshot against the cut at the kill; each takeover's take had no barrier (its gates not yet
  attached), and the load's longest pause across it is within the takeover's pause guard. A departure
  from `main` (decision row 26): a torn snapshot is never finished nor kept, so it cannot
  read as whole.
  At four slices: the kill between snapshot and clone comes between slice 1 and
  slice 2 (the take cut between slices: both hidden snapshots made go, the torn file names both slices).

**P-70 Snapshot and origin can be deleted in either order.**
- main: `ops` Snapshots (the origin may be deleted once its snapshots are created; the snapshots stay).
- kernel: dm-thin snapshots are independent thin devices.
- row: R22.
- check: delete origin first, then the snapshot, and the reverse: the hidden snapshot goes once one clone is
  left; the store's used clusters return to baseline.
- lab: `flows_m7.snapshot_delete_order` (`lab.snapshot_delete_order`, [FEATURE_MAP.md](FEATURE_MAP.md)
  6.34): origin first and snapshot first (the hidden snapshot deleted in the converge of the delete, after the
  volume's lvol; the survivor no longer a clone and clean against its journal; the store back to its
  baseline), a tree (two snapshots of the origin, one of a snapshot) deleted in two seeded random orders
  (after each delete no hidden snapshot with at most one clone, every survivor clean, F3 = metadata +
  every lvol's clusters), the record's refusal of an origin with a snapshot not created (also a unit
  test), and the cluster owners on the metadata image after a clean unload (no cluster mapped twice, the
  used-cluster mask the union of the maps and the metadata).
  At four slices: the same, the volumes written and verified on the CN through
  their stripes, every slice's clone and then every slice's hidden snapshot deleted in the delete's
  converge, every slice's store back to its baseline, the cluster owners per slice.

**P-71 No snapshot of a volume still being filled.**
- main: `ops` Snapshots (refused while the origin is a clone's destination that has not left).
- kernel: the gateway's guard.
- row: R22.
- check: the lab takes no snapshot of a volume whose esnap clone is not detached.
- lab: the snapshot is deferred, not refused (decision row 72): the record accepts it, and the
  agent takes it only after the detach (its blockers: the record's clone that is not detached, and an
  origin lvol that is an esnap clone or whose chain ends in an external snapshot,
  `driver_specific.lvol.esnap_clone` and F4's `external_snapshot`), with unit tests
  (`test_snapshots.py`). `flows_m10.clone_snapshot` (`lab.clone_snapshot`,
  [FEATURE_MAP.md](FEATURE_MAP.md) 6.40): a snapshot of a clone that hydrates gets a pending row naming
  P-71 and no slice taken; after the detach it is taken, and it reads the source's pattern.

## 10. Transfer, clone, cross-pool move

**P-72 Transfer: the origin is parked and exported under its own identity.**
- main: `e2e` copy (an auto-suspended transfer parks the origin; its identity, from cluster, pool and transfer
  ids, is not the origin's; host 1 reads the origin through it); `cnit` clone_xfer (admits only the
  destination CN, refuses the host its list does not name).
- kernel: dm-linear `CnXferFinalName` over the origin's raid0, subsystem `XferNqn`.
- row: R24.
- check: park the origin's gate; a second subsystem `XferNqn` exports the origin's stripe through a gate in
  fail-writes mode; its namespace uuid/nguid = `XferNsIdentity`, not the origin's; a host not listed is
  refused; the listed host reads the origin's digest; a write through it fails.
- lab: `flows_m10.transfer` (`lab.transfer`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.36): a served origin
  `v1` (P-41's refusal, then its namespace parked) and a volume `v2` without a namespace, each
  transferred; the transfer of `v1` has neither the origin's NQN nor its identity; on every source cntlr
  the subsystem `XferNqn` (serial the transfer's id) with one namespace, `XferNsIdentity`, on a gate in
  fail-writes mode, read-only on the primary's base and with no base on the standby; a host the list does
  not name (the host process's own NQN) refused at connect; the listed host NQN (the destination's first
  cntlr's, through a test controller of the host process) reads every pattern block, and a write through
  it fails; the same after a planned handover of the source pool (the "failover" of this check is a
  handover, not a kill).

**P-73 Clone: served at once, filled in the background, skipping what the source never wrote.**
- main: `e2e` copy (bitmaps per source slice appended as chunks; the destination reads the stamp, and zeros
  where the source never wrote); `cnit` clone_xfer (the skip half counted in the first sample; after the
  finalize the never-written half stays unmapped and zero).
- kernel: dm-clone with metadata on the clone meta group; discards of skippable regions.
- row: R23.
- check: the destination namespace serves through its gate over the esnap clones at once; the lab hydrates
  only the clusters F4 marks; after detach the destination reads the source's digest plus the host's writes
  made during the clone; clusters the source never wrote are unallocated (F4) and read zeros.
- lab: `flows_m10.clone` (`lab.clone`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.37; also at four slices,
  through member views): served at once (every slice's lvol an esnap clone holding no cluster, every
  pattern block the source's); the agent hydrates only the record's has-data clusters, which the worker
  took from F4; after the detach every has-data cluster is allocated and nothing else but the host's
  writes and its load's region, the pattern is the source's plus the host's writes, and seven of the
  clusters the source never wrote read zeros (whole), none of them allocated
  (`bdev_lvol_get_allocated_clusters`, no external snapshot left); the destination's legs compared raw.

**P-74 The clone's copy survives a failover of its primary.**
- main: `e2e` Purpose "A clone's copy survives a failover of its primary" (goes on from at least the count read
  before, copies at most what that count left, ends equal); `cnit` clone_xfer (agent restart keeps the held
  count; a CN wiped mid-copy rebuilds and no region is copied twice); `arch` Clone metadata durability.
- kernel: dm-clone loads its metadata from the group on DNs.
- row: R23.
- check: kill -9 the destination's primary at about a quarter hydrated; the takeover re-attaches the source,
  re-creates the member views with the same UUIDs, and hydration resumes from the lvols' allocated map:
  clusters allocated after the takeover <= clusters left at the kill + one batch; the final digest equals
  the source's.
- lab: `flows_m10.clone_takeover` (`lab.clone_takeover`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.38; also
  at four slices; 1 cluster per call, 0.3 s pause): kill -9 of the destination's primary once a quarter
  (2) of the 11 has-data clusters outside the load's region is hydrated, the hydration running up to the
  kill and at least 2 clusters left; the new primary attaches the source and, at four slices, makes the
  views with the same UUIDs before its stores load: every lvol an esnap clone, not degraded. The resume
  from the map is read from the new primary's own `bdev_lvol_hydrate` calls (its RPC log): none covers a
  cluster that was mapped at the kill, and there is at least one; the final pattern the source's; the
  host's journaled load, stopped right before the kill, verified after the detach; the destination's legs
  compared raw.

**P-75 The source goes away mid-clone and comes back.**
- main: `cnit` clone_xfer (the source loses its namespace: the copy holds, the rows read missing with the
  source-fault reason; given back, the dm-clone is reloaded in place and the copy goes on; a hydrated clone
  serves on with no source).
- kernel: dm-clone reload onto the new device number.
- row: R23.
- check: remove the source namespace mid-hydration: hydrated clusters read fine, hydration stops, reads of
  unhydrated clusters are recorded (error or wait); give it back: the lab re-attaches and hydration resumes;
  the final digest is equal. After detach, the source can vanish with no effect.
- lab: `flows_m10.clone_source` (`lab.clone_source`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.39) (a): the
  transfer's listener removed on the source's primary for 4 s while the clone hydrates (1 cluster per
  call): the hydrator's calls fail and it waits, at most one cluster is copied during the cut, four reads
  of clusters not copied are held, none answered; the listener back, the destination's converge resumes
  them, all good, and the hydration goes on. (c) The source's path silent (every packet dropped,
  decision row 73): a cluster hydrated already reads at once, the agent resets its connections
  to the source 10 s after the drops and not before, two reads of clusters not copied stay unanswered, and
  complete, good, once the drops end; the hydration goes on. After the detach the source can go:
  `lab.clone` removes the transfer and the clone still reads.

**P-76 A failover of the source pool mid-clone.**
- main: `e2e` copy (the clone given both of the source's cntlr addresses goes on through the source's new
  primary).
- kernel: the clone's multipath connection to the transfer on every source cntlr.
- row: R25.
- check: attach the source with a path to each source cntlr's `XferNqn`; fail the source pool over; hydration
  goes on through the new source primary and the digest ends equal.
- lab: `lab.clone_source` (b) ([FEATURE_MAP.md](FEATURE_MAP.md) 6.39): the destination's source
  controller has a path to each source cntlr's `XferNqn`; with at least two clusters left and the hydrator
  calling every 1.5 s, a planned handover of the source pool; clusters still left when it ends, and one
  hydrated after it through the new source primary; the detach and an equal pattern. A failover by a kill
  of the source's primary is not run ([open_questions.md](../../open_questions.md) B16).

**P-77 Cross-pool live migration: hosts move with no change on their side.**
- main: `arch` Transfer + clone = cross-SP live migration (same NQN, nsid, uuid, nguid; disjoint cntlid
  slots); `cnit` clone_xfer (between pools on different nodes exporting one NQN and identity).
- kernel: two pools' exports aggregated by the host's multipath.
- row: R25.
- check: the destination pool's subsystem has the source's NQN and the same nsid, uuid and nguid, and
  cntlid slots disjoint from the source's; the host shows one head with paths into both pools; after the
  origin is parked, the host's IO goes to the destination with no host action; an abort before any host
  write through the destination is lossless.
- lab: `flows_m10.live_migration` (`lab.live_migration`, [FEATURE_MAP.md](FEATURE_MAP.md) 6.41): the
  destination pool's subsystem under the source's NQN and serial, its namespace with the same nsid, uuid
  and nguid, its cntlr in slot 1 (the source's in slot 0); the kernel host's one head with a path into
  each pool (waited for), the cntlids in disjoint ranges; after the source's park and the destination's
  unpark the host's journaled load does IO through the destination with no host action and verifies clean.
  The abort before any host write through the destination is not run
  ([open_questions.md](../../open_questions.md) C7).

**P-78 A discard during the copy never undoes a later write (anti).**
- main: `scope` 5.3 "A host's discard during a clone's copy can undo a later write" (a known defect).
- kernel: dm-clone marks a discarded region copied while a copy may be in flight.
- row: R23 (the fork's unit test covers the race; the lane repeats it).
- check: during hydration, loop: unmap a cluster, then write it, while a hydrate batch covering it runs; the
  host always reads its write, never the source's bytes.
- lab: `lab.clone` ([FEATURE_MAP.md](FEATURE_MAP.md) 6.37): with the hydration held, clusters 21 and
  34 (source data, not copied) discarded whole and then written by the host; then, with the hydration
  running at 1 cluster per call, race rounds for up to 10 s: clusters 1, 2, 5, 8 and 60 each discarded
  whole, written and read back, the read always the write, at least two rounds and hydrate calls made
  during them. After the detach the host reads every write, never the source's bytes; a discard alone of
  another such cluster reads the source's bytes after the copy (the difference (18)). Whether a hydrate
  call covered a raced cluster at the very moment of its discard is not shown; that race is the fork's
  unit test `blob_esnap_hydrate_races_write` (fork change 41), which catches the mutant `hydrate_race`
  (`scripts/mutant-hydrate-race.sh`).

## 11. Status, converge, sweep

**P-79 A status read per module says whether the pool is sound.**
- main: `e2e` ending (every thin pool writable, no needs_check, with room; every array clean and whole);
  `cnit` smoke (the raw thin-pool status line the auto-grow parses).
- kernel: `dmsetup status`, md sysfs.
- row: R35.
- check: one "pool sound" predicate from status RPCs, run at the end of every lab test: every mirror has all
  legs healthy and no copy or resync running; the store is writable with free clusters and metadata pages
  reported; every gate passes with no queue; the concat lists every member.
- lab: `status.pool_sound` at the end of every case (`flows.finish`); `flows.status` (`lab.status`) breaks
  one item at a time and checks that the predicate names it (over several slices also a volume's stripe
  deleted under its suspended gate).

**P-80 The sweep removes only what it can attribute.**
- main: `cnit` smoke (hand-made subsystems: a foreign one untouched; dnv-looking leftovers removed once past
  the grace; one that decodes to nothing never removed by reading it); `dnit` smoke (age gate); `arch` dm-device
  kinds, Teardown by sweep.
- kernel: `ParseDmName` and `ParseNqn` are strict; age by configfs time.
- row: R36.
- check: create by hand a bdev and a subsystem with non-dnv names, a dnv-named gate and subsystem that no
  desired state names, and a dnv-prefixed name that does not decode: the converge leaves the foreign and the
  undecodable ones; it removes the dnv orphans only once they are older than the grace (SPDK keeps no
  creation time: the lab records first-seen times in its node file).
- lab: the DN's part in `flows.dn_role` (`lab.dn_role`): a leg subsystem and a side lvol made by hand that no
  side file names stay while younger than the grace and go after it; a foreign subsystem, another cluster's leg
  subsystem, a dnv-prefixed NQN that does not decode and a foreign lvol in the DN's store are left. The CN's
  part: `flows.converge_sweep` (`lab.converge_sweep`): on the primary, a gate, a thin lvol and a host-facing
  subsystem of model `dnv` made by hand stay while younger than the grace and go after it; a malloc bdev, a
  subsystem of another model, one of model `dnv` whose serial is no id, another cluster's gate, a gate whose
  dnv name does not decode and a foreign lvol in the store are left.

**P-81 A half-done step is resumed.**
- main: `cnit` smoke (a raid0 suspended by hand is named and resumed by the re-sent request); `dnit` sides (a
  dm-linear suspended by hand with a table waiting comes back resumed on its dm-error).
- kernel: suspended dm devices found and resumed by the converge.
- row: R36.
- check: leave a gate suspended by hand with a long deadline, and a mirror stopped: the next converge resumes
  the gate and starts the mirror, and the host's IO resumes.
- lab: `flows.converge_sweep` (`lab.converge_sweep`), under host loads: a gate suspended by hand (20 s, then
  fail) resumed by the next converge; a slice left half torn down (gate suspended, store unloaded, concat
  deleted, mirror stopped) rebuilt and its gate resumed; a mirror stopped under its live concat re-stacked in
  place while the gate held the failed IO; no host IO failed. The DN's part: two leg exports left half made
  finished with exactly the calls they lacked.

## 12. Not ported on purpose

Recorded as differences of FEATURE_MAP.md section 4, no lab test: the health block (7); the volatile
write cache and flush commits (1); 512-byte disks (3); metadata auto-grow (4); DN-side dm-clone and
two-sided legs (5); retired legs, bad-block ranges, restore from a retired leg, take-back (6); standbys
with connected legs (9); side zeroing (10); `dmsetup` and md status strings (11); upgrades with IO kept
(12, `e2e` upgrade); two-leg-only groups (13); queueing on a full pool (2). Control plane only: the
cdc and nvme-stas, reaction thresholds, repair stages and `operator_in_charge`, md check scheduling,
etcd backup and restore, the reboot case's start hold, md's copy speed and write-mostly flag.

## 13. Names: `main`'s formats, and what the lab can reuse

### 13.1 `main`'s rules (exact)

Sources: `common/constants.go` (`constants`), `common/name_fmt.go` (`name_fmt`), `model/keys.go`,
`model/ops.go`, `common/repname.go`, `arch` Naming (1165-1390), cntlid slots (8170).

- **Prefixes and formats** (`constants`:317-328, 373-376): `DnvPrefix` = `DmPrefix` = `dnv`; `NqnPrefix` =
  `nqn.2024-01.io.dnv`; `NvmeModel` = `dnv`; `IdKeyFmt` = `%016x` (every id, lower-case, 16 digits);
  `BmIdxFmt` = `%02x`. dm name fields are joined by `-`, NQN fields by `:`.
- **cluster id** (`model/keys.go`:120-128): fnv64a over the cluster name's bytes followed by
  `creation_epoch` as a big-endian uint64. Every dm name and NQN carries it; recreating a cluster under the
  same name gives new names.
- **Ids.** DN, CN and pool ids from per-cluster counters starting at 1, never reused (`arch`:1477-1527). Every
  per-pool object (cntlr, slice, group, leg, side, subsystem `ss_id`, namespace `ns_id`, volume `td_id`,
  clone, transfer, migration, repair) takes its id from the pool's one counter `SpConf.next_id`, starting at
  `SpFirstId` = 1 (`model/ops.go`:141), in creation order; a repair with a fresh leg takes 3 ids in order:
  rep, leg, side. Thin `dev_id` from `next_dev_id` starting at 1, at most 2^24-1. Positions are separate from
  ids: `slice_idx` (0..slice_cnt-1, the stripe order), `leg_idx`, a group's index in its list, `ns_idx`
  (the NVMe NSID).
- **User names** (`constants`:6-7): `cluster_name`, `sp_name`, `td_name`, `clone_name`, `xfer_name`,
  `migr_name`, `rep_name`: at most 64 bytes matching `^[a-zA-Z0-9\-_/.:]+$`. The worker's repair is
  `__internal__{sp:%016x}_{grp:%016x}_{unix_seconds:%016x}` (`common/repname.go`:15, 25).
- **dm kinds** (`name_fmt`:18-36): DN `d0` error, `d1` per-CN linear, `d2` migr-src, `d3` migr-final
  (dm-clone), `d4` side, `d5` migr-meta; CN `c0` pool-meta, `c1` pool-data, `c2` pool-final (thin-pool), `c3`
  thin-dev, `c4` raid0, `c5` error, `c6` ns-dev, `c7` clone-final, `c8` xfer-final, `c9` leg wrapper, `ca`
  one-leg group device. Every name has the pool id first after the kind.

| function | format (`name_fmt` line) |
|---|---|
| `DnErrorName` | `dnv-{cluster}-{dn}-d0-{sp}-{side}-{cn}` (126) |
| `DnLinearName` | `dnv-{cluster}-{dn}-d1-{sp}-{side}-{cn}` (145) |
| `DnSideName` | `dnv-{cluster}-{dn}-d4-{sp}-{side}` (166) |
| `DnMigrMetaDmName` | `dnv-{cluster}-{dn}-d5-{sp}-{migr}` (186) |
| `DnMigrSrcName` | `dnv-{cluster}-{dn}-d2-{sp}-{migr}` (203) |
| `DnMigrFinalName` | `dnv-{cluster}-{dn}-d3-{sp}-{migr}` (220) |
| `CnPoolMetaName` | `dnv-{cluster}-{cn}-c0-{sp}-{slice_id}` (354) |
| `CnPoolDataName` | `dnv-{cluster}-{cn}-c1-{sp}-{slice_id}` (371) |
| `CnPoolFinalName` | `dnv-{cluster}-{cn}-c2-{sp}-{slice_id}` (388) |
| `CnThinDevName` | `dnv-{cluster}-{cn}-c3-{sp}-{td}-{slice_id}` (405) |
| `CnRaid0Name` | `dnv-{cluster}-{cn}-c4-{sp}-{td}` (424) |
| `CnErrorName` | `dnv-{cluster}-{cn}-c5-{sp}-{td}` (441) |
| `CnNsDevName` | `dnv-{cluster}-{cn}-c6-{sp}-{ns_id}`, one per namespace (458) |
| `CnLegName` | `dnv-{cluster}-{cn}-c9-{sp}-{leg}` (482) |
| `CnGrpName` | `dnv-{cluster}-{cn}-ca-{sp}-{grp}`, one-leg groups only (503) |
| `CnCloneFinalName` | `dnv-{cluster}-{cn}-c7-{sp}-{clone}` (520) |
| `CnXferFinalName` | `dnv-{cluster}-{cn}-c8-{sp}-{xfer}` (537) |
| `CnMdDevName` | `{fnv64a("%016x%016x" cluster,cn) low 32 bits:%08x}{sp:%016x}{slice_idx|0x80 if meta:%02x}{grp_idx:%02x}`, under `/dev/md/` (248) |
| `CnMdArrayName` | `dnv-{sp:%016x}-{slice_idx|0x80 if meta:%02x}-{grp_idx:%02x}` (282) |
| `CnCloneMdDevName` / `CnCloneMdArrayName` | `{fnv(cluster,cn,sp):%08x}{grp:%016x}ffff` / `dnv-{sp}-ff-ff` (324, 344) |

| NQN (kind) | format (`name_fmt` line) |
|---|---|
| `DnHostNqn` (0) | `nqn.2024-01.io.dnv:0:{cluster}:{dn}` (568) |
| `CnHostNqn` (1) | `nqn.2024-01.io.dnv:1:{cluster}:{cn}`, per CN, used toward every side and transfer (581) |
| `SideToCnNqn` (2) | `nqn.2024-01.io.dnv:2:{cluster}:{sp}:{leg}:{cn}`, keyed by leg, no DN id (598) |
| `MigrSrcNqn` (3) | `nqn.2024-01.io.dnv:3:{cluster}:{dn}:{sp}:{migr}` (615) |
| `XferNqn` (4) | `nqn.2024-01.io.dnv:4:{cluster}:{sp}:{xfer}`, no node id (632) |
| host-facing subsystem | the user's NQN: `ValidNqnPattern` (`constants`:14), at most 223 bytes, no `..`, never starting with `nqn.2024-01.io.dnv:` |

- **Identities.** Side namespace: nsid 1 (`agent/dnagent/plan.go`:86), uuid/nguid = `DnNsIdentity`: first 16
  bytes of sha256(`dnv-ns:{cluster:%016x}:{sp:%016x}:{leg:%016x}`), nguid = 32 hex digits, uuid = the same hex
  as 8-4-4-4-12 (`name_fmt`:651); serial = leg id `%016x`; model `dnv`. Transfer namespace: nsid =
  `ori_ns_idx`, `XferNsIdentity` = sha256(`dnv-xfer-ns:{cluster}:{sp}:{xfer}`) the same way (`name_fmt`:669);
  serial = xfer id `%016x` (`agent/cnagent/xfer.go`:143). Host-facing: serial = `ss_id` `%016x`, model `dnv`
  ([D2]); namespace nsid = `ns_idx` (not 0, not 0xFFFFFFFF), uuid a random v4 and nguid random hex unless
  given (given only for a clone destination); at most 4 subsystems per pool, 4 namespaces per subsystem, 8
  hosts per subsystem (`constants`:150-152).
- **Host id** (`name_fmt`:885): every `nvme connect` passes `--hostid` = sha256(`dnv-hostid:` + host NQN),
  first 16 bytes as a uuid.
- **cntlid slots** (`constants`:291-296): slot s = [10000 + 5000 s, 10000 + 5000 s + 4999], 8 slots; the
  same formula on DNs. Distinct per cntlr of a pool; one per side; the two sides of a migrating leg differ;
  two pools joined by transfer and clone use disjoint slots.
- **ANA groups** (`constants`:546-548): 1 optimized, 2 non-optimized, 3 inaccessible, fixed per port; a role
  change rewrites the namespace's `ana_grpid`.
- **Local store** (`arch`:1361-1390): `/var/lib/dnv/{kind}-{cluster}-...` with kinds `dn`, `side`, `cn`,
  `cntlr`, `term` (`term-{cluster}-{cn}-{sp}-{cntlr}`), `torn`, `migr-bm`, `clone-bm`, `probe-*`.
- **Limits a lab pool can copy** (`constants`:95-199): 1 to 32 slices (default 2); 1 to 4 cntlrs (default 2);
  data block 64 KiB to 4 MiB (default 1 MiB); stripe at most 1 MiB and stripe x slices at most 4 MiB; at most
  255 groups per list.

### 13.2 What the lab reuses, and what it cannot

SPDK limits that decide it: an lvol store name and an lvol name are 1 to 63 characters
(`spdk-26.09/include/spdk/lvol.h:40-41`; store `blobstore/spdk/lib/lvol/lvol.c:871-873`, lvol
`blobstore/spdk/lib/lvol/lvol.c:1450-1458`); a mirror name at most 127
(`mirror/module/dnv_mirror_internal.h:76`, `DNV_MAX_NAME` with its NUL); serial at most 20 and model at most 40
(`spdk-26.09/include/spdk/nvme_spec.h:2187-2188`); cntlid at most 0xFFEF
(`spdk-26.09/lib/nvmf/nvmf_internal.h:29`, so slots 0 to 7 fit); `bdev_nvme` names a namespace bdev
`{controller name}n{nsid}`. Store and lvol names are written on disk and travel with the legs to the next
primary, so **they must not carry a CN id**; a `main` thin-device name is 91 characters.

| `main` object | SPDK object | the lab's name (`lab/dnvlab/names.py`) | reused from `main`? |
|---|---|---|---|
| leg on a CN | `bdev_nvme` controller / bdev | `dnv-{cluster}-{cn}-c9-{sp}-{leg}` / `...n1` | yes (`CnLegName`) |
| group | `dnv_mirror` (every group) | `dnv-{cluster}-{cn}-ca-{sp}-{grp}` | extended (`CnGrpName` was one-leg only) |
| slice's meta+data concat | `dnv_concat` | `dnv-{cluster}-{cn}-c1-{sp}-{slice_id}` | meaning changed (member 0 is the metadata mirror); `c0` unused |
| thin pool | lvol store (on disk) | `dnv-{cluster}-{sp}-{slice_id}` (54 chars) | new: no CN id, no kind |
| volume per slice | thin lvol in that store (on disk) | `c3-{td}` (alias `dnv-{cluster}-{sp}-{slice_id}/c3-{td}`) | kind reused, shortened |
| hidden snapshot (decision row 26) | read-only lvol snapshot (on disk) | `cb-{td of the snapshot volume}` | new kind |
| raid0 | `dnv_stripe` (absent at one slice) | `dnv-{cluster}-{cn}-c4-{sp}-{td}` | yes (`CnRaid0Name`) |
| ns-dev / dm-error | `dnv_gate` (no base = error) | `dnv-{cluster}-{cn}-c6-{sp}-{ns_id}` | yes (`CnNsDevName`); `c5` unused |
| clone source connection | `bdev_nvme` controller | `dnv-{cluster}-{cn}-c7-{sp}-{td}`, `{td}` the destination volume's id (a clone has no id of its own in the lab's record) | kind reused (`c7` was the dm-clone) |
| member view i | `dnv_stripe` view, UUID `DnvUuid("dnv-view", cluster, sp, td, i)` | `dnv-{cluster}-{cn}-cd-{sp}-{td}-{i:%016x}`: i is the destination stripe's member index, not a source slice (stripe DESIGN 15, point 17) | new kind |
| transfer device | `dnv_gate` in fail-writes | `dnv-{cluster}-{cn}-c8-{sp}-{xfer}` | yes (`CnXferFinalName`) |
| transfer device's bdev UUID | the gate's own UUID | `DnvUuid("dnv-xfer-gate", cluster, sp, xfer)`, not `XferNsIdentity`: the clone's source bdev on a destination CN carries that identity, and one process holds no two bdevs of one UUID | new |
| DN disk | AIO bdev, `fallocate` on (a userspace NVMe bdev on real drives); with the disk option `blk4k`, `dnv_blk4k` over it | `dnv-{cluster}-{dn}-dk`; the adapter `dnv-{cluster}-{dn}-da` | new kinds `dk`, `da` |
| DN disk format | DN lvol store (on disk) | `dnv-{cluster}-{dn}` | new |
| side | thick lvol (on disk) | `d4-{sp}-{side}` | kind reused, shortened |
| side export | one subsystem per leg | `nqn.2024-01.io.dnv:5:{cluster}:{sp}:{leg}` (new kind 5), nsid 1, `DnNsIdentity`, serial leg `%016x` | new kind; section 15, item 1 |
| cntlr host | `bdev_nvme` host NQN of a primary's leg controllers | `nqn.2024-01.io.dnv:6:{cluster}:{sp}:{cntlr}` (new kind 6), one per cntlr, the same in every term | new (`main`'s `CnHostNqn` is per CN); section 15, item 2 |
| host-facing subsystem, namespace, transfer | NVMe-oF target | `main`'s exactly (user NQN; `XferNqn`; serials; identities; cntlid slots) | yes |
| the transfer's namespace | NVMe-oF target | nsid 1 (`main`: `ori_ns_idx`), `XferNsIdentity`; a live migration's destination subsystem takes the source's NQN and serial and its namespace the source's nsid, uuid and nguid, its cntlrs' slots after the source's | nsid differs |
| the lab's user NQN and hosts | NVMe-oF target, the lane's hosts | `nqn.2026-12.io.dnvlab:{pool name}`; hosts `nqn.2026-12.io.dnvlab:host.kernel` (with `NvmeHostId`) and `nqn.2026-12.io.dnvlab:host.spdk` | the lab's own |
| lease group | mirror `lease_group` | `dnv-{cluster}-{sp}` | new; term = `main`'s `primary_revision` |
| node file | the lab's local store, `<case>/nodes/<node>/` | one file per object: `dn-`, `side-`, `fence-` (DN); `cn-`, `cntlr-`, `term-`, `made-`, `torn-` (CN); `seen.json` | `main`'s kinds (`side`, `cn`, `cntlr`, `term`, `torn`), plus `fence`, `made` and `seen` |

Two `main` rules the lab cannot follow as they are:

- **Host id.** `bdev_nvme_attach_controller` takes no host id; every controller of a process uses one random
  id made at start (`spdk-26.09/lib/nvme/nvme.c:575`, `spdk-26.09/lib/nvme/nvme_ctrlr.c:186-188`). `NvmeHostId`
  applies only to the lane's kernel host (`nvme connect --hostid`).
- **ANA groups.** Moving a namespace to another ANA group needs a paused subsystem, and the pause waits for
  the namespace's IO (`spdk-26.09/lib/nvmf/nvmf_rpc.c:1324-1332`), which a holding gate never ends. Each
  namespace has a fixed ANA group (its `ns_idx`), and a role change sets the listener's ANA state for that
  group; a host then sees a constant ANAGRPID (difference (15), decision row 87).

Also: the mirror harness uses the prefix `nqn.2026-12.io.dnv` (`mirror/test/harness/agent.py:47`); the lab
uses `main`'s `nqn.2024-01.io.dnv` for its dnv NQNs (kinds 5 and 6) and `nqn.2026-12.io.dnvlab` for its own
host-facing and host NQNs.

## 14. Test techniques from `main` worth copying

- A positive control next to every negative (a pattern that must still be there, a stall that must have
  happened, a copy that must not be whole yet), so a check cannot pass by measuring nothing (`e2e` copy,
  react; `cnit` isolation, groupcut).
- Bounded polls, never fixed sleeps; a read that does not answer fails the poll (`e2e` The cases).
- A token bucket (`tc`) on the copy's traffic so a step lands mid-copy; nftables cuts per address and port
  (`e2e` copy; `dnit` migr_bitmap).
- Data checked against patterns the system never sees, written through the host with fio verify headers;
  the host kernel log marked before a step and checked for IO errors after (`e2e`, `cnit`).
- Every case ends with the "pool sound" check and then a delete that must leave nothing (`e2e` ending).

## 15. Where `main`'s rules do not fit, and what the lab does

Items 1 to 4 and 7 are the lab's answers where `main`'s names or its test layout do not fit SPDK or the
lane; items 5, 6 and 8 say how far the list goes.

1. DN leg export NQN: `main`'s `SideToCnNqn` carries the CN id (one subsystem per leg per CN); a DN of
   the lab has one subsystem per leg (decision row 17), of a new kind 5,
   `nqn.2024-01.io.dnv:5:{cluster}:{sp}:{leg}`, with no node id (13.2).
2. The cntlr's host NQN: `main`'s `CnHostNqn` is per CN; the lab gives each cntlr its own host NQN
   toward the legs (`mirror/design/CONTRACTS.md` section 3, item 2), a new kind 6
   `nqn.2024-01.io.dnv:6:{cluster}:{sp}:{cntlr}`, the same in every term; when the same cntlr is promoted
   again, the DN's fence removes its host too and adds it back once its earlier controllers are gone
   (FEATURE_MAP.md R3).
3. Lvol store and lvol names cannot be `main`'s (63 characters, no CN id): the lab's are those of 13.2.
4. ANA policy: a fixed ANA group per namespace (`anagrpid` = `ns_idx`) and listener-state changes
   (13.2): difference (15) (decision row 87).
5. Behaviours that no feature-map row names as its own: P-47 (command size), P-48 (write cache in every
   role) and P-65 (no control plane) give the nearest rows; P-49 (shared NQN) sits under R16 and R25,
   P-50 (subsystem made again) under R16, P-64 (many pools per CN) under R28, and the anti checks P-58
   and P-62 under R28 and P-78 under R23. FEATURE_MAP.md R16 counts P-47, P-48 and P-50 among its
   parity checks.
6. P-33: whether a deleted volume's clusters reach the DN as unmaps is recorded, not asserted
   (`lab.discard` records the unmap counters of the mirrors, the concat's members, the leg bdevs and
   each DN side; FEATURE_MAP.md R34); the lab relies only on the store's counts.
7. P-18 and P-20 need a DN that holds no leg of the mirror: with 3-leg mirrors and three DNs that is a fourth
   DN. The lab starts one with `--dn4` (port 4424; core 3 with `--cn-cores 1`, the default, and dn3's
   core with `--cn-cores 2`). Every leg-operation case runs 3-leg mirrors with dn4 but the forced starts,
   which run 2-leg mirrors on dn1 and dn2 with dn3 the repair target (P-24 is a 2-leg scenario).
8. P-15 past the leg deadline is measured: its check asserts only that no acknowledged write is lost
   and `bsinspect.py` is clean, and records the rest. The mirror never fails its last healthy leg,
   and one healthy leg is enough to write (decision row 96); the cuts of 2 s and longer are not run
   ([open_questions.md](../../open_questions.md) C6).
