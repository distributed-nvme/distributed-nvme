# SPDK raid: superblock, assembly, crash behaviour, rebuild, member management

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: SPDK 26.09 source facts |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-facts-wf_9b17ca65-5e3.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | The plan under review then still had several active cntlrs (multi-active). SPDK paths are relative to the SPDK 26.09.0 tree. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

SPDK 26.09 raid1 is a plain mirror with a small superblock and a whole-device rebuild; it is well short of what the plan assumes. What exists is simple and works: superblock assembly, degraded running, automatic re-add, online growth, throttled rebuild. Verified in source: the superblock holds member uuid, slot, state and a sequence number; an array starts only when every member the newest superblock calls configured is present, with no forced degraded start; a returning member is always recopied in full; rebuild progress is not saved; the member count is fixed (no grow, replace or spare). Absent altogether: write-intent bitmap, journal, resync after a crash, delta rebuild, ownership record. After a CN crash mirrors can differ and nothing repairs them. A write is acknowledged before a member's failure is recorded, so acknowledged data can come back stale after failover. The examine re-add path is unguarded during a rebuild, and a failed superblock write leaves the array quiesced. raid1 can replace dm-clone only for the leg move, done as member replacement on the CN; the clone from a read-only origin does not fit. One bdev cannot be both a raid member and an NVMe-oF namespace in one process, which the multi-active raid0 layout needs. The plan is workable only with substantial changes to the raid module, which dnv would then maintain; md, used today, already has most of the missing pieces.

## Findings

### Q1. Superblock: where it is stored, what it records per member, what seq_number means, when it is rewritten, how data_offset is set.

**Answer.** One copy per member at LBA 0 of the base bdev, crc32c-protected, 256 bytes + 64 per slot. Header: array uuid, name, raid_size, block_size, level, seq_number, slot count; the array `state` field is an unused TODO. Per slot: member bdev uuid, data_offset, data_size, slot, state MISSING/CONFIGURED/FAILED (SPARE is defined, never used). No dirty flag, rebuild offset or owner. seq_number is bumped on every superblock write and only used at examine to pick the newest copy. Written: each time the array goes online (every assembly), on member removal or failure, on resize, after a successful rebuild; zeroed by delete with clear_sb. Only still-configured members are written, so a dropped member keeps its old copy. data_offset is 1 MiB (2048 blocks at 512 B), rounded up to the member's optimal_io_boundary; 0 without superblock.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports basic assembly only. The format has no room for crash state, rebuild progress or ownership, so most work items below need a superblock format change. Note that assembling on any node writes to the members.

**Evidence.**

- `module/bdev/raid/bdev_raid.h` lines 449-452

  ~~~
  enum raid_bdev_sb_base_bdev_state {
   RAID_SB_BASE_BDEV_MISSING = 0,
   RAID_SB_BASE_BDEV_CONFIGURED = 1,
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 503-504

  ~~~
  /* sequence number, incremented on every superblock update */
   uint64_t seq_number;
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 83

  ~~~
  /* TODO: sb->state */
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 312

  ~~~
  rc = spdk_bdev_read(desc, ch, ctx->buf, 0, ctx->buf_size, raid_bdev_read_sb_cb, ctx);
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 365

  ~~~
  if (!base_info->is_configured || base_info->remove_scheduled) {
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 432

  ~~~
  sb->seq_number++;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1998

  ~~~
  raid_bdev_write_superblock(raid_bdev, raid_bdev_configure_write_sb_cb, NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3519

  ~~~
  data_offset = RAID_BDEV_MIN_DATA_OFFSET_SIZE / spdk_bdev_get_data_block_size(bdev);
  ~~~


### Q2-online. Assembly at examine: exact conditions for going online; is there a degraded start when only some members appear, automatic or by RPC?

**Answer.** The first member examined creates the array in 'configuring' from its superblock; the expected count is the number of slots marked CONFIGURED. The array goes online only when the discovered count equals that number; block size and raid_size are checked and the superblock is rewritten (seq+1) before the bdev registers. A degraded start is automatic only when the loss was already recorded in the superblock while the array was running. If a member recorded as CONFIGURED never appears, the array stays 'configuring' with no timeout, and there is no RPC to force it: the module registers six RPCs (get_bdevs, create, delete, add_base_bdev, remove_base_bdev, set_options). bdev_raid_create over bdevs that carry a superblock is refused, so it is no way around.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks failover when a CN and one DN are lost together (converged node, rack event) or a DN is down when a CN restarts before the loss was recorded: the standby cannot start the slice. Needs a forced degraded-start RPC in the raid module (small to moderate) plus an 'early fail' step in the control plane (bdev_raid_remove_base_bdev on a dead leg, available today). dnv has both for md today.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3365-3366

  ~~~
  if (raid_bdev->num_base_bdevs_discovered == raid_bdev->num_base_bdevs_operational) {
   rc = raid_bdev_configure(raid_bdev, raid_bdev_configure_cb, base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3709-3711

  ~~~
  if (sb_base_bdev->state == RAID_SB_BASE_BDEV_CONFIGURED) {
   spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
   raid_bdev->num_base_bdevs_operational++;
  ~~~

- `doc/bdev.md` lines 495-497

  ~~~
  RAID volume even if they do not exist yet - as the member disks are registered at
  a later time, the RAID module will claim them and will surface the RAID volume
  after all of the member disks are available.
  ~~~

- `test/bdev/bdev_raid.sh` lines 533-534

  ~~~
  # Check if the RAID bdev was assembled from superblock
  verify_raid_bdev_state $raid_bdev_name "configuring" $raid_level $strip_size $num_base_bdevs
  ~~~

- `test/bdev/bdev_raid.sh` lines 521-522

  ~~~
  # Try to create new RAID bdev from malloc bdevs
  # Should fail due to superblock still present on base bdevs
  ~~~

- `module/bdev/raid/bdev_raid_rpc.c` lines 346

  ~~~
  SPDK_RPC_REGISTER("bdev_raid_remove_base_bdev", rpc_bdev_raid_remove_base_bdev, SPDK_RPC_RUNTIME)
  ~~~

- `dnv/doc/llm/glossary.md` lines 147

  ~~~
  So a lone survivor whose superblock still counts its peer is refused, and one whose superblock recorded its peer failed starts degraded
  ~~~


### Q2-stale. What happens when members carry different seq_numbers (a stale member)?

**Answer.** While the array is configuring, a member with a higher seq_number makes the module delete the array and re-create it from the newer superblock. A member with a lower one is judged by the array's current superblock; if that marks it MISSING or FAILED it is logged as 'not an active member ... Ignoring' and left out. Equal numbers are not compared for content. A stale member cannot start the array alone, because its own old superblock still lists the others as CONFIGURED and the superblock is only rewritten when the array goes online (this last point is my reasoning). If a newer superblock turns up after the array is online there is only a warning and -EBUSY.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan as long as exactly one process assembles the array. A forced-start feature, once added, removes the 'stale member cannot start alone' protection, so the control plane must hold the authoritative member set and needs an RPC to read seq_number and member states; none exists.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3870-3871

  ~~~
  /* remove and then recreate the raid bdev using the newer superblock */
  raid_bdev_delete(raid_bdev, false, NULL, NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3877-3878

  ~~~
  /* use the current raid bdev superblock */
  sb = raid_bdev->sb;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3934-3935

  ~~~
  if (sb_base_bdev->state != RAID_SB_BASE_BDEV_CONFIGURED) {
   SPDK_NOTICELOG("Bdev %s is not an active member of raid bdev %s. Ignoring.\n",
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3864

  ~~~
  SPDK_WARNLOG("Newer version of raid bdev %s superblock found on bdev %s but raid bdev is not in configuring state.\n",
  ~~~

- `test/bdev/bdev_raid.sh` lines 610

  ~~~
  # This should use the newer superblock version and have n-1 online base bdevs
  ~~~


### Q2-reappear. A member that reappears later with an older superblock: is it re-added automatically, and rebuilt?

**Answer.** If the array is online and the current superblock lists that bdev's uuid as MISSING or FAILED, examine logs 'Re-adding bdev' and starts a rebuild onto it automatically. It is always a whole-device copy. If the stale member was examined while the array was still configuring it is ignored and not retried once the array is online, because examine runs once per bdev registration; bdev_raid_add_base_bdev is then needed and takes the same re-add path. A member whose slot was given to a replacement is refused. So whether the re-add is automatic depends on the order in which bdevs appear.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds control-plane work: reconcile membership by polling bdev_raid_get_bdevs and calling add, as dnv's member reconciliation does for md. The cost differs sharply from md: every return of a DN means a full copy of each of its legs.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3932

  ~~~
  SPDK_NOTICELOG("Re-adding bdev %s to raid bdev %s.\n", bdev->name, raid_bdev->bdev.name);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3372-3374

  ~~~
  } else if (base_info->is_process_target) {
   raid_bdev->num_base_bdevs_operational++;
   rc = raid_bdev_start_rebuild(base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3804-3805

  ~~~
  if (base_info->is_configured || spdk_uuid_is_null(&base_info->uuid)) {
   continue;
  ~~~

- `lib/bdev/bdev.c` lines 9482-9483

  ~~~
  /* Examine configuration before initializing I/O */
  bdev_examine(bdev);
  ~~~

- `test/bdev/bdev_raid.sh` lines 838

  ~~~
  # Re-adding a base bdev that was replaced (no longer is a member of the array) should not be allowed
  ~~~

- `CHANGELOG.md` lines 1029

  ~~~
  Re-adding a removed base bdev with superblock will now begin rebuild on applicable RAID levels.
  ~~~


### Q2-readd-race. (extra) Is the automatic re-add safe when a rebuild is already running on the array?

**Answer.** No guard exists. The RPC path refuses with 'raid bdev is in process' (-EPERM), but the examine re-add path has only a TODO ('defer if rebuild in progress on another base bdev') and asserts, which non-debug builds compile out (-DNDEBUG). Two cases reach it with three members: two dropped members return close together; or the old member returns while its slot is being rebuilt onto a replacement. A debug build aborts the whole SPDK process. In a release build my trace gives a second process that resets every channel's rebuild offset, or the slot's uuid overwritten with the old member's and then persisted as CONFIGURED when the rebuild finishes, so a stale member is accepted at the next assembly.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Risk specific to the 3-member focus of the plan. Avoidable by running with auto-examine disabled and letting the control plane serialise re-adds, or by a small source fix (refuse in the online branch when a process runs or the slot is occupied). The missing guard is verified; the release-build outcome is a code trace, not a run.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3343-3344

  ~~~
  /* TODO: defer if rebuild in progress on another base bdev */
  assert(raid_bdev->process == NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3926-3927

  ~~~
  base_info = &raid_bdev->base_bdev_info[sb_base_bdev->slot];
  assert(base_info->is_configured == false);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3931

  ~~~
  spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3626-3627

  ~~~
  if (raid_bdev->process != NULL) {
   SPDK_ERRLOG("raid bdev '%s' is in process\n",
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2630-2632

  ~~~
  sb_base_bdev->state = RAID_SB_BASE_BDEV_CONFIGURED;
  sb_base_bdev->data_offset = base_info->data_offset;
  spdk_uuid_copy(&sb_base_bdev->uuid, &base_info->uuid);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 203

  ~~~
  raid_ch->process.offset = process->window_offset;
  ~~~

- `mk/spdk.common.mk` lines 309

  ~~~
  COMMON_CFLAGS += -DNDEBUG -O2
  ~~~


### Q3. Without a superblock (superblock=false): what is persisted, how are members identified, what is lost?

**Answer.** Nothing is written to the members, and data_offset is 0, so a raid1 member is byte-identical to the array. The array exists only as a bdev_raid_create call in the application's saved JSON config (name, uuid, level, base bdev names); a removed slot is saved as 'removed_base_bdev_N'. Members are matched by bdev name or uuid, and only while the array is configuring; all named members must appear and all are trusted as in sync, since nothing syncs at creation. Lost: which member is stale, failed or missing, seq_number, automatic assembly and re-add, any trace of a rebuild in progress. The control plane would have to track member state itself, and it cannot record a failure before the data path acknowledges the write.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** superblock=false is not safe for the raid1 over legs. It is the only option for the per-volume raid0 (members shared by all CNs and used from LBA 0), which is acceptable because raid0 has no member state to keep.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1182-1184

  ~~~
  if (raid_bdev->superblock_enabled) {
   /* raid bdev configuration is stored in the superblock */
   return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1206

  ~~~
  snprintf(str, sizeof(str), "removed_base_bdev_%u", raid_bdev_base_bdev_slot(base_info));
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3729-3730

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING || raid_bdev->sb != NULL) {
   continue;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3733-3735

  ~~~
  if (base_info->desc == NULL &&
   ((base_info->name != NULL && strcmp(bdev->name, base_info->name) == 0) ||
   spdk_uuid_compare(&base_info->uuid, &bdev->uuid) == 0)) {
  ~~~

- `schema/schema.yaml` lines 4794-4796

  ~~~
  - name: superblock
   type: boolean
   description: 'If set, information about raid bdev will be stored in superblock on each base bdev (default: `false`)'
  ~~~


### Q4. Unclean shutdown: is there any mechanism (dirty flag, write-intent bitmap, journal, resync) that makes raid1 members consistent again? What happens at the next assembly; can two reads of the same block differ?

**Answer.** None. Searching module/bdev/raid for bitmap, resync, dirty, journal, intent, unclean finds nothing; the superblock's array state is 'TODO: sb->state'; nothing is written at shutdown, so a clean and an unclean stop look the same; rebuild is the only background process type. At the next assembly all members with the same seq_number are taken as in sync and no data is compared or copied. raid1 picks, per read, the member with the fewest outstanding read blocks. So for a block whose write was in flight at the crash, members can hold different data and two reads of the same block can return different results, until the block is rewritten or a member is recopied. There is no scrub.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Blocks the stated goal (durability like Ceph or OpenEBS 3 replica) as it stands. The lvstore metadata sits on this raid1 and can read differently before and after a later restart. Needs a write-intent bitmap or journal plus a resync process (large, and it adds a metadata write to the write path), or a full recopy of two members after every unclean CN stop (hours on one copy). dnv's md legs carry a write-intent bitmap today.

**Evidence.**

- `module/bdev/raid/*.c and *.h` lines all

  ~~~
  grep -n -i -E 'bitmap|resync|dirty|journal|intent|unclean' : no match
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 83

  ~~~
  /* TODO: sb->state */
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 16-18

  ~~~
  enum raid_process_type {
   RAID_PROCESS_NONE,
   RAID_PROCESS_REBUILD,
  ~~~

- `module/bdev/raid/raid1.c` lines 228-230

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
   raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
   read_blocks_min = raid1_ch->read_blocks_outstanding[i];
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 205-207

  ~~~
  /* In the future we may have other types of processes which don't use a target bdev,
   * like data scrubbing or strip size migration. Until then, expect that there always is
   * a process target. */
  ~~~

- `dnv/doc/llm/glossary.md` lines 391

  ~~~
  the meta region at the head, holding the md superblock and write-intent bitmap of a redundant leg
  ~~~


### Q4-ack-before-record. (extra) When a member fails a write, is the failure recorded before the host gets the acknowledgement?

**Answer.** No. A raid1 write completes with success if any one member write succeeded. The failing member is only handed to the app thread by a message; removal then quiesces the array, which waits for in-flight IO including that write to complete, and only afterwards writes FAILED into the survivors' superblocks. So the acknowledgement always precedes the durable record. If the CN dies in between, all superblocks are equal and the member that missed an acknowledged write is assembled as in sync; a later read can return the old data. This is reachable without a double fault: when an old CN is fenced at the DNs one after another while it still serves writes, it can acknowledge a write that reached only the not-yet-fenced DNs (my reasoning).

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Data-loss path on the plan's own failover procedure. Needs a source change: hold the write's completion until the membership change is durable on the remaining members, and treat a failed superblock write as failure of that member. Moderate. The ordering is verified; the crash and fencing consequences are reasoning. (md is said to hold such writes back until its superblock is updated: from memory, not checked here.)

**Evidence.**

- `module/bdev/raid/raid1.c` lines 59-61

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  if (base_info) {
   raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/raid1.c` lines 67-69

  ~~~
  raid_bdev_io_complete_part(raid_io, 1, success ?
   SPDK_BDEV_IO_STATUS_SUCCESS :
   SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 708-709

  ~~~
  if (status != raid_io->base_bdev_io_status_default) {
   raid_io->base_bdev_io_status = status;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2418

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2197-2198

  ~~~
  return spdk_bdev_quiesce(&base_info->raid_bdev->bdev, &g_raid_if,
   raid_bdev_remove_base_bdev_on_quiesced, base_info);
  ~~~

- `lib/bdev/bdev.c` lines 10830-10832

  ~~~
  /* The range is now in the locked_ranges, so no new IO can be submitted to this
   * range.  But we need to wait until any outstanding IO overlapping with this range
   * are completed.
  ~~~


### Q5-algorithm. Rebuild: what triggers it, window size, how the window is protected from concurrent host IO, which members receive host writes below and above the rebuild offset.

**Answer.** Trigger: only when a bdev is configured into a vacant slot of an online array, by bdev_raid_add_base_bdev or by the examine re-add. Nothing syncs at creation or assembly. One process per array, on its own SPDK thread. Per window (default 1024 KiB): quiesce that LBA range on the raid bdev, which parks new overlapping IO, reads included, in the bdev layer and waits for in-flight IO to drain; read the window from an in-sync member; write it to the target; advance every channel's offset; unquiesce. raid1 does one read and one write per window, so depth 1. Host writes below the offset go to all members including the target; above it to all except the target, which also serves no reads there. IO that spans the offset is split.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: the mechanism is sound and easy to modify. Throughput is bounded by serial 1 MiB round trips with all data flowing DN to CN to DN; it needs measuring over NVMe/TCP.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 21

  ~~~
  #define RAID_BDEV_PROCESS_WINDOW_SIZE_KB_DEFAULT 1024
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3023-3025

  ~~~
  rc = spdk_bdev_quiesce_range(&raid_bdev->bdev, &g_raid_if,
   process->window_offset, process->max_window_size,
   raid_bdev_process_window_range_locked, process);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 280-281

  ~~~
  * Skip missing base bdevs and the process target, which should also be treated as
   * missing until the process completes.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 879-880

  ~~~
  /* Use the child channel, which corresponds to the already processed range */
  raid_io->raid_ch = raid_ch->process.ch_processed;
  ~~~

- `module/bdev/raid/raid1.c` lines 576-578

  ~~~
  ret = raid1_submit_read_request(raid_io);
  if (spdk_likely(ret == 0)) {
   return process_req->num_blocks;
  ~~~

- `lib/bdev/bdev.c` lines 3864-3866

  ~~~
  if (bdev_io_range_is_locked(bdev_io, range)) {
   TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
   return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3146

  ~~~
  thread = spdk_thread_create(thread_name, NULL);
  ~~~


### Q5-scope. Is rebuild always a copy of the whole device; does it skip unallocated regions; is progress persisted so a restart resumes?

**Answer.** Always the whole array: the offset starts at 0 and the process ends when it equals the raid bdev's block count. No allocation awareness: the raid bdev supports only READ and WRITE plus FLUSH, RESET and UNMAP when all members do, so no SEEK_DATA/SEEK_HOLE, and every window is read and written unconditionally. Progress exists only in memory; the superblock has no field for it and is written only after a successful finish. After a restart or failover the target is not a member, the rebuild neither resumes nor restarts by itself, and a new add starts from zero; the upstream test checks exactly that ('Check if rebuild is not started', then 'Again, start the rebuild').

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds cost and work. A 1 TiB leg is a 1 TiB copy every time, also when the CN fails over mid-rebuild, however little the lvstore above uses. Persisting the offset in the superblock and resuming is moderate; skipping unused space needs a bitmap handed down from the lvstore, as dnv's skip bitmap does for dm-clone today.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3057-3059

  ~~~
  if (process->window_offset == raid_bdev->bdev.blockcnt) {
   SPDK_DEBUGLOG(bdev_raid, "process completed on %s\n", raid_bdev->bdev.name);
   raid_bdev_process_finish(process, 0);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1061-1064

  ~~~
  case SPDK_BDEV_IO_TYPE_FLUSH:
  case SPDK_BDEV_IO_TYPE_RESET:
  case SPDK_BDEV_IO_TYPE_UNMAP:
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1066-1067

  ~~~
  default:
   return false;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2723-2725

  ~~~
  if (raid_bdev->superblock_enabled) {
   spdk_thread_send_msg(spdk_thread_get_app_thread(),
   raid_bdev_process_finish_write_sb,
  ~~~

- `test/bdev/bdev_raid.sh` lines 748-749

  ~~~
  # Check if rebuild is not started
  verify_raid_bdev_process $raid_bdev_name "none" "none"
  ~~~

- `test/bdev/bdev_raid.sh` lines 751-752

  ~~~
  # Again, start the rebuild
  $rpc_py bdev_raid_add_base_bdev $raid_bdev_name "spare"
  ~~~


### Q5-throttle-errors. What throttling exists (bdev_raid_set_options); what happens on a source read error or a target write error during the rebuild?

**Answer.** bdev_raid_set_options has two module-wide values read when a process starts: process_window_size_kb (default 1024) and process_max_bandwidth_mb_sec (default 0, unlimited; a token bucket per process). There is no cap across arrays, and each process preallocates 16 window-sized buffers (16 MiB by default). A source read error is retried on the other in-sync members, and the member that failed the read is rewritten; if no member can supply the data the request fails. A target write error fails the request. Any failed request ends the rebuild and removes the target from the array; no retry, and a later add starts from zero. If the member that could not be read was the last source it is failed as well and the array goes offline.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds control-plane work: schedule, limit and retry rebuilds. A returning DN means one rebuild per leg on it, each unthrottled by default and each holding 16 MiB of pinned memory.

**Evidence.**

- `schema/schema.yaml` lines 4740-4741

  ~~~
  `process_max_bandwidth_mb_sec` parameter defines the maximum bandwidth used by a background process like
  rebuild. Any positive value or zero is valid, zero means no bandwidth limitation for background process.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3268-3269

  ~~~
  for (i = 0; i < RAID_BDEV_PROCESS_MAX_QD; i++) {
   process_req = raid_bdev_process_alloc_request(process);
  ~~~

- `module/bdev/raid/raid1.c` lines 144-145

  ~~~
  /* try to correct the read error by writing data read from the other base bdev */
  raid1_correct_read_error(raid_io);
  ~~~

- `module/bdev/raid/raid1.c` lines 556-558

  ~~~
  if (status != SPDK_BDEV_IO_STATUS_SUCCESS) {
   raid_bdev_process_request_complete(process_req, -EIO);
   return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2682-2684

  ~~~
  if (process->status != 0) {
   status = _raid_bdev_remove_base_bdev(process->target, raid_bdev_process_finish_target_removed,
   process);
  ~~~

- `module/bdev/raid/raid1.c` lines 184-185

  ~~~
  base_info = raid1_get_read_io_base_bdev(raid_io);
  raid_bdev_fail_base_bdev(base_info);
  ~~~


### Q6. Partial or delta rebuild after a short loss of a member (only the regions written meanwhile): does anything like this exist in this tree?

**Answer.** No. Searched the whole tree for delta_bitmap, 'delta bitmap', faulty_state, 'faulty state', base_bdev_delta, and the raid module, python, schema and docs for bitmap, delta, faulty: no hits. The only process type is rebuild, and it copies the whole device. CHANGELOG.md shows rebuild added in v24.01, re-add and raid1 error handling in v24.05, and since then a single raid entry (clear_sb in v26.05). From memory, unverified: Longhorn's SPDK fork carries a raid1 delta-bitmap patch set that might be a starting point.

**Basis:** `not_found`. **Confidence:** high.

**What it means for the plan.** Regression against today's dnv, where md takes a returning member back from its write-intent bitmap. With stock SPDK a DN reboot or a rolling DN upgrade forces full copies of all its legs, with the affected slices on two copies for hours. Delta rebuild is a large item; it can share its bitmap with crash resync.

**Evidence.**

- `(whole tree, .git excluded)` lines n/a

  ~~~
  grep -rn -i 'delta_bitmap|delta bitmap|faulty_state|faulty state|base_bdev_delta|clear_base_bdev_faulty' : no match
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 16-19

  ~~~
  enum raid_process_type {
   RAID_PROCESS_NONE,
   RAID_PROCESS_REBUILD,
  ~~~

- `CHANGELOG.md` lines 282-284

  ~~~
  Added a `clear_sb` parameter to the `bdev_raid_delete` RPC to clear the superblock from base
  bdevs when the raid bdev is deleted. The superblock is also cleared on a failed
  `bdev_raid_create`.
  ~~~

- `CHANGELOG.md` lines 1162

  ~~~
  Added support for rebuild in raid1 and raid5f levels.
  ~~~

- `dnv/doc/llm/glossary.md` lines 389

  ~~~
  added back once its leg is available and its health probe passes, which md resyncs from its write-intent bitmap
  ~~~


### Q7-add-remove. Member management: semantics of bdev_raid_add_base_bdev and bdev_raid_remove_base_bdev.

**Answer.** add(raid_bdev, base_bdev) needs an empty slot and is refused while a rebuild runs. On an online array the bdev becomes the rebuild target and a full rebuild starts. A bdev carrying this array's superblock is routed back to its old slot; one carrying another array's superblock is refused (-EEXIST); the bdev must be large enough and match block size. remove(name) takes only the base bdev name: it quiesces the array, writes MISSING into the survivors' superblocks, drops the channels and unquiesces; the removed bdev keeps its old superblock. If the count falls below the level's minimum the array is unregistered. Removing the rebuild target stops the rebuild. remove is also the way to record a dead leg in the superblock before a restart.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan; these two RPCs are the whole member-management surface the Go agent gets.

**Evidence.**

- `schema/schema.yaml` lines 4812-4813

  ~~~
  Add base bdev to existing raid bdev. The raid bdev must have an empty base bdev slot.
  The bdev must be large enough and have the same block size and metadata format as the other base bdevs.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3407-3408

  ~~~
  SPDK_ERRLOG("Superblock of a different raid bdev found on bdev %s\n", base_info->name);
  status = -EEXIST;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2179-2180

  ~~~
  } else {
   sb_base_bdev->state = RAID_SB_BASE_BDEV_MISSING;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2070-2072

  ~~~
  if (raid_bdev->num_base_bdevs_operational < raid_bdev->min_base_bdevs_operational) {
   /* There is not enough base bdevs to keep the raid bdev operational. */
   raid_bdev_deconfigure(raid_bdev, base_info->remove_cb, base_info->remove_cb_ctx);
  ~~~

- `schema/schema.yaml` lines 4826-4827

  ~~~
  - name: bdev_raid_remove_base_bdev
   description: Remove base bdev from existing raid bdev.
  ~~~


### Q7-grow-replace. Can a raid1 be created with one member and later grown to two or three? Can a full 3-member raid1 get a 4th member so a member is replaced before the old one is removed? Is there a replace operation or hot spare support?

**Answer.** No to all. raid1 needs at least two members at creation and every named member must be present before it goes online. The slot count is fixed for the array's life; a full array answers 'no empty slot found'. There is no replace RPC, and the SPARE state is defined but never used. A member can only be replaced by removing it first, so a 3-member array runs on two copies for the whole copy. Only one rebuild can run per array. SPDK's own test works around the creation rule by creating the raid1 with a null bdev as placeholder, deleting it and adding the real bdev.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work. dnv's repair keeps the old leg in the array while md copies onto the new one. Either create every group with a spare fourth slot through a placeholder (stock code, but the placeholder counts as in sync until removed), or add 'create with missing slots' and 'replace' to the module (moderate). Single-leg groups cannot be raid1 at all.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 621-622

  ~~~
  .base_bdevs_min = 2,
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1556-1557

  ~~~
  if (num_base_bdevs < module->base_bdevs_min) {
   SPDK_ERRLOG("At least %u base devices required for %s\n",
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3656-3657

  ~~~
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
   raid_bdev->bdev.name, name);
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 453

  ~~~
  RAID_SB_BASE_BDEV_SPARE = 3,
  ~~~

- `test/bdev/bdev_raid.sh` lines 1125

  ~~~
  # Create three base bdevs with one null bdev to be replaced later
  ~~~

- `dnv/doc/llm/glossary.md` lines 537

  ~~~
  the primary adds the new leg to the running array, md copies onto it, and the finish puts it in the bad leg's place
  ~~~


### Q8. Resize: what happens when the base bdevs grow; can raid1 grow online?

**Answer.** Yes, online. A base bdev resize event makes raid1 recompute its size as the minimum over present members of (block count minus data_offset); if that changed, the raid bdev's block count is updated in place and data_size and raid_size are rewritten in the superblock. So the array grows only after all members have grown. Shrinking is refused while the bdev is open, which it always is. The added region is not synchronised between members (nothing in the resize path starts a process). Upstream tests cover it with lvols as members, including the size surviving re-assembly. The lvstore on top must then be grown with its own RPC.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports slice growth: grow the three DN lvols, then the lvstore. Minor caveat: never-written regions are not identical across members, as at creation.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 600

  ~~~
  min_blockcnt = spdk_min(min_blockcnt, base_bdev->blockcnt - base_info->data_offset);
  ~~~

- `module/bdev/raid/raid1.c` lines 607

  ~~~
  rc = spdk_bdev_notify_blockcnt_change(&raid_bdev->bdev, min_blockcnt);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2489-2490

  ~~~
  sb->raid_size = raid_bdev->bdev.blockcnt;
  raid_bdev_write_superblock(raid_bdev, raid_bdev_resize_write_sb_cb, NULL);
  ~~~

- `lib/bdev/bdev.c` lines 5800-5802

  ~~~
  /* bdev has open descriptors */
  if (!TAILQ_EMPTY(&bdev->internal.open_descs) &&
   bdev->blockcnt > size) {
  ~~~

- `test/bdev/bdev_raid.sh` lines 968-969

  ~~~
  # After the passthru bdev is re-created, the RAID bdev should start from
  # superblock and its size should be the same as after it was resized.
  ~~~


### Q9-compare. dm-clone semantics compared with raid1 plus rebuild as implemented here.

**Answer.** Alike: the target is filled in the background while IO is served, and reads of uncopied regions come from the source. Different: (1) raid1 always writes the source: above the offset host writes go only to the source, below it to both; dm-clone never writes it. (2) Progress is one in-memory linear offset, not a persistent per-region bitmap. (3) Nothing can be skipped by discard or a supplied bitmap. (4) Creation trusts all members as identical; 'source plus empty destination' needs the placeholder dance. (5) With a superblock each member's data starts 1 MiB in, so a raw existing device can only be a member with superblock=false, which persists nothing. (6) raid1 cannot be unwrapped when done; a one-member raid1 stays in the IO path.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** The plan's sentence 'use spdk raid1 to replace dm-clone' holds only for part of what dm-clone does for dnv, and it loses restart safety and region skipping unless they are built.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 283-285

  ~~~
  if (raid_bdev->base_bdev_info[i].is_configured == false ||
   raid_bdev->base_bdev_info[i].is_process_target == true) {
   continue;
  ~~~

- `module/bdev/raid/raid1.c` lines 296-297

  ~~~
  if (base_ch == NULL) {
   /* skip a missing base bdev's slot */
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3057

  ~~~
  if (process->window_offset == raid_bdev->bdev.blockcnt) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3519

  ~~~
  data_offset = RAID_BDEV_MIN_DATA_OFFSET_SIZE / spdk_bdev_get_data_block_size(bdev);
  ~~~

- `dnv/doc/llm/glossary.md` lines 295

  ~~~
  a region the skip bitmap lets the agent discard needs no copy
  ~~~


### Q9-case-a. Case (a), moving a leg to a new disk node while the leg is in use: what must be changed or added; does it fit raid1's model?

**Answer.** It fits when done on the CN as member replacement in the slice's raid1: add the new leg, rebuild, drop the old. To build or change: replace-before-remove (a spare slot via placeholder, or create-with-missing-slot and a replace operation), otherwise the slice runs on two copies during the move; rebuild offset saved in the superblock with resume after CN restart or failover; optionally a skip bitmap; the examine guards. Data then flows DN to CN to DN, not DN to DN. Doing it dm-clone style on the destination DN (raid1 of remote old side plus local lvol, no superblock) does not fit: the old side must stay writable throughout, whereas dnv fences it today; nothing survives a DN restart; a naive re-create would trust the half-copied side.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Workable with moderate source work, but it changes dnv's migration protocol (the copy moves from the destination DN to the CN and the leg's identity changes in the array) and gives no move mechanism for non-redundant single-leg groups.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3656

  ~~~
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2723-2725

  ~~~
  if (raid_bdev->superblock_enabled) {
   spdk_thread_send_msg(spdk_thread_get_app_thread(),
   raid_bdev_process_finish_write_sb,
  ~~~

- `module/bdev/raid/raid1.c` lines 621

  ~~~
  .base_bdevs_min = 2,
  ~~~

- `dnv/doc/llm/glossary.md` lines 395

  ~~~
  the cutover has the source side fence its per-CN paths and export its side device to the destination disk node, whose dm-clone serves the leg while it pulls the bytes
  ~~~

- `dnv/doc/llm/architecture.md` lines 7151-7152

  ~~~
  with two paths; ANA moved IO onto the destination path, whose dm-clone
  pulls from the source. The leg wrappers are untouched by the switch.*
  ~~~


### Q9-case-b. Case (b), copying a volume of another pool (a read-only origin) into a new thin volume on a controller node: what must be changed or added; does it fit?

**Answer.** It does not fit. Needed in the raid module: a source member that is never written (today every member gets every write, and a member whose write fails is kicked out); host writes to uncopied regions sent to the destination only, which a single offset cannot express, hence a per-region bitmap used by reads, by writes (copy-before-write for partial regions) and by the copier; persistence of that bitmap with crash ordering, with no superblock area available on a raw source; skip-bitmap and discard input; a way to end and unwrap; hole handling, since rebuild writes every block and would fully allocate a thin destination. That is a new clone module. The tree has lvol external-snapshot clones (bdev_lvol_clone_bdev) with inflate, decouple and shallow copy, whose documented semantics match this case.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Do not plan raid1 for this case. Evaluate the lvol external-snapshot route first (I read only the RPC descriptions; the lvol investigator should confirm limits); otherwise budget a new vbdev module.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 59-61

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  if (base_info) {
   raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/raid1.c` lines 536-538

  ~~~
  ret = raid_bdev_writev_blocks_ext(process_req->target, process_req->target_ch,
   raid_io->iovs, raid_io->iovcnt,
   raid_io->offset_blocks, raid_io->num_blocks,
  ~~~

- `schema/schema.yaml` lines 4562-4564

  ~~~
  Create a logical volume based on an external snapshot bdev. The external snapshot bdev
  is a bdev that will not be written to by any consumer and must not be an lvol in the
  lvstore as the clone.
  ~~~

- `schema/schema.yaml` lines 4635-4636

  ~~~
  Inflate a logical volume. All unallocated clusters are allocated and copied from the parent or zero filled
  if not allocated in the parent. Then all dependencies on the parent are removed.
  ~~~

- `schema/schema.yaml` lines 4709

  ~~~
  Start a shallow copy of an lvol over a given bdev. Only clusters allocated to the lvol will be written on the bdev.
  ~~~

- `dnv/doc/llm/glossary.md` lines 79

  ~~~
  a pull of an external NVMe-oF namespace into a local thin device through a dm-clone on the primary cntlr
  ~~~


### Q10-identity. Identity: what ties members to an array, and how are the raid bdev's own UUID and name set?

**Answer.** The array's identity is the uuid in the superblock, which is also the raid bdev's UUID: taken from bdev_raid_create's optional uuid parameter, else generated. The name is stored in the superblock too (63 characters at most). On assembly the array is re-created with that stored name and uuid, so it looks the same on whichever node assembles it; a clash with an existing raid bdev name makes assembly fail with -EEXIST. Members are tied by the base bdev UUID stored per slot and compared with the bdev's UUID at examine. For NVMe-oF members that is the remote namespace's NGUID or UUID, which SPDK's target defaults to the exported bdev's UUID, so a DN lvol's UUID identifies the member on every CN.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. The control plane must pick raid names that are unique per SPDK process and should pass the uuid itself.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1715-1717

  ~~~
  if (superblock_enabled && spdk_uuid_is_null(uuid)) {
   /* we need to have the uuid to store in the superblock before the bdev is registered */
   spdk_uuid_generate(&raid_bdev->bdev.uuid);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3690-3691

  ~~~
  rc = _raid_bdev_create(sb->name, (sb->strip_size * sb->block_size) / 1024, sb->num_base_bdevs,
   sb->level, true, &sb->uuid, &raid_bdev);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3887

  ~~~
  if (spdk_uuid_compare(&sb_base_bdev->uuid, spdk_bdev_get_uuid(bdev)) == 0) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1534-1536

  ~~~
  if (raid_bdev_find_by_name(name) != NULL) {
   SPDK_ERRLOG("Duplicate raid bdev name found: %s\n", name);
   return -EEXIST;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4717-4718

  ~~~
  } else {
   memcpy(&disk->uuid, nsdata->nguid, sizeof(disk->uuid));
  ~~~

- `lib/nvmf/subsystem.c` lines 2644-2645

  ~~~
  if (spdk_uuid_is_null(&opts.uuid)) {
   opts.uuid = *spdk_bdev_get_uuid(ns->bdev);
  ~~~

- `lib/nvmf/subsystem.c` lines 2651

  ~~~
  memcpy(opts.nguid, spdk_bdev_get_uuid(ns->bdev), sizeof(opts.nguid));
  ~~~


### Q10-ownership. Could two SPDK processes on different machines assemble the same array at the same time from the same remote members; is there any ownership or lock record?

**Answer.** Yes they could, and nothing records ownership. The superblock has no owner, host, lock or heartbeat field, and the only claim is inside one process. Auto-examine is on by default, so any SPDK process that attaches all members assembles the array without being asked, rewrites the superblock (seq+1) and registers the bdev; the lvol module's examine would then load the lvstore on it. Two processes doing this both write seq+1; equal sequence numbers are not compared, so it goes undetected. With auto-examine turned off (bdev_set_options), nothing assembles until bdev_examine is called for a bdev, once per registration.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Standby cntlrs must not attach a slice's legs unless auto-examine is off; with it off the Go agent must drive assembly step by step, which also gives it the point to intervene before the lvstore loads. Fencing at the DNs before promotion stays mandatory (other areas). An owner or epoch stamp in the superblock would be a cheap added guard.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~

- `lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE true
  ~~~

- `lib/bdev/bdev.c` lines 724-727

  ~~~
  if (g_bdev_opts.bdev_auto_examine) {
   return true;
  } else {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3858

  ~~~
  if (sb->seq_number > raid_bdev->sb->seq_number) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3873

  ~~~
  } else if (sb->seq_number < raid_bdev->sb->seq_number) {
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1799

  ~~~
  _vbdev_lvs_examine(bdev, req, vbdev_lvs_load);
  ~~~

- `lib/bdev/bdev.c` lines 845-847

  ~~~
  if (g_bdev_opts.bdev_auto_examine) {
   SPDK_ERRLOG("Manual examine is not allowed if auto examine is enabled\n");
   return -EINVAL;
  ~~~


### X-sb-write-fail-hang. (extra) What happens if the superblock write fails while a member is being removed from an online array?

**Answer.** The removal path quiesces the whole raid bdev, updates the superblock, and unquiesces only on the success path. If the superblock write fails on any surviving member, the callback logs 'Failed to write raid bdev superblock', reports the removal as failed and returns without unquiescing. The raid bdev then stays quiesced: all IO is parked in the bdev layer without end, and later removals queue behind the stuck quiesce. The member stays configured in memory although the in-memory superblock already marks it. It takes a second member failing the superblock write shortly after the first failed a data write (members already scheduled for removal are skipped).

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Risk: an IO hang where an error or a degraded array is expected, when two DNs misbehave within a short time. Small source fix; it belongs with the ack-gating change. The code path is verified by reading; it was not run.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2144-2148

  ~~~
  if (status != 0) {
   SPDK_ERRLOG("Failed to write raid bdev '%s' superblock: %s\n",
   raid_bdev->bdev.name, spdk_strerror(-status));
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2147-2148

  ~~~
  raid_bdev_remove_base_bdev_done(base_info, status);
  return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2126-2127

  ~~~
  spdk_bdev_unquiesce(&raid_bdev->bdev, &g_raid_if, raid_bdev_remove_base_bdev_on_unquiesced,
   base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2065-2066

  ~~~
  assert(base_info->remove_scheduled);
  base_info->remove_scheduled = false;
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 343-345

  ~~~
  if (!success) {
   SPDK_ERRLOG("Failed to save superblock on bdev %s\n", bdev_io->bdev->name);
   status = -EIO;
  ~~~


### X-claim-conflict. (extra) Can one bdev be a raid member and an NVMe-oF namespace at the same time in one SPDK process?

**Answer.** No. The raid module opens each base bdev for write and takes an exclusive claim. The NVMe-oF target also opens a namespace's bdev for write and takes an exclusive claim. A write open of a claimed bdev is refused with -EPERM, and so is a claim on a claimed bdev, so whichever comes second fails. In the reviewer's reading the owning CN's slice lvol must be both: a member of that CN's own raid0 and a namespace exported to the other CNs. That cannot be configured with stock code.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the multi-active layout as drawn. Ways out: the owning CN reaches its own slice lvol through an NVMe/TCP loopback to its own target (an upstream test does a loopback of this kind; it costs a TCP hop on local IO), or change raid and nvmf to shared claims in source (small, but it touches the bdev claim model).

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3475

  ~~~
  rc = spdk_bdev_open_ext(base_info->name, true, raid_bdev_event_base_bdev, NULL, &desc);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3494-3496

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  if (rc != 0) {
   SPDK_ERRLOG("Unable to claim this bdev as it is already claimed\n");
  ~~~

- `lib/nvmf/subsystem.c` lines 2591

  ~~~
  rc = spdk_bdev_open_ext_v2(bdev_name, true, nvmf_ns_event, ns, &open_opts, &ns->desc);
  ~~~

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `lib/bdev/bdev.c` lines 8949-8950

  ~~~
  if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
   LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~

- `lib/bdev/bdev.c` lines 9500-9501

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
   LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~

- `test/bdev/bdev_raid.sh` lines 1038

  ~~~
  # Connect back to own NVMe-oF target to create local controller
  ~~~


### X-raid0-member-loss. (extra) What does the raid module do with a raid0 when one member bdev is removed?

**Answer.** raid0 declares no redundancy, so its minimum equals its member count, and removing any base bdev deconfigures the array ('This raid bdev does not tolerate removing a base bdev'): the raid0 bdev is unregistered and the array is left 'offline'. It does not come back by itself when the member returns, because examine without superblock only serves arrays in 'configuring'; it has to be deleted and created again. raid0 does not drop a member on IO errors, only when the member bdev itself is removed. In the plan each CN's raid0 has members reached through other CNs, so if bdev_nvme deletes such a member after a controller loss, the host-facing namespace disappears on every other CN (this consequence is my reasoning).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: keep the member bdev registered across a peer CN's failure (bdev_nvme reconnect settings, or a second path to the standby), or have the agent rebuild the raid0 and re-add the namespace after promotion. It belongs to the multi-active design; reported here because it is the generic removal path.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2334-2336

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
   /* This raid bdev does not tolerate removing a base bdev. */
   raid_bdev->num_base_bdevs_operational--;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1576

  ~~~
  min_operational = num_base_bdevs;
  ~~~

- `module/bdev/raid/raid0.c` lines 437-439

  ~~~
  static struct raid_bdev_module g_raid0_module = {
   .level = SPDK_BDEV_RAID_LEVEL_RAID0,
   .base_bdevs_min = 1,
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3729-3730

  ~~~
  if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING || raid_bdev->sb != NULL) {
   continue;
  ~~~

- `test/bdev/bdev_raid.sh` lines 327-328

  ~~~
  if ! has_redundancy $raid_level; then
   expected_state="offline"
  ~~~


### X-observability. (extra) What can the control plane see and decide through the raid RPCs?

**Answer.** bdev_raid_get_bdevs reports the array state, discovered and operational counts, the rebuild target with progress, and per slot the name, uuid, is_configured, data_offset and data_size. It does not show seq_number or the per-member superblock state (MISSING or FAILED); there is no RPC that reads a bdev's raid superblock; and the module sends no notifications, so failures and rebuild completion must be polled. raid1's minimum is fixed at one operational member: it keeps accepting writes on a single copy, and an unrecoverable read error on the last member fails that member and takes the array offline.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** dnv's agent reads md superblocks itself today to decide forced start and to check identity; under SPDK it cannot open a member, so a superblock-dump RPC must be added (small). Decide whether single-copy writes are wanted or a 2-of-3 minimum, which needs a small source change.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1131-1133

  ~~~
  spdk_json_write_named_uuid(w, "uuid", &base_info->uuid);
  spdk_json_write_named_bool(w, "is_configured", base_info->is_configured);
  spdk_json_write_named_uint64(w, "data_offset", base_info->data_offset);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1115-1117

  ~~~
  spdk_json_write_named_object_begin(w, "progress");
  spdk_json_write_named_uint64(w, "blocks", offset);
  spdk_json_write_named_uint32(w, "percent", offset * 100.0 / raid_bdev->bdev.blockcnt);
  ~~~

- `module/bdev/raid/*.c` lines all

  ~~~
  grep -n 'spdk_notify' : no match
  ~~~

- `module/bdev/raid/raid1.c` lines 622

  ~~~
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `module/bdev/raid/raid1.c` lines 184-185

  ~~~
  base_info = raid1_get_read_io_base_bdev(raid_io);
  raid_bdev_fail_base_bdev(base_info);
  ~~~

- `dnv/doc/llm/glossary.md` lines 645

  ~~~
  The cn agent's own read of a member's md superblock area
  ~~~


## Work the plan needs (reader's list)

- Crash consistency for raid1 (source): a write-intent bitmap or journal on the members, a dirty marker in the superblock, and a resync process at assembly. Large; it adds a metadata write to the write path.
- Ack gating (source): hold a write's completion until the membership change is durable on the surviving members; treat a failed superblock write as that member's failure; add the missing unquiesce on the error path. Moderate.
- Delta rebuild for a returning member (source), sharing the bitmap of the first item. Large together with it.
- A forced degraded-start RPC and a superblock-dump RPC (seq_number, per-member state), so the Go agent can apply dnv's existing gate and forced-start rules. Small to moderate.
- Rebuild checkpoint in the superblock with resume and automatic restart after a CN restart or failover. Moderate. Optional: skip regions the lvstore does not use, through a bitmap input.
- Member replacement that keeps three copies: create with missing slots, a replace operation or a spare slot, and more than one rebuild at a time. Moderate. Stopgap with stock code: a null-bdev placeholder at creation.
- Guards in the examine re-add path (rebuild running, slot occupied). Small. Until then run with auto-examine disabled.
- Control plane: auto-examine off with explicit bdev_examine and add per step; unique raid names and explicit uuids; 'early fail' of dead legs with bdev_raid_remove_base_bdev; polling of bdev_raid_get_bdevs since there are no events; rebuild scheduling, retry and bandwidth limits; never attach a slice's legs on a standby before the old owner is fenced.
- Resolve the claim conflict for a slice lvol that is both a local raid0 member and an exported namespace: NVMe/TCP loopback, or shared claims in source.
- For the clone case (read-only origin into a thin volume) use lvol external-snapshot clones if they hold up, else write a new clone vbdev; do not extend raid1 for it. Decide how non-redundant single-leg groups are moved, since they cannot be raid1.
- Tests: fault injection and kill -9 runs of raid1 over NVMe/TCP members with data verification. Upstream has no unclean-stop test, and its one raid1-over-NVMe-oF test only checks that the process does not crash.

## Risks (reader's list)

- Silent mirror divergence after any unclean CN stop, with the lvstore metadata sitting on top of it; stale reads of acknowledged writes after a failover that fences the DNs one by one.
- Correlated loss of a CN and one DN leaves a slice that cannot be started, because there is no forced degraded start.
- Every DN outage or rolling DN upgrade costs full copies of all its legs. Slices run on two copies for hours, or on one copy after a double loss because only one rebuild runs per array.
- Examine re-add during a rebuild: a debug build aborts the whole data plane process; a release build can start a second rebuild or persist the wrong member uuid (code trace, not run).
- IO hang, not an error, when a superblock write fails during a member removal.
- dnv would maintain a fork of a data-integrity-critical module with little upstream activity (one raid changelog entry between v24.05 and v26.09) and thin failure testing, in place of md, which has the missing features. 'We can modify the source easily' holds for small fixes, not for bitmap, resync and ack gating.
- A forced-start feature removes the 'stale member cannot start alone' protection unless the control plane holds the authoritative member set.
- raid1 keeps accepting writes on a single surviving copy (minimum fixed at 1), and an unrecoverable read error on the last member takes the array offline.
- A host FLUSH cannot pass through an lvol layer: lvol bdevs do not support FLUSH (module/bdev/lvol/vbdev_lvol.c:843-859) and the raid bdev reports no write cache (bdev_raid.c:1634). Durability on DN power loss then depends on the disks.
- Read-error repair writes the data back to the member without any range lock (raid1.c:97-126), so it can race with a host write to the same blocks; with network members transient read errors are common. Inferred, not run.
- Many rebuilds at once after a DN returns: 16 MiB of pinned memory per rebuild and no throttle across arrays.

## Questions the reader could not settle

- Does bdev_nvme keep a member bdev registered through a DN outage (then the member is failed by IO errors and never re-examined) or delete it (recorded MISSING and re-examined on return)? This decides which raid paths fire. Other area.
- How does the lvstore (blobstore) behave when a metadata page differs between mirrors after a crash? Not checked.
- Does Linux md really hold a write's completion until the member failure is in its superblock? I stated it from memory; it decides whether today's dnv has a guarantee that SPDK raid1 lacks.
- Is the raid1 delta-bitmap patch set in Longhorn's SPDK fork real, usable under its licence and portable to 26.09? From memory, unverified.
- Rebuild throughput over NVMe/TCP with 1 MiB windows at depth 1, and the effect of a larger window on host latency: needs measurement.
- Are new or never-written regions of thick DN lvols zeroed? It matters because raid1 never syncs at creation or after growth.
- Is the release-build outcome of the two examine re-add cases as I traced it? I read the code; nothing was run.
- Does the plan want writes to continue on one surviving replica (what md and SPDK raid1 do) or to stop below two of three (Ceph's default)?
- With auto-examine off, is one bdev_examine per registration enough for every re-assembly the agent needs (for example after bdev_raid_delete that keeps the superblock), or must it detach and re-attach the members each time?
