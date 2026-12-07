# dnv today: the mechanisms built from kernel pieces that an SPDK design must provide again

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | Source: dnv's design docs (doc/llm/architecture.md, cnagent.md, dnagent.md) and Go code in the kernel-data-plane repository. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

dnv today is about 138k lines of hand-written Go (288k of tests, 87k of shell suites, 62k of docs) whose data plane is only kernel pieces: dm, md, nvmet, the NVMe host. The plan names the big replacements (raid0, 3-member raid1, thin lvol, thick lvol) but leaves out most of the guarantees dnv built from kernel behaviour, and SPDK 26.09 lacks several of them [V]: raid1 has no write-intent bitmap, no resync after an unclean stop, no scrub, no persisted rebuild progress, and completes a write before a failed member is recorded; a thin lvol does not zero around a partial first write (it trusts unmap), does not pass flush, and fails a write at once when the lvstore is full. Nothing in the plan or the ticket spec fences a replaced slice owner at the disk nodes; the spec covers a delayed write through a relay and a reconnect of the same node. Snapshots across slices on different CNs need a distributed quiesce. A restart of the per-node SPDK process stops IO, which an agent restart does not today, and dnv's lockstep upgrade stops working. Easier in SPDK: ending a removed host's connection, and owning the error mapping. Two facts the plan changes without saying so: today's RAID1 has two legs, and under CSI a pool has one slice, so the other active CNs would only relay. Tags: [V] verified_in_source, [I] inferred_from_source, [M] from_memory_unverified, [N] not_found. Quotes are verbatim, indentation aside.

## Mechanisms

### 1. Device stack on a controller node and on a disk node

**What it does today.** Disk node, bottom-up: raw disk in dnv's own format (header, two volume-table slots, clone-metadata area, extents); side device, a dm-linear over the side's extent runs; per cntlr a dm-error and a dm-linear (on the side device for the primary's CN, on dm-error for standbys); per cntlr an nvmet subsystem named after the leg, one namespace, ANA by role. Controller node, primary, bottom-up: one kernel multipath NVMe namespace per leg; dm-linear leg wrapper; group (md-raid1 with bitmap, or dm-linear); per slice two dm-linear concats (meta groups, data groups) under one dm thin-pool; a dm-thin per volume and slice; a dm-striped raid0 per volume; a dm-linear 'ns-dev' per namespace; nvmet namespace. Standby: leg connections, ns-dev on dm-error, namespaces inaccessible. [V]

**Kernel piece and the property dnv relies on.** Device-mapper table reload: the exported device stays while what is under it changes (fence, park, read-only through dm-flakey, clone switch), and the reload's suspend flushes in-flight IO. Deterministic names make converge and sweep idempotent. nvmet: allowed hosts per subsystem, three fixed ANA groups per port, a namespace moved by rewriting its group. Kernel NVMe multipath merges the two sides of a migrating leg into one device. dm-thin takes separate metadata and data devices. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** A counterpart for each switch point: per-CN gating of a side on the DN (nvmf host lists and per-namespace host visibility exist [V]); a way to park, make read-only or re-back a host namespace without removing it; names or UUIDs the agent can sweep by. Two stack facts: the raid bdev passes only READ, WRITE, FLUSH, RESET and UNMAP [V], so the spec's raw-command relay cannot cross the per-volume raid0 as written; and the spec has one admission node per namespace, while the plan's raid0 spreads one host write over slices with different owners [I]. An lvstore keeps metadata and data on one device [V], so the meta/data group split goes.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 488-490

  ~~~
  The data plane is built from stock Linux pieces: the device-mapper targets
  error, linear, striped (raid0), thin-pool, thin and clone, md-raid1, and the
  kernel nvmet target and nvme host. Every device dnv creates has a
  ~~~

- `dnv/doc/llm/architecture.md` lines 618-620

  ~~~
  `SyncupSideRequest`): a dm-error device `DnErrorName`, a dm-linear device
  `DnLinearName` whose table points at the **side device** for the primary
  cntlr's CN and at the **dm-error** device for every standby CN, and an
  ~~~

- `dnv/doc/llm/architecture.md` lines 863-865

  ~~~
  3. **Per slice** (fig. `040Slice`): a dm-linear concat `CnPoolMetaName` over
  the slice's meta group devices (in `meta_grp_list` order) and a dm-linear
  concat `CnPoolDataName` over its data group devices; a dm thin-pool
  ~~~

- `dnv/doc/llm/architecture.md` lines 891-893

  ~~~
  the permanent reload target. **Per namespace** (Subsystems, namespaces):
  a dm-linear `CnNsDevName` of the cluster, cn, sp and `ns_id` — **the**
  namespace backing device — whose table points at its td's raid0
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1056-1067

  ~~~
  default:
  return false;
  ~~~

- `new-repo/ticket-admission-spec.md` lines 154

  ~~~
  The counter is B-wide, not per namespace, because one queue can carry commands for several namespaces and a slot holds a single ticket.
  ~~~


### 2. Failover: demotion, fence at the disk nodes, fence order, md assembly, thin-pool activation, ANA moves

**What it does today.** Triggered only by an etcd change, in three bounded waits. Old primary: namespaces to ANA inaccessible first, ns-devs onto dm-error, stack torn down. Each side, in one DN pass: the old primary's dm-linear onto dm-error (the fence), then the new primary's onto the side device only once every other linear is proven fenced, then the two ANA moves. In each RAID1 group the worker fences last the leg md would copy from. New primary: assembles the md arrays, runs thin_check where dm-thin left its needs_check mark, builds pools, volumes and raid0s, then moves namespaces to optimized. Hosts see a pause. A 'term' stops an old primary from reusing a stale thin pool; a fence watch makes a cut-off primary go inaccessible by itself. [V]

**Kernel piece and the property dnv relies on.** dm-error fails IO at once, and one DN pass fences before it opens, so a side never has two writers. mdadm refuses to start a lone member whose superblock still counts a clean full array; event counts pick the newer leg; a start from equal superblocks resyncs from the lowest in-sync slot (pinned only by a hand-run lab script). dm-thin reads pool metadata only when the pool device is made, and marks needs_check after a failed commit. nvmet enforces ANA inaccessible at the target, so hosts queue. The docs say it plainly: 'dnv adds no fencing epoch of its own'. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** A fence of the old slice owner on each of the three disk nodes before the new owner writes, and a rule for the window in which some legs are fenced and others not. The ticket spec covers a delayed write through a relay and a reconnect of the same B; it has no takeover of B's role by another node [V]. Control of assembly: bdev auto-examine is on by default and raid and lvol both assemble at examine [V]; the raid superblock's seq_number decides only while the array is still configuring [V]. While an owner is replaced every active CN must put the pool's namespaces in a queueing ANA state, since each volume uses every slice: one CN failure pauses the whole pool, as today [I]. Blobstore recovery runs on every unclean load [V].

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 6912-6916

  ~~~
  1. Reload the old primary CN's dm-linear onto its dm-error device: the
  fence.
  2. Reload the new primary CN's dm-linear so that it sits on the side
  ~~~

- `dnv/doc/llm/architecture.md` lines 6941-6943

  ~~~
  The sp worker pushes the failover's `SyncupSide` calls in one order only:
  in each RAID1 group the fence-last leg's sides — the leg whose member md
  holds in sync in the lowest slot, by the old primary's reports — after the
  ~~~

- `dnv/doc/llm/architecture.md` lines 6959-6961

  ~~~
  counts pick the newer one and resync overwrites the stale leg. dnv adds no
  fencing epoch of its own, so (b) is an explicit dependency on mdadm's
  behaviour ([D16]). (b) holds where md's record of a failed leg reaches a
  ~~~

- `dnv/doc/llm/cnagent.md` lines 4690-4692

  ~~~
  or a pool concat of the cntlr. dm-thin reads a pool's metadata from its
  legs only when the pool device is made, and the build keeps an array or a
  pool it finds; so an old primary that got the role back while such a pool
  ~~~

- `new-repo/ticket-admission-spec.md` lines 343-344

  ~~~
  - D MUST accept connections from B's host NQN only.
  - D MUST NOT accept a new association from B while an older association from B still exists.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3863-3866

  ~~~
  SPDK_WARNLOG("Newer version of raid bdev %s superblock found on bdev %s but raid bdev is not in configuring state.\n",
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE true
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5074-5075

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  bs_recover(ctx);
  ~~~


### 3. RAID1 leg consistency after a primary dies with writes in flight, and after a leg was unreachable

**What it does today.** Each RAID1 group is an md array with an internal write-intent bitmap (default chunk 128 pool blocks). When a primary dies with writes in flight, the next start finds the array not clean and md resyncs the marked regions from the lowest in-sync slot, so the legs are equal again. When a leg was unreachable, md fails it (every member is failfast), goes on marking the regions written, and the put-back copies only those regions. A whole copy is made only for a new leg, a retired leg taken back, a leg with a recopy mark, or one of another identity under force. On an idle array the primary fails a dead member early, so the survivor's superblock records the death. [V]

**Kernel piece and the property dnv relies on.** md's write-intent bitmap and its bitmap-limited resync and re-add; md's superblock event count and per-member state, written to the surviving members when one fails; failfast members. Copy speed is bounded only by md's sysctls. The docs state the gaps they accept: equal superblocks when a fence cuts md's record off (the resync then copies the lowest slot), and paths of one group that die one after the other. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** SPDK 26.09 raid1 has none of this: no bitmap, no resync, no clean flag; its only background process is a whole-member rebuild whose progress is kept in memory [V]. Reads go to the member with the fewest outstanding blocks [V], so after an owner crash one block can read two ways, and the lvstore's metadata pages sit on that mirror [I]. A write that failed on one member is completed before the superblock records the failure (read in the code, not run) [V]. Needed: a dirty-region log with a resync at takeover, or a full resync each time; a durable 'member is stale' record before the ack, or a quorum rule; and a catch-up copy for a leg that was away, or every DN restart means whole rebuilds of every leg on it [I].

**Evidence.**

- `dnv/doc/llm/cnagent.md` lines 2128-2130

  ~~~
  adds wait for a copy source (below). md then resyncs: a
  bitmap catch-up for a briefly absent leg or a member put back, a full
  copy for a repair's new leg, a retired leg taken back among them, which
  ~~~

- `dnv/doc/llm/cnagent.md` lines 2269-2271

  ~~~
  copied whole (the take-back check, below) — and md resyncs only the
  regions its write-intent bitmap marks, since
  md keeps every region written while the array is degraded marked in
  ~~~

- `dnv/doc/llm/architecture.md` lines 10296-10298

  ~~~
  equal superblocks, and the new primary's start of the array
  (`cnagent.md` CN12, case 2) finds it not clean and resyncs from the
  lowest in-sync slot. The fence round fences that slot's leg, the
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 204-206

  ~~~
  /* In the future we may have other types of processes which don't use a target bdev,
   * like data scrubbing or strip size migration. Until then, expect that there always is
   * a process target. */
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 59-61

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  if (base_info) {
  raid_bdev_fail_base_bdev(base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2416-2418

  ~~~
  raid_bdev_fail_base_bdev(struct raid_base_bdev_info *base_info)
  {
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-229

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 66-83 (77)

  ~~~
  uint64_t window_offset;
  ~~~


### 4. Leg repair: new legs, replacing a failed leg, retired legs, forced start

**What it does today.** The design docs have no spare legs (the short human glossary still names them). A repair replaces a group's 'bad leg' by a 'new leg': the worker creates it once the leg or side thresholds pass, the disk node zeroes the new side, the primary adds it with mdadm and md copies, and the finish puts it in the group. The replaced leg is kept with its data as a 'retired leg' (two per group at most), can be taken back, and is deleted by a timer once the group is whole. For an array md will not start, an operator's forced start names one leg; the primary zeroes the other members' superblocks and starts under a new identity. A group has two legs today. [V]

**Kernel piece and the property dnv relies on.** mdadm --add, --fail and --remove on a running array; md's per-member state in sysfs (in_sync, faulty, slot); md marking the array broken rather than losing its last in-sync member; the superblock's identity and event count telling an older history from the array's; md bad-block lists; assemble with run and force; zero-superblock. cnagent.md gives about 1,550 lines (CN12) to these rules. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** Three members instead of two: the allocator, three locations per group, the transaction budgets and every two-leg rule change; a majority rule becomes possible [I]. SPDK raid's RPCs are create, delete, add_base_bdev, remove_base_bdev, get and set_options [V]: no fail, no forced start, no read of a member's superblock. The member count is fixed; an add needs an empty slot and no running process [V]; a member that returns is re-added by itself at examine and rebuilt whole [V]. The design must say what replaces the in-sync guard, the identity and event-count checks, retired legs and the forced start, and who may start an array from one named member.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 258-260

  ~~~
  * **repair** — The replacement of one leg of an md-raid1 group, its **bad
  leg**, by a **new leg** that the primary adds to the group's running
  array: a `Repair` record of its own, named by `rep_name`, that carries
  ~~~

- `dnv/doc/llm/architecture.md` lines 274-276

  ~~~
  * **retired leg** — The leg a finished repair replaced: a `RetiredLeg`
  record under the leg's own id, out of the group's `leg_list` and listed
  in the group's `retired_leg_id_list` and the pool's. Its side stays on
  ~~~

- `dnv/common/constants.go` lines 212

  ~~~
  MaxAllocLegPerGrp = 2
  ~~~

- `dnv/doc/human/scope.md` lines 74

  ~~~
  | RAID1 with three legs | not yet |
  ~~~

- `dnv/doc/human/core_glossary.md` lines 59

  ~~~
  **spare leg** — A leg that is connected and health-checked but is not a member of the RAID1 array. It takes the place of a leg that fails.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3655-3656

  ~~~
  if (base_info == NULL) {
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3626-3627

  ~~~
  if (raid_bdev->process != NULL) {
  SPDK_ERRLOG("raid bdev '%s' is in process\n",
  ~~~


### 5. The periodic consistency check of arrays (md's check)

**What it does today.** A cluster setting gives each RAID1 group of a pool md's own check every so many days. The worker keeps the schedule in the group's record and asks the primary for one check at a time per pool; md runs it at md's speed; the primary reports when md has run it to the end. md rewrites from another member a sector that one member cannot read; a rewrite that fails records a bad-block range, which the worker answers with a leg repair from a clean leg. The system's own md check timers are masked on controller nodes. Mismatch counts over never-written blocks are ignored. [V]

**Kernel piece and the property dnv relies on.** md's check action: a full read of every member, a rewrite of unreadable sectors from another member, per-member bad-block lists, and md's rule that no copy onto a new member starts while a check runs. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** A background scrub. SPDK raid1 repairs only when a host read fails: it reads another member and rewrites, and fails the whole member if the rewrite fails [V]; its source names scrubbing as something for 'the future' [V]. There is no bad-block list, so one unreadable sector costs a whole member and then a whole rebuild [I]. With three copies the need is smaller, but a latent error still shows only when it is read. The plan's aim, 'similar reliability and durability as ceph and openebs 3 replica', needs this; three members alone do not give it.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 7818-7820

  ~~~
  system's md check timers (Components: invocation reference). md's check rewrites from
  another member a sector one member cannot read: a rewrite that lands heals the sector, and one that fails records a
  bad-block range on the member, which the primary's reading of the group
  ~~~

- `dnv/doc/llm/architecture.md` lines 7825-7827

  ~~~
  failfast member on a read error and puts nothing back over the bad sector
  (`cnagent.md`, Known limits), so without a check a bad region is found only
  when a read meets it, possibly once the other copy is gone. A zero turns
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 144-145

  ~~~
  /* try to correct the read error by writing data read from the other base bdev */
  raid1_correct_read_error(raid_io);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 204-206

  ~~~
  /* In the future we may have other types of processes which don't use a target bdev,
   * like data scrubbing or strip size migration. Until then, expect that there always is
  ~~~


### 6. Thin provisioning: one thin pool per slice, meta and data groups, auto-grow, pool full

**What it does today.** One dm thin-pool per slice. Its metadata device is a dm-linear concat of the slice's meta groups, its data device a concat of its data groups. Volumes are dm-thin devices with 24-bit ids that are never reused. Auto-grow: dm-thin raises an event at the low-water mark; the worker reads the pool's raw status line and appends a group; the agent reloads the concat and then the pool, which takes the new size at resume. Metadata grows on a doubling ladder up to dm-thin's maximum. A full pool queues IO that needs a new block for dm-thin's no-space timeout and then fails it; mapped blocks keep serving. Measured: a volume grew eight times under a fill, about 4 s a grow, no write failed. [V]

**Kernel piece and the property dnv relies on.** dm-thin: separate metadata and data devices, each grown by a table reload; queue_if_no_space with a timeout; the low-water event; a status line with usage and mode; needs_check and thin_check; read-only when out of metadata space and writable again after a resume on a larger device; a metadata snapshot for reading mappings while the pool runs. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** A full lvstore fails the write at once: lvol maps every error but ENOMEM to FAILED [V]. So either lvol queues until a grow lands (a source change) or pools are never over-committed, which ends the CSI model of a volume that starts at one eighth of its size. Growth: bdev_lvol_grow_lvstore exists, but the metadata region is sized at init ('1 page per cluster') and a grow past the reserve fails with 'No space to grow blobstore' [V]; raid1 has a resize hook [V]. The design must choose between resizing the thick sides and the raid1, or adding groups, and must reserve metadata for the largest size. Usage has to be polled [M]. Thin ids go; snapshot and clone chains take their place.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 174-175

  ~~~
  * **slice** — A vertical shard of an SP. Each slice is one dm thin-pool on
  the primary, and thin devices are striped (raid0) across all slices.
  ~~~

- `dnv/doc/llm/cnagent.md` lines 3382-3383

  ~~~
  `GrowSlice` arrives as longer group lists: the converge reloads the
  concats with the appended targets and then reloads the pool. The pool
  ~~~

- `dnv/doc/llm/architecture.md` lines 11152-11154

  ~~~
  dm-thin's default "queue_if_no_space": IO needing a new block queues for
  the kernel's "no_space_timeout" (a dm-thin module parameter) and then
  fails with EIO, while already-provisioned blocks keep serving. A
  ~~~

- `dnv/doc/human/introduction.md` lines 644-647

  ~~~
  grew eight times while the fill ran. Each grow took about 4 s from the pool
  passing half of its data space, and the writes spent most of the fill
  waiting for the grows: the grows, not the device, set how fast the volume
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 869-872

  ~~~
  status = SPDK_BDEV_IO_STATUS_NOMEM;
  } else {
  status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5650-5657

  ~~~
  /* By default, allocate 1 page per cluster.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 10082-10083

  ~~~
  SPDK_DEBUGLOG(blob, "No space to grow blobstore\n");
  bs_grow_live_done(ctx, -ENOSPC);
  ~~~


### 7. Snapshots of a volume striped over several slices

**What it does today.** A volume is striped over every slice, so a snapshot is consistent only if all slices are captured at one instant. The primary suspends the volume's dm-striped raid0, then per slice suspends the origin's thin volume, sends create_snap to that slice's pool and resumes it; then it resumes the raid0. The window is at most four commands per slice. A snapshot not completed in one pass is marked 'torn', the mark is saved on the node and in etcd, and the remedy is to delete it and take it again. Snapshots are thin devices of their own, and the origin may be deleted once its snapshots exist. A snapshot of a volume that a clone still fills is refused. [V]

**Kernel piece and the property dnv relies on.** A dm suspend of the raid0, which waits for in-flight IO and holds new IO, on the one node that serves the volume. dm-thin's create_snap: an instant, metadata-only, writable snapshot with its own id, whose life does not depend on the origin's. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** In the plan the slices of one volume are lvols in lvstores on different CNs, and the volume has N front ends. A consistent snapshot then needs every active CN to hold the volume's IO and drain what it relays, each owner to snapshot its slice lvol, and all to resume: a distributed quiesce with a time bound and a 'torn' rule, driven by the control plane [I]. bdev_lvol_snapshot works on one lvol, and spdk_bdev_quiesce is a module API with no RPC [V]. Blobstore snapshots are read-only and tie origin, snapshot and clone into a chain with delete rules of its own [M], so the API's rules for snapshots and deletes must be decided again.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 3810-3812

  ~~~
  **Snapshot point-in-time.** A td is striped across every slice, so a
  snapshot is crash-consistent only if all `slice_cnt` `create_snap` messages
  capture one instant. The primary therefore quiesces the origin td's raid0
  ~~~

- `dnv/doc/llm/cnagent.md` lines 3585-3587

  ~~~
  snapshot message and the origin td's raid0 (`CnRaid0Name`) is live, the
  agent therefore suspends that raid0 first, issues every needed slice's
  snapshot message (each under its own per-slice origin-thin suspend —
  ~~~

- `dnv/doc/llm/architecture.md` lines 3966-3967

  ~~~
  `dev_id` is never reused. Deleting the origin of snapshots is allowed —
  dm-thin snapshots stay valid — once every snapshot of it is created. The
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c` lines 330

  ~~~
  SPDK_RPC_REGISTER("bdev_lvol_snapshot", rpc_bdev_lvol_snapshot, SPDK_RPC_RUNTIME)
  ~~~

- `spdk-26.09/include/spdk/bdev_module.h` lines 1915

  ~~~
  int spdk_bdev_quiesce(struct spdk_bdev *bdev, struct spdk_bdev_module *module,
  ~~~


### 8. Discards and flushes through the stack

**What it does today.** Discard: host, nvmet, ns-dev, dm-striped (each slice gets its share unsplit), dm-thin, which frees only whole aligned blocks and completes the rest with success, then down through the concat, md and the leg to the disk node's disk. While a leg has two sides the pool is loaded with no_discard_passdown, and every dm-clone carries it. A deleted volume is discarded first so that the disks see it. Flush: nvmet reports a volatile write cache; a flush or FUA makes dm-thin flush its data device and commit its metadata; md passes it to the legs. Placeholder devices are built to report a write cache, so that a path reads 'write back' before a role change. [V]

**Kernel piece and the property dnv relies on.** dm-thin's discard granularity and passdown switch; dm-thin's commit on flush (about once a second otherwise); the block layer's write-cache flag, carried through dm tables and read by nvmet and by the NVMe host at connect; md completing a flush over its members. One gap is kept and written down: an fsync in flight when the primary dies can complete with nothing committed. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** Flush does not travel in SPDK 26.09 as the plan stacks it: the lvol bdev has no FLUSH support [V]; nvmf answers success for a bdev without it [V]; a raid bdev supports FLUSH only if every base bdev does [V]; bdev_nvme sends one only with enable_flush and a write cache [V], the one part the spec notes. So a host flush ends at the first lvol, on the CN and again on the DN [I]. Either require DN disks with no volatile cache, or add FLUSH to lvol, and say what a completed flush means. Discard: a thin lvol frees a cluster only on a whole-cluster unmap [V]; decide whether unmap goes on to the legs and how it meets a rebuild.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 11162-11164

  ~~~
  * **A host discard frees pool space only where it covers, on every slice, a
  whole aligned block.** dm-thin frees whole blocks only, completes a
  shorter or misaligned discard with success, and advertises one block as a
  ~~~

- `dnv/doc/llm/architecture.md` lines 10221-10223

  ~~~
  block's mapping; a flush, or a write the host marks FUA, to a thin device
  with uncommitted changes commits the metadata first, after flushing the
  data device, so a completed fsync is durable when the primary that took
  ~~~

- `dnv/doc/llm/architecture.md` lines 1082-1084

  ~~~
  same way. nvmet marks a namespace as having no volatile write cache while
  the namespace's device has none, and a device-mapper device takes the
  write cache of the devices its table names only when that table is loaded.
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 843-860

  ~~~
  default:
  return false;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  response->status.sct = SPDK_NVME_SCT_GENERIC;
  response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 3441-3442

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  if (!bdev->write_cache || !g_opts.enable_flush) {
  ~~~

- `new-repo/ticket-admission-spec.md` lines 515

  ~~~
  - **Flush:** `bdev_nvme` completes Flush locally unless `enable_flush` is set (default off, option added in SPDK v25.09). Set it on B, C and D.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3286-3287

  ~~~
  blob_backed_with_zeroes_dev(blob) &&
  bs_io_units_per_cluster(blob) == length) {
  ~~~


### 9. Zeroing, and the promise that a tenant never reads another pool's old bytes

**What it does today.** dnv promises that one pool never reads another pool's bytes. Freed extents go to any pool with the bytes they hold. Hosts read only through thin devices: a block never provisioned reads as zeros, and dm-thin writes a newly provisioned block whole, zeros around a partial write, before a host can read it. So data sides are never zeroed. The disk node zeroes only where the design assumes zeros, with real writes (blkdiscard --zeroout), before the first export and behind a 'provisioned' flag: a meta group's side over its whole span, a data side over its md meta region and its first data block. A suite shows the promise on a real kernel. [V]

**Kernel piece and the property dnv relies on.** dm-thin's default block zeroing (the pool table never carries skip_block_zeroing); dm-thin and dm-clone formatting fresh metadata only where the first block reads zero; mdadm taking a member with no superblock as fresh. The docs refuse to rely on discard for zeros: 'discard-reads-zeros is not a hardware property'. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** Blobstore does not zero a new cluster around a partial write: with no parent it only inserts the cluster [V]. It counts on clusters being cleared when they are freed and at init, by unmap by default; its own comment says the unmap is there so that a reclaimed cluster 'won't leak old data' [V]. So the promise would rest on unmap reading back zeros through the CN's raid1, the DN's thick lvol and the DN's disk [I], which dnv's docs reject. The choices: write_zeroes clear methods (a full write of every new slice on every leg), zero-on-allocate added to blobstore, or disks that guarantee zeros after deallocate. Blobstore does write zeros over its own metadata region at init [V], which covers today's zeroing of meta sides.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 9347-9349

  ~~~
  it (System overview): a thin device returns zeros for a block it has not
  provisioned, and dm-thin writes a block it provisions whole — zeros
  around a write that covers only part of it — before a host can read any
  ~~~

- `dnv/doc/llm/architecture.md` lines 5671-5673

  ~~~
  zeroed, below). A discard cannot give those zeros: discard-reads-zeros is
  not a hardware property — the kernel does not promise that a discarded
  region reads as zeros, and NVMe read-zeroes after deallocate is
  ~~~

- `dnv/doc/llm/architecture.md` lines 9381-9383

  ~~~
  a data group's side is never zeroed: no pool reads a block of it before
  writing the block whole, and zeroing it would write every extent of
  every new side. Nor is a tail: old md formats and some partition and
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2977-2991

  ~~~
  } else {
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3307-3308

  ~~~
  * 1. Unmap the underlying area (so if the cluster is reclaimed in the future, it won't leak
  * old data)
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5795-5797

  ~~~
  case BS_CLEAR_WITH_UNMAP:
  /* Trim data clusters */
  bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~


### 10. Leg migration with dm-clone on the disk node, the written-blocks bitmap, the cutover through ANA

**What it does today.** An operator moves one leg to another disk node while it serves. The new side is allocated and zeroed first, and every cntlr connects it as a second path of the leg's one multipath device. At the cutover the source moves its namespaces to inaccessible, holds each per-CN dm-linear suspended for a grace window and then reloads it onto dm-error, so that the IO it absorbed is failed and never replayed. The destination builds a dm-clone (source: the old side over NVMe-oF; destination: the new side), serves at once, pulls on demand and copies in the background. The worker reads the leg's map of written blocks from the primary and pushes it, and unwritten regions are skipped. The group keeps all its copies throughout. [V]

**Kernel piece and the property dnv relies on.** dm-clone: serve while copying; persistent, region-granular metadata on the disk node's disk, so a reboot resumes the copy; a discard marks a region copied with no copy. Kernel NVMe multipath with ANA: the switch is an ANA flip and 'md never sees a device change'. A dm suspend followed by a reload onto dm-error for the cutover. dm-thin's metadata snapshot, to read which blocks are mapped. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** 'Use spdk raid1 to replace dm-clone' is all the plan says. Stock raid1 cannot move a healthy leg without giving up a copy: the member count is fixed, an add needs an empty slot and no running process, so the leg must be removed first [V]. The copy covers the whole member, written or not, and its progress is in memory, so an owner failover starts it again [V]. Changes raid1 would need: a replace mode with one member more for the time of the copy, a checkpoint of the progress, and a hint of the allocated clusters from the lvstore above, or full copies are accepted. A rebuild throttle exists [V]. The ANA-flip method and its cntlid-slot rule go.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 9067-9069

  ~~~
  them: the CN holds **one** namespace device per leg with one path per
  side, and a migration is an ANA flip between paths — md never sees a
  device change, and the switch costs no reconnect and no dm reload. The
  ~~~

- `dnv/doc/llm/architecture.md` lines 7337-7339

  ~~~
  IO then flows host → primary cntlr → destination side, whose dm-clone pulls
  missing regions from the source on demand and hydrates in the background.
  The dm-clone metadata lives on disk, in the [D13] clone-metadata area, so a
  ~~~

- `dnv/doc/llm/architecture.md` lines 7342-7344

  ~~~
  bitmap fast-path: the sp worker reads the leg's bitmap from the primary's
  cn agent (`GetLegBm`, Bitmap reads), cuts it into pieces and pushes them
  with `PushMigrBitmap` (Bitmap push protocol; `dnv-worker.md` BM7); the
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3655-3656

  ~~~
  if (base_info == NULL) {
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2626-2630

  ~~~
  if (sb_base_bdev->state != RAID_SB_BASE_BDEV_CONFIGURED &&
  sb_base_bdev->slot < raid_bdev->num_base_bdevs) {
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 92-93

  ~~~
  .process_window_size_kb = RAID_BDEV_PROCESS_WINDOW_SIZE_KB_DEFAULT,
  .process_max_bandwidth_mb_sec = RAID_BDEV_PROCESS_MAX_BANDWIDTH_MB_SEC_DEFAULT,
  ~~~


### 11. Clone and transfer between pools with dm-clone on the controller node; where its metadata lives

**What it does today.** A transfer exports a volume's raid0 from the source pool through a subsystem of its own to the destination pool's controller nodes, with the origin namespace parked. A clone, on the destination pool's primary, connects that export, or any NVMe-oF namespace, also of another cluster, and builds a dm-clone from it onto an empty thin device, puts the host namespace on it and goes optimized. Both pools export the same NQN, nsid, nguid and uuid with disjoint cntlid slots, so hosts move with no change. The copy's progress lives on a 'clone meta group', a small group of the destination pool on disk nodes, so it survives a failover and a reboot. Bitmaps of the source's unwritten blocks are pushed to skip regions. [V]

**Kernel piece and the property dnv relies on.** dm-clone as on the disk node: the destination serves reads and writes while it copies; the source is only read; the metadata sits on a device dnv chooses (the design docs put it on disk nodes, 'never on the CN'; the short human glossary still says a file on a controller node); a discard marks regions copied. mdadm's degraded gate keeps a stale leg from handing dm-clone old metadata. A dm table reload moves the namespace from the dm-clone to the raid0 once the copy is whole. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** The plan's only words are 'spdk raid1 to replace dm-clone'. A mirror differs from dm-clone in ways the design must settle [I]: raid1 writes every member, so the source would be written; members must match in size; a raid superblock would land on a foreign namespace; and rebuild progress is not persisted [V]. In the plan a volume is also N raid0s over lvols on several CNs, so 'one dm-clone on the primary' has no single place. SPDK has pieces nearer to dm-clone that should be checked: bdev_lvol_clone_bdev (external snapshot), bdev_lvol_inflate, bdev_lvol_start_shallow_copy (the RPCs exist [V]; their behaviour was not read). The same-identity host move and the read of a volume's written-block map need new mechanisms.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 211-213

  ~~~
  * **clone** — A pull-copy of an external NVMe-oF namespace into a local
  thin device through dm-clone, on the primary cntlr. Fig. `090Clone`
  (Clones).
  ~~~

- `dnv/doc/llm/architecture.md` lines 8003-8005

  ~~~
  A clone's progress is its dm-clone's metadata, which records the regions
  copied, and that metadata is on the clone's clone meta group (Terminology
  and object model), a group of the pool on DNs, never on the CN ([D14]).
  ~~~

- `dnv/doc/llm/architecture.md` lines 7834-7836

  ~~~
  A clone's source can be *any* NVMe-oF namespace; when the source is a dnv
  transfer, the pair performs live migration of a volume between SPs, even
  across clusters (figs `090Clone` and `100Transfer`, Clones and Transfers).
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c` lines 444

  ~~~
  SPDK_RPC_REGISTER("bdev_lvol_clone_bdev", rpc_bdev_lvol_clone_bdev, SPDK_RPC_RUNTIME)
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 66-83 (77)

  ~~~
  uint64_t window_offset;
  ~~~


### 12. Removing a host: ending its connection

**What it does today.** A subsystem admits exactly the hosts its list names, and an empty list admits none. nvmet checks the list only at connect, so on every converge every cntlr, primary or standby, also ends the live connections of hosts that left the list ('the cut') before it puts data under the namespaces. A subsystem whose cut did not hold has its namespaces moved to inaccessible. The CSI attach waits for the cut, so that the next node does not write beside the old one. Where the kernel cannot cut, the agent runs without it and a removed host keeps its connection until it disconnects. [V]

**Kernel piece and the property dnv relies on.** nvmet's debugfs: one directory per connection with its host NQN and a state file that ends the connection on a write of 'fatal'. It needs CONFIG_NVME_TARGET_DEBUGFS, a kernel of 6.11 or newer, debugfs mounted and no lockdown; the docs note that most distributions build their kernels without that option. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** This one is easier in SPDK: the nvmf_subsystem_remove_host RPC removes the host and then disconnects its controllers [V]. The design must still keep today's order, the cut before any data is served to the new list, and now on every active front end instead of one primary; the CSI attach must wait for the cut on all of them [I]. The same call is the natural fence for the CN-to-CN exports of slice lvols and for the disk nodes' exports, whose host lists decide who may write a leg.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 912-914

  ~~~
  hosts are granted. nvmet checks the list only when a host connects, so
  every converge of every cntlr, primary or standby, also ends each nvmet
  connection of each subsystem it steps, the pool's or a transfer's, whose
  ~~~

- `dnv/doc/llm/cnagent.md` lines 4445-4447

  ~~~
  kernel built with `CONFIG_NVME_TARGET_DEBUGFS`, of 6.11 or newer, with
  debugfs mounted, shows each nvmet connection as a directory of the
  subsystem's debug directory (`agent.NvmetDebugRoot`), whose "hostnqn"
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1695

  ~~~
  rc = spdk_nvmf_subsystem_remove_host(subsystem, ctx->host);
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1703

  ~~~
  rc = spdk_nvmf_subsystem_disconnect_host(subsystem, ctx->host,
  ~~~


### 13. Agent restart: the kernel keeps serving; what the agent reads back at start

**What it does today.** The agent only configures; the kernel serves. An agent that stops, crashes or is replaced leaves every device, array, pool, export and connection running, and hosts keep doing IO. At start it opens its gRPC listener, answers 'starting', loads its stored requests, bitmap chunks, torn marks and terms, and applies them again probe-first, which changes nothing on a healthy node; the worker holds its verdicts for a bounded start hold. A boot-id compare tells a reboot, after which the devices are gone, from a restart. dnv upgrades in lockstep: every dnv program stops, the binaries are swapped, and volumes serve through it. With etcd away, too, 'the data plane goes on serving what it last applied'. [V]

**Kernel piece and the property dnv relies on.** The data plane lives in the kernel, outside every dnv process: dm, md, nvmet and NVMe host state stays until a reboot and can be read back by name from sysfs, configfs and dmsetup. What needs the agent and stops with it: the leg probes, the fence watch, the host cut, side zeroing. [V]

**Mentioned in the plan of 2026-12-03:** no.

**What an SPDK design must provide.** With one SPDK process per node as the data plane, its restart or crash is an outage of that node's data plane [I]. On a CN every host path to it and every relay through it drop, and the slices it owns stop, so every volume of those pools stops on every CN until a takeover or its return. On a DN every side, up to 1024, drops at once, and with no write-intent bitmap each leg is then rebuilt whole. Only raid superblocks and lvstores persist; the agent replays the rest [I], and auto-examine assembles at attach [V]. A lockstep upgrade would stop all IO, so the data plane needs rolling upgrades with on-disk and wire compatibility; today that is 'not yet'.

**Evidence.**

- `dnv/doc/llm/cnagent.md` lines 543-544

  ~~~
  where it was. A plain agent restart preserves the whole stack, and the
  converge is a no-op re-apply for a clone whose build had enabled hydration.
  ~~~

- `dnv/doc/llm/architecture.md` lines 8214-8215

  ~~~
  overview), so while etcd is unreachable the control plane changes nothing,
  and the data plane goes on serving what it last applied:
  ~~~

- `dnv/doc/llm/architecture.md` lines 8441-8444

  ~~~
  connections of its staged volumes in place (`csi.md` CSI16), and their
  mounts, which a stop never touches, so that those volumes serve through the
  upgrade — every binary is replaced by the one of the new build, `dnvctl`
  ~~~

- `dnv/doc/llm/dnagent.md` lines 299-301

  ~~~
  a save left is removed (SH6). After a reboot the kernel's devices are gone, so the hold the
  worker gives a restarted agent's serving stack keeps nothing, and the
  worker fails the node's primaries over at their usual time while another
  ~~~

- `dnv/doc/human/scope.md` lines 82

  ~~~
  | Rolling upgrades | not yet; every program is upgraded at once |
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1497

  ~~~
  .examine_disk = raid_bdev_examine,
  ~~~


### 14. The sizes involved: slices and cntlrs per pool, memory per cntlr, connection counts

**What it does today.** Limits enforced today: up to 32 slices per pool (default 2); 1 to 4 cntlrs per pool (default 2, one primary); 256 cntlrs per controller node; 1024 sides per disk node; 2 legs per RAID1 group; 255 groups per slice and kind; 1024 volumes per pool; 4 subsystems, 4 namespaces each, 8 hosts each; 8 cntlid slots; 8 IO queues per path. Measured on small guests: about 4 MiB of memory per cntlr on a controller node and 0.4 MiB per side on a disk node. A controller node holds one NVMe/TCP controller per leg path of each cntlr, standbys included, and each IO queue is one TCP connection. Under CSI every volume is a pool of its own with one slice. [V]

**Kernel piece and the property dnv relies on.** Kernel objects are cheap, and idle ones cost no CPU: the stacks of 256 pools ran on one guest of 8 CPUs and 3.3 GiB. nvmet's attr_qid_max caps the queues per subsystem; one cntlid space per kernel is cut into slots. [V]

**Mentioned in the plan of 2026-12-03:** partly.

**What an SPDK design must provide.** Numbers for the new shape [I]. With one slice per pool, as under CSI today, one CN owns the data and the others only relay; to spread a volume it needs at least N slices, each a 3-member raid1: 3N sides per volume (9 at N=3, against 4 today), one lvstore and one raid1 per slice per pool, N(N-1) CN-to-CN controller pairs per pool, one relayed namespace per volume and foreign slice, and IO on all N host paths. To measure in SPDK: memory per lvstore, raid1 and NVMe/TCP qpair, hugepages and busy-polling cores per node [M]; the default pools are 65535 bdev_io and 8192 small plus 1024 large iobufs [V]. Decide whether 256 pools per CN and one pool per volume survive.

**Evidence.**

- `dnv/common/constants.go` lines 153-155

  ~~~
  MaxSliceCntPerSp     = 32
  MaxCntlrCntPerSp     = 4
  MinCntlrCntPerSp     = 1
  ~~~

- `dnv/common/constants.go` lines 176-177

  ~~~
  MaxSideCntPerDn       = 1024
  MaxCntlrCntPerCn      = 256
  ~~~

- `dnv/doc/human/introduction.md` lines 738-739

  ~~~
  past 128, the slowest 1.7 s. The controller node used about 4 MiB of memory
  a cntlr, and the disk node about 0.4 MiB a side. Emptying a disk node of
  ~~~

- `dnv/doc/llm/architecture.md` lines 9695-9697

  ~~~
  stream per object it owns (Check streams). A controller node holds one
  NVMe/TCP controller per leg path of each cntlr it hosts and, on a
  primary, one per transport of each clone's source, and a disk node one
  ~~~

- `dnv/doc/llm/csi.md` lines 20-21

  ~~~
  Every Kubernetes volume is a storage pool of its own with one thin device,
  one subsystem and one namespace. The pool, the thin device and the
  ~~~

- `dnv/doc/human/scope.md` lines 2923-2925

  ~~~
  table bound the volume count. A controller node holds at most 256
  cntlrs, so with the default two cntlrs per volume a cluster holds at
  most 128 volumes per controller node it has. A RAID1 volume takes four
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 42

  ~~~
  #define SPDK_BDEV_IO_POOL_SIZE (64 * 1024 - 1)
  ~~~


## Things the plan of 2026-12-03 did not mention

- The fence of a replaced slice owner at the disk nodes, and its order across the three legs. The ticket spec handles a delayed write through a relay and a reconnect of the same B; it has no takeover of B's role by another node. [V]
- What makes the three legs equal after an owner dies with writes in flight. md's write-intent bitmap and resync have no counterpart in SPDK 26.09 raid1. [V]
- The cost of a leg that was away for a short time: a bitmap catch-up today, a whole rebuild with unpersisted progress in SPDK. One DN process restart drops up to 1024 sides at once. [V for the parts, I for the sum]
- Which leg's history wins at assembly (md event counts, identity and degraded gate today). In SPDK, auto-examine assembles at attach and the superblock seq_number decides only while the array is still configuring. [V]
- A write acknowledged after one member failed: SPDK raid1 completes it before any superblock records the failure. [V, read in code, not run]
- Stale pool state held in memory by an old owner (today's 'term' and fence watch). A loaded lvstore is held in memory the same way. [V for dnv, I for SPDK]
- The tenant promise: zeros around a partial first write. Blobstore does not zero on allocate and counts on unmap. [V]
- Flush: the lvol bdev has no FLUSH support, so in the plan's stack a host flush never reaches a disk node's disk. [V, I for the path]
- A full pool and how a slice grows: today IO queues while auto-grow adds a group; an lvstore fails the write at once and sizes its metadata at init. [V]
- Consistent snapshots of a volume whose slices live in lvstores on different CNs, with N front ends. [I]
- The periodic check, bad sectors, leg repair, retired legs, the forced start and the operator's tools for them. [V]
- Leg migration that keeps every copy and skips never-written blocks; clone and transfer from any NVMe-oF namespace with progress that survives a failover. The plan has one sentence on raid1. [V]
- The pool level ladder used for disaster recovery (read-only, no clone, no thin pool, no redundancy, no migration, no side, disabled) and its read-only level, a dm-flakey table on the ns-dev. [V]
- Standbys: today connected but dark, their paths ending in dm-error on the disk node. Whether an SPDK standby attaches legs before promotion, with auto-examine on by default. [V, I]
- ANA while an owner is replaced: every volume uses every slice, so all active CNs must make hosts queue. One CN failure pauses the whole pool, as today; multi-active adds throughput, not availability. [I]
- Restart, crash and upgrade of the per-node data-plane process. Today's lockstep upgrade keeps volumes serving only because the kernel serves. [V, I]
- The CSI volume model (one pool per volume, one slice, 256 cntlrs per controller node) and the node ceilings. [V]
- Several dn agents on one machine, one per disk, sharing one kernel, against one SPDK application per node. [V for dnv, M for SPDK]
- The reports the worker's reactions read: rows named after dm and md objects, the raw dmsetup status line, md's sysfs state, the leg health probe. [V]
- The host side: round robin is the host's own I/O policy [M]; the discovery listing rule [D18] and the CSI node plugin's path rules assume one optimized path [V]. The spec's host facts were read at one Linux commit, so the host kernel stays a dependency. [V]
- How much must be written in C: SPDK's raid module is 8,217 lines in all (raid1.c 634) and lacks the md features above; the spec lists the whole ticket mechanism under 'Missing in SPDK today, to be written'. dnv has no C code today. [V]
- What of dnv is carried over: the plan's own directory is a new repository with one commit (LICENSE). [V]

## How much of dnv is tied to the kernel data plane

Go, hand-written, non-test: 137,739 lines; tests 287,547; generated pb.go 27,731; no C today. Bound to the kernel: agent/ 47,669 (cnagent 26,668, md.go alone 4,460; dnagent 11,424; dm.go, nvmet.go and nvmehost.go 3,328; nodecheck 2,937) with its 113,848 test lines; common's osclient, dm_status and name_fmt, 2,734. Shaped by md and dm semantics though they touch no device: worker 19,871 (reaction.go 5,989, sprole.go 5,876), model 10,875, gateway 17,678, and schema.proto (RedundMdRaid1, DmPoolConf, DmCloneConf, MdCheck, ForcedStart, row maps named dm_* and md_raid). Neutral: etcdutil 1,123, cdc 3,206, csi 4,335, ctl 4,472, worker membership, logging and gRPC, the agent's store, revision and observation frame (about 2,400). Suites: 87,151 lines of shell; e2e 36,096, cnagent 15,318 and dnagent 5,827 drive kernel devices; gateway 7,841 and worker 7,044 run on fake agents; 21,431 lines of Go helpers. Docs: 62,359 lines; cnagent.md 8,515, dnagent.md 5,246, operations.md 9,354 and architecture.md's stacks, procedures and limits are kernel-specific. [V, wc on 2026-12-03]

## Questions the reader could not settle

- What fences a failed or cut-off slice owner on each of the three disk nodes before a standby writes, and what rule covers the moment when some legs are fenced and others not: an order, a quorum, or a per-write epoch checked at the disk node?
- After an owner crash, what makes the three legs equal before the lvstore is loaded: a dirty-region log added to raid1, or a full resync at every takeover?
- Is a leg that was away for seconds rebuilt whole (a DN process restart, a network blip, bdev_retry_count = 0 as the spec asks, which is a process-wide bdev_nvme option)? How many rebuilds does one DN restart start at once?
- How is the tenant promise kept: zero-on-allocate added to blobstore, write_zeroes clear methods, or trust in unmap?
- Do the disk nodes' disks have a volatile write cache? If so lvol needs FLUSH. What does a completed host flush guarantee?
- When an lvstore fills, does the write fail, or queue until a grow lands as today? How does a slice grow, and how much metadata is reserved at init?
- Who quiesces a volume on all N front ends for a snapshot, and what are the snapshot, clone and delete rules on blobstore chains?
- Does the CSI model stay 'one pool per volume, one slice'? If yes, the other active CNs only relay. If no, what does a volume cost in sides, lvstores, raid1s, memory and cores at 256 pools per controller node?
- Do standbys attach legs before promotion? With auto-examine on, an attach assembles the raid1 and loads the lvstore.
- How is the data-plane process upgraded without stopping IO, and which on-disk formats and wire fields must stay compatible across versions?
- The ticket spec has one admission node per namespace and a raw passthrough relay. The plan's raid0 splits one host write over slices owned by different CNs, and the raid bdev passes no NVMe passthrough. How do tickets cross the raid0, and is a ticket a vector with one entry per owner? (Outside this area; raised by the stack.)
- With three legs, is there a majority rule for acknowledging writes and for assembly? Today's two-leg rules do not carry over.
- What replaces the md check, bad-block lists, retired legs and the forced start, and which of them are dropped on purpose?
- For leg migration and cross-pool clone on raid1: is the source written, is progress kept across an owner failover, and can a healthy leg move without the group dropping to two copies?
- Is the Go agent a separate process from the SPDK application, so that an agent restart stays harmless, and is there one SPDK application per node or per disk?
- Which parts of dnv are kept? The etcd model, the gateway, the worker's reactions and the suites are shaped by md and dm objects.
