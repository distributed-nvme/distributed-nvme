# raid1-io: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: the SPDK raid1 IO path and failure handling, read for the review of the
"SPDK data plane" plan. Tree: spdk-26.09
(VERSION 26.09.0). All paths below are relative to that root. Nothing was built
or run; this is a source read.

Files read in full: module/bdev/raid/raid1.c, bdev_raid.h, bdev_raid_sb.c,
bdev_raid_rpc.c, test/bdev/bdev_raid.sh. Read in targeted parts:
module/bdev/raid/bdev_raid.c (all of it, in six passes), lib/bdev/bdev.c
(quiesce, range locks, io type cache, write zeroes, abort, unregister, examine),
module/bdev/nvme/bdev_nvme.c (defaults, flush, io types, timeout callback),
module/bdev/lvol/vbdev_lvol.c (io types, hot remove), lib/nvmf/ctrlr_bdev.c
(flush), lib/blob/blobstore.c (unmap), test/unit/lib/bdev/raid/raid1.c/raid1_ut.c,
test/unit/lib/bdev/raid/common.c, doc/bdev.md (RAID section), CHANGELOG.md,
MAINTAINERS, schema/schema.yaml (bdev_raid_* RPCs).

## 1. Write path (Q1)

raid1.c:275-328 raid1_submit_write_request
- 286-289: `base_bdev_io_remaining = num_base_bdevs`, default status FAILED.
- 292-321: one write per slot, same iovs, all in parallel. A slot with no
  channel (missing member, or the rebuild target above the rebuild frontier) is
  counted as one FAILED part (296-301).
- completion raid1.c:52-70 raid1_write_bdev_io_completion: on failure
  `raid_bdev_fail_base_bdev(base_info)`, then `raid_bdev_io_complete_part(..1..)`.
- bdev_raid.c:701-718 raid_bdev_io_complete_part: a part whose status differs
  from the default (so: any SUCCESS) sets the io status; the io completes when
  `base_bdev_io_remaining == 0`.

So: the write is acknowledged only after EVERY member has answered (success or
failure), and the status is SUCCESS when at least one member succeeded, FAILED
only when all failed or are missing. Unit test raid1_ut.c:273-321 asserts
exactly this (one ok of n => SUCCESS; none => FAILED).

Side case: a non-ENOMEM submit error on member k (raid1.c:306-318) counts
members k..n-1 as failed parts but does NOT fail them out of the array. If an
earlier member succeeded the write returns SUCCESS and members k..n-1 silently
miss it. Rare (submit errors other than ENOMEM), but there is no handling.

## 2. Member failure and removal (Q2)

Trace from a failed member write:
1. raid1.c:56-63 -> raid_bdev_fail_base_bdev (bdev_raid.c:2415-2419):
   `spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info)`.
   (exec_msg runs inline only when already on the app thread, include/spdk/thread.h:547-558.)
2. raid1.c:67-69: the part is completed right away; when it is the last part the
   user's write completes now.
3. bdev_raid.c:2396-2413 _raid_bdev_fail_base_bdev: sets is_failed, logs
   "Failing base bdev in slot %d", calls _raid_bdev_remove_base_bdev.
4. bdev_raid.c:2299-2354: remove_scheduled = true; for raid1 goes to
   raid_bdev_remove_base_bdev_quiesce (2192-2199) -> spdk_bdev_quiesce on the
   whole raid bdev (or, when a rebuild runs, through the process thread first).
5. lib/bdev/bdev.c:10819-10854 bdev_lock_lba_range_check_io: the quiesce waits,
   polling, "until any outstanding IO overlapping with this range are completed".
   New IO is parked: bdev.c:3860-3866 (`TAILQ_INSERT_TAIL(&ch->io_locked, ...)`).
6. bdev_raid.c:2155-2190 raid_bdev_remove_base_bdev_on_quiesced: sets the sb
   entry to RAID_SB_BASE_BDEV_FAILED (or MISSING for a hot-removed bdev), calls
   raid_bdev_write_superblock.
7. bdev_raid_sb.c:353-449: seq_number++, crc, one plain write to each member
   that is configured and not being removed (365-369). The failed member's own
   superblock is never updated. No flush after the write.
8. bdev_raid.c:2140-2152 write_sb_cb -> 2131-2137 remove_base_bdev_cont:
   deconfigure, then for each channel put the member's channel (2097-2116).
9. bdev_raid.c:2119-2128: free the member (release claim, close desc),
   spdk_bdev_unquiesce.
10. bdev_raid.c:2061-2080: num_base_bdevs_operational--, and deconfigure the
    whole raid when it falls under min_base_bdevs_operational.

Order of the acknowledgement and the superblock: the acknowledgement is first,
by construction. The superblock is touched only in step 6, which runs only when
the quiesce has completed, and the quiesce cannot complete while the triggering
write (or any other write) is still outstanding on the raid bdev. Every write
that completes between the first member error and step 7 is acknowledged as
success while the on-disk superblocks still call the failed member CONFIGURED.

Crash in that window: at the next assembly all three superblocks carry the same
seq_number and all list the member as CONFIGURED; raid_bdev_create_from_sb
(bdev_raid.c:3705-3712) counts it operational; there is no dirty flag
(bdev_raid_sb.c:83 `/* TODO: sb->state */`), no write-intent bitmap, no journal
and no resync (grep for bitmap|dirty|resync|journal|intent|unclean in
module/bdev/raid finds nothing). The stale member is assembled as in sync and
serves reads. The window is not small: it lasts for the drain of all in-flight
IO (including IO waiting on another slow member) plus a superblock write to the
remaining members over the network.

The same hole exists with no member failure at all: writes in flight at a crash
can be on one member and not on another; nothing records that, and nothing
resyncs. md does a resync (bitmap-guided) after an unclean stop; this module
has no equivalent. For the thin lvstore above, this means reads of a block that
was being written at the crash can return different data from different
members.

### Bug: superblock write failure leaves the raid bdev quiesced for good
bdev_raid.c:2140-2152: when the superblock write fails,
`raid_bdev_remove_base_bdev_done(base_info, status); return;` and
raid_bdev_remove_base_bdev_done (2061-2080) only clears remove_scheduled and
calls remove_cb. The only spdk_bdev_unquiesce on the removal path is at 2126,
reached only after a successful superblock write. So the raid bdev stays
quiesced: all later IO is parked in io_locked (no timeout, not aborted by
unregister: bdev.c:5064-5071 aborts only nomem and buf-wait IO), a later
removal's quiesce goes to pending_locked_ranges (bdev.c:10952-10957), and
unregister waits for the range (bdev.c:8766-8770). Only a process restart
clears it. Trigger: a second member is unreachable while the first one's
failure is being recorded (two disk nodes down, or the controller node cut off
from two of three). The unit test cannot see it: its superblock write stub
always succeeds (test/unit/lib/bdev/raid/bdev_raid.c/bdev_raid_ut.c:218-222).

### Bug candidate: write error during rebuild, in the rebuilt range
bdev_raid.c:215 `raid_ch_processed = calloc(1, sizeof(*raid_ch_processed));` is a
bare struct, not an io channel context. bdev_raid.c:880 and 636 set
`raid_io->raid_ch` to it for IO in the already rebuilt range. raid1.c:59 calls
raid_bdev_channel_get_base_info(raid_io->raid_ch, ...) on a member error, and
that function (bdev_raid.c:155-158) does spdk_io_channel_from_ctx(raid_ch)
(lib/thread/thread.c:2578-2582: ctx minus sizeof(struct spdk_io_channel)) and
spdk_io_channel_get_io_device(ch) (`ch->dev->io_device`). For the calloc'ed
struct that pointer is before the allocation. Reading: out of bounds read, most
likely a crash of the whole application, when a member write/unmap/flush fails
during a rebuild for a block below the rebuild frontier. The unit tests stub
this function (test/unit/lib/bdev/raid/common.c:290-294), and the functional
rebuild-with-IO test injects no errors. Not run here; inferred from the code.

## 3. Read path (Q3)

- raid1.c:219-236 raid1_channel_next_read_base_bdev: the member with the fewest
  outstanding read blocks on this channel (per thread); ties go to the lowest
  slot. No latency measure, no preferred member, no option.
- error: raid1.c:190-207 -> raid1_read_other_base_bdev (148-188) tries the other
  members in slot order; on the first success raid1_correct_read_error
  (97-126) writes the data back to the member that failed; if that write fails
  the member is failed out, and the read still returns SUCCESS (79-95).
  If every member fails the read: the member tried first is failed out and the
  read returns FAILED (184-187).
- The rewrite takes no range lock or quiesce (raid1.c:113-116 is a direct
  raid_bdev_writev_blocks_ext). A user write to the same blocks that lands
  between the read from the good member and the rewrite is overwritten on that
  one member by the older data. Inferred.
- No checksum on data. The superblock has crc32c (bdev_raid_sb.c:130-135).
  raid1 does not accept DIF/DIX base bdevs (raid1.c:619-631 sets no
  dif_supported; bdev_raid.c:3552-3557 rejects them).
- No scrub, verify or check: bdev_raid.h:16-20 has only RAID_PROCESS_REBUILD;
  bdev_raid.c:205-207 "In the future we may have other types of processes ...
  like data scrubbing".

dnv today uses md's check, scheduled by the worker (dnv doc
llm/cnagent.md:3095 "The md check"), the md write-intent bitmap
(llm/architecture.md:184-188) and failfast (llm/cnagent.md:1698-1708). None of
the three has an SPDK raid1 equivalent.

## 4. Hung member (Q4)

- The raid module has no timer. grep timeout|poller|abort in module/bdev/raid:
  only the rebuild QoS poller (bdev_raid.c:63, 3088).
- A write completes only when all members answered (section 1), so one member
  that never answers holds every write that touched it.
- The raid bdev does not support ABORT (bdev_raid.c:1056-1068, default false),
  so spdk_bdev_abort from above returns -ENOTSUP (bdev.c:7832-7834).
- Removing the hung member by RPC does not help: removal quiesces the raid bdev
  first, and the quiesce waits for the hung IO (bdev.c:10830-10843).
- So the only source of a bound is the base bdev. bdev_nvme defaults
  (module/bdev/nvme/bdev_nvme.c:271-303): timeout_us 0, action_on_timeout NONE,
  ctrlr_loss_timeout_sec 0, reconnect_delay_sec 0, fast_io_fail_timeout_sec 0,
  transport_ack_timeout 0. The timeout callback is registered only when
  timeout_us > 0 (6152-6158). The one in-tree test of raid1 over NVMe-oF legs
  sets `--ctrlr-loss-timeout-sec=2 --fast-io-fail-timeout-sec=2
  --reconnect-delay-sec=1` (test/bdev/bdev_raid.sh:1039-1040).

## 5. Flush, unmap, write zeroes (Q5)

- raid1.c:368-433 raid1_submit_null_payload_request: UNMAP and FLUSH go to
  every member; completion is the write completion (362-366), so: success when
  one member succeeds, a failing member is failed out.
- WRITE_ZEROES is not supported by the raid bdev (bdev_raid.c:1056-1068). The
  bdev layer emulates it with zero-buffer writes (bdev.c:4137-4139,
  6929-6937), which then fan out as ordinary writes to all members.
- UNMAP/FLUSH/RESET are reported when the level has a null-payload handler and
  every base bdev that is present supports the type (bdev_raid.c:1016-1039).
  The answer is cached once at registration (bdev.c:8539-8541).
- bdev_nvme reports UNMAP when the remote controller sets ONCS DSM
  (bdev_nvme.c:3642-3644).
- raid bdev sets write_cache = 0 (bdev_raid.c:1634).
- FLUSH in the plan's stack: the lvol bdev does not support FLUSH
  (module/bdev/lvol/vbdev_lvol.c:843-860), and the NVMe-oF target answers a
  Flush with success when the bdev lacks it (lib/nvmf/ctrlr_bdev.c:705-713).
  So a host Flush ends at the controller node's target and never reaches the
  raid1 or the disk nodes. Even a flush that did reach a leg: bdev_nvme
  completes it without sending unless write_cache and `enable_flush` are set,
  and enable_flush defaults to false (bdev_nvme.c:299, 3440-3445). Durability
  then rests on every disk node's device being durable at write completion.
- UNMAP and member equality: on the disk node a thick lvol passes unmap of
  allocated clusters to the device (lib/blob/blobstore.c:3346-3348). Whether the
  three devices then read the same bytes depends on the devices. raid1 has no
  way to notice a difference.

## 6. Minimum members (Q6)

- raid1.c:619-623: base_bdevs_min = 2, constraint MIN_BASE_BDEVS_OPERATIONAL 1.
- bdev_raid.c:1563-1569: min_operational = 1 for any member count.
- 3 -> 2 -> 1: stays online; each removal is a whole-bdev quiesce + superblock
  write + channel update. Writes keep being accepted on one member.
- 1 -> 0: bdev_raid.c:2068-2074 -> raid_bdev_deconfigure (2018-2032): state
  OFFLINE, spdk_bdev_unregister. The last member is failed like any other;
  there is no "keep the last one" rule. When the last member goes, the
  superblock write has no target (bdev_raid_sb.c:365-369), so that member's
  on-disk superblock still calls itself CONFIGURED: it is the one the next
  assembly starts from.
- Above: IO gets SPDK_BDEV_IO_STATUS_FAILED (NVMe Internal Device Error,
  bdev.c:8354-8356), then the REMOVE event. The lvstore closes
  (vbdev_lvol.c:144-153 "bdev %s being removed: closing lvstore %s"), its lvols
  go, and a raid0 above them goes too (raid0 has no removal tolerance:
  bdev_raid.c:2334-2337).
- A transient outage of the controller node's network that fails IO on all
  three legs therefore takes the array apart; afterwards two legs need a full
  rebuild, one after the other.

## 7. Policy options (Q7)

- bdev_raid.h:535-540: the only module options are process_window_size_kb and
  process_max_bandwidth_mb_sec.
- schema/schema.yaml:4768-4796: bdev_raid_create takes name, strip_size_kb,
  raid_level, base_bdevs, uuid, superblock.
- No minimum in-sync count for writes, no write-mostly, no preferred read
  member, no read policy, no failfast flag.
- RPC list (bdev_raid_rpc.c): bdev_raid_get_bdevs, bdev_raid_create,
  bdev_raid_delete, bdev_raid_add_base_bdev, bdev_raid_remove_base_bdev,
  bdev_raid_set_options.

## 8. Overlapping writes (Q8)

- raid1 sends each write straight to every member (raid1.c:292-321). No lock,
  no order. Range locks exist only for the rebuild window
  (bdev_raid.c:3023-3025) and whole-bdev quiesce for member removal and rebuild
  finish.
- Two overlapping writes in flight together can be applied in different orders
  on different legs (separate TCP connections, separate threads) and leave the
  legs different for good. Nothing detects it.
- The ticket spec's order rule (ticket-admission-spec.md section 5 and 10.3:
  accepted writes on the same blocks go down one at a time) would give the
  needed order for host writes, if every write to a slice lvol passes the
  owner's admission. It does not cover the module's own writes (read repair).

## 9. In-flight writes at removal, rebuild (Q9)

- Nothing is tracked. The only persistent record is the member state in the
  superblock.
- Re-adding a member always runs a full rebuild from block 0 to the end:
  process is calloc'ed (window_offset 0, bdev_raid.c:3245), ends at
  `window_offset == blockcnt` (3057-3061); raid1 copies read-from-raid,
  write-to-target (raid1.c:564-584, 528-548). No skip of unwritten ranges.
- Progress is not persisted; the target becomes CONFIGURED in the superblock
  only at the end (bdev_raid.c:2614-2638). A restart mid-rebuild starts over.
- One rebuild at a time. RPC path refuses: bdev_raid.c:3626-3630 "raid bdev
  '%s' is in process" -EPERM. The examine path does not check: 3341-3349
  `/* TODO: defer if rebuild in progress on another base bdev */` then
  `assert(raid_bdev->process == NULL)`. With three members, when two failed legs
  come back and are examined while the first rebuild runs, a debug build
  aborts; a release build (asserts compiled out) goes on and
  raid_bdev_ch_process_setup (bdev_raid.c:197-244) overwrites the running
  rebuild's per-channel offset, target channel and ch_processed. Inferred.
- A late write on the failed leg (still queued at the disk node when the
  controller node gave up) is harmless only if it cannot land after the rebuild
  has passed that block. That needs the disk node to end the old association
  before it accepts the new one (the spec's 10.5 rule, per leg).

## 10. Assembly rules that matter for failover

- bdev_raid.c:3365-3366: the raid is configured only when
  `num_base_bdevs_discovered == num_base_bdevs_operational`; the operational
  count comes from the superblock (3709-3712) or is the full count for a new
  raid (1721). It is lowered only while ONLINE (2069, 2336). 2321-2322:
  "Removing a base bdev at this stage does not change the number of operational
  base bdevs". There is no RPC or code path to start an array with fewer
  members than its superblock expects. The functional test shows the wait
  (test/bdev/bdev_raid.sh:576-582).
  Consequence: controller node and one disk node lost together (superblocks
  still say three) => the standby cannot bring the slice up.
- bdev_raid_create over bdevs that carry a superblock fails
  (test/bdev/bdev_raid.sh:521-523), and a raid without superblock also needs all
  members to start.
- Every assembly writes the superblock and bumps seq_number
  (bdev_raid.c:1972-1998, bdev_raid_sb.c:432).
- The raid module examines every new bdev (bdev_raid.c:1497 examine_disk,
  bdev.c:724-728 auto examine, default true at bdev.c:45) and assembles from
  superblocks by itself. A second controller node that attaches the legs
  assembles the same array, writes superblocks, and its lvol module would load
  the same lvstore.
- seq_number is the only version. Equal numbers with different content are not
  resolved (3858-3879 handles only > and <); a newer superblock that turns up
  when the raid is already online is only logged, -EBUSY (3863-3868). There is
  no owner or epoch in the superblock.
- Slots are fixed at creation; add needs an empty slot (3646-3659,
  schema.yaml:4811-4813). No replace operation, no fourth mirror for a
  migration.
- During a rebuild, writes always go to the old members; the target gets them
  only below the frontier (bdev_raid.c:855-883, 227-235). A raid1 rebuild is a
  two-way mirror from the first block copied, not a one-way clone.

## 11. Maturity (Q10)

- doc/bdev.md:486-507 is the whole user documentation: 14 lines of text. It
  says "For RAID levels with redundancy (1 and 5F) degraded operation and
  rebuild are supported" and that the superblock "is not enabled by default for
  backward compatibility". No statement on crash consistency, failure
  semantics or the superblock format.
- "experimental" appears only for the first raid0 module in v18.07
  (CHANGELOG.md:4864-4867). Nothing in the tree calls raid1 experimental.
- MAINTAINERS:370-373: "RAID BDEV MODULE", one maintainer, "S: Supported".
- CHANGELOG: v18.07 raid module (raid0); v22.05 concat; v22.09 raid5 renamed
  raid5f; raid1: no entry (raid1.c header: Copyright 2022); v23.09
  bdev_raid_remove_base_bdev; v24.01 rebuild for raid1/raid5f, superblock,
  bdev_raid_add_base_bdev, bdev_raid_set_options (1160-1172); v24.05 "Added
  RAID1 I/O error handling", re-add starts rebuild (1021-1029); v26.05 clear_sb
  (280-284). No raid entries in v24.09 to v26.01 and none in v26.09.
- TODO comments: bdev_raid_sb.c:83 (sb->state), bdev_raid.c:3107 (update sb
  when a rebuild fails to start), 3343 (defer second rebuild), 1896, 1258.
- Functional tests (test/bdev/bdev_raid.sh), run only with SPDK_TEST_RAID=1
  (autotest.sh:172-175): state changes with 2..4 members; assembly from
  superblock including degraded and old-superblock cases; one injected read or
  write error on malloc bdevs (855-917); rebuild with and without bdevperf IO
  for 2 and 4 members (634-853, 1234-1239); resize; unmap data check on raid1
  of two malloc bdevs; lvstore + thin lvol on raid1 of two aio files under fio
  (107-166); raid1 of ten NVMe/TCP legs, listeners pulled under fio, pass =
  "the target did not crash" (980-1116, "Reproduces issue:
  https://github.com/spdk/spdk/issues/3703", a use-after-free).
- Not tested anywhere: process kill or power loss and what the members hold
  afterwards; a member that hangs; superblock write failure; errors during a
  rebuild; two members returning together; overlapping writes; member equality
  after any failure test except the rebuild compare.
- Unit tests: raid1_ut.c has four cases (start, read balancing, write error,
  read error) with stubs for the generic layer.

## 12. What stock raid1 gives, in one paragraph

A write is acknowledged when all present members answered and at least one
accepted it. A member that fails a write is dropped, and that fact is recorded
on the others after the acknowledgement. One member is enough to keep serving
writes. A returning member is copied in full, one at a time. After an unclean
stop nothing is compared or resynced. Nothing ever compares members. That is
weaker than Ceph size 3 / min_size 2 on four counts: a write can be
acknowledged with one copy; the record of who is stale can be lost in a crash;
replicas are not reconciled after a crash; there is no scrub. (The Ceph and
Mayastor comparisons are from memory, not checked here: Ceph acknowledges after
all acting replicas commit and stops IO under min_size; OpenEBS Mayastor does
not use bdev_raid but its own nexus module, with child state kept in etcd and a
partial rebuild log.)

## 13. Work the plan needs in this area

1. Make the failure of a member durable before any write that the member
   missed is acknowledged (superblock on the others, or a record the control
   plane keeps). The present removal path cannot simply be reordered: it
   quiesces, and a held write blocks the quiesce.
2. Crash consistency: a write-intent bitmap or region log plus a resync at
   unclean start; or a rule that an unclean start trusts one member and rebuilds
   the others.
3. A minimum in-sync member count for writes (refuse or hold under it), chosen
   per pool.
4. Fix: unquiesce and handle the member when the superblock write fails.
5. Fix: the write-error path for IO routed through ch_processed.
6. Fix or forbid: a second rebuild started through examine.
7. A forced/degraded start with the member list given by the control plane, and
   an owner/epoch in the superblock (or no automatic examine and all membership
   in etcd).
8. Bounded failure detection: bdev_nvme timeouts set by the agent on every leg;
   decide what a hung leg does to the other legs' writes.
9. Partial rebuild (bitmap-guided) so that a short leg outage does not cost a
   full copy; several rebuilds or a queue.
10. A scrub process that compares members, with a repair rule.
11. Range lock around the read-error rewrite.
12. Keep-the-last-member rule: return IO errors instead of taking the array and
    the lvstore down.
13. Fencing on the disk node per leg (one association per controller node,
    old one ended first), and no automatic assembly on standbys.
14. Decide flush: disk node devices without volatile cache, or carry flush
    through lvol and bdev_nvme.
15. For leg migration and the dm-clone role: a replace operation or a spare
    slot, and a one-way copy mode.
16. Tests: kill -9 and power-cut tests with a data checker that reads every
    member, hung-leg tests, errors during rebuild.

## 13a. Late additions (checked after the list above was written)

- There is no "assemble" RPC. raid_bdev_examine is reachable only as the
  module's examine_disk callback (bdev_raid.c:1497, 4099). Assembly from
  superblock therefore happens only when the bdev layer examines a leg:
  automatically at registration, or through the bdev_examine RPC, which is
  refused while auto examine is on (lib/bdev/bdev.c:845-848 "Manual examine is
  not allowed if auto examine is enabled") and works once per registered bdev
  (850-853; the allowlist entry goes away at unregister, 8716). After an array
  was freed (all legs failed) while the leg bdevs stayed registered, the agent
  must re-register the legs (detach and attach the NVMe controllers) or run with
  auto examine off.
- bdev_raid_create over legs that carry a superblock fails in both cases:
  another array's uuid gives -EEXIST (bdev_raid.c:3407-3408 "Superblock of a
  different raid bdev found on bdev %s"); the same uuid reaches
  raid_bdev_examine_sb, which finds the just-created raid with sb == NULL and
  returns -EINVAL (3852-3856 "raid superblock is null"). A failed create calls
  raid_bdev_delete(..., true, ...) (1666-1669), but the clear runs only when
  raid_bdev->sb != NULL (2597-2600), so foreign superblocks are not wiped in
  this case.
- lvol adds no ordering for overlapping writes: for an allocated cluster the
  blobstore passes the write straight to the device
  (lib/blob/blobstore.c:3239-3260, bs_batch_write_dev). Write zeroes on an
  allocated cluster becomes bs_batch_write_zeroes_dev, which on a raid1 base is
  emulated as zero-buffer writes to all legs.
- Default build compiles asserts out: CONFIG:23 CONFIG_DEBUG=n,
  mk/spdk.common.mk:309 `COMMON_CFLAGS += -DNDEBUG -O2`.
- Superblock format: version 1.0 (bdev_raid.h:444-445), 118 reserved bytes in
  the header and 23 per member (bdev_raid.h:470, 508), `flags` fields unused,
  RAID_SB_BASE_BDEV_SPARE defined and never used. There is room for a dirty
  flag, an epoch or an owner without a format break.
- How realistic is the stuck-quiesce case: when two legs fail in the same
  instant, both are marked remove_scheduled before the first superblock write
  and the write skips both, so it succeeds. The stuck case needs the second
  leg to fail (or hang) after the first eviction's quiesce completed and before
  its superblock write returned. During that time the array is quiesced, so no
  user IO can report the second leg; the superblock write is the first IO to
  meet it. TCP connections to different disk nodes time out at slightly
  different moments, so this ordering is the likely one in a network fault.

## 14. Could not settle

- Whether the ch_processed error path really crashes (needs a run with an
  injected write error during rebuild).
- Whether upstream has fixes after 26.09 for the superblock-write-failure path
  or the second-rebuild TODO (no network here; the tree is not an SPDK git
  checkout, so no history).
- How long the ack-before-superblock window is in practice on NVMe/TCP legs.
- How blobstore behaves when its metadata reads differ between members after a
  crash (other area).
- Exact bdev_nvme behaviour for queued IO during reconnect with the timeouts
  the plan would choose (other area).
