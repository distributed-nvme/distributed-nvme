# dnv-arch — working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: the mechanisms and guarantees dnv's current design builds from kernel
pieces, as a checklist of what an SPDK-based design must provide again.

Basis tags used below:
- [V] verified_in_source — I read the text or code that decides it.
- [I] inferred_from_source — follows from what I read, with a reasoning step.
- [M] from_memory_unverified — my own knowledge, not checked here.
- [N] not_found — looked, not found.

Paths:
- dnv repo: <main-checkout> (docs under doc/llm and doc/human)
- spec: docs/investigation/context/ticket-admission-spec.md
- SPDK: spdk-26.09 (VERSION says 26.09.0)

Read fully or in the relevant parts: doc/llm/README.md; architecture.md
(System overview, object model, Cardinality limits, Data-plane device stacks,
Thin devices, GrowSlice, Bitmap reads, Common agent rules, Side provisioning
protocol, Bitmap push protocol, Automatic reactions, all of Procedures up to
Running without the control plane, Upgrade in lockstep head, Recorded design
decisions D1-D19, all of Known limits); cnagent.md (CN2 startup reconcile,
CN12 head + member reconciliation + in-sync guard + early fail + put-back,
CN13, CN14, CN33, CN34, CN35); dnagent.md (SH1/SH33/SH27, SH19, SH20, SH32,
DN10, DN11); dnv-worker.md HL8; glossary.md entries; human/core_glossary.md,
scope.md sections 1-5.1 and 10, introduction.md status-and-limits, csi.md The
volume model; common/constants.go; the whole ticket spec; SPDK
module/bdev/raid/{bdev_raid.c,raid1.c,bdev_raid.h,bdev_raid_rpc.c},
lib/blob/blobstore.c (parts), module/bdev/lvol/vbdev_lvol.c (parts),
lib/nvmf/{ctrlr_bdev.c,nvmf_rpc.c,subsystem.c} (parts),
module/bdev/nvme/bdev_nvme.c (g_opts).

--------------------------------------------------------------------------
## 1. The device stacks today [V]

architecture.md:488-490 "The data plane is built from stock Linux pieces: the
device-mapper targets error, linear, striped (raid0), thin-pool, thin and
clone, md-raid1, and the kernel nvmet target and nvme host."

### Disk node, bottom-up (architecture.md "Disk node", lines 505-735)
1. raw `--disk` with the dnv disk format [D13]: header block, two alternating
   CRC volume-table slots, a clone-metadata area (dm-clone metadata of
   migrations whose destination is this DN), extent area from DnDataOffset.
   "The on-disk table — not the agent's local store — is authoritative for
   extent placement" (571-573).
2. side device: one dm-linear over the side's extent runs (604-606).
   Zeroed prefix before first export (side provisioning protocol).
3. per cntlr of the pool: a dm-error, a dm-linear (-> side device for the
   primary's CN, -> dm-error for each standby's CN) (616-620).
4. per cntlr: one nvmet subsystem `SideToCnNqn` (names the leg, not the
   side), allowed host = that CN only, one namespace over that dm-linear, ANA
   group by role: optimized for the primary's CN, non-optimized for standbys
   (621-628). One nvmet port per agent, three fixed ANA groups [D4].
5. migration source: extra dm-linear + nvmet subsystem for the destination
   DN. Migration destination: nvme host connection to the source, a wrapper
   dm-linear over a metadata slot, a dm-clone (dest = side device, source =
   remote nvme device); the per-CN dm-linears then sit on the dm-clone
   (715-735).

### Controller node, primary, bottom-up (lines 801-951)
1. per side: `nvme connect` to the leg's subsystem; the kernel's native NVMe
   multipath gives ONE namespace device per leg with one path per side
   (838-845). fast_io_fail_tmo per pool, ctrl-loss never (dnagent.md SH20).
2. leg device: a dm-linear wrapper over that multipath device (846-848).
3. group: RedundNone = dm-linear over the leg's data region; RedundMdRaid1 =
   md-raid1 over the leg wrappers, internal write-intent bitmap, data offset
   past the meta region, every member failfast (853-862; cnagent.md
   1698-1707). Each leg starts with a meta region: md superblock, bitmap,
   health block (1127-1163).
4. per slice: dm-linear concat of the meta groups, dm-linear concat of the
   data groups, one dm thin-pool over the two (863-881).
5. per thin device and slice: one dm-thin volume (882-887).
6. per thin device: dm-striped raid0 over its per-slice thin volumes, and a
   dm-error of the same size (888-891).
7. per namespace: a dm-linear "ns-dev" that points at the raid0, or at a
   dm-clone (while a clone fills the td), or at the dm-error (parked,
   standby), or a dm-flakey error_writes table at the read-only level
   (891-901).
8. nvmet subsystem per Subsystem on the CN's one port: cntlid range from the
   cntlr's slot, serial/model, allowed hosts, namespaces with nguid/uuid from
   etcd, in the optimized ANA group only on an enabled primary (902-950).

### Standby cntlr (995-1027)
Leg connections + wrappers (paths end in dm-error at the DN), per-td dm-error,
ns-dev -> dm-error, nvmet namespaces in the inaccessible group. "no md arrays,
pools, thin volumes or raid0s". Health from transport liveness only.

### What the plan names of this [V plan text]
raid0 per volume on every active cntlr, raid1 (3 members), lvstore + thin
lvol instead of dm-thinpool, lvstore + thick lvol as the side. Not named:
the per-CN export gating on the DN (the fence point), the ns-dev indirection
(park / read-only / clone switch without changing the exported namespace),
the leg wrapper, separate meta and data groups, the health block, the
write-cache-reporting placeholders.

SPDK facts that bear on the stack:
- raid bdev supports only READ, WRITE, FLUSH, RESET, UNMAP
  (bdev_raid.c:1053-1071) [V]. No NVMe passthrough through a raid0. The
  ticket spec's relay uses the nvmf `passthrough` subsystem option and
  `spdk_bdev_nvme_iov_passthru_md()` (spec line 399), which needs an NVMe
  bdev directly under the namespace; in the plan a raid0 sits there [I].
- The spec has ONE admission node B per namespace ("The counter is B-wide",
  line 154). In the plan one host write is split by the raid0 over slices
  owned by different CNs, so a volume has N admission nodes and a slot needs
  one ticket per owner. Not in the spec [V: spec has no multi-owner text; I
  for the consequence]. (Outside my area; noted because it is a stack fact.)

--------------------------------------------------------------------------
## 2. Failover today [V]

Trigger: only an etcd change, fanned out in three bounded waits
(architecture.md 6819-6836).

old primary (6838-6849): (1) namespaces optimized -> inaccessible FIRST,
(2) ns-dev reloaded onto dm-error ("the reload's own suspend flushes the
in-flight IO first"), (3) tear down raid0s, thin volumes, pools, concats, md.

sides (6908-6938), one converge pass per DN, in this order: (1) reload the
old primary CN's dm-linear onto dm-error = the fence; (2) reload the new
primary CN's dm-linear onto the side device "only once every other dm-linear
of the side is proven on its own dm-error"; (3) old primary's namespace
optimized -> non-optimized; (4) new primary's namespace -> optimized. "The
side never has two writers."

Order of fences (6940-6978, D16 9424-9517): the worker tells, in each RAID1
group, the "fence-last leg" (the member md holds in sync in the lowest slot)
last, after the other sides reported their fence or after
FenceRoundIntervals. Reason: a write in flight fails on each leg the round
fences and lands on the fence-last leg; md's record of the failed legs
reaches that leg before its fence; where the record is cut off, md's resync
on the next start copies the lowest in-sync slot, which is that leg. "dnv
adds no fencing epoch of its own, so (b) is an explicit dependency on
mdadm's behaviour" (6959-6960). D16 ends: "Closing that residue takes a
fencing epoch checked on the data path (NVMe reservations, or a per-revision
gate at the side exports)" (9516-9517).

new primary (6851-6892): make all groups available (md create / assemble /
add), build pools, thin volumes, raid0s, reload ns-devs, then inaccessible
-> optimized.

md assembly ("Make sure all groups are available", 7041-7091; cnagent.md
CN12 1716-1822): create only when every leg is available, none has a
superblock and the group never ran (`array_made`); otherwise `mdadm
--assemble` of the members of one identity; "a lone survivor whose
superblock still counts a clean full array is refused"; event counts pick
the newer leg; resync overwrites the stale leg.

thin-pool activation (cnagent.md CN13 3286-3360): before creating the pool
device the primary reads the thin superblock with direct IO; if dm-thin's
needs_check mark is set it runs `thin_check --clear-needs-check-flag` in the
background and loads the pool only after a pass.

The term (cnagent.md CN35 4687-4751): each failover gives the new primary a
term; an agent removes a stack built under another term before building,
because "dm-thin reads a pool's metadata from its legs only when the pool
device is made" and a stale pool "would serve from mappings that miss every
block the other primary wrote in between".

The fence watch (cnagent.md CN34 4626-4685): a primary that reads "no leg
path live and optimized, and at least one live and non-optimized" moves its
namespaces to inaccessible by itself.

What hosts see (6980-7039): a pause (IO queued against ANA inaccessible),
except an old primary still optimized at the fence returns DNR internal
errors that multipath does not retry.

### Plan vs this
Plan text: "if any active cntlrs fails, promote a standby cntlr to active".
Nothing on demotion, fence, fence order, assembly, activation checks, ANA.

Ticket spec: section 10.5 "D MUST accept connections from B's host NQN only"
and "D MUST NOT accept a new association from B while an older association
from B still exists" (lines 343-344); 10.6 Restart of B. Both are about the
SAME B. The spec has no section on another node taking over B's role while B
may still be alive (I read the whole spec; no standby / promotion / takeover
text) [V]. Summary line 24 says "no fencing of C" — C, not B.

So the owner-takeover fence at the disk nodes is not specified anywhere in
the plan [V]. With raid1 over three DNs the fence is three separate actions
on three machines, so the partial-fence window of D16 exists again [I].

### SPDK facts for takeover
- raid assembly is automatic at bdev examine: bdev auto-examine defaults to
  true (lib/bdev/bdev.c:45 `#define SPDK_BDEV_AUTO_EXAMINE true`), raid has
  `.examine_disk = raid_bdev_examine` (bdev_raid.c:1497), lvol has
  examine_config/examine_disk (vbdev_lvol.c:35-36) [V]. So attaching a leg
  on a standby assembles the raid1 and loads the lvstore unless auto-examine
  is off and the agent drives `bdev_examine` itself [I].
- Which members count: `raid_bdev_create_from_sb` counts the members whose
  state is CONFIGURED in the superblock it was created from
  (bdev_raid.c:3705-3712); the array goes online when discovered ==
  operational (3365-3366) [V]. A survivor whose superblock records the
  others FAILED starts alone; one whose superblock counts all three waits.
  That is the same shape as mdadm's degraded gate [I].
- Arbitration between superblocks is the `seq_number` ("incremented on every
  superblock update", bdev_raid.h:503-504). A newer superblock replaces an
  older one only while the array is still CONFIGURING; once ONLINE a newer
  one gets -EBUSY: "Newer version of raid bdev %s superblock found on bdev
  %s but raid bdev is not in configuring state." (bdev_raid.c:3863-3868)
  [V]. So the order in which legs are examined can decide which history
  wins [I].
- The superblock is updated on membership changes, not on writes. A write
  that fails on one member and lands on another is completed at once
  (raid1.c:52-69: `raid_bdev_fail_base_bdev(base_info)` then
  `raid_bdev_io_complete_part`), while the failure is recorded later on the
  app thread: quiesce, then superblock write (bdev_raid.c:2415-2419,
  2155-2184) [V]. So a write can be acknowledged before any surviving
  member's superblock says the other member is stale [I]. md holds this
  case differently per the dnv docs ("md fails the first leg (failfast) and
  completes the write from the copy that landed. When md's record of that
  failure ... then fails ... both legs keep equal superblocks, and the new
  primary's start ... finds it not clean and resyncs from the lowest in-sync
  slot", architecture.md 10292-10298) — md at least resyncs; SPDK raid1 has
  no resync (section 3).
- lvstore activation: blobstore superblock has a `clean` flag; a load with
  clean == 0 runs `bs_recover` ("Performing recovery on blobstore",
  blobstore.c:4982-4986, 5074-5075) [V]. A takeover after a crash is always
  unclean, so it always scans the metadata pages [I].
- nvmf has `nvmf_subsystem_remove_host`, which removes the host and then
  disconnects it (nvmf_rpc.c:1695-1703), per-namespace host visibility RPCs
  (`nvmf_ns_add_host`, `nvmf_ns_remove_host`), ANA per listener
  (`nvmf_subsystem_listener_set_ana_state`, nvmf_rpc.c:1142) and
  `nvmf_subsystem_set_ns_ana_group` (1371) [V]. So the building blocks for a
  DN-side fence and for ANA moves exist [I].

### ANA in the plan [I]
Every volume is striped over all slices, so the loss of one slice owner
makes every volume of the pool unservable through EVERY active CN until the
takeover ends. All active CNs must then move the pool's namespaces to a
state in which hosts queue (inaccessible / change) and back. A single CN
failure is a whole-pool pause, as today; multi-active adds throughput, not
availability. The plan does not say this.

--------------------------------------------------------------------------
## 3. RAID1 leg consistency [V for dnv, V for SPDK absence]

dnv today:
- internal write-intent bitmap per array, chunk =
  `bitmap_chunk_block_cnt` pool blocks (default 128, constants.go:144)
  (cnagent.md 1698-1702).
- primary dies with writes in flight: the next start "finds it not clean
  and resyncs from the lowest in-sync slot" (architecture.md 10296-10298),
  only "in the regions that were being written" (scope.md 630-632).
- leg away for a while: "md then resyncs: a bitmap catch-up for a briefly
  absent leg or a member put back, a full copy for a repair's new leg"
  (cnagent.md 2128-2130); "md resyncs only the regions its write-intent
  bitmap marks, since md keeps every region written while the array is
  degraded marked in that bitmap" (2269-2272).
- exceptions that force a whole copy: a retired leg taken back, a leg with
  a recopy mark, a leg of another identity under force (2272-2276).
- failfast on every member; early fail of a dead member on an idle array so
  the survivor's superblock records the death (2198-2222).

SPDK 26.09 raid1:
- grep for bitmap|delta|write.intent|dirty|resync|scrub in
  module/bdev/raid/*.c *.h finds one line, a comment: "In the future we may
  have other types of processes which don't use a target bdev, like data
  scrubbing or strip size migration." (bdev_raid.c:204-206) [V].
- no clean/unclean notion in raid1.c or bdev_raid_sb.c (grep empty) [V].
- reads go to the member with the fewest outstanding read blocks
  (raid1.c:220-236) [V]. After an owner crash with a write on some legs and
  not others, two reads of one block can return two values [I].
- the only background process is the rebuild of a whole member; its
  progress `window_offset` is memory only (bdev_raid.c:77) and the member's
  superblock state becomes CONFIGURED only when it finishes (2626-2630) [V].
  An interrupted rebuild starts again from zero [I].
- `bdev_raid_add_base_bdev` needs an empty slot and refuses while a process
  runs ("raid bdev '%s' is in process", 3626-3630; "no empty slot found",
  3655-3658) [V].
- rebuild throttle exists: `process_window_size_kb`,
  `process_max_bandwidth_mb_sec` (bdev_raid.c:92-93) [V].

Why this matters under the lvstore [I]: blobstore metadata pages sit on that
raid1. After an owner crash a page can be new on one leg and old on another.
A load reads one version; a later load after another failover can read the
other. The cluster map of a blob could then differ between loads.

Cost of "leg away for a while" without a bitmap [I]: every leg that drops
out is rebuilt in full. A DN's SPDK process restart (upgrade, crash) drops
every side on that node — up to MaxSideCntPerDn = 1024 (constants.go:176).
The ticket spec asks for `bdev_retry_count = 0` on B (spec line 410); that
is a field of the process-global `g_opts` in bdev_nvme.c (271-285, default
3) [V], so it also governs B's links to its legs [I]: a short blip fails the
write on that leg and raid1 fails the member.

--------------------------------------------------------------------------
## 4. Leg repair, retired legs, forced start [V]

- The design docs have no "spare leg". core_glossary.md:59 still defines
  "spare leg" and line 105 describes repair by spare; architecture.md
  describes a `Repair` record with a bad leg and a new leg (258-273) and a
  `RetiredLeg` (274-290). The human glossary is out of step with the design
  docs. (Also core_glossary.md:127 says a clone's metadata area is "a file
  on a controller node"; architecture.md D14 says it is on a clone meta
  group on DNs.)
- Repair: worker creates a repair with a fresh new leg after thresholds;
  primary adds the new leg to the running array (mdadm --add), md copies;
  finish swaps it into leg_list; the bad leg becomes a retired leg whose
  side "stays on its DN with its extents and the data as it was"
  (architecture.md 7382-7389, 7588-7592).
- Guards built on md state: the in-sync guard ("md answers a fail of the
  last in-sync member of a mirror by marking the whole array broken",
  cnagent.md 2150-2152), the copy source rule, the identity check (uuid),
  the take-back check (event counts).
- Forced start: operator names one leg; primary zeroes the other members'
  superblocks, assembles with run+force under a new identity; overrides
  BAD_BLOCKS, COPY_TARGET, OLDER_LEG, PARTIAL (7633-7782).
- Today RAID1 has TWO legs: `MaxAllocLegPerGrp = 2` (constants.go:212),
  scope.md:43 "RAID1 over two legs", scope.md:74 "RAID1 with three legs |
  not yet". "a plain majority ties one against one in a group of two legs"
  (cnagent.md 1819). Three legs change the allocator (three locations per
  group), the transaction budgets cited at constants.go:204-211, and allow a
  majority rule.

SPDK: RPCs are bdev_raid_get_bdevs, create, delete, add_base_bdev,
remove_base_bdev, set_options (bdev_raid_rpc.c:67,145,222,288,346,377) [V].
No fail-member, no forced start, no identity/event inspection RPC. A removed
member is re-added automatically at examine when the array is online
("Re-adding bdev %s to raid bdev %s.", bdev_raid.c:3932) and then rebuilt
[V]. Member count is fixed at create [V by add_base_bdev's empty-slot rule].

--------------------------------------------------------------------------
## 5. The md check [V]

architecture.md 7804-7830: the worker schedules md's own check per group
(`md_check_conf.interval_days`), one at a time per pool; "md's check
rewrites from another member a sector one member cannot read: a rewrite that
lands heals the sector, and one that fails records a bad-block range on the
member"; leg repair replaces a leg with bad-block ranges. Reason given: "md
fails a failfast member on a read error and puts nothing back over the bad
sector ... so without a check a bad region is found only when a read meets
it, possibly once the other copy is gone."

SPDK raid1: on a host read error it reads another member and rewrites
("try to correct the read error by writing data read from the other base
bdev", raid1.c:144-145); a failed rewrite fails the whole member (86-92)
[V]. No background check, no bad-block list (section 3 grep) [V].

--------------------------------------------------------------------------
## 6. Thin provisioning [V]

- one dm thin-pool per slice; metadata device = concat of meta groups; data
  device = concat of data groups (architecture.md 174-189, 863-881).
- growth: `GrowSlice` appends a group; "the converge reloads the concats
  with the appended targets and then reloads the pool" (cnagent.md
  3382-3383); "A concat may only ever grow" (3445). Meta ladder doubles up
  to dm-thin's maximum (architecture.md 3593-3615); data grow appends a
  group of the first data group's size, at most MaxGrpCntPerSlice = 255.
- trigger: dm event at `low_water_mark_pct`; the worker parses the raw
  `dmsetup status` line (cnagent.md 3438-3444).
- full: "an exhausted pool behaves as dm-thin's default
  "queue_if_no_space": IO needing a new block queues for the kernel's
  "no_space_timeout" ... and then fails with EIO, while already-provisioned
  blocks keep serving" (architecture.md 11150-11154). Measured: a 4 GiB CSI
  volume grew eight times under a fill; "Each grow took about 4 s ... No
  write failed" (introduction.md 643-648).
- out of metadata space: pool goes read-only without needs_check; cured by
  the metadata auto-grow (cnagent.md 3374-3379).
- thin ids are 24 bits and never reused (constants.go:285-289).

SPDK lvstore/lvol:
- a write that cannot allocate a cluster fails at once: lvol completion maps
  -ENOMEM to NOMEM and everything else to FAILED (vbdev_lvol.c:868-872);
  blobstore returns -ENOSPC from the allocator (blobstore.c:187,203) [V]. No
  queue-until-grown.
- `bdev_lvol_grow_lvstore` exists (vbdev_lvol_rpc.c:1017) [V]. The metadata
  region is sized at init: "By default, allocate 1 page per cluster"
  (blobstore.c:5651-5657) and the used-cluster mask reserve is computed from
  it (5722-5731); a live grow fails with "No space to grow blobstore"
  (10078-10084) [V]. There is no separate metadata device to grow.
- raid1 has `.resize = raid1_resize` (raid1.c:587, 630) [V]; so growth could
  be "resize each thick side, raid1 resize, lvstore grow" [I], or a concat
  of raid1s (concat.c exists; not read) [N for dynamic add].
- no low-water event; usage must be polled (`bdev_lvol_get_lvstores`) [M].

--------------------------------------------------------------------------
## 7. Snapshots [V]

architecture.md 3810-3834: "A td is striped across every slice, so a
snapshot is crash-consistent only if all `slice_cnt` `create_snap` messages
capture one instant. The primary therefore quiesces the origin td's raid0
... around the whole per-slice sequence". cnagent.md 3582-3603: suspend the
raid0, then per slice suspend the origin thin volume, send `create_snap`,
resume; resume the raid0. "The window is bounded by up to four commands per
slice". A snapshot not taken in one pass is "torn"; mark stored locally and
in etcd; remedy: delete and re-create.

Snapshots are thin devices (writable, own thin id); "Deleting the origin of
snapshots is allowed — dm-thin snapshots stay valid" (3966-3967).

Plan: not mentioned. Under the plan the slices of one volume live in
lvstores on DIFFERENT CNs and there are N front ends, so the quiesce has to
stop the volume on every active CN (and drain relayed IO) before each owner
snapshots its slice lvol [I]. SPDK: `bdev_lvol_snapshot` is per lvol
(vbdev_lvol_rpc.c:330); `spdk_bdev_quiesce` is a module API in
include/spdk/bdev_module.h:1915, with no RPC (the nvmf RPC list has none)
[V]. Snapshot/clone/delete rules of blobstore differ from dm-thin's [M].

--------------------------------------------------------------------------
## 8. Discards and flushes [V]

Discard path today: host -> nvmet -> ns-dev -> dm-striped ("hands each slice
its contiguous share of a discard unsplit") -> dm-thin ("frees whole blocks
only, completes a shorter or misaligned discard with success",
architecture.md 11162-11167) -> pool passdown -> concat -> md -> leg -> DN
nvmet -> dm-linear -> disk. Exceptions: while a leg has two sides the pool
is loaded with `no_discard_passdown` (7200-7210); every dm-clone carries
`no_discard_passdown` (D7 9138-9150). Volume delete: the primary first
discards the volume's blocks so the disks get them (scope.md 2979-2997).

Flush path today: nvmet reports a volatile write cache per namespace device
(1082-1087); a flush or FUA "commits the metadata first, after flushing the
data device" (10218-10224); md completes a flush "whatever its members'
flushes returned" (10410); a whole machinery keeps placeholder devices
reporting a write cache so that paths read "write back" before a role
change (1076-1125). Accepted gap: an fsync in flight when the primary dies
can complete with nothing committed (scope.md 465-499).

SPDK:
- lvol bdev supports WRITE, UNMAP, WRITE_ZEROES, RESET, READ, SEEK_DATA,
  SEEK_HOLE and nothing else (vbdev_lvol.c:843-860); the file has no
  SPDK_BDEV_IO_TYPE_FLUSH at all [V].
- nvmf answers a flush with success when the bdev has no FLUSH support
  (ctrlr_bdev.c:709-713) [V].
- a raid bdev supports FLUSH only if every base bdev does
  (bdev_raid.c:1021-1038) [V]; a raid0 with a local lvol under it therefore
  does not [I].
- bdev_nvme sends a flush only if `bdev->write_cache && g_opts.enable_flush`
  (bdev_nvme.c:3442; default false at 299) [V]. The spec knows this part:
  "Flush: bdev_nvme completes Flush locally unless enable_flush is set ...
  Set it on B, C and D" (line 515).
- so in the plan's stack a host flush ends at the first lvol, on the CN and
  again on the DN, and never reaches a DN disk [I]. Either the DN disks have
  no volatile cache (power-loss protection) or lvol must be changed.
- unmap of a thin lvol releases a cluster only when it covers the whole
  cluster (blobstore.c:3284-3287) [V] — the same whole-unit rule as dm-thin,
  at the lvstore cluster size.
- cluster allocation persists the blob metadata before the write completes
  (blob_insert_cluster_on_md_thread, blobstore.c:2989) [I/M], so the
  "commit about once a second" gap of dm-thin does not carry over as such.

--------------------------------------------------------------------------
## 9. Zeroing and the tenant promise [V]

Promise (architecture.md 28-42, D15 9343-9423): "the data of one storage
pool is never readable from another storage pool". Mechanism: extents are
recycled with their bytes; "a thin device returns zeros for a block it has
not provisioned, and dm-thin writes a block it provisions whole — zeros
around a write that covers only part of it — before a host can read any of
it" (9346-9350). The pool table never carries skip_block_zeroing.

Zeroing by the DN before first export, with `blkdiscard --zeroout`: a meta
group's side over its whole span; a data side over its meta region and first
data block (5692-5727). "A discard cannot give those zeros:
discard-reads-zeros is not a hardware property" (5671-5674). Gate:
`Side.provisioned`, progress on the on-disk volume table.

SPDK blobstore:
- allocating a cluster for a blob with no parent (or a zeroes backing
  range) does not write the rest of the cluster: the branch at
  blobstore.c:2977-2991 copies only when there is a non-zero parent and
  otherwise only inserts the cluster [V].
- it counts on clusters being cleared when they are released: "1. Unmap the
  underlying area (so if the cluster is reclaimed in the future, it won't
  leak old data)" (3306-3308); the per-blob clear method defaults to unmap
  (1809-1820) [V].
- at init it write-zeroes the metadata region ("Clear metadata space",
  5788-5789) and by default unmaps the data clusters (5794-5797) [V].
- so "a new cluster reads zero around a partial write" holds only if unmap
  reads back zeros on everything below — the CN raid1, the DN's thick lvol,
  the DN disk — or if the clear methods are set to write_zeroes [I]. The dnv
  docs reject relying on discard for zeros.
- write_zeroes clear at lvstore init writes the whole slice once per leg;
  dnv today deliberately does not zero data sides: "zeroing it would write
  every extent of every new side" (9382-9383).

--------------------------------------------------------------------------
## 10. Leg migration (dm-clone on the DN) [V]

- two sides of one leg export the same NQN and namespace identity; "the CN
  holds one namespace device per leg with one path per side, and a migration
  is an ANA flip between paths — md never sees a device change" (D1
  9063-9069). Cost: disjoint cntlid slots.
- destination zeroes first (Phase 0), every cntlr connects it as a second
  path, then the cutover: source moves its namespaces inaccessible, suspends
  each per-CN dm-linear for at least SuspendSeconds (60) and reloads it onto
  dm-error so absorbed IO is "errored at the end of the window, never
  replayed" (7257-7283; D12).
- destination: dm-clone (dest = local side, source = remote export, region =
  pool block), serves at once, pulls on demand, hydrates in the background;
  metadata on disk in the DN's clone-metadata area, "so a DN reboot resumes
  hydration where it left off" (7337-7341).
- bitmap fast path: the worker reads the leg's map of written blocks from
  the primary (thin metadata snapshot, `GetLegBm`), cuts it in pieces,
  `PushMigrBitmap`; the DN discards never-written regions on the dm-clone so
  they are not copied (7342-7377). The pool keeps host discards from the
  legs meanwhile.
- the group keeps its full redundancy during the move.

Plan: "Use spdk raid1 to replace dm-clone. We may modify the raid1 source
code to do that." With stock raid1: fixed member count, add only into an
empty slot, one process at a time, whole-member copy, progress not
persisted (section 3) [V]. So a healthy leg can only move by first removing
it (group down to two copies) and rebuilding all of it, written or not, and
an owner failover restarts the copy [I]. An N+1 "replace" mode and a
written-blocks hint are raid1 changes the plan would need.

--------------------------------------------------------------------------
## 11. Clone and transfer (dm-clone on the CN) [V]

- transfer: the source pool exports the volume's raid0 through its own
  subsystem to the destination pool's CNs; origin namespace parked.
- clone: destination pool's primary connects the source and builds a
  dm-clone (source = remote namespace, dest = the td's raid0), puts the
  namespace's ns-dev on it and goes optimized; hosts move with no change
  because both pools export the same NQN, nsid, nguid, uuid with disjoint
  cntlid slots (architecture.md 7832-7954).
- "A clone's source can be *any* NVMe-oF namespace" (7834), also another
  cluster or a non-dnv target.
- progress = dm-clone metadata on the clone's "clone meta group", a group of
  the pool on DNs, "never on the CN" (8003-8007), so "a failover, a cntlr
  replacement, a CN reboot, a lost CN and an agent restart all leave the
  metadata in place".
- source bitmaps via GetThinDeviceBitmap -> AppendCloneBitmap ->
  PushCloneBitmap; both dm-clone features `no_hydration` and
  `no_discard_passdown` mandatory (D7).
- dm-clone never writes the source.

Plan: only the sentence on raid1. A raid1 writes every member, needs equal
sizes, and (with a superblock) writes its own metadata onto members; the
source of a clone is a foreign namespace [I]. SPDK has other pieces closer
to dm-clone: `bdev_lvol_clone_bdev` (external snapshot), `bdev_lvol_inflate`,
`bdev_lvol_start_shallow_copy` (vbdev_lvol_rpc.c:444, 560, 1124) [V that the
RPCs exist; behaviour not read].

--------------------------------------------------------------------------
## 12. Removing a host [V]

"nvmet checks the list only when a host connects, so every converge of every
cntlr, primary or standby, also ends each nvmet connection ... whose host is
off its list" (architecture.md 912-915). Mechanism: nvmet debugfs, a write
of "fatal" to the connection's state; needs CONFIG_NVME_TARGET_DEBUGFS,
kernel >= 6.11, debugfs mounted, no lockdown (cnagent.md 4445-4449); else
the agent runs "without the cut" and "a removed host keeps its connection".
The CSI attach waits for the cut (csi.md 60-70).

SPDK: `nvmf_subsystem_remove_host` removes the host and calls
`spdk_nvmf_subsystem_disconnect_host` (nvmf_rpc.c:1695-1703) [V]. This is
one place where SPDK is plainly better than the kernel piece.

--------------------------------------------------------------------------
## 13. Agent restart [V]

- the agent is a control program; the kernel holds the data plane. "A plain
  agent restart preserves the whole stack, and the converge is a no-op
  re-apply" (cnagent.md 543-544). "Agents keep serving from their stores. An
  agent needs no call to keep what it has built" (architecture.md
  8217-8220).
- at start: serve, then reconcile; loads every stored request, bitmap chunk,
  torn mark and term file and re-applies probe-first; answers "starting"
  meanwhile; the worker holds its verdict for a bounded start hold
  (dnagent.md SH1, SH33; dnv-worker.md HL8). A boot-id compare tells a
  reboot from a restart (dnagent.md 284-302).
- upgrade is "in lockstep": every dnv program stops, binaries are replaced,
  then they start; volumes "serve through the upgrade" because the kernel
  serves (architecture.md 8438-8450). scope.md:82 "Rolling upgrades | not
  yet".
- what does stop with the agent: the fence watch, probes, cuts ("Nothing of
  this runs while the agent is stopped", cnagent.md 4680).

SPDK contrast [I]: one process holds the nvmf target, the bdev_nvme
connections, raid1, lvstores. When it stops: on a CN, every host path to
that CN, every relay path through it, and every slice it owns (so every
volume of those pools, on every CN) stop until a takeover or the restart; on
a DN, every side on the node stops at once, and without a write-intent
bitmap each such leg is rebuilt in full afterwards. Nothing but the on-disk
raid superblock and lvstore survives; the Go agent must replay the whole
configuration. A lockstep upgrade of "our data plane" stops all IO, so a
rolling upgrade with format and wire compatibility becomes a requirement.

--------------------------------------------------------------------------
## 14. Sizes [V]

constants.go: MaxSliceCntPerSp = 32 (153), DefaultSliceCntPerSp = 2 (164),
MaxCntlrCntPerSp = 4, Min 1, Default 2 (154-156), MaxCntlrCntPerCn = 256
(177), MaxSideCntPerDn = 1024 (176), MaxAllocLegPerGrp = 2 (212),
MaxGrpCntPerSlice = 255 (199), MaxTdCntPerSp = 1024, MaxSsCntPerSp = 4,
MaxNsCntPerSs = 4, MaxHostCntPerSs = 8 (149-152), CnCntlidSlotCnt = 8 (293),
NvmetQidMax = 8 (535), MaxSpCntPerCluster = 4096 (148).

Measured (introduction.md 730-743): one CN guest of 8 CPUs and 3.3 GiB
stepped to 256 cntlrs; one DN guest of 2 CPUs and 7.2 GiB to 1024 sides.
"The controller node used about 4 MiB of memory a cntlr, and the disk node
about 0.4 MiB a side."

Connections (architecture.md 9694-9704, 9735-9742): one NVMe/TCP controller
per leg path of each cntlr (standbys too); one TCP connection per IO queue;
queues capped at NvmetQidMax per subsystem.

CSI (csi.md 20-21, 48): "Every Kubernetes volume is a storage pool of its
own with one thin device, one subsystem and one namespace." "A pool has one
slice". scope.md 2923-2926: 256 cntlrs per CN -> 128 volumes per CN at two
cntlrs; "A RAID1 volume takes four sides at create".

Plan arithmetic [I]: with one slice per pool there is one owner; the other
active CNs only relay. To spread a volume the pool needs >= N slices, each a
3-leg raid1: >= 3N sides per volume (9 at N = 3, against 4 today), three
locations per group, one lvstore + one raid1 per slice per pool on its owner
CN, one relayed namespace per (volume, foreign slice) on each CN, N(N-1)
CN-to-CN controller pairs per pool, and all N host paths carry IO. SPDK
defaults seen: bdev io pool 65535 (bdev.c:42), iobuf small pool 8192 x 8 KiB
and large pool 1024 x 132 KiB (iobuf.c:14-24) [V]; hugepages and busy-polling
cores per SPDK process [M]. Today's "4 MiB a cntlr" has no SPDK counterpart
measured.

--------------------------------------------------------------------------
## 15. Things the plan does not mention, which the design depends on

1. The fence of a failed or cut-off owner at the disk nodes, and its order
   across the three legs.
2. What makes the legs equal after an owner dies with writes in flight (no
   write-intent bitmap or resync in SPDK raid1).
3. What a leg costs after a short absence (full rebuild), DN process
   restarts included.
4. That a write acknowledged after one member failed must be covered by a
   durable record of that failure before the ack, or by a quorum rule.
5. Stale in-memory lvstore on an old owner (today's term, CN35).
6. The tenant promise: zero around a partial first write.
7. Flush through lvol; what a completed flush means.
8. Pool-full behaviour and how a slice grows; metadata reserve.
9. Snapshots across slices that live on different CNs.
10. The periodic check and bad sectors.
11. Repair, retired legs, forced start, the operator's tools.
12. Leg migration that keeps full redundancy and skips unwritten blocks.
13. Clone/transfer from any NVMe-oF namespace with durable progress.
14. The sp_level ladder and the read-only level (dm-flakey on the ns-dev).
15. Standbys "pre-connected but dark", and SPDK auto-examine.
16. Restart and upgrade of the data-plane process; lockstep upgrade.
17. ANA moves of all active CNs while a slice owner is replaced.
18. The CSI model (one pool per volume, one slice) and node ceilings.
19. Several dn agents per kernel (one per disk) vs one SPDK app per node.
20. The reports the worker's reactions read (rows named after dm/md
    objects; raw dmsetup status line; md sysfs).
21. The node kit: udev rules, mdadm.conf, lvm settings, md check timers,
    kernel series checks — all go; hugepages, core pinning, NIC/driver
    binding come [M].
22. Host side: round robin is a host setting (iopolicy) [M]; [D18] listing
    rule and the CSI node plugin's path rules assume one optimized path.

--------------------------------------------------------------------------
## 16. Rewrite scope (wc -l, 2026-12-03, main at cd4e841)

Go, hand-written, non-test: 137,739 lines. Tests: 287,547. Generated pb.go:
27,731. No C code in the repository (find *.c *.h: none). 832 commits,
2024-02-06 to 2026-12-02.

| package | non-test | test | tie to the kernel data plane |
|---|---|---|---|
| agent (all) | 47,669 | 113,848 | almost all |
|   agent/ shared | 6,640 | 8,390 | dm.go 1,149, nvmet.go 1,327, nvmehost.go 852 tied; store/revision/locks/observation/bitmap ~2,400 reusable |
|   agent/cnagent | 26,668 | 65,421 | tied (md.go 4,460; sweep.go 3,448; leg.go 1,906; plan.go 1,516; clone.go 1,297; td.go 1,026; pool.go 806; thinbm.go 775) |
|   agent/dnagent | 11,424 | 37,624 | tied (sweep 2,345; syncup_side 1,835; diskmeta 1,609; migr 1,261) |
|   agent/nodecheck | 2,937 | 2,413 | tied (kernel, mdadm, udev checks) |
| worker | 19,871 | 56,415 | reaction.go 5,989 + sprole.go 5,876 + health.go 1,583 encode the failover/fence/repair/grow choreography; vote.go 1,620, shard.go 499, revision.go 1,409 neutral |
| gateway | 17,678 | 40,699 | API and validation; repair 1,383, migration 1,196, clone 1,133, status 2,400 follow the md/dm object model |
| model | 10,875 | 20,739 | etcd model; repair.go 1,919, forcedstart, mdcheck, arraymade, fencelast, migration are md/dm shaped |
| common | 5,052 | 6,342 | osclient.go 1,452, dm_status.go 392, name_fmt.go 890 tied; log/interceptor neutral |
| ctl | 4,472 | 6,992 | follows the API |
| csi | 4,335 | 7,133 | neutral (host side uses kernel nvme) |
| cdc | 3,206 | 10,842 | neutral |
| cmd | 2,027 | 4,169 | flags |
| etcdutil | 1,123 | 2,463 | neutral |
| integtest (Go helpers) | 21,431 | 15,390 | fake agents and drivers; plant 5,027 and agentfake 4,672 model kernel objects |

Lines that name kernel tools or objects (dmsetup, mdadm, nvmet, configfs,
/sys/, thin_check, blkdiscard, udev, superblock ...), non-test: cnagent
1,225 of 26,668; dnagent 378 of 11,424; agent shared 369 of 6,640; nodecheck
261 of 2,937; gateway 139; common 123; worker 68; model 68; cdc 30; csi 12;
etcdutil 0.

pb/schema.proto: 3,408 lines; names the kernel pieces in its messages:
`RedundMdRaid1`, `DmPoolConf`, `DmRaid0Conf`, `DmCloneConf`, `MdCheck`,
`ForcedStart`, row maps `slice_id_to_dm_pool`, `grp_id_to_md_raid`,
`cn_id_to_dm_linear`.

Integration suites, shell: 87,151 lines. e2e_test.sh 36,096; cnagent_test.sh
15,318; dnagent_test.sh 5,827 (these three drive and inspect real kernel
devices: 485, 614 and 132 lines name the tools); gateway_test.sh 7,841 and
worker_test.sh 7,044 run on fake agents (9 and 32 such lines);
csi_test.sh 5,160; cdc_test.sh 3,964; dnvctl_test.sh 1,973;
tutorial_test.sh 1,693; md_fence_order.sh 165.

Docs: doc/llm 47,471 lines (architecture 11,390; cnagent 8,515; dnv-worker
8,396; dnagent 5,246; gateway 2,566; e2e_integtest 2,562; cnagent_integtest
1,586; csi 1,436; cdc 1,071; dnvctl 1,069; osclient 847; glossary 725;
dnagent_integtest 572; log 529; grpc 274; layout 274; tutorial_integtest
247; README 106; dependencies 60). doc/human 14,888 (operations 9,354; scope
3,078; introduction 803; two tutorials 1,514; core_glossary 139).
cnagent.md CN12 (md groups) alone runs from line 1683 to 3230; Known limits
of architecture.md from 9665 to 11390, most of them kernel md/dm/nvmet/nvme
host behaviour read in kernel source or measured in the lab.

The plan's own directory, <project-root>, is a
fresh git repository: one commit "Initial commit" (LICENSE), with
schema.proto (1 byte), the spec and the SPDK tree untracked [V].

--------------------------------------------------------------------------
## 17. Where the plan answers a stated limit of today's design

- "One primary per SP is the volume throughput ceiling" (architecture.md
  9673-9677); scope.md:85 "More than one primary per pool | not yet". The
  plan addresses exactly this.
- scope.md:74 "RAID1 with three legs | not yet". The plan asks for it.
- D16's residue: "Closing that residue takes a fencing epoch checked on the
  data path". The ticket spec is a data-path check, but for a different
  case (a delayed write through a relay), not for owner takeover.
- The cut of a removed host: native in SPDK.
- "A host's fsync completes after the primary died" waits for a kernel
  dm-thin option (scope.md 474-476): with owned source this could be fixed.
- Kernel-version pinning ("Every controller node of a cluster runs one
  kernel series", "dnv is tested on the 7.0 series only") goes away for the
  nodes; hosts still use the kernel initiator.

## 18. Open questions (from this area)

1. What fences a failed or cut-off slice owner on each of the three disk
   nodes before a standby writes, and what rule covers the moment when some
   legs are fenced and others not (an order, a quorum, or a per-write epoch
   checked at the DN)?
2. After an owner crash, what makes the three legs equal before the lvstore
   is loaded: a dirty-region log added to raid1, or a full resync at every
   takeover?
3. Is a leg that was away for seconds rebuilt in full (DN process restart,
   network blip, `bdev_retry_count = 0` as the spec asks)? How many rebuilds
   does one DN restart start at once?
4. How is the tenant promise kept: zero-on-allocate added to blobstore,
   write_zeroes clear methods, or trust in unmap?
5. Do DN disks have a volatile write cache? If so lvol needs FLUSH; what
   does a completed host flush guarantee?
6. When an lvstore fills: fail the write, or queue until a grow lands as
   today? How does a slice grow and how much metadata is reserved at init?
7. Who quiesces a volume on all N front ends for a snapshot, and what are
   the snapshot, clone and delete rules on blobstore chains?
8. Does the CSI model stay "one pool per volume, one slice"? If yes the
   other active CNs only relay; if no, what does a volume cost in sides,
   lvstores, raid1s, memory and cores at 256 pools per CN?
9. Do standbys attach legs before promotion? With auto-examine on, an attach
   assembles the raid1 and loads the lvstore.
10. How is the data-plane process upgraded without stopping IO, and which
    on-disk formats and wire fields must stay compatible across versions?
11. The ticket spec has one admission node per namespace and a raw
    passthrough relay; the plan's raid0 splits one host write over slices
    owned by different CNs, and the raid bdev passes no NVMe passthrough.
    How do tickets cross the raid0; is a ticket a vector, one per owner?
12. With three legs, is there a majority rule for acks and for assembly?
13. What replaces the md check, bad-block lists, retired legs and the forced
    start, and which are dropped on purpose?
14. For leg migration and cross-pool clone on raid1: is the source written,
    is progress kept across an owner failover, can a healthy leg move
    without dropping to two copies?
15. Is the Go agent a separate process from the SPDK app, and is there one
    SPDK app per node or per disk?
16. Which parts of dnv are kept? The etcd model, the gateway, the worker's
    reactions and the suites are shaped by md/dm objects.

## 19. Size of the SPDK pieces the plan leans on [V]

module/bdev/raid: 8,217 lines in all (bdev_raid.c 4,147; raid1.c 634;
raid0.c 449; concat.c 330; raid5f.c 1,241; bdev_raid_sb.c 493). The spec's
own list "Missing in SPDK today, to be written" (line 417) covers the whole
ticket mechanism. The spec's host facts were read at one Linux commit
("Linux mainline at commit `0df8958` (v7.4-rc5)", line 520), so the host's
kernel stays a dependency.
