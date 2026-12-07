# Re-check: SPDK raid1 durability claims

| | |
|---|---|
| Part of | Round 2: adversarial re-check of round 1 claims against SPDK 26.09 source |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-wf_0ad4a0ba-950.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## Verdicts

### R1.1: confirmed (confidence high)

**Claim as tested.** A raid1 write is completed to the caller with SUCCESS if at least one member write succeeded (FAILED only if every member failed or is missing), and raid1 keeps running and accepting writes with a single remaining member. Pointers: module/bdev/raid/raid1.c:278-312, 52-69; module/bdev/raid/bdev_raid.c:696-718; raid1.c:615-625.

**Correction or qualification.** Holds for the normal path. Qualifications: (1) a member is failed only when its write completes with an error. If the submit call itself returns an error other than -ENOMEM, that member and all later ones are counted as failed without being written and without being failed; the write still returns SUCCESS if an earlier member succeeded, and FAILED if it was the first member, even with healthy members left. (2) During a rebuild a write that straddles the rebuild offset runs as two parts; each part needs one success, possibly on different members. (3) SUCCESS carries no sign that a member was lost.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid1.c` lines 286-288

  ~~~
  if (raid_io->base_bdev_io_submitted == 0) {
  raid_io->base_bdev_io_remaining = raid_bdev->num_base_bdevs;
  raid_bdev_io_set_default_status(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 708-710

  ~~~
  if (status != raid_io->base_bdev_io_status_default) {
  raid_io->base_bdev_io_status = status;
  }
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 67-69

  ~~~
  raid_bdev_io_complete_part(raid_io, 1, success ?
  SPDK_BDEV_IO_STATUS_SUCCESS :
  SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 297-299

  ~~~
  /* skip a missing base bdev's slot */
  raid_io->base_bdev_io_submitted++;
  raid_bdev_io_complete_part(raid_io, 1, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 622

  ~~~
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2069-2071

  ~~~
  raid_bdev->num_base_bdevs_operational--;
  if (raid_bdev->num_base_bdevs_operational < raid_bdev->min_base_bdevs_operational) {
  /* There is not enough base bdevs to keep the raid bdev operational. */
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 313-315

  ~~~
  base_bdev_io_not_submitted = raid_bdev->num_base_bdevs -
  raid_io->base_bdev_io_submitted;
  raid_bdev_io_complete_part(raid_io, base_bdev_io_not_submitted,
  ~~~

- `spdk-26.09/test/unit/lib/bdev/raid/raid1.c/raid1_ut.c` lines 291, 307

  ~~~
  /* all except first completion failed */
  CU_ASSERT(g_io_status == SPDK_BDEV_IO_STATUS_SUCCESS);
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 910, 913

  ~~~
  # RAID levels with redundancy should handle the errors and not show any failures
  [[ "$fail_per_s" = "0.00" ]]
  ~~~


### R1.2: confirmed (confidence high)

**Claim as tested.** When a member's write fails, the record of that failure in the surviving members' superblocks is written only AFTER the triggering write (and every other in-flight write) has been completed to its caller. Reason given: the failure is posted to the app thread, the removal begins with spdk_bdev_quiesce() on the whole raid bdev, quiesce waits for outstanding IO, and the superblock is changed only in the quiesce callback. Consequence claimed: if the process crashes between the acknowledgement and the superblock write, all superblocks are equal and still list the stale member as CONFIGURED, so the next assembly takes it as in sync. Pointers: raid1.c:52-69; bdev_raid.c:2400-2422, 2155-2200; lib/bdev/bdev.c around 10780-10900 (quiesce / lba range lock).

**Correction or qualification.** Holds. The failure handler runs inline when the failing completion is already on the app thread, but quiesce is always asynchronous and waits for the IO, so the order is the same. Qualifications on the consequence: (1) the stale member must be present at the next start. An array assembled from superblocks goes online only when every member listed as CONFIGURED is present, so if the stale member is absent the array stays 'configuring' and exports nothing. (2) If one surviving member received the new superblock before the crash, assembly uses that newer copy and leaves the stale member out. (3) The superblock is off by default; without it nothing is recorded.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid1.c` lines 59-61

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  if (base_info) {
  raid_bdev_fail_base_bdev(base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2418

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2197-2198

  ~~~
  return spdk_bdev_quiesce(&base_info->raid_bdev->bdev, &g_raid_if,
  raid_bdev_remove_base_bdev_on_quiesced, base_info);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 10830-10832

  ~~~
  /* The range is now in the locked_ranges, so no new IO can be submitted to this
   * range.  But we need to wait until any outstanding IO overlapping with this range
   * are completed.
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 10834-10835, 10842

  ~~~
  TAILQ_FOREACH(bdev_io, &ch->io_submitted, internal.ch_link) {
  if (bdev_io_range_is_locked(bdev_io, range)) {
  ctx->poller = SPDK_POLLER_REGISTER(bdev_lock_lba_range_check_io, i, 100);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8035, 8050

  ~~~
  bdev_ch_remove_from_io_submitted(bdev_io);
  _bdev_io_complete(bdev_io);
  ~~~

- `spdk-26.09/lib/thread/thread.c` lines 2719

  ~~~
  spdk_thread_send_msg(i->cur_thread, _call_channel, i);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2177-2178, 2183

  ~~~
  if (base_info->is_failed) {
  sb_base_bdev->state = RAID_SB_BASE_BDEV_FAILED;
  raid_bdev_write_superblock(raid_bdev, raid_bdev_remove_base_bdev_write_sb_cb, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3709-3711

  ~~~
  if (sb_base_bdev->state == RAID_SB_BASE_BDEV_CONFIGURED) {
  spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  raid_bdev->num_base_bdevs_operational++;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3365-3366

  ~~~
  if (raid_bdev->num_base_bdevs_discovered == raid_bdev->num_base_bdevs_operational) {
  rc = raid_bdev_configure(raid_bdev, raid_bdev_configure_cb, base_info);
  ~~~


### R1.3: confirmed (confidence high)

**Claim as tested.** The raid module has no mechanism that makes raid1 members consistent again after an unclean stop: no dirty flag, write-intent bitmap, journal or resync; assembly from superblocks compares no data; and raid1 picks the member for each read by load, so a block whose write was in flight at the crash can read differently from one read to the next. Pointers: module/bdev/raid/bdev_raid_sb.c:83; module/bdev/raid/bdev_raid.h:16-20; raid1.c:215-240; bdev_raid.c:3700-3715. Search the raid module yourself.

**Correction or qualification.** Holds. Details: the superblock's state and flags fields are never written or read. Rebuild is the only background process; it runs only for a member being added or re-added and copies the whole device from block 0. Read choice is per IO channel: the member with the fewest outstanding read blocks, ties to the lowest slot. With one read at a time the same member answers every time; the difference shows under concurrent reads, on another thread's channel, or after that member drops out. The only repair in the IO path follows a read error (read another member, write the data back).

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid_sb.c` lines 83

  ~~~
  /* TODO: sb->state */
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 16-18

  ~~~
  enum raid_process_type {
  RAID_PROCESS_NONE,
  RAID_PROCESS_REBUILD,
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 205-207

  ~~~
  /* In the future we may have other types of processes which don't use a target bdev,
   * like data scrubbing or strip size migration. Until then, expect that there always is
   * a process target. */
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-230

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  read_blocks_min = raid1_ch->read_blocks_outstanding[i];
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3858, 3873, 3878

  ~~~
  if (sb->seq_number > raid_bdev->sb->seq_number) {
  } else if (sb->seq_number < raid_bdev->sb->seq_number) {
  sb = raid_bdev->sb;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3352, 3354

  ~~~
  base_info->is_configured = true;
  raid_bdev->num_base_bdevs_discovered++;
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 144-145

  ~~~
  /* try to correct the read error by writing data read from the other base bdev */
  raid1_correct_read_error(raid_io);
  ~~~

- `spdk-26.09/doc/bdev.md` lines 490-491

  ~~~
  For RAID levels with redundancy
  (1 and 5F) degraded operation and rebuild are supported.
  ~~~


### R1.4: confirmed (confidence high)

**Claim as tested.** If the superblock write fails while a member is being removed from an online array, the raid bdev is left quiesced: that error path never calls spdk_bdev_unquiesce(), so all IO stays parked until the application restarts. Pointers: bdev_raid.c:2040-2200 (raid_bdev_remove_base_bdev_write_sb_cb, raid_bdev_remove_base_bdev_done and what it calls).

**Correction or qualification.** Holds, and is easier to reach than the wording suggests. While the array is quiesced the superblock write is the only IO sent to the remaining members; if one of them fails it, the callback only records -EIO and that member is not failed, so a second member failing during the first one's removal hangs the array instead of degrading it. Early errors inside raid_bdev_write_superblock (-ENOMEM, -EINVAL) take the same path. Afterwards any later removal's quiesce request queues behind the stuck one, parked IO is not aborted, and unregistering or deleting the raid bdev waits for the unlock, so a clean shutdown probably hangs too (read from code, not run).

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2144, 2147-2148

  ~~~
  if (status != 0) {
  raid_bdev_remove_base_bdev_done(base_info, status);
  return;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2066, 2077-2078

  ~~~
  base_info->remove_scheduled = false;
  if (base_info->remove_cb != NULL) {
  base_info->remove_cb(base_info->remove_cb_ctx, status);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2389-2391

  ~~~
  if (status != 0) {
  SPDK_WARNLOG("Failed to remove base bdev %s\n", base_info->name);
  base_info->is_failed = false;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2126-2127

  ~~~
  spdk_bdev_unquiesce(&raid_bdev->bdev, &g_raid_if, raid_bdev_remove_base_bdev_on_unquiesced,
  base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid_sb.c` lines 343-345

  ~~~
  if (!success) {
  SPDK_ERRLOG("Failed to save superblock on bdev %s\n", bdev_io->bdev->name);
  status = -EIO;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 3864-3866

  ~~~
  if (bdev_io_range_is_locked(bdev_io, range)) {
  TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
  return;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 10952, 10957

  ~~~
  if (bdev_lba_range_overlaps_tailq(&ctx->range, &bdev->internal.locked_ranges)) {
  TAILQ_INSERT_TAIL(&bdev->internal.pending_locked_ranges, &ctx->range, tailq);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8766-8767

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.locked_ranges)) {
  /* Unregister will be continued after all ranges are unlocked. */
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 5069-5070

  ~~~
  bdev_abort_all_nomem_io(ch);
  bdev_abort_all_buf_io(mgmt_ch, ch);
  ~~~

- `spdk-26.09/test/unit/lib/bdev/raid/bdev_raid.c/bdev_raid_ut.c` lines 219-221

  ~~~
  raid_bdev_write_superblock(struct raid_bdev *raid_bdev, raid_bdev_write_sb_cb cb, void *cb_ctx)
  {
  cb(0, raid_bdev, cb_ctx);
  ~~~


### R1.5: confirmed (confidence high)

**Claim as tested.** During a rebuild, IO in the already-rebuilt range uses a "processed" raid channel that is a plain calloc'ed struct rather than an io_channel context; raid1's write-error path passes that pointer to raid_bdev_channel_get_base_info(), which converts it back to an spdk_io_channel by pointer arithmetic and dereferences it, so a member write error in that situation reads invalid memory (likely a crash). Pointers: bdev_raid.c:140-290 and 870-885; raid1.c:52-69; lib/thread/thread.c around 2570-2590 (spdk_io_channel_from_ctx).

**Correction or qualification.** Holds as a memory-safety defect. struct spdk_io_channel is 96 bytes, so the code reads a pointer from 88 bytes before the calloc'ed block and follows it. The result is undefined: a crash is the likely outcome, but the lookup can also return NULL or a bogus pointer, and then the failed member is not failed and stays in the mirror, or the failure handler is run on garbage. It applies to write, unmap and flush errors on any member, including the rebuild target, and to the second part of a write split at the rebuild offset. The raid1 unit test replaces this lookup with a stub, so the path is untested.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 215, 219

  ~~~
  raid_ch_processed = calloc(1, sizeof(*raid_ch_processed));
  raid_ch->process.ch_processed = raid_ch_processed;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 879-880

  ~~~
  /* Use the child channel, which corresponds to the already processed range */
  raid_io->raid_ch = raid_ch->process.ch_processed;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 636

  ~~~
  raid_io->raid_ch = raid_io->raid_ch->process.ch_processed;
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 56, 59

  ~~~
  if (!success) {
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 157-158

  ~~~
  struct spdk_io_channel *ch = spdk_io_channel_from_ctx(raid_ch);
  struct raid_bdev *raid_bdev = spdk_io_channel_get_io_device(ch);
  ~~~

- `spdk-26.09/lib/thread/thread.c` lines 2581

  ~~~
  return (struct spdk_io_channel *)((uint8_t *)ctx - sizeof(struct spdk_io_channel));
  ~~~

- `spdk-26.09/lib/thread/thread.c` lines 2593

  ~~~
  return ch->dev->io_device;
  ~~~

- `spdk-26.09/include/spdk/thread.h` lines 173

  ~~~
  #define SPDK_IO_CHANNEL_STRUCT_SIZE	96
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 365

  ~~~
  raid1_write_bdev_io_completion(bdev_io, success, cb_arg);
  ~~~

- `spdk-26.09/test/unit/lib/bdev/raid/common.c` lines 291-293

  ~~~
  raid_bdev_channel_get_base_info(struct raid_bdev_io_channel *raid_ch, struct spdk_bdev *base_bdev)
  {
  return base_bdev->ctxt;
  ~~~


### R1.6: confirmed (confidence high)

**Claim as tested.** The examine path that re-adds a returning member to an online array has no guard against a rebuild already running on another member: there is only a TODO comment and asserts, and release builds compile asserts out (-DNDEBUG). The RPC path does refuse. Pointers: bdev_raid.c:3335-3350, 3920-3935, 3620-3632; mk/spdk.common.mk around 305-312.

**Correction or qualification.** Holds. By build (read from code, not run): a debug build aborts the process on the assert; a release build makes the returning member a second rebuild target and starts a second rebuild, which overwrites raid_bdev->process and every channel's rebuild offset, target channel and processed channel while the first rebuild is still running. The RPC refusal has a small gap: raid_bdev->process is set only after the channel iteration that follows the start of a rebuild, so a second add arriving before that passes the check. The only switch that keeps the examine path from running is outside the raid module: disable bdev auto-examine globally and call bdev_examine yourself.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3341-3342

  ~~~
  if (raid_bdev->num_base_bdevs_discovered == raid_bdev->num_base_bdevs_operational &&
  base_info->is_process_target == false) {
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3343-3344, 3346

  ~~~
  /* TODO: defer if rebuild in progress on another base bdev */
  assert(raid_bdev->process == NULL);
  base_info->is_process_target = true;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3927-3929

  ~~~
  assert(base_info->is_configured == false);
  assert(sb_base_bdev->state == RAID_SB_BASE_BDEV_MISSING ||
  sb_base_bdev->state == RAID_SB_BASE_BDEV_FAILED);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3931-3932

  ~~~
  spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  SPDK_NOTICELOG("Re-adding bdev %s to raid bdev %s.\n", bdev->name, raid_bdev->bdev.name);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3626, 3629

  ~~~
  if (raid_bdev->process != NULL) {
  return -EPERM;
  ~~~

- `spdk-26.09/mk/spdk.common.mk` lines 306, 308-309

  ~~~
  ifeq ($(CONFIG_DEBUG), y)
  else
  COMMON_CFLAGS += -DNDEBUG -O2
  ~~~

- `spdk-26.09/CONFIG` lines 23

  ~~~
  CONFIG_DEBUG=n
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3153

  ~~~
  raid_bdev->process = process;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 203, 210, 219

  ~~~
  raid_ch->process.offset = process->window_offset;
  raid_ch->process.target_ch = spdk_bdev_get_io_channel(process->target->desc);
  raid_ch->process.ch_processed = raid_ch_processed;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 724-725

  ~~~
  if (g_bdev_opts.bdev_auto_examine) {
  return true;
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 826, 829

  ~~~
  # Same as above but re-add through examine
  $rpc_py bdev_passthru_create -b "spare_delay" -p "spare"
  ~~~


## Other findings of this reader

- No degraded start. An array assembled from superblocks goes online only when every member listed as CONFIGURED is present (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/module/bdev/raid/bdev_raid.c lines 3365 and 3709-3712). The module has no timer and no RPC to start without a member or to drop an absent one, and bdev_raid_create fails on bdevs that already carry a raid superblock (same file 3397-3409 and 3852-3856; /home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/test/bdev/bdev_raid.sh lines 521-523). After a crash in the R1.2 window the array stays down until the stale member returns.
- R1.4 and R1.5 end in the R1.2 window by construction. The R1.5 crash happens at the moment a member write fails during a rebuild; the R1.4 hang is cleared only by a restart, with none or only some of the surviving superblocks updated. 'Crash between acknowledgement and superblock write' is therefore the expected result of a double fault or of a fault during rebuild, not a rare race.
- Read from code, not run: if an old member is registered again (and so examined) while its replacement is rebuilding in the same slot, /home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/module/bdev/raid/bdev_raid.c lines 3926-3931 overwrite the slot's uuid with the old member's (asserts only), configure then fails on the name check (3466-3469), and the superblock written when the rebuild finishes (2629-2632) lists the old uuid as CONFIGURED. After a restart the rebuilt replacement is rejected (3892-3895) and the stale old member is accepted. A debug build aborts on the assert instead.
- Rebuild always copies the whole member from block 0, one rebuild per array, with no saved progress; the target is marked CONFIGURED in the superblock only at the end (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/module/bdev/raid/bdev_raid.c lines 3057 and 2626-2632; /home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/test/bdev/bdev_raid.sh lines 745-754). Examine runs only when a bdev is registered (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/lib/bdev/bdev.c line 9483, auto-examine defaults to true at line 45): a failed member whose bdev stays registered comes back only through bdev_raid_add_base_bdev, while re-attaching a remote controller re-registers its namespaces and enters the unguarded examine path of R1.6 with no raid RPC.
- If all members fail the same writes, each is failed in turn. Superblock writes skip members already scheduled for removal (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/module/bdev/raid/bdev_raid_sb.c line 365), so possibly nothing is recorded on disk; when the last member goes the raid bdev is unregistered (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/module/bdev/raid/bdev_raid.c lines 2070-2073) and is not assembled again until its members are registered or examined again, then all as in sync. With slightly different timing the same event ends in the R1.4 hang.
- Upstream tests do not cover these paths. Unit tests stub raid_bdev_write_superblock to always succeed, spdk_bdev_quiesce to call back at once, and the base-info lookup (/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/test/unit/lib/bdev/raid/bdev_raid.c/bdev_raid_ut.c lines 218-222 and 591-600; /home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/test/unit/lib/bdev/raid/common.c lines 290-294). /home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09/test/bdev/bdev_raid.sh has no kill-under-IO consistency check and no member error during rebuild; its raid_nvmf_uaf_test (lines 980-1116: raid1 over NVMe-oF members, no superblock, no rebuild) only checks that the target does not crash.
