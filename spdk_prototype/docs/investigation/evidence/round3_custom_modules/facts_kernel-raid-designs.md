# Linux md raid1, the lockless bitmap, dm mirror and dm-clone as design material

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 3: the custom mirror and suspend-module proposal (single active cntlr) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-custom-modules-review-wf_3aa065fe-365.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

"The new lockless way" is md's lockless write-intent bitmap (md-llbitmap.c): first in v6.18, present at v7.0, still marked experimental, with a stale-data fix as late as August 2026. It is a bitmap for md raid1, not part of the device-mapper mirror, and it refuses dm-raid, so "dm raid1 with the lockless way" mixes two things. Worth taking from it: one state byte per region (Unwritten, Clean, Dirty, NeedSync, Syncing), the rule that the map block is on every in-sync leg before the data write, lazy cleaning, no cleaning while a leg is out, skipping never-written regions. Not worth taking: its per-CPU machinery, its maturity, md's discard rule. The author's architecture (a mirror with a fixed leg set, reconfigured from outside under suspend) is what the old dm mirror target plus dm suspend already do, including holding a failed write until user space has reconfigured. md does not do that in dnv's failfast setup: there a write is acknowledged before the failure is recorded. md's assembly rules assume one kernel that sees all members; with remote legs and failover, membership truth must sit in etcd and the DN must fence. Offline replacement removes md's online membership code, not the online copy. All these kernel files are GPL-2.0. Sources read are under <scratch>/review2/ (session scratch, not kept) (linux-md-v7.0, linux-md-master, mdadm-src, web).

## Findings

### Q1-lockless. What is "the new lockless way"? Does drivers/md/md-llbitmap.c exist at v7.0, when was it merged, and what is it?

**Answer.** Almost surely md's "lockless bitmap" (llbitmap), a second write-intent bitmap for md arrays. drivers/md/md-llbitmap.c exists at v7.0 (1,628 lines); the file is absent at v6.17 and present at v6.18 (first commit 5ab829f1971d, written 2025-08-29). It replaces the classic bitmap's array-wide spinlock, taken at the start and end of every write, with one state byte per chunk and a per-CPU reference per bitmap page. mdadm selects it with --bitmap=lockless. Kconfig calls it experimental at v7.0 and still on master, and it refuses arrays run through dm-raid. This machine's 7.0.0-44 kernel has CONFIG_MD_LLBITMAP=y; dnv today creates its arrays with --bitmap internal, the classic one.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The author's reference is a region log, not a mirror: it supplies the state set and the durability order for the custom mirror's bitmap. It is young code that upstream itself labels experimental, so it is design material, not a proven model to port.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 35-36

  ~~~
  *  - IO fastpath is lockless, if user issues lots of write IO to the same
  *  bitmap bit in a short time, only the first write has additional overhead
  ~~~

- `linux v7.0: drivers/md/Kconfig` lines 62

  ~~~
  Note, this is an experimental feature.
  ~~~

- `https://github.com/torvalds/linux/commit/5ab829f1971d (message, dated 2025-08-29)` lines commit message

  ~~~
  implementation, this new bitmap is invented without locking from IO fast
  path and can be used with fast disks.
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 766-767

  ~~~
  if (mddev_is_dm(mddev)) {
  pr_notice("md/llbitmap: %s: doesn't support dm-raid\n",
  ~~~

- `https://raw.githubusercontent.com/torvalds/linux/<tag>/drivers/md/md-llbitmap.c` lines HTTP status per tag (my check, not a quote)

  ~~~
  v6.16 404, v6.17 404, v6.18 200, v6.19 200, v7.0 200
  ~~~

- `dnv: agent/cnagent/md.go` lines 1121

  ~~~
  "--bitmap", "internal",
  ~~~


### Q1-barrier-and-dm-raid1. What are raid1's barrier buckets, which mechanism does the author most likely mean, and does "dm raid1" mean dm-raid1.c or md raid1?

**Answer.** raid1's barrier keeps resync and normal IO apart with 1,024 buckets of atomic counters (4 KiB pages); each 64 MiB unit of the array hashes to a bucket and IO is cut at unit ends. Normal IO increments nr_pending[bucket] and proceeds with no lock when barrier[bucket] is zero; resync raises barrier[bucket] and waits for nr_pending to drain. It dates from 2017 (its commit says "lockless-like"), so it is not "new". "dm raid1" is ambiguous: dm-raid1.c is the old device-mapper "mirror" target (one worker thread, spinlocks, no lockless path), while llbitmap belongs to md raid1 and refuses dm-raid. My reading: the author means md raid1, which dnv runs today through mdadm, plus llbitmap. Ask him. His suspend-and-replace idea, though, is the dm mirror target's design.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** The reviewer should name the split for the author: IO rules and region log from md raid1 plus llbitmap; overall shape (fixed leg set, hold, reconfigure under suspend) from the dm mirror target and dm core. The bucket barrier's SPDK counterpart already exists as spdk_bdev_quiesce_range.

**Evidence.**

- `linux v7.0: drivers/md/raid1.h` lines 5-9

  ~~~
  * each barrier unit size is 64MB fow now
  * note: it must be larger than RESYNC_DEPTH
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 1062-1064

  ~~~
  if (!READ_ONCE(conf->array_frozen) &&
  !atomic_read(&conf->barrier[idx]))
  return ret;
  ~~~

- `https://github.com/torvalds/linux/commit/824e47daddbf (dated 2017-02-18)` lines commit message

  ~~~
  The solution is a lockless-like algorithm in I/O barrier code, and only
  holding conf->resync_lock when it has to.
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 1484-1485

  ~~~
  static struct target_type mirror_target = {
  .name	 = "mirror",
  ~~~

- `linux v7.0: Documentation/admin-guide/device-mapper/dm-raid.rst` lines 5-7

  ~~~
  The device-mapper RAID (dm-raid) target provides a bridge from DM to MD.
  It allows the MD RAID drivers to be accessed using a device-mapper
  interface.
  ~~~


### Q2-states. llbitmap: what are the states of a bit and which events move between them?

**Answer.** One byte per chunk; at v7.0 five states. Unwritten (never written), Clean, Dirty (a write may be in flight; members are equal once IO ends), NeedSync, Syncing. Events: write start: Unwritten or Clean to Dirty (to NeedSync if the array is degraded); daemon: Dirty to Clean; sync start: NeedSync to Syncing; sync end: Syncing to Dirty; sync abort: Syncing to NeedSync; reload at assembly: Dirty and Syncing to NeedSync; stale bitmap: Clean, Dirty and Syncing to NeedSync; discard: any of them to Unwritten. Master has since added three more states, used by raid456 only.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** This table fits the mirror's region log almost unchanged, for two or three legs: one shared map is enough as long as nothing is cleaned while any leg is out. Write the table in the module's own words; the kernel's comment table is GPL text.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 98

  ~~~
  * NeedSync --Startsync--> Syncing --Endsync--> Dirty --Daemon--> Clean
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 323-324

  ~~~
  [BitmapActionReload]		= BitNeedSync,
  [BitmapActionDaemon]		= BitClean,
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 636-639

  ~~~
  /* For degraded array, mark new data as need sync. */
  if (state == BitDirty &&
  action == BitmapActionStartwrite)
  ~~~

- `https://raw.githubusercontent.com/torvalds/linux/master/drivers/md/md-llbitmap.c` lines 217-219

  ~~~
  BitNeedSyncUnwritten,
  /* Proactive sync in progress for unwritten region */
  BitSyncingUnwritten,
  ~~~


### Q2-format-durability. llbitmap: what is the on-disk format, where is it stored, and what must be durable before a write is issued?

**Answer.** On disk: a 1,024-byte area holding md's bitmap superblock (version 6), then one byte per chunk, inside every member at a fixed offset from the member's md superblock. Internal only: no bitmap file, no external metadata. Default area 128 KiB; the chunk starts at 64 KiB and doubles until the map fits. All pages are read once at assembly from the first working member and kept in memory. Rule: when a write turns a byte Dirty or NeedSync, the logical block of the map that holds it is written to every working member, and those writes complete, before the data write is issued; raid1 does this in its unplug step. md sends such metadata with PREFLUSH and FUA, and a member whose map write fails is failed.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror needs the same order: map block on all in-sync legs, then data. Over NVMe/TCP that is one extra round trip on the first write into a cold map block. The plan has no flush anywhere, so "completed" must mean "durable": the no-cache assumption carries the mirror's metadata too. A leg that misses a map write must be excluded like a leg that misses data.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 153-155

  ~~~
  * From IO path, if one bit is changed to Dirty or NeedSync, the corresponding
  * subpage will be marked dirty, such block must write first before the IO is
  * issued.
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 126-127

  ~~~
  * The default bitmap size is 128k, incluing 1k bitmap super block, and
  * the default size of segment of data in the array each bit(chunksize) is 64k,
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 499-501

  ~~~
  sector = mddev->bitmap_info.offset + rdev->sb_start +
  (idx << PAGE_SECTORS_SHIFT) +
  block * bit_sector;
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 901-902

  ~~~
  /* flush any pending bitmap writes to disk before proceeding w/ I/O */
  raid1_prepare_flush_writes(conf->mddev);
  ~~~

- `linux v7.0: drivers/md/md.c` lines 1140-1141

  ~~~
  REQ_OP_WRITE | REQ_SYNC | REQ_IDLE | REQ_META
  | REQ_PREFLUSH | REQ_FUA,
  ~~~


### Q2-fastpath-clean. llbitmap: what is the lock-free fast path, what does it rely on, and how and when do dirty bits return to clean?

**Answer.** Fast path: the writer reads the chunk's byte; if it is already Dirty nothing changes, and it takes a per-page per-CPU reference (percpu_ref_tryget_live) and stamps the page's expiry. No lock, no shared counter. It relies on byte-sized states (one store, idempotent), per-CPU references, and "infection": when a second byte of one on-disk block goes Dirty, every byte of that block is set Dirty, so later writes there need no map IO. Cleaning: a timer (30 s) runs a daemon; for a page with no write for 5 s it kills the reference, waits for writers to leave, flips Dirty to Clean in memory and revives the reference. Clean is not written then; it reaches disk at the next write of that block, a sync checkpoint or a clean stop.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** In SPDK the per-CPU reference becomes a per-channel counter drained with spdk_for_each_channel, and any thread may read the shared byte map. Lazy cleaning saves map writes but enlarges the resync after every unclean stop, and in dnv every failover is an unclean stop; with infection one touched 512-byte map block can mean 32 MiB or more to resync. Size regions and map blocks with that in mind.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 692-693

  ~~~
  if (likely(percpu_ref_tryget_live(&pctl->active))) {
  WRITE_ONCE(pctl->expire, jiffies + llbitmap->barrier_idle * HZ);
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 409-411

  ~~~
  * written. To avoid impacting write performance, when multiple bits
  * within the same sector are modified within llbitmap->barrier_idle,
  * all bits in the sector will be collectively marked as dirty at once.
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 959-960

  ~~~
  llbitmap_state_machine(llbitmap, start, end, BitmapActionDaemon);
  llbitmap_resume(llbitmap, idx);
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 440-441

  ~~~
  if (state == BitDirty || state == BitNeedSync)
  llbitmap_set_page_dirty(llbitmap, idx, bit);
  ~~~


### Q2-degraded-unclean-unwritten-discard. llbitmap: what happens to bits while degraded, after an unclean stop, for never-written space (lazy initial sync), and on discard?

**Answer.** Degraded: the daemon does nothing, so Dirty is never cleaned; a first write to a Clean or Unwritten chunk goes straight to NeedSync; no infection. A returning member is copied only for Dirty and NeedSync chunks. Unclean stop: at load Dirty and Syncing become NeedSync and a resync starts; if the map's event count is behind the array's, everything written becomes NeedSync. Unwritten: a new array starts all Unwritten; raid1 does no initial sync, and resync and recovery always skip Unwritten chunks, so a new member receives only chunks ever written. Never-written blocks are not made equal across members. Discard sets chunks Unwritten; inferred, not run: the last chunk is marked even when only partly discarded (start rounded up, end not rounded down; same on master).

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the design.** Unwritten gives a leg replacement that copies only written data and could replace dnv's pushed skip bitmaps for leg migration. But the plan's lvol does not zero a new cluster, so the mirror must itself return zeros for Unwritten regions and zero-fill around a first partial write of a region, or every leg must be proven zero. Round discards inward at both ends.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 116-117

  ~~~
  * - Dirty bits will never be cleared, daemon will just do nothing, so that if
  *   a disk is readded, Clean bits can be skipped with recovery;
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1037-1040

  ~~~
  if (test_and_clear_bit(BITMAP_STALE, &llbitmap->flags))
  action = BitmapActionStale;
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1241-1243

  ~~~
  /* always skip unwritten blocks */
  if (c == BitUnwritten)
  return blocks;
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1099-1100

  ~~~
  unsigned long start = DIV_ROUND_UP_SECTOR_T(offset, llbitmap->chunksize);
  unsigned long end = (offset + sectors - 1) >> llbitmap->chunkshift;
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 76-77

  ~~~
  * 2.1) write new data to raid1/raid10:
  * Unwritten --StartWrite--> Dirty
  ~~~


### Q2-maturity. How settled is the llbitmap code that the author wants to refer to?

**Answer.** Not settled. Thirty commits touch the file so far. Fixes made after v7.0 include: "raise barrier before state machine transition" (at v7.0 a writer runs the state change before it holds the page reference; by my reading the daemon can then clean a chunk under a write in flight); "skip reading rdevs that are not in_sync"; "only end fully synced chunks", August 2026 (a checkpoint marked a half-repaired chunk synced, and a later resync could "leave stale mirror data behind"); "clear flush state after daemon flush". All four defects are in the v7.0 file. Master is 2,421 lines and its write path now takes a reader lock for reshape. It also never advances events_cleared (see Q3).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Each of these bugs is an ordering mistake between the map, the copy and the writers: the same class the new module will meet, written by people who know md well. Plan a model or a randomized crash-and-compare test for the region log before trusting it, and do not cite llbitmap to the author as proof that the scheme is safe.

**Evidence.**

- `https://github.com/torvalds/linux/commit/ef4ca3d4bf09 (dated 2026-02-23)` lines commit message

  ~~~
  ensures the barrier is in place before any state transitions occur,
  preventing potential race conditions where the state machine could
  complete before the barrier is properly raised.
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1072-1075

  ~~~
  llbitmap_state_machine(llbitmap, start, end, BitmapActionStartwrite);
  
  while (page_start <= page_end) {
  ~~~

- `https://github.com/torvalds/linux/commit/dbd21b489ac1 (dated 2026-08-03)` lines commit message

  ~~~
  the rest of the chunk was repaired. A later bitmap-assisted RAID1 resync
  could then skip the remainder of that chunk and leave stale mirror data
  behind.
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1324-1325

  ~~~
  llbitmap_state_machine(llbitmap, 0, sector >> llbitmap->chunkshift,
  BitmapActionEndsync);
  ~~~

- `https://api.github.com/repos/torvalds/linux/commits?path=drivers/md/md-llbitmap.c` lines listing (my count, not a quote)

  ~~~
  30 commits, 2025-08-29 to 2026-09-02; 23 by the bitmap's author
  ~~~


### Q3-classic-bitmap. How does the classic md bitmap work in comparison, and how does md decide whether a returning member can be caught up from the bitmap?

**Answer.** On disk one bit per chunk after a 256-byte header, replicated on every member. In memory a 16-bit word per chunk: a 14-bit count of writes in flight plus "resync needed" and "resync active" flags. A write takes the array-wide spinlock, sets the disk bit if the count was 0 and counts up; dirty pages go to all members before data. A sweep clears a bit after two to three idle periods (5 s each) and writes the page. While degraded, write end sets "needed", so bits stay. The header holds events and events_cleared; the latter advances only while the array is not degraded. A returning member whose own event count is at least events_cleared is caught up from the bitmap; an older one gets a full recovery. llbitmap never advances events_cleared (v7.0 and master), so that test cannot fire there.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror needs this rule spelled out: a generation at which the map last allowed cleaning, compared with the generation in which a leg last took part. In dnv that generation should be issued by the control plane and stored on the legs, not be a counter that only the legs hold. Without the rule a leg that was out across a cleaning period could be caught up partially and stay stale.

**Evidence.**

- `linux v7.0: drivers/md/md-bitmap.c` lines 65-67

  ~~~
  * The counter counts pending write requests, plus the on-disk bit.
  * When the counter is '1' and the resync bits are clear, the on-disk
  * bit can be cleared as well, thus setting the counter to 0.
  ~~~

- `linux v7.0: drivers/md/md-bitmap.c` lines 1751-1753

  ~~~
  if (!bitmap->mddev->degraded) {
  if (bitmap->events_cleared < bitmap->mddev->events) {
  bitmap->events_cleared = bitmap->mddev->events;
  ~~~

- `linux v7.0: drivers/md/md-bitmap.h` lines 60-62

  ~~~
  *    this represents the last time that any bits were cleared.
  *    If a device is being added that has an event count with this value or
  *    higher, it is accepted as conforming to the bitmap.
  ~~~

- `linux v7.0: drivers/md/md.c` lines 2093-2096

  ~~~
  if (ev1 < md_bitmap_events_cleared(mddev))
  return 0;
  if (ev1 < mddev->events)
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1372-1373

  ~~~
  if (mddev->events < llbitmap->events_cleared)
  llbitmap->events_cleared = mddev->events;
  ~~~


### Q4-write-failure. md raid1: when is a write completed, and what happens when one member's write fails (md_error, superblock update, does the completion wait, last device, failfast)?

**Answer.** A write is cloned to every working member and the caller is answered when all have answered: success if at least one in-sync member took it. Member error: (a) without failfast the request goes to the raid1 thread, which retries block by block, records bad blocks or fails the member, and completes the request only after the superblock update. (b) With failfast, which dnv sets on every member, md_error runs at once and the request completes without that wait; so do other in-flight writes failing on a member already Faulty. New writes wait until the survivors' superblocks are written (the Blocked flag; md_write_start); the failed member's superblock is not written. The last in-sync member is never failed: the array is marked broken and refuses writes.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** This contradicts any line in the draft saying md records a failure before the acknowledgement: in dnv's failfast setup it does not, and dnv's fence-last-leg rule exists for that gap. md also acknowledges on one copy, like stock SPDK raid1; what md adds is the record, the bitmap and the resync. The new mirror should hold every write a leg missed until the leg's exclusion is durable, and keep md's last-leg rule instead of deleting the array.

**Evidence.**

- `linux v7.0: drivers/md/raid1.c` lines 472, 479-480

  ~~~
  md_error(r1_bio->mddev, rdev);
  if (!test_bit(Faulty, &rdev->flags))
  set_bit(R1BIO_WriteError, &r1_bio->state);
  ~~~

- `linux v7.0: drivers/md/raid1.h` lines 67-69

  ~~~
  /* A separate list of r1bio which just need raid_end_bio_io called.
  * This mustn't happen for writes which had any errors if the superblock
  * needs to be written.
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 2667-2668

  ~~~
  if (!list_empty_careful(&conf->bio_end_io_list) &&
  !test_bit(MD_SB_CHANGE_PENDING, &mddev->sb_flags)) {
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 1757-1759

  ~~~
  if (test_bit(In_sync, &rdev->flags) &&
  (conf->raid_disks - mddev->degraded) == 1) {
  set_bit(MD_BROKEN, &mddev->flags);
  ~~~

- `linux v7.0: drivers/md/md.h` lines 1064-1066

  ~~~
  * Blocked will be set by error handler and cleared by daemon after
  * updating superblock, meanwhile write IO should be blocked to prevent
  * reading old data after power failure.
  ~~~

- `dnv: agent/cnagent/md.go` lines 1132-1133

  ~~~
  // --failfast applies to the devices listed after it.
  args = append(args, "--failfast")
  ~~~


### Q4-reads. md raid1: how are reads balanced, what is the rule during a resync, and how is a read error fixed and serialised against writes?

**Answer.** Balancing skips members that are Faulty, still recovering above the request, write-mostly, or bad-blocked there; it keeps a sequential stream on one member, else picks the fewest pending requests (if any member is non-rotational) or the nearest head. While an unclean array is being resynced, every read above the resync point goes to the first working member, the one resync copies from, so a block cannot read two ways. A failed read is retried on another member. The repair runs in the raid1 thread with the whole array frozen: read each page from a good member, write it to the others, read it back; a failed rewrite records a bad block or fails the member. For a failfast member there is no repair: the member is failed on the first read error.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Take the rule that a region not yet resynced is read only from the resync source; stock SPDK raid1 reads by load after a crash, so one block can read two ways. Do not take the frozen-array repair: over NVMe/TCP a leg read error is nearly always a path fault, so exclude the leg and catch it up from the region log, as md's failfast path does.

**Evidence.**

- `linux v7.0: drivers/md/raid1-10.c` lines 275-276

  ~~~
  * Balance on the whole device if no resync is going on (recovery is ok) or
  * below the resync window. Otherwise, take the first readable disk.
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 837-839

  ~~~
  if (ctl.min_pending_disk != -1 &&
  (READ_ONCE(conf->nonrot_disks) || ctl.min_pending == 0))
  return ctl.min_pending_disk;
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 2636-2638

  ~~~
  freeze_array(conf, 1);
  fix_read_error(conf, r1_bio);
  unfreeze_array(conf);
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 2639-2640

  ~~~
  } else if (mddev->ro == 0 && test_bit(FailFast, &rdev->flags)) {
  md_error(mddev, rdev);
  ~~~


### Q4-resync. md raid1: how do resync and recovery choose the source, use the bitmap, checkpoint, and stay apart from normal IO?

**Answer.** Resync (after an unclean stop) reads the first in-sync member and overwrites all the others; recovery reads in-sync members and writes the members that are not. With a bitmap, resync starts at 0 and skips chunks the bitmap does not flag; a re-added former member skips too, a new member gets everything (llbitmap still skips Unwritten). Before a recovery with a bitmap, md quiesces once so no earlier write can set a bit behind the scan. Progress is checkpointed: every sixteenth of the device or 5 minutes md waits for sync IO to drain and writes resync_offset, or each member's recovery_offset, to the superblocks. Resync and IO are kept apart per 64 MiB bucket, at most 32 resync requests of 64 KiB deep.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror needs all four: a named source, map-guided skipping, a drain before the scan starts, and a persisted position per leg. "First slot wins" is an accident of md; choose the source by rule, which is only correct if every in-sync leg holds every acknowledged write (Q4-write-failure). spdk_bdev_quiesce_range is the counterpart of the bucket barrier.

**Evidence.**

- `linux v7.0: drivers/md/raid1.c` lines 2959-2961

  ~~~
  if (test_bit(MD_RECOVERY_SYNC, &mddev->recovery) && read_targets > 0)
  /* extra read targets are also write targets */
  write_targets += read_targets-1;
  ~~~

- `linux v7.0: drivers/md/md.c` lines 9383-9385

  ~~~
  if (!mddev->bitmap)
  return mddev->resync_offset;
  return 0;
  ~~~

- `linux v7.0: drivers/md/md.c` lines 9412-9414

  ~~~
  /* If there is a bitmap, we need to make sure all
  * writes that started before we added a spare
  * complete before we start doing a recovery.
  ~~~

- `linux v7.0: drivers/md/md.c` lines 9665-9668

  ~~~
  /* time to update curr_resync_completed */
  wait_event(mddev->recovery_wait,
  atomic_read(&mddev->recovery_active) == 0);
  ~~~

- `linux v7.0: drivers/md/raid1.c` lines 138

  ~~~
  #define RESYNC_DEPTH 32
  ~~~


### Q4-superblock-assembly. md: which superblock fields are used at assembly, how is an array that was not stopped cleanly treated, and what are bad block lists for?

**Answer.** Each member's v1 superblock holds: events (raised on every update), resync_offset (written as 0 while the array is active, so an unclean stop means "resync"), a role per device (slot, spare, faulty), its own recovery_offset, and a bad-block log. Before the first write after idle, md writes "active" to all superblocks and waits. At assembly the kernel takes the highest events as freshest, drops members more than one event behind, and for a member exactly one behind takes its role from the freshest record. raid1 starts with one working member. mdadm adds: require as many in-sync members as the freshest record counts unless --run, and reject a member that reports the freshest as failed. Bad-block lists let md keep a member with unwritable sectors; failfast members are expected to have none.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Keep in the mirror's own leg header: a generation, a clean or active mark, each leg's state and copy position. Note that the "refuse a lone member" rule dnv leans on lives in mdadm, in user space, so in the new design it is the agent's or the worker's job. Drop bad-block lists.

**Evidence.**

- `linux v7.0: drivers/md/md.c` lines 2205-2206

  ~~~
  else
  sb->resync_offset = cpu_to_le64(0);
  ~~~

- `linux v7.0: drivers/md/md.c` lines 2087-2088

  ~~~
  if (ev1 + 1 < mddev->events)
  return -EINVAL;
  ~~~

- `linux v7.0: drivers/md/md.c` lines 2109-2110

  ~~~
  * If we are assembling, and our event counter is smaller than the
  * highest event counter, we cannot trust our superblock about the role.
  ~~~

- `linux v7.0: drivers/md/md.c` lines 9137-9138

  ~~~
  wait_event(mddev->sb_wait,
  !test_bit(MD_SB_CHANGE_PENDING, &mddev->sb_flags));
  ~~~

- `https://raw.githubusercontent.com/md-raid-utilities/mdadm/main/Assemble.c (main branch, not the lab's mdadm build)` lines 1149-1150, 1655-1656

  ~~~
  /* Get number of in-sync devices according to the superblock.
  * We must have this number to start the array without -s or -R
  /* If this device thinks that 'most_recent' has failed, then
  ~~~

- `linux v7.0: drivers/md/md.h` lines 286-287

  ~~~
  * It is expects that no bad block log
  * is present.
  ~~~


### Q5-dm-mirror. dm-raid1 (the device-mapper mirror): region states, dirty log, recovery, failure handling, why LVM moved to dm-raid, and what is worth taking?

**Answer.** Regions are CLEAN, DIRTY, NOSYNC or RECOVERING. All writes pass one worker: it marks regions dirty in the log, flushes the log, then writes all legs; writes to a RECOVERING region wait; NOSYNC regions are written to the primary only. Reads balance only in in-sync regions, else use the primary. Logs: "core" (memory only, full resync after restart) or "disk" (header plus clean bitset on a separate device; at start clean is copied to sync). Recovery: one region at a time, kcopyd copies primary to the others once the region's writes drain. On a leg error (handle_errors set) the target counts it, raises an event, marks the region NOSYNC and holds the failed write until user space suspends and loads a new table. LVM moved to md through dm-raid: per-image bitmap, transient failures handled, larger developer base.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** This is the closest prior art for the author's pair of modules. Take: one owner thread for all state changes, log before write, hold until reconfigured, read the primary when a region is not in sync. Leave: the separate log device, error state kept only in memory, single-copy writes to NOSYNC regions. LVM's move away is a warning about the stall while user space reacts, not about the shape itself.

**Evidence.**

- `linux v7.0: drivers/md/dm-raid1.c` lines 598-600

  ~~~
  * SYNC:	increment pending, use kcopyd to write to *all* mirrors
  * RECOVERING:	delay the io until recovery completes
  * NOSYNC:	increment pending, just write to the default mirror
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 829-831

  ~~~
  * If we have been told to handle errors, and keep_log
  * isn't enabled, hold the bio and wait for userspace to
  * deal with the problem.
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 833-835

  ~~~
  * Otherwise pretend that the I/O succeeded. (This would
  * be wrong if the failed leg returned after reboot and
  * got replicated back to the good legs.)
  ~~~

- `linux v7.0: drivers/md/dm-log.c` lines 626-627

  ~~~
  /* copy clean across to sync */
  memcpy(lc->sync_bits, lc->clean_bits, size);
  ~~~

- `https://man7.org/linux/man-pages/man7/lvmraid.7.html (HISTORY)` lines HISTORY section

  ~~~
  The capabilities of the LVM raid1 type have surpassed
  the old mirror type.  raid1 is now recommended instead of mirror.
  ~~~

- `https://docs.redhat.com/en/documentation/red_hat_enterprise_linux/6/html/logical_volume_manager_administration/raid_volumes (text seen through a search result; direct fetch returned 403)` lines section 5.4.16

  ~~~
  The new implementation of mirroring maintains a fully redundant bitmap area for each mirror image, which increases its fault handling capabilities.
  ~~~


### Q6-dm-clone. dm-clone: hydration bitmap and commit rule, IO to regions not yet hydrated, background hydration, discards, and the exact reason for dnv's documented hazard?

**Answer.** A bitmap, in memory and on a metadata device, says which regions are valid on the destination. Reads of other regions go to the source. A write to such a region waits while the region is copied, unless it covers the whole region; then it is written directly. A worker copies the remaining regions through kcopyd and pauses while user IO is in flight. A discard of regions not yet copied only sets their bits. Metadata is committed on FLUSH or FUA, else once a second, after a flush of the destination. The hazard: the discard path sets bits without looking for a copy in flight; a later write then goes straight to the destination and the late copy lands over it. dnv's description is correct.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** A clone feature must order a discard with any copy of the same region, and must persist a region's bit before acknowledging a write that depends on it: with no cache and no flush in the plan, dm-clone's one-second commit would lose acknowledged writes at a crash. A clone has a read-only source, so it is a different state machine from a mirror; a separate small module is cleaner than folding it into the mirror. Leg migration needs no clone: it is mirror recovery onto a new leg.

**Evidence.**

- `linux v7.0: Documentation/admin-guide/device-mapper/dm-clone.rst` lines 127-129

  ~~~
  On-disk metadata is committed every time a FLUSH or FUA bio is written. If no
  such requests are made then commits will occur every second. This means the
  dm-clone device behaves like a physical disk that has a volatile write cache. If
  ~~~

- `linux v7.0: drivers/md/dm-clone-metadata.c` lines 889-890, 894

  ~~~
  for (region_nr = start; region_nr < (start + nr_regions); region_nr++) {
  if (!test_bit(region_nr, cmd->region_map)) {
  __set_bit(region_nr, cmd->region_map);
  ~~~

- `linux v7.0: drivers/md/dm-clone-target.c` lines 1359-1361

  ~~~
  if (dm_clone_is_region_hydrated(clone->cmd, region_nr)) {
  remap_and_issue(clone, bio);
  return DM_MAPIO_SUBMITTED;
  ~~~

- `linux v7.0: drivers/md/dm-clone-target.c` lines 1152

  ~~~
  r = blkdev_issue_flush(clone->dest_dev->bdev);
  ~~~

- `dnv: doc/llm/architecture.md` lines 6193-6195

  ~~~
  **The apply pauses the writers.** dm-clone takes a discard of a region not
  yet copied as "copied" without looking at a copy of that region in
  flight, and sends a write to a region it holds as copied straight to the
  ~~~


### Q7-kernel-vs-spdk. Which kernel facilities do these mechanisms lean on, what is the SPDK counterpart, and which ideas map well or badly?

**Answer.** Spinlocks (bitmap counts, device_lock, region lock): state owned by one SPDK thread, messages for the rest. Per-CPU references (md active_io, llbitmap pages): per-channel counters drained with spdk_for_each_channel, or spdk_bdev_quiesce. Atomic bucket barriers: spdk_bdev_quiesce_range. Kernel threads and workqueues (raid1d, sync thread, kmirrord, kcopyd, daemons): pollers and messages. RCU on member pointers: per-channel leg tables, or a leg set fixed for the life of the bdev. bio splitting at region ends: the bdev layer's split on optimal_io_boundary, READ and WRITE only. Sleeping waits: parked-IO lists and callbacks. Map well: region states, log before data, hold until recorded, lazy cleaning, range-locked copy, suspend as queue, drain, swap. Map badly: synchronous repair with the array frozen, bad-block lists, anything that sleeps in the IO path.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** "Lockless" is the kernel's answer to many CPUs sharing one structure. In SPDK, give each mirror one owner thread for every state change and let other threads only read the byte map and count their own IO; that needs no core change. The module must split UNMAP and WRITE ZEROES across regions itself, and every kernel wait becomes a list of parked IO.

**Evidence.**

- `linux v7.0: drivers/md/md-bitmap.c` lines 1689-1690

  ~~~
  spin_lock_irq(&bitmap->counts.lock);
  bmc = md_bitmap_get_counter(&bitmap->counts, offset, &blocks, 1);
  ~~~

- `linux v7.0: drivers/md/md.c` lines 491-494

  ~~~
  percpu_ref_kill(&mddev->active_io);
  if (interruptible)
  err = wait_event_interruptible(mddev->sb_wait,
  ~~~

- `spdk-26.09: include/spdk/bdev_module.h` lines 1902-1906

  ~~~
  * Quiesce a bdev. All I/O submitted after this function is called will be queued until
  * the bdev is unquiesced. A callback will be called when all outstanding I/O on this bdev
  * Only the module that registered the bdev may call this function.
  ~~~

- `spdk-26.09: include/spdk/bdev_module.h` lines 476-477

  ~~~
  * Note that this field cannot be used to force splitting of
  * UNMAP, WRITE_ZEROES or FLUSH I/O.
  ~~~


### Q8-licence. What are the SPDX lines of these kernel files, and what plain facts matter to an MIT project that wants to learn from them?

**Answer.** SPDX lines at v7.0: raid1.c, md.c, md.h, md-llbitmap.c: GPL-2.0-or-later. raid1.h, raid1-10.c, md-bitmap.h: GPL-2.0. md-bitmap.c, dm-raid1.c, dm-log.c, dm-region-hash.c, dm-clone-target.c, dm-clone-metadata.c, dm-kcopyd.c, dm-raid.c, dm.c, dm-clone.rst: GPL-2.0-only. md.rst and dm-raid.rst carry no SPDX line; the tree's COPYING sets GPL-2.0. dm-log.c's old header comment says LGPL while its SPDX line says GPL-2.0-only. SPDK is BSD-3-Clause; dnv's LICENSE is MIT. Facts: none of these files is permissively licensed; the GPL's conditions attach to copies and derived versions of the code, comments and tables; a mechanism described in one's own words, and a new on-disk format, are not kernel text. This is not legal advice.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Write both modules from design notes such as this one, not with kernel files open beside the editor: no ported functions, no copied comments, no copied state-table text. Since nothing of today's data plane is kept, define a new on-disk format; that also removes any need to stay compatible with md.

**Evidence.**

- `linux v7.0: drivers/md/md-llbitmap.c` lines 1

  ~~~
  // SPDX-License-Identifier: GPL-2.0-or-later
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 1

  ~~~
  // SPDX-License-Identifier: GPL-2.0-only
  ~~~

- `linux v7.0: drivers/md/dm-log.c` lines 1, 6

  ~~~
  // SPDX-License-Identifier: GPL-2.0-only
  * This file is released under the LGPL.
  ~~~

- `linux v7.0: COPYING` lines 3

  ~~~
  SPDX-License-Identifier: GPL-2.0 WITH Linux-syscall-note
  ~~~

- `spdk-26.09: LICENSE` lines 11-12

  ~~~
  The rest of the SPDK repository uses the Open Source BSD-3-Clause
  license.  SPDK also uses SPDX Unique License Identifiers to eliminate
  ~~~

- `dnv: LICENSE` lines 1

  ~~~
  MIT License
  ~~~


### Q9-assembly-remote. Which parts of md's assembly logic are safe to imitate when legs are remote, another node may assemble after a failover, and a deposed node may still run?

**Answer.** Safe as checks: a generation in each leg's header, written to the surviving legs and not to the failed one; trusting the freshest record's role table over an older leg's own claim; rejecting a leg that calls the freshest failed; refusing to start with fewer in-sync legs than the freshest record counts unless an operator names the legs; a copy position per leg. Not safe: treating "freshest among the legs I can reach" as truth (after a failover the freshest leg may be the unreachable one); resync from the lowest slot when counters are equal; assembly triggered by a leg appearing; letting any node that reaches a leg write its header (a deposed node could raise the generation). md assumes one kernel that sees every member and is the only writer.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Membership truth belongs in etcd, changed only by the worker. Leg headers carry the same generation plus an owner identity as a cross-check, the DN admits one owner per leg, and the mirror bdev is created from an explicit leg list with states, never by examine. This is where a rebuild can be better than today's dependence on mdadm's arbitration.

**Evidence.**

- `linux v7.0: drivers/md/md.c` lines 3923-3925

  ~~~
  pr_warn("md: kicking non-fresh %pg from array!\n",
  rdev->bdev);
  md_kick_rdev_from_array(rdev);
  ~~~

- `linux v7.0: drivers/md/md.c` lines 2111-2112

  ~~~
  * It could happen that our rdev was marked as Faulty, and all other
  * superblocks were updated with +1 event counter.
  ~~~

- `dnv: doc/llm/architecture.md` lines 6959-6961

  ~~~
  counts pick the newer one and resync overwrites the stale leg. dnv adds no
  fencing epoch of its own, so (b) is an explicit dependency on mdadm's
  behaviour ([D16]). (b) holds where md's record of a failed leg reaches a
  ~~~

- `dnv: doc/llm/architecture.md` lines 6962-6963

  ~~~
  surviving leg; a fence that cuts that record off leaves the legs equal,
  and the start's resync copies the lowest in-sync slot over the others.
  ~~~


### X-dm-suspend. What exactly does device-mapper suspend and resume do, as a model for the pass-through module?

**Answer.** Suspend sets a flag so new bios are put on a deferred list, calls the targets' presuspend hooks, waits for in-flight IO to finish, then calls postsuspend. A new table is swapped in only while suspended; resume calls the targets' resume hooks, clears the flag and resubmits the deferred bios. The wait has no timeout. dm copes with IO that cannot finish through a "noflush" suspend: a target may hand such IO back (BLK_STS_DM_REQUEUE) and the core puts the original bio back on the deferred list, to be issued to the new table after resume. The mirror target uses exactly this for the writes it held after a leg failure.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** spdk_bdev_quiesce gives the queue-and-drain half, and it too has no timeout. The pass-through module also needs the hand-back half: bounded leg timeouts and abort below it, and a rule for a write whose leg IO was aborted and may still land later on the DN. Otherwise a suspend taken because a leg hangs will hang as well. The stall must stay under the host's 30 s IO timeout.

**Evidence.**

- `linux v7.0: drivers/md/dm.c` lines 2079-2080

  ~~~
  /* If suspended, queue this IO for later */
  if (unlikely(test_bit(DMF_BLOCK_IO_FOR_SUSPEND, &md->flags))) {
  ~~~

- `linux v7.0: drivers/md/dm.c` lines 3008-3010

  ~~~
  * At this point no more requests are entering target request routines.
  * We call dm_wait_for_completion to wait for all existing requests
  * to finish.
  ~~~

- `linux v7.0: drivers/md/dm.c` lines 920-924

  ~~~
  if ((__noflush_suspending(md) &&
  !WARN_ON_ONCE(dm_is_zone_write(md, bio))) ||
  handle_polled_eagain || first_stage) {
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 493-494

  ~~~
  if (dm_noflush_suspending(ms->ti))
  bio->bi_status = BLK_STS_DM_REQUEUE;
  ~~~


### X-offline-replacement. Does "our mirror does not need online replacement" remove the hard part of a mirror?

**Answer.** Only part of it. With a leg set fixed for the life of a mirror instance, md's hardest code goes away: member pointers changing under IO, the Blocked and FaultRecorded hand-off, replacement slots, hot add and remove. The kernel shows the size of that difference: dm-raid1.c, dm-region-hash.c, dm-log.c and dm-kcopyd.c total 4,168 lines, against 3,500 for raid1.c, 3,033 and 1,628 for the two bitmaps and 10,870 for md.c (shared by all levels). But the copy to a new or returning leg cannot run under suspend, because hosts time out IO after 30 s. So the mirror still needs region recovery while IO runs, a persisted position, a throttle, and its state carried across the re-create.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** The author's split is sound and has a kernel precedent, but it does not reduce the mirror to a fan-out. The reviewer should say it in these words: membership changes offline, copying stays online. The pass-through belongs directly above the mirror and below the lvstore, so that re-creating the mirror does not unload the lvstore.

**Evidence.**

- `linux v7.0: drivers/md (line counts by wc -l, not a quote)` lines whole files

  ~~~
  3500 raid1.c; 10870 md.c; 3033 md-bitmap.c; 1628 md-llbitmap.c; 1531 dm-raid1.c; 727 dm-region-hash.c; 912 dm-log.c; 998 dm-kcopyd.c
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 27

  ~~~
  #define MAX_RECOVERY 1	/* Maximum number of regions recovered in parallel. */
  ~~~

- `linux v7.0: drivers/md/dm-raid1.c` lines 599

  ~~~
  * RECOVERING:	delay the io until recovery completes
  ~~~


### X-discard-semantics. How does md raid1 treat discard, and can the custom mirror copy that rule?

**Answer.** md raid1 treats discard as advice: a discard error on a member is ignored and does not fail the member, a member without discard support is skipped, and nothing makes the members read alike afterwards. llbitmap then marks the chunks Unwritten, and reads of them still go to any member. The plan's lvol layer is different: it does not zero a newly allocated cluster and relies on clusters having been cleared by unmap (established fact 3), so there unmap is the zeroing step. A mirror that copies md's rule could leave old bytes on one leg and zeros on another, and a read would differ by leg.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** In the custom mirror treat UNMAP and WRITE ZEROES as writes: region log first, and every in-sync leg takes them or is excluded. Then either the legs guarantee zeros after unmap, or the mirror serves zeros for such regions itself. This decides whether dnv keeps its promise that a volume never shows another pool's old bytes.

**Evidence.**

- `linux v7.0: drivers/md/raid1.c` lines 456-457

  ~~~
  bool ignore_error = !raid1_should_handle_error(bio) ||
  (bio->bi_status && bio_op(bio) == REQ_OP_DISCARD);
  ~~~

- `linux v7.0: drivers/md/raid1-10.c` lines 120-123

  ~~~
  else if (unlikely(bio_op(bio) ==  REQ_OP_DISCARD &&
  !bdev_max_discard_sectors(bio->bi_bdev)))
  /* Just ignore it */
  ~~~

- `linux v7.0: drivers/md/md-llbitmap.c` lines 92-93

  ~~~
  * 4) discard
  * {Clean, Dirty, NeedSync, Syncing} --Discard--> Unwritten
  ~~~


## Advice (reader's list)

- Ask the author which he means by "dm raid1". Tell him the two sources serve different parts: md raid1 plus llbitmap for the IO rules and the region log; the dm mirror target plus dm core suspend for the shape he proposes (fixed leg set, hold, reconfigure from outside).
- Make one invariant the centre of the mirror: no write that an in-sync leg missed is acknowledged until that leg's exclusion is durable where the next assembler will read it. md does this only on its non-failfast path; dm-raid1 does it with its hold list. With that invariant any in-sync leg is a valid resync source.
- Take from llbitmap: a byte per region with an Unwritten state, map block on all in-sync legs before data, lazy cleaning with whole-block dirtying, no cleaning while a leg is out, reload turns Dirty into NeedSync. Add what it lacks: a cleared-at generation to decide catch-up against full copy, and inward rounding of discards.
- Do not port the per-CPU reference machinery. Give each mirror one owner thread for state changes; other threads read the byte map and keep per-channel counts; drain with spdk_for_each_channel or spdk_bdev_quiesce_range.
- Keep membership truth in etcd, written by the worker. Put a generation and an owner identity in each leg header as a cross-check, create the mirror from an explicit leg list, never assemble by examine, and fence at the DN so a deposed CN can write neither data nor headers.
- Treat UNMAP and WRITE ZEROES as writes in the mirror, and decide who guarantees zeros for never-written regions: the mirror (serve zeros for Unwritten, zero-fill around a first partial write) or the legs.
- Build the clone as its own small module with dm-clone's semantics and two changes: a discard waits for any copy of the region, and a region's bit is persisted before the write that depends on it is acknowledged. Do leg migration as mirror recovery onto a new leg.
- For the pass-through module copy dm's contract (queue new IO, drain, swap the base, resume, resubmit) and add a bounded drain: leg timeouts and abort below, a stated rule for IO that was aborted, and a stall budget under the host's 30 s IO timeout.
- Say plainly that offline replacement removes md's online membership code but not the online copy: budget for range-locked region recovery, a persisted position per leg, and a throttle.
- Read after an unclean start only from the chosen source for regions not yet resynced, as md does; and keep md's last-leg rule (keep the last in-sync leg, refuse writes) instead of tearing the mirror down.
- Write the modules from design notes, not from the kernel files: all of them are GPL-2.0. Use a new on-disk format.
- Before trusting the region log, test it the way upstream did not at first: kill and power-cut runs with a checker that reads every leg, and a leg failure together with a CN failover, which is md's failfast window.

## Risks (reader's list)

- Treating llbitmap as proven: it is labelled experimental at v7.0 and on master, and a fix for stale mirror data landed in August 2026.
- Re-creating md's windows in new code: acknowledgement before the failure record (failfast path), and resync from whichever leg is first when records are equal.
- Hold-until-recorded ties IO progress after a leg failure to wherever the record goes. If that is etcd, a leg failure while the control plane is slow or down stalls writes until hosts time out; this is what LVM disliked in the old mirror.
- A map on remote legs costs an extra network round on first writes, and a short network fault can fail every leg's map write at once; without a last-leg rule the mirror would exclude all legs.
- Lazy cleaning makes each failover resync everything recently written, not only what was in flight; with coarse regions that can be a large copy on every failover.
- An unbounded quiesce: a suspend or a range lock taken while a leg hangs waits for ever unless leg timeouts and abort are set below.
- Copying dm-clone's commit rule (on flush, else every second) into a stack that never flushes loses acknowledged writes at a crash.
- Unwritten regions and discards that differ between legs can return old bytes or different bytes per leg, breaking the tenant promise that dm-thin's zeroing gives today.
- GPL text entering an MIT project through ported functions, comments or tables.
- The no-cache assumption now carries the mirror's own metadata as well as tenant data; if it ever fails for one DN device type, flush must be added through lvol, mirror and bdev_nvme.

## Questions the reader could not settle

- Which did the author mean by "dm raid1": the device-mapper mirror target, or md raid1 as dnv uses it today?
- With three legs, how many in-sync legs must take a write before it is acknowledged, and where is a leg's exclusion recorded: on the surviving legs, in etcd, or both, and which wins at assembly?
- Region size against the lvol cluster size (4 MiB default) and the map block size: what is the cost of the first write to a cold map block over NVMe/TCP, and how much is resynced after a failover?
- Where do the leg header and the map live: inside each leg in front of the data (the stock raid0 probe of LBA 0 and data offsets then matter), or on a small separate metadata device per leg as dm-raid does?
- At assembly, should the map copies of all in-sync legs be merged (OR) instead of read from the first leg, as md does?
- Are the two llbitmap observations real upstream defects: a partly discarded last chunk marked Unwritten, and events_cleared never advanced? Both were read in the code at v7.0 and on master; neither was run.
- What should the pass-through do with a write whose leg IO was aborted during suspend and may still be applied later by the DN?
- Does the DN side guarantee zeros after unmap and for never-written space on every leg type the plan allows?
