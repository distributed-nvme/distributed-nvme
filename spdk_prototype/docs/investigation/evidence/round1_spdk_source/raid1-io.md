# SPDK raid1: the IO path and failure handling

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

Read in full: raid1.c, bdev_raid.c, bdev_raid_sb.c, the RPC file, the unit and functional tests. Nothing was built or run. Stock raid1 gives working 3-way mirroring: automatic eviction of a failing member, read-error repair, a superblock with member states and a sequence number, degraded running, and a full background rebuild. In-tree tests put an lvstore on raid1 and run raid1 over NVMe/TCP legs. It does not give Ceph-like guarantees. (1) A write is acknowledged when one of three members took it, and the array keeps writing on a single member. (2) The record that a member is stale is written after the write is acknowledged; a crash in between leaves a stale member that looks in sync. (3) There is no dirty flag, bitmap, resync after an unclean stop, or scrub. (4) There is no timeout: a hung leg stalls writes, and eviction itself waits for it. (5) Every returning leg costs a full copy, one at a time. (6) An array cannot start with fewer members than its superblock expects. Three defects found by reading: a superblock write failure during eviction leaves the array quiesced until restart; a second rebuild begun through examine is an unhandled TODO; the write-error path during a rebuild uses an invalid channel pointer. The plan needs the project to own raid1 and rebuild what md gives dnv today: bitmap, check, failfast, forced start.

## Findings

### Q1. Write path: how is a write sent to the members, when does it complete, and with what status on partial and total failure?

**Answer.** raid1 sends the same write to every member that has a channel, in parallel. A missing slot counts as one failed part. The write completes to the caller only when every member has answered. The default status is FAILED and any one successful member turns it into SUCCESS; it is FAILED only when all members failed or are missing. So a write can be acknowledged with one copy out of three, and a write is as slow as the slowest member. The unit test asserts that 'all except first completion failed' still gives SUCCESS.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports basic 3-way mirroring. Works against the '3 replica' goal: acknowledged does not mean two copies exist. A quorum rule would have to be added (moderate change in raid1.c plus a policy field).

**Evidence.**

- `module/bdev/raid/raid1.c` lines 286-289

  ~~~
  raid_io->base_bdev_io_remaining = raid_bdev->num_base_bdevs;
  		raid_bdev_io_set_default_status(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 708-714

  ~~~
  if (status != raid_io->base_bdev_io_status_default) {
  		raid_io->base_bdev_io_status = status;
  	}
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 712-713

  ~~~
  if (raid_io->base_bdev_io_remaining == 0) {
  		raid_bdev_io_complete(raid_io, raid_io->base_bdev_io_status);
  ~~~

- `test/unit/lib/bdev/raid/raid1.c/raid1_ut.c` lines 291-307

  ~~~
  /* all except first completion failed */
  ~~~


### Q2-trace. When a member's write fails, is the member failed and removed? Trace the code.

**Answer.** Yes. On a failed member write raid1 calls raid_bdev_fail_base_bdev, which runs on the app thread: mark is_failed, then remove the member: quiesce the whole raid bdev (wait for all in-flight IO, park new IO), set the member FAILED in the in-memory superblock, write the superblock (seq_number+1) to the remaining members only, then drop the member's channel on every thread, close it, unquiesce, and lower the operational count. A hot-removed base bdev takes the same path with state MISSING. Flush and unmap errors evict the same way. The failed member's own superblock is not updated; it is recognised later only by its lower seq_number.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: automatic eviction exists, and 'superblock first, then stop using the member' is the right order. Cost: each eviction pauses all IO of the slice for a drain plus a superblock write over the network.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 59-62

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  		if (base_info) {
  			raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2177-2183

  ~~~
  if (base_info->is_failed) {
  					sb_base_bdev->state = RAID_SB_BASE_BDEV_FAILED;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2106-2108

  ~~~
  if (raid_ch->base_channel[idx] != NULL) {
  		spdk_put_io_channel(raid_ch->base_channel[idx]);
  		raid_ch->base_channel[idx] = NULL;
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 365-368

  ~~~
  if (!base_info->is_configured || base_info->remove_scheduled) {
  ~~~


### Q2-order. Is the user's write acknowledged before or after the surviving members' superblock records the failure?

**Answer.** BEFORE. The failing completion posts the failure to the app thread and completes its part of the user write in the same function. The superblock is changed only in the quiesce callback, and the bdev layer's quiesce waits until no IO is outstanding on the raid bdev. So the superblock update cannot even start before the triggering write, and every other in-flight write, has been completed to its caller. All writes that complete between the first member error and the end of the superblock write are acknowledged as success while every on-disk superblock still lists the failed member as CONFIGURED.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the durability goal as the code stands. The fix is not a reorder: writes that a member missed must be held until the failure is durable, and holding them today would deadlock the quiesce. The eviction path must be redesigned. Significant change.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 67-69

  ~~~
  raid_bdev_io_complete_part(raid_io, 1, success ?
  				   SPDK_BDEV_IO_STATUS_SUCCESS :
  				   SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2415-2419

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2197-2198

  ~~~
  return spdk_bdev_quiesce(&base_info->raid_bdev->bdev, &g_raid_if,
  				 raid_bdev_remove_base_bdev_on_quiesced, base_info);
  ~~~

- `lib/bdev/bdev.c` lines 10830-10833

  ~~~
  /* The range is now in the locked_ranges, so no new IO can be submitted to this
  	 * range.  But we need to wait until any outstanding IO overlapping with this range
  	 * are completed.
  ~~~


### Q2-crash. If the application crashes between the acknowledgement and the superblock update, would the stale member look in sync at the next assembly?

**Answer.** Yes. After a crash in that window all three superblocks have the same seq_number and list all members CONFIGURED; assembly counts every CONFIGURED entry as operational and starts the array with all three. There is no array-level dirty flag (the superblock state field is a TODO), no write-intent bitmap, no journal and no resync at start; the only background process type is REBUILD. The stale member then serves reads, chosen by load. The same holds with no member failure at all: writes in flight at a crash may be on some members only and are never reconciled.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Blocks 'similar to Ceph'. A standby that takes over after a controller node dies assembles exactly this way. Needs a region log or bitmap plus resync at unclean start, or member state kept by the control plane. Large work.

**Evidence.**

- `module/bdev/raid/bdev_raid_sb.c` lines 83

  ~~~
  /* TODO: sb->state */
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3709-3711

  ~~~
  if (sb_base_bdev->state == RAID_SB_BASE_BDEV_CONFIGURED) {
  			spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  			raid_bdev->num_base_bdevs_operational++;
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 16-20

  ~~~
  enum raid_process_type {
  	RAID_PROCESS_NONE,
  	RAID_PROCESS_REBUILD,
  ~~~


### Q2-sb-write-failure. What happens when the superblock write of an eviction fails?

**Answer.** The array stays quiesced until the application restarts. If the superblock write fails (for example a second leg drops just then), the callback calls raid_bdev_remove_base_bdev_done and returns. The only spdk_bdev_unquiesce of the eviction path is reached after a successful superblock write. Every later IO is parked in the channel's io_locked list, which has no timeout and is drained only by an unquiesce; a later eviction queues behind the held range; unregister waits for it too. The unit tests stub the superblock write as always successful, so this path is untested. Not run here.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: must be fixed before remote legs are used. Two legs failing moments apart is the normal shape of a network fault, and during the quiesce the superblock write is the first IO to meet the second dead leg. Small code fix; the right behaviour (evict the second member too, write again) needs thought.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2144-2149

  ~~~
  raid_bdev_remove_base_bdev_done(base_info, status);
  		return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2126-2127

  ~~~
  spdk_bdev_unquiesce(&raid_bdev->bdev, &g_raid_if, raid_bdev_remove_base_bdev_on_unquiesced,
  			    base_info);
  ~~~

- `lib/bdev/bdev.c` lines 3864-3866

  ~~~
  if (bdev_io_range_is_locked(bdev_io, range)) {
  				TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
  				return;
  ~~~

- `test/unit/lib/bdev/raid/bdev_raid.c/bdev_raid_ut.c` lines 218-222

  ~~~
  raid_bdev_write_superblock(struct raid_bdev *raid_bdev, raid_bdev_write_sb_cb cb, void *cb_ctx)
  {
  	cb(0, raid_bdev, cb_ctx);
  ~~~


### Q3-select. Read path: how is the member chosen?

**Answer.** Per IO channel (per thread) raid1 keeps a counter of outstanding read blocks for each member and sends a read to the member with the fewest. Ties go to the lowest slot, so at low queue depth slot 0 gets the reads. A member being rebuilt is not read above the rebuild frontier. There is no latency measure, no locality, and no option to prefer or avoid a member.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan as it is. If a leg on the same node or rack should be preferred, a read policy must be added (small).

**Evidence.**

- `module/bdev/raid/raid1.c` lines 227-233

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  		    raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~

- `module/bdev/raid/raid1.c` lines 17-18

  ~~~
  /* Array of per-base_bdev counters of outstanding read blocks on this channel */
  	uint64_t read_blocks_outstanding[0];
  ~~~


### Q3-error. What happens on a read error (retry on another member, rewrite of the bad block)?

**Answer.** A failed read is retried on the other members in slot order. On success raid1 writes the data back to the member that failed; if that write fails the member is evicted; the read returns SUCCESS either way. If all members fail, the member tried first is evicted and the read returns FAILED. The write-back takes no range lock or quiesce, so a user write to the same blocks that lands between the good read and the write-back is overwritten on that one member with older data (this race is inferred). There is no bad-block list.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Mostly supports: read errors are repaired from another copy. Adds work: lock the range around the write-back. Note that a network fault seen first by reads also evicts members one by one.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 144-145

  ~~~
  /* try to correct the read error by writing data read from the other base bdev */
  	raid1_correct_read_error(raid_io);
  ~~~

- `module/bdev/raid/raid1.c` lines 89-91

  ~~~
  /* Writing to the bdev that had the read error failed so fail the base bdev
  		 * but complete the raid_io successfully. */
  		raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/raid1.c` lines 184-187

  ~~~
  base_info = raid1_get_read_io_base_bdev(raid_io);
  	raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/raid1.c` lines 114-116

  ~~~
  ret = raid_bdev_writev_blocks_ext(base_info, base_ch, raid_io->iovs, raid_io->iovcnt,
  					  raid_io->offset_blocks, raid_io->num_blocks,
  					  raid1_correct_read_error_completion, raid_io, &io_opts);
  ~~~


### Q3-scrub. Is there any checksum, verify, scrub or check facility that compares members?

**Answer.** None. Data has no checksum; only the superblock has a crc32c. raid1 refuses base bdevs with DIF/DIX because it does not set dif_supported. The only background process type is REBUILD; a comment names 'data scrubbing' as a possible future process. No RPC compares members. Searched the raid sources for scrub, verify, checksum. dnv today runs md's check on a schedule and uses md's write-intent bitmap and failfast, so this is a loss against the present system.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work for the stated goal. Ceph scrubs and checksums; here differences between legs (from the gaps in the other findings) are never found. A compare-and-repair process must be written on the existing process framework (medium).

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 205-207

  ~~~
  /* In the future we may have other types of processes which don't use a target bdev,
  	 * like data scrubbing or strip size migration. Until then, expect that there always is
  	 * a process target. */
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3552-3554

  ~~~
  if (!raid_bdev->module->dif_supported && spdk_bdev_get_dif_type(bdev) != SPDK_DIF_DISABLE) {
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 133-134

  ~~~
  sb->crc = 0;
  	sb->crc = spdk_crc32c_update(sb, sb->length, 0);
  ~~~

- `dnv/doc/llm/cnagent.md` lines 3095

  ~~~
  **The md check.** The worker asks for md's check of one group at a time
  ~~~


### Q4. If a member's IO never completes, does the raid module have a timeout of its own, or does it wait for the base bdev?

**Answer.** It waits. The raid module has no timer and no IO-abort support, and a write completes only after every member has answered, so one leg that never answers holds every write that touched it. Removing the hung leg by RPC does not help: removal starts with a quiesce that waits for that same IO. The bound must come from the base bdev, and bdev_nvme's defaults give none: timeout_us 0, action NONE, ctrlr_loss, reconnect and fast_io_fail timeouts 0; the timeout callback is registered only when timeout_us > 0. The one in-tree raid1-over-NVMe/TCP test sets 2s/2s/1s at attach.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: the agent must set bdev_nvme timeouts on every leg, and the plan must accept that all writes of a slice stall for that long on any leg fault. A raid-level timeout or completion on quorum would be new code.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1056-1068

  ~~~
  default:
  		return false;
  ~~~

- `lib/bdev/bdev.c` lines 7832-7834

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) {
  		return -ENOTSUP;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 272-274

  ~~~
  .action_on_timeout = SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE,
  	.keep_alive_timeout_ms = SPDK_BDEV_NVME_DEFAULT_KEEP_ALIVE_TIMEOUT_IN_MS,
  	.timeout_us = 0,
  ~~~

- `test/bdev/bdev_raid.sh` lines 1039-1040

  ~~~
  --ctrlr-loss-timeout-sec=2 --fast-io-fail-timeout-sec=2 --reconnect-delay-sec=1
  ~~~


### Q5-handling. Flush, unmap and write zeroes on raid1: how is each handled, and when does raid1 report unmap support?

**Answer.** Flush and unmap share one handler: the command goes to every member, the result follows the write rule (success if one member succeeds), and a member that fails it is evicted. Write zeroes is not supported by the raid bdev; the bdev layer turns it into ordinary writes of a zero buffer, which then go to all members. raid1 reports unmap (and flush) only if every base bdev present supports it; the bdev layer asks once, at registration, and caches the answer. A bdev_nvme leg supports unmap when the remote controller reports Dataset Management.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: unmap from the thin lvstore reaches all legs. Costs: write zeroes sends real data over the network three times, and after an unmap nothing guarantees the three legs read the same bytes.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 363-365

  ~~~
  raid1_null_payload_request_io_completion(struct spdk_bdev_io *bdev_io, bool success, void *cb_arg)
  {
  	raid1_write_bdev_io_completion(bdev_io, success, cb_arg);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1033-1035

  ~~~
  if (spdk_bdev_io_type_supported(spdk_bdev_desc_get_bdev(base_info->desc), io_type) == false) {
  			return false;
  ~~~

- `lib/bdev/bdev.c` lines 4138-4139

  ~~~
  /* The bdev layer will emulate write zeroes as long as write is supported. */
  			supported = bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_WRITE);
  ~~~

- `lib/bdev/bdev.c` lines 8540-8541

  ~~~
  if (bdev_module_io_type_supported(bdev, io_type)) {
  			bdev->io_type_supported |= (1u << (uint32_t)io_type);
  ~~~


### Q5-flush-stack. Does a flush reach raid1 and the legs in the plan's stack?

**Answer.** No. The lvol bdev does not support FLUSH, and the NVMe-oF target answers a Flush with success when the bdev lacks it, so a host Flush ends at the controller node. If a flush did reach a leg, bdev_nvme completes it without sending unless the remote reports a volatile cache and enable_flush is set; enable_flush defaults to false. raid1's own superblock writes are plain writes with no flush. So the durability of acknowledged writes, and of the member-failed record, rests on every disk node device being durable at write completion.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds a requirement rather than raid1 code: disk node devices must have no volatile write cache (or power-loss protection), or flush must be carried through lvol, raid1 and bdev_nvme, which touches several modules.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 847-859

  ~~~
  case SPDK_BDEV_IO_TYPE_SEEK_HOLE:
  		return true;
  	default:
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 705-709

  ~~~
  /* As for NVMeoF controller, SPDK always set volatile write
  	 * cache bit to 1, return success for those block devices
  	 * which can't support FLUSH command.
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3441-3443

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  		if (!bdev->write_cache || !g_opts.enable_flush) {
  			bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 299

  ~~~
  .enable_flush = false,
  ~~~


### Q6-thresholds. Minimum members for raid1: what happens with 3 members after losing 1, then 2, then all?

**Answer.** raid1 needs 2 members to be created and 1 to keep running, whatever the member count. With 3 members: after losing 1 it stays online with 2; after losing 2 it stays online with 1 and keeps accepting writes; after losing the last it is set OFFLINE and unregistered. Each loss is a full quiesce plus superblock write. The last member is evicted like any other on a single write error; nothing protects it. Its on-disk superblock still says CONFIGURED, because no member is left to write to, so a later assembly starts from it alone.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Works against the goal: there is no stop at 'fewer than 2 in sync'. A brief fault that fails IO on all three legs takes the array apart and afterwards costs two full rebuilds. Needs a minimum-members rule and a keep-the-last-member rule.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 621-622

  ~~~
  .base_bdevs_min = 2,
  	.base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2069-2072

  ~~~
  raid_bdev->num_base_bdevs_operational--;
  		if (raid_bdev->num_base_bdevs_operational < raid_bdev->min_base_bdevs_operational) {
  			/* There is not enough base bdevs to keep the raid bdev operational. */
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2028-2031

  ~~~
  spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);
  ~~~


### Q6-above. When does the raid bdev go offline or get unregistered, and what do bdevs stacked on top see?

**Answer.** While at least one member remains, bdevs above see only pauses. With none, IO completes FAILED (the NVMe-oF target reports Internal Device Error) and the raid bdev is unregistered. The lvol module reacts to the remove event by closing the lvstore, so all thin lvols of the slice disappear. A raid0 above those lvols is taken down at its first lost member, because raid0 tolerates none. The raid1 object is freed; it comes back only when a leg is examined again, and there is no assemble RPC.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work in the agent: a slice that lost all legs for a moment must be reassembled, and every volume's raid0 and namespace rebuilt on every controller node. The recovery path must be designed, including how assembly is triggered.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 150-152

  ~~~
  SPDK_NOTICELOG("bdev %s being removed: closing lvstore %s\n",
  			       spdk_bdev_get_name(bdev), lvs_bdev->lvs->name);
  		vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);
  ~~~

- `lib/bdev/bdev.c` lines 8354-8357

  ~~~
  *sct = SPDK_NVME_SCT_GENERIC;
  		*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2334-2337

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
  		/* This raid bdev does not tolerate removing a base bdev. */
  ~~~

- `lib/bdev/bdev.c` lines 845-848

  ~~~
  SPDK_ERRLOG("Manual examine is not allowed if auto examine is enabled\n");
  ~~~


### Q7. Is there a policy option such as a minimum number of in-sync members for writes, write-mostly, or preferred read member?

**Answer.** No. The module has two options, both for the rebuild: window size and bandwidth limit. bdev_raid_create takes name, strip size, level, base bdevs, uuid and superblock. There is no minimum number of in-sync members for writes, no write-mostly, no preferred or excluded read member, no failfast flag, and no option to start degraded. Checked the options struct, the six RPCs in bdev_raid_rpc.c and schema.yaml.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: every policy the plan wants (a minimum in-sync count like Ceph min_size, read preference) is new code plus a new RPC or superblock field. The superblock has reserved bytes for it.

**Evidence.**

- `module/bdev/raid/bdev_raid.h` lines 535-540

  ~~~
  struct spdk_raid_bdev_opts {
  	/* Size of the background process window in KiB */
  	uint32_t process_window_size_kb;
  ~~~

- `schema/schema.yaml` lines 4768-4796

  ~~~
  description: 'If set, information about raid bdev will be stored in superblock on each base bdev (default: `false`)'
  ~~~


### Q8. Overlapping concurrent writes: does raid1 serialize or lock ranges for normal writes?

**Answer.** No, it leaves this to upper layers. raid1 submits each write straight to every member; there is no range lock or ordering for normal IO. Range locks are used only for the rebuild window, and a whole-bdev quiesce only for member removal and rebuild end. The lvol layer adds none: a write to an allocated cluster goes straight to the device. Two overlapping writes in flight together can therefore be applied in different orders on different legs (separate connections and threads) and leave the legs different, with nothing to detect it (inferred).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** The ticket spec's order rule at the slice owner would cover host writes, if every write to a slice lvol passes it. That makes the ticket work a precondition for mirror consistency, not only for stale writes.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 303-305

  ~~~
  ret = raid_bdev_writev_blocks_ext(base_info, base_ch, raid_io->iovs, raid_io->iovcnt,
  						  raid_io->offset_blocks, raid_io->num_blocks,
  						  raid1_write_bdev_io_completion, raid_io, &io_opts);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3023-3025

  ~~~
  rc = spdk_bdev_quiesce_range(&raid_bdev->bdev, &g_raid_if,
  				     process->window_offset, process->max_window_size,
  				     raid_bdev_process_window_range_locked, process);
  ~~~

- `lib/blob/blobstore.c` lines 3254-3255

  ~~~
  if (op_type == SPDK_BLOB_WRITE) {
  				bs_batch_write_dev(batch, payload, lba, lba_count);
  ~~~


### Q9-tracking. Are in-flight writes tracked when a member is removed, so that a later resync could cover them?

**Answer.** No. The removal path drains in-flight IO and records only the member's state. A returning or new member always gets a full rebuild from block 0 to the end of the array, window by window, each window quiesced, read from a healthy member and written to the target; unwritten space is copied too. Progress is not saved: the target becomes CONFIGURED in the superblock only at the end, so a restart starts over. A re-registered old member is re-added and rebuilt automatically through examine; a new one needs bdev_raid_add_base_bdev.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Works but costly: every leg outage longer than the failure timeout means copying the whole leg over the network while the slice has fewer copies. dnv's md bitmap gives partial resync today; an equivalent must be built (large) or the cost accepted.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3057-3059

  ~~~
  if (process->window_offset == raid_bdev->bdev.blockcnt) {
  		SPDK_DEBUGLOG(bdev_raid, "process completed on %s\n", raid_bdev->bdev.name);
  		raid_bdev_process_finish(process, 0);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2629-2630

  ~~~
  if (base_info->is_configured) {
  				sb_base_bdev->state = RAID_SB_BASE_BDEV_CONFIGURED;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3932

  ~~~
  SPDK_NOTICELOG("Re-adding bdev %s to raid bdev %s.\n", bdev->name, raid_bdev->bdev.name);
  ~~~

- `dnv/doc/llm/cnagent.md` lines 1700-1702

  ~~~
  `CnMdArrayName`, an internal bitmap with its chunk from
    `bitmap_chunk_block_cnt` and the block size, the data offset from
    `meta_blocks` and the block size, every member `--failfast`,
  ~~~


### Q9-one-rebuild. Can two members be rebuilt, as a 3-member array needs after a double loss?

**Answer.** Only one rebuild can run per array. The RPC refuses a second ('is in process', -EPERM). The examine path has no such check: it reaches a TODO ('defer if rebuild in progress on another base bdev') followed by an assert. With three members this is reachable: two failed legs return and the second is examined while the first rebuilds. A debug build aborts. The default build compiles asserts out and goes on, and the second rebuild's setup overwrites the first one's per-channel offset, target channel and processed-channel (inferred; not run).

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work specific to 3 members: fix the TODO (queue rebuilds), or make the agent the only one that adds members (no automatic examine, one at a time). Until then recovery from a double leg loss is unsafe.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3341-3349

  ~~~
  /* TODO: defer if rebuild in progress on another base bdev */
  		assert(raid_bdev->process == NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3626-3630

  ~~~
  if (raid_bdev->process != NULL) {
  		SPDK_ERRLOG("raid bdev '%s' is in process\n",
  ~~~

- `mk/spdk.common.mk` lines 309

  ~~~
  COMMON_CFLAGS += -DNDEBUG -O2
  ~~~


### X-rebuild-error-path. What happens when a member write fails during a rebuild?

**Answer.** Probably a crash, by reading. During a rebuild, IO below the rebuild frontier is switched to a 'processed' channel that is a bare calloc'ed struct, not an io-channel context. raid1's write-error path passes that pointer to raid_bdev_channel_get_base_info, which finds the io channel by subtracting the channel header size and then follows ch->dev. For the calloc'ed struct that reads memory before the allocation. So a write, unmap or flush error on a member during a rebuild, in the already rebuilt range, likely crashes the application. The unit tests stub this function; the functional rebuild test injects no errors.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work: a small fix (use raid_io->raid_bdev) and an error-during-rebuild test. It matters because rebuilds will be long and frequent in the plan, and one crash takes down every slice on that controller node.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 215

  ~~~
  raid_ch_processed = calloc(1, sizeof(*raid_ch_processed));
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 879-880

  ~~~
  /* Use the child channel, which corresponds to the already processed range */
  			raid_io->raid_ch = raid_ch->process.ch_processed;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 157-158

  ~~~
  struct spdk_io_channel *ch = spdk_io_channel_from_ctx(raid_ch);
  	struct raid_bdev *raid_bdev = spdk_io_channel_get_io_device(ch);
  ~~~

- `lib/thread/thread.c` lines 2578-2582

  ~~~
  return (struct spdk_io_channel *)((uint8_t *)ctx - sizeof(struct spdk_io_channel));
  ~~~


### X-assembly. Can an array be started when a member the superblock expects is missing (failover with a disk node down)?

**Answer.** No. An array is started only when the number of discovered members equals the number the superblock lists as CONFIGURED (or all members, for a new array). That number is lowered only while the array is online. There is no RPC or code path to start with fewer, and bdev_raid_create over legs that carry a superblock fails. So if a controller node and one disk node are lost together while the superblocks still say three, the standby's array stays in 'configuring' for ever. The functional test shows the wait.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks failover in a double-fault case. Needs a forced or degraded start that takes the trusted member list from the control plane (medium change, plus the policy of which legs to trust). dnv has this today as md's forced start.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3365-3366

  ~~~
  if (raid_bdev->num_base_bdevs_discovered == raid_bdev->num_base_bdevs_operational) {
  		rc = raid_bdev_configure(raid_bdev, raid_bdev_configure_cb, base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2321-2322

  ~~~
  * Removing a base bdev at this stage does not change the number of operational
  		 * base bdevs, only the number of discovered base bdevs.
  ~~~

- `test/bdev/bdev_raid.sh` lines 580-581

  ~~~
  # Check if the RAID bdev is in configuring state
  ~~~

- `test/bdev/bdev_raid.sh` lines 521-523

  ~~~
  # Should fail due to superblock still present on base bdevs
  ~~~


### X-examine-ownership. Who assembles the array, and what stops two controller nodes from assembling the same legs?

**Answer.** Nothing in the raid module. It examines every newly registered bdev (auto examine is on by default), reads the superblock and assembles by itself; every assembly rewrites the superblock on all members with seq_number+1. The superblock has no owner or epoch: seq_number is the only version, equal numbers with different content are not resolved, and a newer superblock that appears when the array is already online is only logged with -EBUSY. A second controller node that attaches the legs would assemble the same array and its lvol module would load the same lvstore (inferred).

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work: standbys must not attach legs with examine enabled, and the disk node must admit one controller node per leg. Membership truth should live in etcd as it does today, with the superblock as a check.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1998

  ~~~
  raid_bdev_write_superblock(raid_bdev, raid_bdev_configure_write_sb_cb, NULL);
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 432

  ~~~
  sb->seq_number++;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3863-3868

  ~~~
  SPDK_WARNLOG("Newer version of raid bdev %s superblock found on bdev %s but raid bdev is not in configuring state.\n",
  ~~~

- `lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE			true
  ~~~


### X-clone. Can raid1 as it is stand in for dm-clone (leg migration, clone and transfer)?

**Answer.** Not as it is. Member slots are fixed at creation; adding needs an empty slot and there is no replace operation, so moving a leg of a full 3-member array means dropping to 2 copies first and then a full rebuild. During a rebuild, user writes always go to the old members, and to the target only below the frontier. So a rebuild is a two-way mirror for everything already copied, not dm-clone's one-way fill from a read-only source: used for a clone or transfer it would write into the source.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Confirms the author's 'we may modify raid1'. Leg migration needs a replace or spare-slot operation; clone and transfer need a one-way mode or a different module. Both are real changes to bdev_raid.c.

**Evidence.**

- `schema/schema.yaml` lines 4810-4813

  ~~~
  Add base bdev to existing raid bdev. The raid bdev must have an empty base bdev slot.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 280-281

  ~~~
  * Skip missing base bdevs and the process target, which should also be treated as
  		 * missing until the process completes.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 230-234

  ~~~
  if (base_info != process->target) {
  			raid_ch_processed->base_channel[slot] = raid_ch->base_channel[slot];
  		} else {
  ~~~


### Q10-docs-history. Maturity signals: 'experimental' wording, TODO comments, and the CHANGELOG history of raid1, superblock and rebuild.

**Answer.** The user documentation is one 14-line section in doc/bdev.md: degraded operation and rebuild are 'supported' for raid1 and 5F, and the superblock is off by default. Nothing describes crash behaviour or failure semantics. 'Experimental' appears only for the first raid module in v18.07. History: raid1 itself has no CHANGELOG entry (source copyright 2022); v23.09 remove RPC; v24.01 superblock, rebuild, add RPC; v24.05 'Added RAID1 I/O error handling'; v26.05 clear_sb; no raid entries in between or in v26.09. MAINTAINERS lists one maintainer, status Supported. Open TODOs: superblock state, superblock update after a failed rebuild start, deferring a second rebuild.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Neutral to weak support: the module is maintained and not labelled experimental, but raid1 error handling is about two years old and thinly documented. Plan on owning this code and carrying patches across SPDK releases.

**Evidence.**

- `doc/bdev.md` lines 488-499

  ~~~
  RAID5F, configure SPDK using the `--with-raid5f` option. For RAID levels with redundancy
  (1 and 5F) degraded operation and rebuild are supported. RAID metadata may be stored
  ~~~

- `CHANGELOG.md` lines 4864-4867

  ~~~
  A new bdev module called "raid" has been added as experimental module which
  aggregates underlying NVMe bdevs and exposes a single raid bdev. Please note
  ~~~

- `CHANGELOG.md` lines 1021-1025

  ~~~
  Added RAID1 I/O error handling.
  ~~~

- `MAINTAINERS` lines 370-373

  ~~~
  RAID BDEV MODULE
  M:	Artur Paszkiewicz <artur.paszkiewicz@solidigm.com>
  S:	Supported
  ~~~


### Q10-tests. What do the functional tests cover?

**Answer.** Covered: state changes with 2 to 4 members; assembly from superblock, including degraded and stale-superblock cases; one injected read or write error on malloc bdevs; rebuild with and without bdevperf IO (2 and 4 members) with a data compare; an lvstore with a thin lvol on a 2-member raid1 under fio; and a raid1 of ten NVMe/TCP legs whose listeners are pulled under fio, added to reproduce a use-after-free, where pass means the target did not crash. Not covered: kill or power loss and member equality afterwards, a hung member, superblock write failure, errors during rebuild, two members returning, overlapping writes. Runs only with SPDK_TEST_RAID=1.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports that the plan's stack shape (lvstore on raid1, raid1 on NVMe/TCP legs) at least runs upstream. The failure cases the plan depends on are untested upstream; the project must write those tests itself.

**Evidence.**

- `test/bdev/bdev_raid.sh` lines 980-983

  ~~~
  # Test for use-after-free crash in RAID1 bdev during NVMe-oF controller failures
  	# Reproduces issue: https://github.com/spdk/spdk/issues/3703
  ~~~

- `test/bdev/bdev_raid.sh` lines 898-899

  ~~~
  if [[ $raid_level = "raid1" && $error_io_type = "write" ]]; then
  		expected_num_base_bdevs=$((num_base_bdevs - 1))
  ~~~

- `test/bdev/bdev_raid.sh` lines 124-126

  ~~~
  $rpc_py bdev_lvol_create_lvstore raid lvs -c 8192
  ~~~

- `autotest.sh` lines 172-173

  ~~~
  if [[ $SPDK_TEST_RAID -eq 1 ]]; then
  		run_test "bdev_raid" $rootdir/test/bdev/bdev_raid.sh
  ~~~


### X-ticket. Does the ticket spec's model of the storage below the owner (D) still hold when D is a raid1 over three legs?

**Answer.** Not as written. The spec treats D as one device with one association: any non-success from D means 'result unknown', resolved by resetting that association. With raid1 below the owner, a write returns SUCCESS when one leg took it, raid1 turns every leg error into plain FAILED, and each leg has its own association. A leg write that timed out can still be applied later by its disk node; that is harmless only if the leg is fully rebuilt and the late write cannot land after the rebuild passed that block. So the spec's single-writer rule is needed per leg.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds design work: sections 10.3 and 10.5 of the spec must be re-derived for three legs under a mirror. Not a blocker, but the spec as written does not cover it.

**Evidence.**

- `docs/investigation/context/ticket-admission-spec.md` lines 317

  ~~~
  **Any** non-success completion of a write from D's direction MUST be treated as "result unknown". The write may still be applied by D.
  ~~~

- `docs/investigation/context/ticket-admission-spec.md` lines 344

  ~~~
  D MUST NOT accept a new association from B while an older association from B still exists.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 708-710

  ~~~
  if (status != raid_io->base_bdev_io_status_default) {
  		raid_io->base_bdev_io_status = status;
  ~~~


## Work the plan needs (reader's list)

- Make a member's failure durable before any write that the member missed is acknowledged (superblock on the survivors, or a record kept by the control plane). The eviction path must be redesigned for this: it quiesces first, and a held write blocks the quiesce.
- Crash consistency: a write-intent bitmap or region log plus a resync at unclean start, or a rule that an unclean start trusts one member and rebuilds the others. Use the unused superblock state/flags fields.
- A minimum in-sync member count for writes (refuse or hold below it), per pool, and a keep-the-last-member rule that returns IO errors instead of taking down the array and the lvstore.
- Fix: superblock write failure during eviction must unquiesce and deal with the second member (bdev_raid.c:2140-2152).
- Fix: the member-error path for IO routed through the rebuild's processed channel (raid1.c:59 with bdev_raid.c:155-158, 215, 880).
- Fix or forbid: a second rebuild started through examine while one runs (bdev_raid.c:3341-3349). Queue rebuilds, or let only the agent add members.
- A forced/degraded start that takes the trusted member list from the control plane, and an explicit assemble path; add an owner or epoch to the superblock, or keep all membership in etcd and switch automatic examine off.
- Bounded failure detection: the agent sets bdev_nvme timeouts on every leg (timeout_us and action, ctrlr_loss, fast_io_fail, reconnect); decide whether a raid-level timeout or completion on quorum is needed so one slow leg does not stall the slice.
- Partial rebuild guided by a bitmap, so a short leg outage does not cost a full copy of the leg; rebuild progress saved across restarts.
- A scrub process that compares members and repairs, on the existing background-process framework.
- Range lock around the read-error write-back (raid1.c:97-126).
- Per-leg fencing on the disk node: one controller node per leg, and the old association ended before a new one is accepted; standbys must not assemble.
- Decide flush and unmap: disk node devices without volatile write cache or flush carried through lvol, raid1 and bdev_nvme (enable_flush); a rule for what legs read after unmap.
- For the dm-clone role: a replace or spare-slot operation for leg migration, and a one-way copy mode for clone and transfer.
- Re-derive the ticket spec's B-to-D rules (10.3, 10.5) for three legs under a mirror.
- Tests the tree lacks: kill -9 and power-cut runs with a checker that reads every member, hung-leg runs, errors during rebuild, two legs returning together, superblock write failure.

## Risks (reader's list)

- Silent stale reads: a controller node crash (or a failover) that follows a leg failure can leave a stale leg that every superblock calls in sync; reads are then served from it by load.
- Legs differ after any unclean stop and are never reconciled; the thin lvstore's metadata and data can read differently depending on the member chosen.
- Acknowledged writes held by one leg only: raid1 acknowledges with one copy and runs on one member, so losing that leg loses acknowledged data although the array reported normal degraded running.
- Whole-slice hangs: the array left quiesced after a superblock write failure; a hung leg with no timeout; eviction that cannot proceed while another leg is slow. A hang on the owner also hangs relayed IO from the other controller nodes.
- Application crashes that take down every slice on a controller node: the error path during rebuild, and the area's history (the in-tree NVMe-oF raid1 test exists because of a use-after-free).
- Long windows with fewer copies: every outage costs a full leg copy, one leg at a time; a short network fault on the controller node can evict all three legs and free the array.
- Failover dead ends: the standby's array stuck in 'configuring' when a leg the superblocks expect is missing, with no forced start.
- Double assembly: any node that attaches the legs with automatic examine assembles the array and rewrites superblocks; the superblock has no owner.
- Undetected divergence: no scrub or checksum; overlapping writes, unmap, the read-error write-back race and late writes on a failed leg can each make legs differ.
- Durability depends on disk node devices: flush does not travel down the stack, and the member-failed record is itself an unflushed write.
- Ownership cost: raid1 error handling is about two years old, one upstream maintainer, thin documentation; the changes listed amount to rebuilding what md gives dnv today (bitmap, check, failfast, forced start) and must be carried across SPDK releases.

## Questions the reader could not settle

- Does the processed-channel error path really crash? It needs a run with an injected write error during a rebuild; I only read the code.
- Has upstream fixed the superblock-write-failure path or the second-rebuild TODO after 26.09? The tree is not an SPDK git checkout and I had no network.
- Where will member state live: in the raid superblock only, or in etcd as the authority (as today)? This choice decides most of the raid1 changes.
- What minimum in-sync count does the author want: keep writing on 1 of 3, or stop below 2?
- Is a full copy per leg outage acceptable for the intended leg sizes, or is a bitmap needed from the first version?
- How long is the acknowledge-before-superblock window in practice on NVMe/TCP legs? Not measurable without running.
- How does blobstore behave when metadata pages read differently from different legs after a crash? (another investigator's area)
- Exact bdev_nvme behaviour for queued and retried IO with the timeouts the plan would choose, and whether bdev_retry_count must be 0 on legs as the ticket spec asks for B to D. (another area)
- From memory, not checked here: OpenEBS Mayastor does not use bdev_raid; it has its own nexus module with child state kept in etcd and a partial-rebuild log, and Ceph acknowledges after all acting replicas commit and stops IO below min_size. Worth confirming, since the plan names both as the bar.
- Do the disk node devices have volatile write caches, and what do they return after unmap?
