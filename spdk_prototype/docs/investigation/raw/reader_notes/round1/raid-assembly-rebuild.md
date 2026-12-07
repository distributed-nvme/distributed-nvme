# Working notes: area "raid-assembly-rebuild"

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

SPDK tree: spdk-26.09 (VERSION 26.09.0). All paths below are
relative to that root unless they start with "/". Nothing was built or run. Read-only work.

Files read in full: module/bdev/raid/bdev_raid.c (4147 lines), bdev_raid_sb.c, bdev_raid.h,
bdev_raid_rpc.c, raid1.c, include/spdk/module/bdev/raid.h. Read in part: test/bdev/bdev_raid.sh,
schema/schema.yaml (raid and lvol RPCs), doc/bdev.md (RAID section), CHANGELOG.md (raid entries),
lib/bdev/bdev.c (examine, claims, quiesce, blockcnt change), module/bdev/nvme/bdev_nvme.c (uuid),
lib/nvmf/subsystem.c (ns uuid default, ns open and claim), module/bdev/lvol/vbdev_lvol.c (io types, examine).
dnv docs read for comparison: main:doc/llm/glossary.md, architecture.md (Migration).

Basis tags used: [V] verified in source, [I] inferred from source with a reasoning step,
[M] from memory, not checked here, [NF] searched, not found.

---------------------------------------------------------------------------------------------------
## 1. Superblock (Q1)

Layout [V] (bdev_raid.h:444-520):
- struct raid_bdev_superblock, 256 bytes fixed + 64 bytes per slot. 3 slots = 448 bytes, 4 slots = 512.
  Max 256 + 255*64 = 16576 bytes; min data offset 1 MiB (bdev_raid.h:13).
- header: signature "SPDKRAID", version 1.0, length, crc (crc32c of whole sb), flags (unused),
  uuid (array), name[64], raid_size (blocks), block_size, level, strip_size, state, seq_number,
  num_base_bdevs, base_bdevs_size.
  - `state` is never set: bdev_raid_sb.c:83 "/* TODO: sb->state */".
- per slot (struct raid_bdev_sb_base_bdev): uuid (of the member bdev), data_offset, data_size,
  state, flags (unused), slot.
  - states (bdev_raid.h:449-454): MISSING=0, CONFIGURED=1, FAILED=2, SPARE=3.
    SPARE is referenced nowhere else in the tree (grep RAID_SB_BASE_BDEV_SPARE: only the definition).
- No field for: dirty/clean, rebuild offset, owner/host, event history, bitmap location.

Where [V]: one copy per member at LBA 0.
- read: bdev_raid_sb.c:312 `spdk_bdev_read(desc, ch, ctx->buf, 0, ctx->buf_size, ...)`
- write: bdev_raid_sb.c:372-375 `spdk_bdev_write_blocks_with_md(..., raid_bdev->sb_io_buf, raid_bdev->sb_io_md_buf, 0, ...)`
- A bad CRC is treated as "no superblock" (bdev_raid_sb.c:173-176 -> -EINVAL -> bdev_raid.c:4078-4082
  "no valid superblock, check if it can be claimed anyway").

seq_number [V]: bdev_raid.h:503 "sequence number, incremented on every superblock update";
bdev_raid_sb.c:432 `sb->seq_number++;` inside raid_bdev_write_superblock. Only use: comparison at examine
(bdev_raid.c:3858, 3873).

Write points [V] (all callers of raid_bdev_write_superblock / clear):
1. bdev_raid.c:1998 raid_bdev_configure: every time the array goes online, i.e. creation AND every assembly.
2. bdev_raid.c:2183 member removed from an online array (state FAILED if is_failed else MISSING).
3. bdev_raid.c:2490 after a resize.
4. bdev_raid.c:2637 after a background process finished with status 0 (target -> CONFIGURED, uuid, data_offset).
5. bdev_raid.c:2598 clear on delete with clear_sb; also bdev_raid.c:1668 on a failed create.
Not written: at rebuild start, during rebuild, at clean shutdown (raid_bdev_fini_start does no IO), periodically.
Written only to members with is_configured && !remove_scheduled (bdev_raid_sb.c:365), so a dropped member keeps
its old superblock (old seq, still calling itself CONFIGURED).

data_offset [V] (bdev_raid.c:3514-3534): with superblock, 1 MiB / data block size (2048 at 512 B), rounded up
to the member's optimal_io_boundary if set; kept from the superblock on assembly; cleared to 0 when a slot is
freed so it is recomputed for a new member (bdev_raid.c:443-444). Without superblock: 0.
Test: test/bdev/bdev_raid.sh:1133 expects 2048, :1143 expects 2070 with boundary 30.

---------------------------------------------------------------------------------------------------
## 2. Assembly at examine (Q2)

Flow [V]:
- raid_bdev_examine (bdev_raid.c:4098) is the module's examine_disk. Runs for each bdev at registration
  (lib/bdev/bdev.c:9482-9483) if auto-examine is on (bdev.c:724-728) or once after `bdev_examine <name>`.
- reads sb read-only; valid -> raid_bdev_examine_sb; invalid -> raid_bdev_examine_no_sb.
- raid_bdev_examine_sb (3827-3971):
  - find existing raid by sb uuid.
  - existing and sb newer (seq >): if raid is not configuring -> warn + -EBUSY (3863-3867); else delete the raid
    and re-create from the newer sb (3870-3872).
  - existing and sb older (seq <): use the raid's current sb (3873-3878).
  - equal: nothing compared.
  - find this bdev's uuid in the chosen sb; absent -> "raid superblock does not contain this bdev's uuid" -EINVAL.
  - no raid yet: raid_bdev_create_from_sb (3684-3720): name and uuid from sb, operational = count of CONFIGURED
    slots, uuid copied into base_info only for CONFIGURED slots; afterwards raid_bdev_examine_others looks for the
    other expected members that are already registered.
  - raid ONLINE: slot from sb, asserts (not configured, state MISSING/FAILED, uuid null), "Re-adding bdev %s to
    raid bdev %s." (3924-3932) -> configure -> becomes rebuild target.
  - raid not online: state != CONFIGURED -> "Bdev %s is not an active member of raid bdev %s. Ignoring." (3934-3938).
- raid_bdev_configure_base_bdev_cont (3336-3384): array is configured (goes online) when
  num_base_bdevs_discovered == num_base_bdevs_operational (3365-3366).
- raid_bdev_configure (1943-2004): start module, check block_size and raid_size against sb, write sb (seq+1),
  then register the bdev.

Consequences:
- Degraded start is automatic only if the superblock already says so (loss recorded while running).
  Test bdev_raid.sh:557-589.
- A member the newest superblock calls CONFIGURED but that never appears -> array stays "configuring" forever.
  No timeout. No RPC to force. RPC list (bdev_raid_rpc.c:67,145,222,288,346,377): bdev_raid_get_bdevs, _create,
  _delete, _add_base_bdev, _remove_base_bdev, _set_options. doc/bdev.md:494-497: "will surface the RAID volume
  after all of the member disks are available".
- Workarounds for a forced start with stock code, all bad [I]:
  - bdev_raid_create over bdevs that carry a superblock fails: other uuid -> "Superblock of a different raid bdev
    found on bdev %s" -EEXIST (3407-3408); same uuid -> routed to examine_sb, which finds the raid being created
    with sb == NULL -> "raid superblock is null" -EINVAL (3852-3856). Test :521-523 "Should fail due to superblock
    still present on base bdevs".
  - bdev_raid_delete --clear-sb on the configuring array and creating a fresh array from the survivors works but
    throws the metadata away and needs a placeholder for the third slot.
- "Early fail" is available: bdev_raid_remove_base_bdev on a still-registered dead leg writes MISSING into the
  survivors (2167-2185). It cannot be done when CN and DN die together.
- Stale member cannot start the array alone [I]: its own old superblock still lists the others as CONFIGURED, and
  the superblock is only rewritten when the array goes online. A forced-start feature would remove this property
  (a force-started stale member would get seq+1 and look as new as the real survivors).
- Reappearing member [V]: online + listed MISSING/FAILED -> automatic re-add and full rebuild (also CHANGELOG.md:1029,
  test :826-831). Examined while configuring -> ignored; not retried later because examine runs once per registration
  and raid_bdev_examine_others skips slots with null uuid (3804); test :621 expects is_configured false. Then
  bdev_raid_add_base_bdev is needed (it lands on the same re-add path, 3399-3405). Replaced member -> refused (test :838-847).
- After bdev_raid_delete without clear_sb the members keep their superblocks but nothing re-examines them; assembly
  needs the base bdevs to be registered again (detach/attach), or with auto-examine off one `bdev_examine` per
  registration (a second call returns -EEXIST "Duplicate bdev name for manual examine", bdev.c:850-853).

Unguarded re-add from examine [I] (missing guard is [V]):
- RPC path: bdev_raid.c:3626-3630 "raid bdev '%s' is in process" -EPERM.
- examine path: only bdev_raid.c:3343-3344 "/* TODO: defer if rebuild in progress on another base bdev */
  assert(raid_bdev->process == NULL);" and 3927 "assert(base_info->is_configured == false);".
  Non-debug builds compile asserts out: mk/spdk.common.mk:309 "COMMON_CFLAGS += -DNDEBUG -O2".
- Case A, 3-member array, B and C dropped, B returns (rebuild B starts), C returns during it:
  discovered(2)==operational(2) -> C becomes a second target; raid_bdev_start_rebuild -> raid_bdev_ch_process_setup
  on every channel resets raid_ch->process.offset to the new process's 0 and replaces ch_processed
  (bdev_raid.c:203, 219-235) -> host writes to the part B already copied stop reaching B; raid_bdev->process is
  overwritten (3153). B later "finishes" and is recorded CONFIGURED although stale. Debug build: abort.
- Case B, C dropped, D being rebuilt into C's slot, C's bdev is registered again:
  current sb still has slot entry {uuid C, FAILED} (the entry is only rewritten at finish), so C is found, the
  ONLINE branch takes base_info of D's slot, 3931 overwrites base_info->uuid with C's uuid, then
  raid_bdev_configure_base_bdev fails with "Name mismatch" (3466-3469) but the uuid stays overwritten; at finish
  2629-2632 persists C's uuid as CONFIGURED for that slot. Next assembly: D is rejected ("does not contain this
  bdev's uuid"), stale C is accepted as in sync. Debug build: abort at 3927.
- Upstream test covers a replaced member returning only after the rebuild finished (:838-847).
- Mitigation: auto-examine off and never examine a dropped member while a rebuild runs; or a small source fix
  (return -EBUSY in the ONLINE branch when process != NULL or the slot is occupied).

---------------------------------------------------------------------------------------------------
## 3. Without superblock (Q3) [V]

- Nothing on the members. data_offset 0: a raid1 member is byte-identical to the array.
- Persistence only through the app's saved JSON config: raid_bdev_write_config_json (1174-1214) emits
  bdev_raid_create {name, uuid, strip_size_kb, raid_level, base_bdevs[names]}; with a superblock it emits nothing
  ("raid bdev configuration is stored in the superblock", 1182-1185). A removed slot is saved as
  "removed_base_bdev_%u" (1206), so a degraded array reloaded from config waits forever.
- Members identified by name given at create, or uuid; matched only while the array is configuring and has no sb
  (raid_bdev_examine_no_sb, 3722-3741).
- All named members must be present; all are trusted as in sync (no initial sync anywhere: raid_bdev_start_rebuild
  has a single caller, 3374, the add-to-online-array path).
- Lost: member states, seq_number, auto assembly, auto re-add, rebuild knowledge.
- Needed for the plan's raid0 front device: its members are shared by all CNs and must be used from LBA 0.

---------------------------------------------------------------------------------------------------
## 4. Unclean shutdown (Q4)

[NF] grep -n -i -E "bitmap|resync|dirty|journal|intent|delta|faulty|write.hole|hot.?spare|replace|grow|seek_|unclean"
over module/bdev/raid/*.c and *.h: no hits. The process framework only has RAID_PROCESS_REBUILD
(bdev_raid.h:16-20); comment bdev_raid.c:205-207 mentions "data scrubbing" as a future type.
test/bdev/bdev_raid.sh has no kill -9 / unclean test (grep: none).

Next assembly [I]: members with the same seq_number and CONFIGURED are all taken as in sync; superblock rewritten
with seq+1; no comparison, no copy. Reads: raid1_channel_next_read_base_bdev (raid1.c:219-236) picks the member
with the fewest outstanding read blocks on that channel (ties: lowest slot). So for a block with a write in flight
at the crash the members can hold different data and two reads can differ; it stays so until the block is
rewritten, a member is rebuilt, or the read source changes (e.g. slot 0 fails later).

Exposure of the layer above [I/M]: the lvstore metadata (blob md pages, extent pages for thin allocation) lives on
this raid1. A page whose write was in flight can read "allocated" from one member now and "not allocated" from
another after the next restart. Not checked in blobstore source (other area).

Write acknowledged before the failure is recorded [V for the mechanism, I for the consequence]:
- raid1 write: default status FAILED, any successful member write flips the IO to SUCCESS
  (raid1.c:286-289; bdev_raid.c:702-718). So 1 of 3 is enough.
- failing member: raid1.c:52-70 calls raid_bdev_fail_base_bdev and immediately completes its part.
- raid_bdev_fail_base_bdev (bdev_raid.c:2415-2419) posts to the app thread -> _raid_bdev_remove_base_bdev ->
  spdk_bdev_quiesce (2197) which waits for in-flight IO (bdev.c:10830-10845) -> on_quiesced writes the superblock
  with FAILED (2177-2183).
- So host ack comes first, durable record later. Crash in between: three equal superblocks, one member missing an
  acknowledged write, assembled as in sync.
- Reachable without a double fault [I]: when an old CN is fenced at the DNs one after another while it still serves
  writes, a write can succeed on the not-yet-fenced DNs and fail on the fenced one; the old CN acks it; its
  superblock update may be blocked by the fence. The new CN then sees equal superblocks.
- md comparison [M]: Linux md raid1 holds back completion of a write that failed on a member until the superblock
  change is written (bio_end_io_list / MD_SB_CHANGE_PENDING). Not checked here.
- Smaller window [I]: until the quiesce reaches each channel the failed member still has a channel and can be
  picked for reads (read path checks only channel != NULL).

Read-error repair is not serialised [I]: raid1.c:97-126, 130-146 read the data from another member and write it
back to the member that failed the read, with no range lock. A host write to the same blocks racing with that
repair write can leave that member with the older data. More likely with network members (transient errors).

---------------------------------------------------------------------------------------------------
## 5. Rebuild (Q5)

Trigger [V]: only raid_bdev_configure_base_bdev_cont when a bdev is configured into an online array
(3341-3350 sets is_process_target; 3372-3374 operational++ and raid_bdev_start_rebuild). Reached from
bdev_raid_add_base_bdev (RPC) and from examine re-add. No sync at creation or assembly.

Algorithm [V]:
- raid_bdev_process_alloc (3237-3279): max_window_size = max(process_window_size_kb*1024/blocksize, write_unit_size);
  16 requests preallocated (RAID_BDEV_PROCESS_MAX_QD), each with a window-sized DMA buffer (3207-3208) = 16 MiB
  per process at the default.
- raid_bdev_process_start: per channel raid_bdev_ch_process_setup (196-244) creates a child channel
  "ch_processed" that includes the target; the normal channel keeps the target slot NULL (280-286).
- own SPDK thread per process (3146, name "<raid>_rebuild").
- loop (3043-3066, 3006-3030, 2943-2966, 2881-2905, 2829-2859):
  quiesce range [window_offset, +max_window_size) on the raid bdev -> submit process request ->
  raid1_submit_process_request (raid1.c:564-584): read whole window through the raid1 read path, then write it to
  the target (raid1.c:528-548) -> on completion for_each_channel sets process.offset = window_offset + window_size
  -> unquiesce -> next window. raid1 handles the whole window in one request, so depth is 1.
- Window protection: spdk_bdev_quiesce_range = bdev-layer LBA range lock with quiesce flag: new overlapping IO,
  reads included, is parked on ch->io_locked (bdev.c:3795-3800, 3860-3868); lock is granted after in-flight
  overlapping IO drained (bdev.c:10830-10845, polled every 100 us).
- Host IO routing (bdev_raid.c:854-883): end <= offset -> ch_processed (all members incl. target, target may serve
  reads); begin >= offset -> normal channel (target gets nothing); spanning -> split, upper part first.
- Finish (2707-2737, 2614-2638): quiesce whole bdev, move target channel into base_channel, unquiesce; if status 0
  and superblock enabled, write sb with target CONFIGURED. On status != 0 the target is removed (2682-2689).

Scope [V]: 0 .. blockcnt (3057-3059). No allocation awareness: raid bdev io types are READ, WRITE and, if all
members support them, FLUSH, RESET, UNMAP (1053-1071). No SEEK_DATA/SEEK_HOLE, no WRITE_ZEROES, no COPY.
Every window is read and written.

Persistence [V]: none. window_offset is in struct raid_bdev_process only. Superblock has no field and is written
only at successful finish. Test :732-755: after stop and re-assembly "Check if rebuild is not started" then
"Again, start the rebuild" by RPC -> from zero.

Throttle [V]: bdev_raid_set_options {process_window_size_kb (default 1024, 0 rejected), process_max_bandwidth_mb_sec
(default 0 = off)}; module-wide g_opts read at process alloc; token bucket per process (2989-3004, 3259-3266).
schema/schema.yaml:4731-4753. No global cap over several arrays.

Errors [V]:
- source read error: raid1 read path retries on the other members that have a channel (raid1.c:148-188) and
  rewrites the member that failed; if nobody can supply the data the request fails with -EIO and the member first
  read is failed (raid1.c:184-187).
- target write error: -EIO (raid1.c:508-516).
- either way: window_status -> raid_bdev_process_finish -> target removed. No retry. Restart by RPC from zero.
- if the failed source was the last in-sync member: operational drops below min -> array deconfigured (2069-2074).

Rough cost [I]: one read round trip + one write round trip + three cross-thread channel passes per MiB; all data
flows DN -> CN -> DN. Needs measurement.

---------------------------------------------------------------------------------------------------
## 6. Delta rebuild (Q6) [NF]

grep -rn -i "delta_bitmap|delta bitmap|faulty_state|faulty state|base_bdev_delta|clear_base_bdev_faulty" over the
whole tree: no hits. grep -i faulty in module/bdev/raid, python/spdk, schema, doc/bdev.md, doc/jsonrpc.md.jinja2,
CHANGELOG.md: no hits. Not in this tree.
CHANGELOG.md raid entries: v24.01 (line 1160-1170) rebuild, superblock, add_base_bdev, set_options; v24.05
(1021-1033) raid1 IO error handling, examine others, re-add starts rebuild; v26.05 (280-284) clear_sb. Nothing else
between v24.05 and v26.09.
[M] Longhorn's SPDK fork is said to carry a raid1 delta-bitmap patch set. Unverified.
dnv today: main:doc/llm/glossary.md:389 "...added back once its leg is available
and its health probe passes, which md resyncs from its write-intent bitmap".

---------------------------------------------------------------------------------------------------
## 7. Member management (Q7) [V]

bdev_raid_add_base_bdev(raid_bdev, base_bdev) (bdev_raid.c:3616-3681; schema.yaml:4810-4825):
- -EPERM while a process runs.
- slot: configuring -> slot with name NULL and same uuid; otherwise/online -> slot with name NULL and null uuid;
  none -> "no empty slot found in raid bdev '%s' for new base bdev '%s'" -EINVAL.
- then raid_bdev_configure_base_bdev(existing=false): opens for write, uuid check, exclusive claim, data_offset,
  size check ("Data offset and size exceeds base bdev capacity"), blocklen/metadata check, reads the bdev's sb:
  same array -> examine path (old slot); other array -> -EEXIST; none -> continue; online array -> rebuild target.
bdev_raid_remove_base_bdev(name) (2369-2382, 2298-2354; schema.yaml:4826-4835):
- not online: frees the slot, operational unchanged (2317-2333).
- online, level without redundancy (min operational == num): array deconfigured (2334-2337).
- online, redundant: (stop process first if target or at minimum, 2231-2260) quiesce -> sb MISSING/FAILED -> write
  sb to the others -> drop channels -> unquiesce -> operational--; below min -> deconfigure.
- the removed bdev keeps its superblock and stays registered.
Fixed geometry: raid1 base_bdevs_min 2 (raid1.c:621; check bdev_raid.c:1555-1561); num_base_bdevs fixed at create
(base_bdev_info calloc at 1598-1600, never resized; stored in sb). No grow, no 4th member, no replace, no spare.
Placeholder trick in upstream test: test/bdev/bdev_raid.sh:1125-1140 creates raid1 "malloc0 malloc1 null0", deletes
null0, adds malloc2.
Only one process per array at a time.
Observability: bdev_raid_get_bdevs (bdev_raid.c:1091-1138) gives state, num_base_bdevs, discovered, operational,
process {type, target, progress blocks/percent}, per slot name, uuid, is_configured, data_offset, data_size.
Not exposed: seq_number, per-slot sb state. No RPC to dump a bdev's superblock. No spdk_notify calls in the module
(grep: none) -> polling.
raid1 keeps running on one member: raid1.c:622 {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1}.

Bug path, superblock write fails during removal [V]: quiesce taken at 2197; unquiesce only at 2126 on the success
path; on sb write error 2144-2149 calls raid_bdev_remove_base_bdev_done and returns -> raid bdev stays quiesced,
IO parks for ever; later quiesce requests queue behind it. Needs the sb write to fail on a member that is not
itself being removed (members with remove_scheduled are skipped, so three members failing the same write do not
hit it: all are skipped, no IO, array goes offline cleanly).

Claim conflict [V]: raid opens members for write (3475) and claims exclusively (3494). nvmf opens a namespace's bdev
for write (lib/nvmf/subsystem.c:2591) and claims exclusively (2628). bdev_open refuses a write open of a claimed
bdev with -EPERM (lib/bdev/bdev.c:8949-8953); spdk_bdev_module_claim_bdev refuses a claimed bdev (9500-9504).
So one bdev cannot be a raid member and an exported namespace in one process. The plan's owning CN needs both for
its slice lvol (member of the local raid0, exported to the other CNs). Options: loopback NVMe/TCP attach of its own
export (test raid_nvmf_uaf_test does a loopback, bdev_raid.sh:1038-1040), or shared claims by source change.

raid0 member loss [V]: raid0 has no constraint (raid0.c:439 base_bdevs_min 1; CONSTRAINT_UNSET -> min_operational
= num_base_bdevs, bdev_raid.c:1570-1577) -> removal of any member deconfigures: 2334-2337. Array stays in the list
as "offline" while it still holds members; examine_no_sb only handles "configuring" arrays (3729), so it does not
return by itself. Test :327-332 expects "offline". raid0 does not fail a member on IO error (no
raid_bdev_fail_base_bdev call in raid0.c), so only a bdev removal triggers it.

---------------------------------------------------------------------------------------------------
## 8. Resize (Q8) [V]

Base bdev RESIZE event -> raid_bdev_resize_base_bdev (2440-2492) -> raid1_resize (raid1.c:586-617): min over
members with a descriptor of (blockcnt - data_offset); changed -> spdk_bdev_notify_blockcnt_change -> data_size
updated -> superblock data_size/raid_size rewritten. Grows online when all members have grown. Shrink refused while
open: lib/bdev/bdev.c:5800-5803 (-EBUSY); the raid bdev always holds its own descriptor (1898).
Tests: raid1_resize_test (:397-456, "The size of Raid should be updated" only after both grew),
raid1_resize_superblock_test (:919-978, lvols as members, size survives re-assembly).
No sync of the added region [I]. Absent members are not considered in the min; a later re-add must be big enough.

---------------------------------------------------------------------------------------------------
## 9. dm-clone replacement (Q9)

dnv today (dnv docs): migration = destination DN runs dm-clone over {source side pulled over NVMe-oF, read only;
local side}, the CN keeps the same leg and only its path moves (architecture.md:7149-7152; glossary.md:395);
clone = dm-clone on the primary cntlr pulling an external namespace into an empty thin device (glossary.md:79);
skip bitmap lets dm-clone discard never-written regions (glossary.md:607); repair = add new leg to the running md
array, md copies, new leg takes the bad leg's place (glossary.md:537).

raid1 + rebuild versus dm-clone:
| dm-clone                                   | raid1 + rebuild in this tree                                      |
| source read-only, never written            | source is a full member: gets every write; above the offset it is the ONLY one written |
| writes go to destination only              | destination gets writes only below the offset                      |
| reads of uncopied regions from source      | same (above offset reads never use the target)                     |
| persistent per-region bitmap               | one in-memory linear offset; lost on restart                       |
| discard / external bitmap skips regions    | none; every block copied                                           |
| source is a raw device                     | with superblock, member data starts at 1 MiB; raw source needs superblock=false |
| destination known to be empty              | creation trusts all members; "empty destination" needs the placeholder dance |
| can be replaced by linear when done        | raid1 stays in the IO path (1-member raid1)                        |

Case (a) leg move:
- (a1) at the CN, as member replacement in the slice's 3-way raid1: fits. To build: replace-before-remove
  (extra slot via placeholder with stock code, or create-with-missing-slot + replace op in source); rebuild offset
  in the superblock + resume/auto-restart after CN restart or failover; skip bitmap input (optional); examine
  guards; scheduling in the control plane. Differences that remain: copy runs DN -> CN -> DN; full copy.
- (a2) at the destination DN, dm-clone style (raid1 {remote old side, local lvol}, superblock=false): does not
  fit. Old side must stay writable for the whole copy (dnv fences it today); nothing persisted, a DN restart loses
  the fact that the local side is incomplete; needs the placeholder dance; ends as a 1-member raid1 under the export.
- Non-redundant single-leg groups cannot be raid1 (min 2 members), so they have no move mechanism here.

Case (b) clone from a read-only origin into a new thin volume: does not fit. To build inside the raid module:
1. member role "read-only source" that never receives writes (today: every member with a channel gets every write;
   a failed write kicks the member, raid1.c:52-63);
2. writes to uncopied regions go to the destination only -> a single offset cannot express it -> per-region bitmap,
   used by reads, by writes (copy-before-write for partial regions), by the copier;
3. bitmap persistence with crash ordering; no superblock area exists when the source is raw;
4. skip bitmap / discard input;
5. end-of-copy: drop the source and unwrap;
6. zero/hole handling so a thin destination is not fully allocated (rebuild issues a plain write for every block).
That is a new clone module. In-tree alternative to evaluate (schema.yaml descriptions only, lvol area):
bdev_lvol_clone_bdev (4560-4584, thin clone over an external read-only bdev), bdev_lvol_inflate (4633-4644),
bdev_lvol_decouple_parent (4645-4657), bdev_lvol_set_parent_bdev (4688-4706), bdev_lvol_start_shallow_copy
(4707-4723, "Only clusters allocated to the lvol will be written on the bdev").

---------------------------------------------------------------------------------------------------
## 10. Identity and ownership (Q10)

Identity [V]:
- array uuid: bdev_raid_create's optional uuid (schema.yaml:4791-4793), else generated when superblock is on
  (bdev_raid.c:1715-1718), else by the bdev layer at register (lib/bdev/bdev.c:8521-8525). Stored in sb
  (bdev_raid_sb.c:77) and it is the raid bdev's UUID.
- name: stored in sb (bdev_raid_sb.c:78, max 63 chars, bdev_raid.c:1529-1532). Assembly re-creates with
  sb->name and sb->uuid (3690-3691). Duplicate name -> -EEXIST (1534-1537) and assembly fails.
- members: slot uuid == spdk_bdev_get_uuid(bdev) (3887). NVMe-oF members: bdev uuid = namespace NGUID, else ns
  UUID, else generated only with generate_uuids (module/bdev/nvme/bdev_nvme.c:4705-4719). SPDK nvmf target defaults
  ns UUID and NGUID to the exported bdev's UUID (lib/nvmf/subsystem.c:2644-2651). So a DN lvol's UUID is the member
  identity on every CN.
Ownership [V]: none. No owner/host/lock/heartbeat in the superblock. Claim is per process (3494). Auto-examine
default on (lib/bdev/bdev.c:154, 724-728): any process that attaches all members assembles, writes sb (seq+1),
registers the raid bdev; lvol examine then loads the lvstore (module/bdev/lvol/vbdev_lvol.c:35-36, 1799).
Two processes at once: both write seq+1; equal seq not compared -> undetected.
With auto-examine off: bdev_examine <name> once per registration (bdev.c:838-870); examine is per bdev for all
modules; "Manual examine is not allowed if auto examine is enabled".

---------------------------------------------------------------------------------------------------
## 11. Other facts noted

- FLUSH: raid bdev sets write_cache = 0 (bdev_raid.c:1634); supports FLUSH only if every member does (1021-1038);
  lvol bdevs do not support FLUSH (module/bdev/lvol/vbdev_lvol.c:843-859). So a host FLUSH cannot travel through
  an lvol layer to the disks. (lvol/nvmf areas should confirm what the target answers to FLUSH.)
- raid1 over NVMe-oF members is exercised upstream only by a crash regression test (raid_nvmf_uaf_test,
  bdev_raid.sh:980-1116, "Test for use-after-free crash in RAID1 bdev during NVMe-oF controller failures"); it does
  not check data.
- Tests use malloc/passthru/null bdevs; no unclean-shutdown test.
- dnv's own md logic that has no SPDK counterpart: write-intent bitmap put-back, forced start, own superblock read
  (glossary.md:147, 189, 389, 645).

---------------------------------------------------------------------------------------------------
## 12. Work list (sizes are rough)

Source changes in the raid module:
1. Crash consistency: write-intent bitmap or journal on the members, dirty marker, resync process at assembly. Large.
2. Hold write completion until the membership change is durable; treat a failed superblock write as failure of
   that member; fix the missing unquiesce. Moderate.
3. Delta rebuild for a returning member (shares the bitmap of 1). Large together with 1.
4. Forced degraded start RPC; superblock dump RPC (seq_number, per-slot state). Small to moderate.
5. Rebuild offset in the superblock, resume and auto-restart after restart/failover. Moderate.
6. Replace-before-remove: create with missing slots, replace op or extra slot; more than one rebuild at a time. Moderate.
7. Examine re-add guards. Small.
8. Optional: skip regions the lvstore does not use; owner/epoch stamp; configurable minimum (2 of 3). Small to moderate each.
9. Shared claim so an lvol can be raid member and nvmf namespace (or loopback). Small, but touches bdev claims.
Not in raid: clone case (b) via lvol external-snapshot clones or a new clone vbdev.
Control plane: auto-examine off and explicit assembly; unique raid names and uuids; early fail; polling;
rebuild scheduling, retry and throttling; placeholders if stock code is kept; fault-injection tests with kill -9.
