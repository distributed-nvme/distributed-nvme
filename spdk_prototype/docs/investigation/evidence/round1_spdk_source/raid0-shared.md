# SPDK raid0 as a shared front device, and per-IO side data through the bdev stack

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

Stock raid0 with superblock=false is a pure, stateless mapping: three nodes can build the same device from the same ordered member list and strip size, and the namespace identity (NSID, NGUID, UUID) can be made equal with explicit parameters. That part of the plan holds; with superblock=true it would not. The stack around raid0 does not fit as read, though. (1) raid and the NVMe-oF target both take exclusive claims, so a slice lvol cannot be a local raid0 member and an exported namespace at once. (2) The ticket spec's forwarding route (passthrough subsystem, raw command) is refused for a raid0 namespace. A ticket needs new per-IO plumbing through about eight files: raid0 forwards only four ext options, unmap and write zeroes carry none, and a completion returns one 32-bit value that raid0 discards. (3) raid0 turns every member error into Internal Device Error; when a member bdev disappears it goes offline and its namespace is removed, with no automatic return. (4) Stock raid, and with auto examine also lvol and gpt, read tenant blocks as SPDK metadata. (5) Resets fan out to shared controllers; flush and FUA do not propagate. Growth exists only by growing all members. raid0 itself adds no thread hops and scales with cores. Most gaps are small patches or one own stripe module; the ticket plumbing is the large item.

## Findings

### Q1a. Q1. raid0 with superblock=false: is the mapping purely a function of the ordered member list and the strip size? Is anything written to the members?

**Answer.** Yes. Member index = strip number mod member count; member LBA = (strip number / member count) x strip size + offset in the strip, plus data_offset, which stays 0 because it is only set when the superblock is on. Device size = smallest member, cut to a strip multiple, times the member count. Nothing is written to the members: without a superblock the configure step goes straight to registering the bdev. Assembly only reads the first blocks of each member. The raid bdev UUID is a create parameter; if omitted, each process generates a random one. So three processes build identical devices if the control plane passes the same UUID, member order and strip size.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. No SPDK work; the control plane must pass identical parameters on all nodes.

**Evidence.**

- `module/bdev/raid/raid0.c` lines 103-105

  ~~~
  pd_idx = start_strip % raid_bdev->num_base_bdevs;
  offset_in_strip = raid_io->offset_blocks & (raid_bdev->strip_size - 1);
  pd_lba = (pd_strip << raid_bdev->strip_size_shift) + offset_in_strip;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1999-2000

  ~~~
  } else {
  raid_bdev_configure_cont(raid_bdev);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3514-3515

  ~~~
  if (raid_bdev->superblock_enabled) {
  uint64_t data_offset;
  ~~~

- `lib/bdev/bdev.c` lines 8523-8524

  ~~~
  if (spdk_uuid_is_null(&bdev->uuid)) {
  spdk_uuid_generate(&bdev->uuid);
  ~~~


### Q1b. Q1. With superblock=true, what happens if three SPDK processes each assemble the same raid0? Which setting fits the plan?

**Answer.** The superblock design assumes one assembler. It sits at LBA 0 of every member; data starts 1 MiB in, rounded up to the member's optimal IO boundary, which differs between the local lvol view and the remote NVMe view of one slice. Every assembly, also from an existing superblock, rewrites it on all members and increments seq_number. Three processes would keep overwriting each other; a process that finds a newer number while configuring deletes and rebuilds its raid, otherwise it gets -EBUSY. With auto examine, any process that attaches the members assembles the raid by itself, a standby included. superblock=false fits the plan: the control plane already holds the member list.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** No work: do not use raid superblocks for the shared raid0. But see the next finding.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1998

  ~~~
  raid_bdev_write_superblock(raid_bdev, raid_bdev_configure_write_sb_cb, NULL);
  ~~~

- `module/bdev/raid/bdev_raid_sb.c` lines 432

  ~~~
  sb->seq_number++;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3870-3871

  ~~~
  /* remove and then recreate the raid bdev using the newer superblock */
  raid_bdev_delete(raid_bdev, false, NULL, NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3524-3525

  ~~~
  if (bdev->optimal_io_boundary != 0) {
  data_offset = spdk_round_up(data_offset, bdev->optimal_io_boundary);
  ~~~


### X1-lba0-probe. Extra (Q1): with superblock=false, does stock raid still read tenant data as its own metadata?

**Answer.** Yes. bdev_raid_create probes the first block of every new member for an SPDK raid superblock, whatever the superblock flag says. Without a superblock data_offset is 0, so LBA 0 of member 0 is LBA 0 of the host's volume. If the tenant has a valid SPDK raid superblock there (a tenant running SPDK raid with a superblock on dnv volumes writes exactly that), every later create of that volume's raid0 fails: -EEXIST for a foreign UUID, -EINVAL for a matching one. The volume then cannot be assembled after a restart, a failover or a slice move. I read the code path; I did not run it.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Adds small work: patch bdev_raid.c to skip the probe when the superblock is off, or use an own stripe module. Without it a volume can become impossible to assemble.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3600-3602

  ~~~
  /* check for existing superblock when using a new bdev */
  rc = raid_bdev_load_base_bdev_superblock(desc, base_info->app_thread_ch,
  raid_bdev_configure_base_bdev_check_sb_cb, base_info);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3407-3408

  ~~~
  SPDK_ERRLOG("Superblock of a different raid bdev found on bdev %s\n", base_info->name);
  status = -EEXIST;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3852-3854

  ~~~
  if (raid_bdev->sb == NULL) {
  SPDK_WARNLOG("raid superblock is null\n");
  rc = -EINVAL;
  ~~~


### Q2. Q2. Member constraints: block size, sizes (how the raid0 size is computed), metadata/DIF settings.

**Answer.** All members need the same block length and the same metadata format (md size, interleave, DIF type, check flags, DIF position, PI format). The first member sets them; a differing member is rejected with -EINVAL. raid0 accepts DIF members, concat does not. Size = smallest member, rounded down to a strip multiple, times the member count; lvol sizes are whole clusters, so a volume's size moves in steps of member count x cluster. The strip must be a power of two in KiB and at least one block. The member count is 8-bit and fixed at creation. raid sets no alignment, max-IO or unmap limits of its own and always reports no write cache.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. The control plane must create equally sized slice lvols and keep one block size per pool; volume sizes are rounded.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3573

  ~~~
  if (raid_bdev->bdev.blocklen != bdev->blocklen) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3580-3581

  ~~~
  if (raid_bdev->bdev.md_len != spdk_bdev_get_md_size(bdev) ||
  raid_bdev->bdev.md_interleave != spdk_bdev_is_md_interleaved(bdev) ||
  ~~~

- `module/bdev/raid/raid0.c` lines 374

  ~~~
  base_bdev_data_size = (min_blockcnt >> raid_bdev->strip_size_shift) << raid_bdev->strip_size_shift;
  ~~~

- `module/bdev/raid/raid0.c` lines 388

  ~~~
  raid_bdev->bdev.blockcnt = base_bdev_data_size * raid_bdev->num_base_bdevs;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~


### X2-claims. Extra: can a slice lvol be a member of the local raid0 and at the same time be exported to the other nodes, as the reviewer's reading assumes?

**Answer.** No. raid opens every member for writing and takes an exclusive claim; the NVMe-oF target does the same with every namespace bdev. A claimed bdev can be neither opened for writing nor claimed again (-EPERM). So the slice lvol cannot be a local raid0 member and an exported namespace at once; neither can one filter vbdev serve both, nor one bdev sit in two subsystems. Ways out: (a) every node, the owner too, reaches a slice through bdev_nvme (TCP loopback on the owner; the tree has no in-process transport); (b) a vbdev that opens the lvol once and registers two front bdevs (the part library does not check overlap); (c) patch raid and the target to use the shared claim type.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the layout as the reviewer read it. A design choice is needed first: (a) needs no SPDK change but adds a loopback hop to local IO; (b) and (c) are small code.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `lib/bdev/bdev.c` lines 8949

  ~~~
  if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  ~~~

- `lib/bdev/bdev.c` lines 9500-9501

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~


### Q3a. Q3. How is a request mapped to members? Are requests that cross a strip boundary split by the bdev layer or by raid0?

**Answer.** The bdev layer splits; raid0 does not. With more than one member raid0 sets optimal_io_boundary to the strip and split_on_optimal_io_boundary to true. The bdev layer then cuts every READ and WRITE at strip boundaries before the module sees it. The children are new bdev_ios on the same raid bdev and channel, several in flight at once, and are never split again. raid0 maps each child to exactly one member and fails an IO that still crosses a strip (an assert in debug builds). FLUSH and UNMAP are not split by the bdev layer; raid0 fans them out itself. Each child costs one bdev_io on the raid bdev and one on the member.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. Consequence for the ticket design: one host write can become child writes to several owners, each needing that owner's ticket, with no atomicity across owners.

**Evidence.**

- `module/bdev/raid/raid0.c` lines 391-392

  ~~~
  raid_bdev->bdev.optimal_io_boundary = raid_bdev->strip_size;
  raid_bdev->bdev.split_on_optimal_io_boundary = true;
  ~~~

- `lib/bdev/bdev.c` lines 3123-3124

  ~~~
  if (start_stripe != end_stripe) {
  return true;
  ~~~

- `lib/bdev/bdev.c` lines 4086-4088

  ~~~
  if (cb == bdev_io_split_done) {
  bdev_io->internal.f.child_io = true;
  bdev_io->internal.f.split = false;
  ~~~

- `module/bdev/raid/raid0.c` lines 95-97

  ~~~
  if (start_strip != end_strip && raid_bdev->num_base_bdevs > 1) {
  assert(false);
  SPDK_ERRLOG("I/O spans strip boundary!\n");
  ~~~

- `lib/bdev/bdev.c` lines 3396-3397

  ~~~
  while (remaining > 0 && parent_iovpos < parent_iovcnt &&
  child_iovcnt < SPDK_BDEV_IO_NUM_CHILD_IOV) {
  ~~~


### Q3b. Q3. What limits the IO size?

**Answer.** raid0 sets no maximum. A child is at most one strip; the parent is bounded by the NVMe-oF transport's max IO size. The target reports the strip to the host as NOIOB, capped at that max IO size, so a host that honours it does not cross strips. Below raid0 two more layers split: the member bdev (an lvol splits at its cluster size) and the NVMe driver (MDTS and stripe boundary). One host write can therefore reach an owner as several wire commands. Splitting runs in rounds limited by 32 child iovecs per parent. The strip in blocks is computed with 32-bit arithmetic from KiB, so strips of 4 GiB and more would overflow (my reading of the expression).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Neutral. Pick the strip no smaller than the host max IO size and aligned with the lvol cluster size, so one host write normally stays with one owner.

**Evidence.**

- `lib/nvmf/ctrlr_bdev.c` lines 215

  ~~~
  nsdata->noiob = spdk_min(spdk_bdev_get_optimal_io_boundary(bdev), max_num_blocks);
  ~~~

- `include/spdk/bdev_module.h` lines 856

  ~~~
  #define SPDK_BDEV_IO_NUM_CHILD_IOV 32
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1196-1197

  ~~~
  bdev->split_on_optimal_io_boundary = true;
  bdev->optimal_io_boundary = spdk_bs_get_cluster_size(lvol->lvol_store->blobstore) / bdev->blocklen;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4737-4738

  ~~~
  /* NVMe driver will split one request into multiple requests
   * based on MDTS and stripe boundary, the bdev layer will use
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1955

  ~~~
  raid_bdev->strip_size = (raid_bdev->strip_size_kb * 1024) / data_block_size;
  ~~~


### Q4a. Q4. Flush and unmap on raid0: fan-out and completion rule; what happens when one member fails the request.

**Answer.** raid natively handles READ and WRITE, and FLUSH, UNMAP, RESET only when every member supports them. For FLUSH and UNMAP raid0 sends one child per involved member, each covering that member's contiguous part of the range. The parent completes after all children have completed and fails if any child failed. Nothing is rolled back or retried: the other members' unmaps stay applied, and raid0 never marks a member failed. The target sends one bdev unmap per DSM range and a whole-device flush, both without ext options. zcopy and NVMe passthrough are not available on a raid bdev; write zeroes, compare, compare-and-write and copy are emulated above it by the bdev layer.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Works as is. For the ticket design it adds work: deallocate needs a ticket, but unmap carries no options anywhere on the path.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1061-1063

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

- `module/bdev/raid/raid0.c` lines 277-279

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

- `lib/nvmf/ctrlr_bdev.c` lines 852-853

  ~~~
  rc = spdk_bdev_unmap_blocks(desc, ch, lba, lba_count,
  nvmf_bdev_ctrlr_unmap_cpl, unmap_ctx);
  ~~~


### Q4b. Q4. Write zeroes on raid0.

**Answer.** raid has no native write zeroes, but the bdev layer reports it as supported and emulates it, so the target advertises it. The range is cut into pieces of at most min(strip, 1 MiB zero buffer), up to 8 in flight; each piece is submitted as an ordinary WRITE of a shared zero buffer and then takes the normal strip split. A host Write Zeroes thus becomes real zero data sent to the slice owners, which allocates clusters in thin lvols. The emulated writes are built inside bdev.c without ext options, and their error is flattened to plain failure. The same holds for emulated compare-and-write and copy. The transport options masked_oncs and masked_fuses can switch these commands off.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work or a restriction: give the stripe layer native write zeroes with ticket support, or mask write zeroes, copy and compare-and-write on the host-facing transport in the first versions.

**Evidence.**

- `lib/bdev/bdev.c` lines 4137-4139

  ~~~
  case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
  /* The bdev layer will emulate write zeroes as long as write is supported. */
  supported = bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_WRITE);
  ~~~

- `lib/bdev/bdev.c` lines 10140-10142

  ~~~
  rc = bdev_write_blocks_with_md(bdev_io->internal.desc,
  spdk_io_channel_from_ctx(bdev_io->internal.ch),
  g_bdev_mgr.zero_buffer, md_buf,
  ~~~

- `lib/bdev/bdev.c` lines 8587

  ~~~
  bdev->max_write_zeroes = spdk_min(write_boundary, zero_buffer_num_blocks);
  ~~~

- `lib/bdev/bdev.c` lines 10165

  ~~~
  parent_io->internal.status = success ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `lib/nvmf/nvmf_rpc.c` lines 2095-2096

  ~~~
  opts.oncs.raw = req->masked_oncs;
  opts.fuses.raw = req->masked_fuses;
  ~~~


### X3-flush-fua. Extra (Q4): do host Flush and FUA reach the storage below raid0?

**Answer.** No, they stop at the first hop. The raid bdev always reports no write cache. lvol has no FLUSH, so a raid0 with a local lvol member has none, and the target then answers Flush with success without doing anything. With bdev_nvme members raid0 does fan the flush out, but bdev_nvme completes it locally unless the remote reports a write cache and enable_flush is set (default off). FUA is never forwarded: bdev_nvme takes only the directive type out of CDW12, and a search of lib/bdev, lib/nvmf and module/bdev/nvme finds no use of the FUA flag. Whether this loses data on power failure depends on the disk-node side, which is not my area.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** A risk the plan must settle outside my area: either the disk nodes need no flush (no volatile cache), or flush and FUA need plumbing through lvol, raid and bdev_nvme.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  response->status.sct = SPDK_NVME_SCT_GENERIC;
  response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 857-858

  ~~~
  default:
  return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3442-3443

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) {
  bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 8619

  ~~~
  bio->ext_opts.io_flags = flags | SPDK_NVME_IO_FLAGS_DIRECTIVE(cdw12.write.dtype);
  ~~~


### Q5a. Q5. What does raid0 do when a member returns IO errors (a remote node is down)?

**Answer.** raid0 fails the parent IO and stays online; only raid1 ever fails a member. The child's NVMe status is dropped: raid0 completes with the generic failed status, which the target reports as Internal Device Error without DNR. That is not a path-related status, so the host has no reason to switch paths (the ticket spec, section 18, says Linux retries on the same path and then errors). With bdev_retry_count=0, which the ticket spec requires, bdev_nvme neither queues nor resends, so every IO for a slice whose owner is unreachable fails at once on that node. A refusal from the owner (TICKET_REJECTED) would be flattened the same way.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds required work before any multi-active test: pass the child's NVMe status up in the stripe layer, and map next-hop loss and refusals in the target to a path status or the spec's refusal status. Small in raid0, moderate in the target.

**Evidence.**

- `module/bdev/raid/raid0.c` lines 49-50

  ~~~
  } else {
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/bdev/bdev.c` lines 8354-8356

  ~~~
  } else {
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1716-1718

  ~~~
  if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
  (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  goto complete;
  ~~~

- `module/bdev/raid/raid1.c` lines 61

  ~~~
  raid_bdev_fail_base_bdev(base_info);
  ~~~


### Q5b. Q5. What happens when a member bdev is hot-removed: does raid0 go offline, is its bdev unregistered, does the namespace disappear, and what brings it back?

**Answer.** The raid0 goes offline and its bdev is unregistered: a level without redundancy does not tolerate a removed member. The NVMe-oF namespace on top gets the remove event and is deleted from the subsystem; hosts lose the namespace on that node. The raid object stays in the list as offline and keeps its claims on the remaining members (SPDK's own test expects 'offline'). Nothing brings it back: the examine path only completes raids in 'configuring' state, and adding a member to an offline raid0 runs into an assert on 'online' (this last point is inferred). The control plane must delete the raid, create it again and add the namespace again with the same NSID and identity.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds control-plane work (detect offline, delete, create, re-add the namespace, per volume) and a risk: one lost member bdev removes every volume's namespace on that node. Better avoided than repaired; see the next finding.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2334-2335

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
  /* This raid bdev does not tolerate removing a base bdev. */
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2031

  ~~~
  spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);
  ~~~

- `lib/nvmf/subsystem.c` lines 2375-2376

  ~~~
  case SPDK_BDEV_EVENT_REMOVE:
  nvmf_ns_hot_remove(event_ctx);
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

- `module/bdev/raid/bdev_raid.c` lines 3344-3345

  ~~~
  assert(raid_bdev->process == NULL);
  assert(raid_bdev->state == SPDK_BDEV_RAID_STATE_ONLINE);
  ~~~


### Q5c. Q5. When does bdev_nvme really delete its bdev, and can a slice move to a standby node without tearing down raid0?

**Answer.** bdev_nvme unregisters a bdev only when its last path is gone. A lost controller is destroyed only if reconnect_delay_sec is set and a positive ctrlr_loss_timeout_sec expires; with -1 it reconnects for ever. One bdev per controller name and NSID can have several paths; another path is accepted if NGUID, EUI64, UUID and CSI match and the cntlid differs. So a slice can move without touching raid0: the new owner exports the same NQN, NSID and identity with a disjoint cntlid range, relays add that path and then drop the old one. This helps only for members that are bdev_nvme bdevs. Where the owner uses its lvol directly, a move forces delete and create of every volume's raid0 on the nodes that change role, because stock raid cannot replace a member.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** A strong argument for reaching every slice through bdev_nvme on every node, the owner included (or for an own stripe module with replaceable members). Then a slice move is a path change and raid0 is untouched.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 5266-5268

  ~~~
  nbdev->ref--;
  if (nbdev->ref == 0) {
  spdk_bdev_unregister(&nbdev->disk, NULL, NULL);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2232-2234

  ~~~
  if (nvme_ctrlr->opts.ctrlr_loss_timeout_sec == 0 ||
  nvme_ctrlr->opts.ctrlr_loss_timeout_sec == -1) {
  return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4921-4922

  ~~~
  return memcmp(nsdata1->nguid, nsdata2->nguid, sizeof(nsdata1->nguid)) == 0 &&
  nsdata1->eui64 == nsdata2->eui64 &&
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5937-5938

  ~~~
  if (cdata->cntlid == tmp_cdata->cntlid) {
  NVME_CTRLR_ERRLOG(tmp, "cntlid %u are duplicated.\n", tmp_cdata->cntlid);
  ~~~


### Q6. Q6. Where do NGUID, EUI64 and UUID come from when a raid bdev is exported, and can three independent targets export the identical identity?

**Answer.** The identity comes from the namespace options, with the bdev UUID as default: UUID = bdev UUID when not given, NGUID = the 16 bytes of the bdev UUID when not given, EUI64 only when given. The add-namespace RPC takes nsid, nguid, eui64, uuid and anagrpid; the raid bdev's UUID is a create parameter. Three independent targets can therefore export the identical identity, but only because the control plane passes every value (also subsystem NQN, serial and disjoint min/max cntlid ranges); nothing in SPDK coordinates it. The namespace size is the raid0 size, so the nodes agree only while they see the same member sizes; during a volume resize they change at different moments.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. Only control-plane work: assign and pass the same values on all nodes.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2644-2645

  ~~~
  if (spdk_uuid_is_null(&opts.uuid)) {
  opts.uuid = *spdk_bdev_get_uuid(ns->bdev);
  ~~~

- `lib/nvmf/subsystem.c` lines 2651

  ~~~
  memcpy(opts.nguid, spdk_bdev_get_uuid(ns->bdev), sizeof(opts.nguid));
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 221

  ~~~
  memcpy(nsdata->nguid, ns->opts.nguid, sizeof(nsdata->nguid));
  ~~~

- `lib/nvmf/nvmf_rpc.c` lines 1223-1224

  ~~~
  if (ctx->namespace.nguid != NULL) {
  if (decode_hex_string_be(ctx->namespace.nguid, ns_opts.nguid, sizeof(ns_opts.nguid))) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1635

  ~~~
  spdk_uuid_copy(&raid_bdev_gen->uuid, uuid);
  ~~~


### Q7a. Q7. What exists today for per-IO side data: the ext option fields, what the target fills, what raid0 forwards, whether splitting keeps them, how bdev_nvme turns them into command fields?

**Answer.** spdk_bdev_ext_io_opts has: size, memory_domain, memory_domain_ctx, metadata, accel_sequence, dif_check_flags_exclude_mask, nvme_cdw12, nvme_cdw13 (packed, size asserted at 52). The target fills size, memory domain and context, accel_sequence, cdw12 and cdw13 raw and the DIF mask, for READ and WRITE only; CDW2, CDW3 and CDW14 of the host command are not copied. The bdev layer unpacks them into bdev_io fields; split WRITE children inherit memory domain, metadata, DIF flags, cdw12 and cdw13. raid0 (like concat, passthru and part) rebuilds the options from four fields: size, memory domain, its context and metadata, so cdw12/cdw13 are already lost there. bdev_nvme uses only the directive type of cdw12 and cdw13 raw; the NVMe driver never sets CDW2/CDW3 and sets CDW14 only for PI.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Shows the gap: there is no carrier for a ticket today, and even the existing options do not survive raid0.

**Evidence.**

- `include/spdk/bdev.h` lines 310-312

  ~~~
  union spdk_bdev_nvme_cdw13 nvme_cdw13;
  } __attribute__((packed));
  SPDK_STATIC_ASSERT(sizeof(struct spdk_bdev_ext_io_opts) == 52, "Incorrect size");
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 309

  ~~~
  opts->nvme_cdw12.raw = from_le32(&cmd->cdw12);
  ~~~

- `module/bdev/raid/raid0.c` lines 122-124

  ~~~
  io_opts.memory_domain = raid_io->memory_domain;
  io_opts.memory_domain_ctx = raid_io->memory_domain_ctx;
  io_opts.metadata = raid_io->md_buf;
  ~~~

- `lib/bdev/bdev.c` lines 3283-3284

  ~~~
  bdev_io->u.bdev.nvme_cdw12.raw,
  bdev_io->u.bdev.nvme_cdw13.raw,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 8619

  ~~~
  bio->ext_opts.io_flags = flags | SPDK_NVME_IO_FLAGS_DIRECTIVE(cdw12.write.dtype);
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 233-234

  ~~~
  cmd->cdw12 = lba_count - 1;
  cmd->cdw12 |= (io_flags & SPDK_NVME_IO_FLAGS_CDW12_MASK);
  ~~~


### Q7b-spec-route. Q7. Can the ticket spec's own forwarding method (passthrough subsystem, raw command from relay to owner, sync by admin passthrough) be used when the exported namespace is a raid0?

**Answer.** No. The spec forwards the raw command from the relay through a subsystem with the 'passthrough' option. Such a subsystem accepts only bdev_nvme namespaces, and a raid bdev has no NVMe passthrough IO type, so a raid0 namespace cannot use that route; vendor commands cannot cross raid0 either. The spec's sync command cannot use the bdev admin passthrough on a member: that call needs a writable descriptor, and the member is claimed by raid. It has to be sent from inside bdev_nvme or with the bdev_nvme_send_cmd RPC. So in the plan's layout the ticket must travel as per-IO data through the bdev stack, or the stripe layer itself must build the raw commands.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** The ticket spec's implementation map does not fit the plan's layout and must be rewritten for it. This is the largest piece of new SPDK code in my area.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2636-2637

  ~~~
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `lib/bdev/bdev.c` lines 7573-7574

  ~~~
  } else if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_NVME_IO))) {
  return -ENOTSUP;
  ~~~

- `lib/bdev/bdev.c` lines 7438-7439

  ~~~
  if (!desc->write) {
  return -EBADF;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5280

  ~~~
  if (ctrlr->subsys->opts.passthrough) {
  ~~~


### Q7c-work. Q7. What must be added, file by file, to carry a ticket from the NVMe-oF target request through raid0 into the NVMe write command?

**Answer.** (1) include/spdk/bdev.h and bdev_module.h: a ticket field in spdk_bdev_ext_io_opts and in the bdev_io block parameters; with several owners a pointer to a per-request array is the cheapest form. (2) lib/bdev/bdev.c: copy it in the ext write call, into split children and into the writes bdev.c creates itself; add option-taking unmap and write-zeroes calls. (3) raid0.c and concat.c: forward it, also on the unmap path, and pick the owner's element. (4) bdev_nvme.c plus lib/nvme (nvme_ns_cmd.c, nvme.h): set CDW2/CDW3/CDW14 for write, write zeroes and DSM. (5) lib/nvmf: fill it on the relay, read it on the owner. (6) Every filter vbdev forwards it. Step 4 can be avoided if the stripe layer sends raw commands with spdk_bdev_nvme_iov_passthru_md.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds moderate to large work spread over hot-path core files and two size-asserted public structs; it has to be re-applied at every SPDK upgrade. An own stripe module that sends raw commands removes the bdev_nvme and lib/nvme part.

**Evidence.**

- `module/bdev/raid/bdev_raid.h` lines 424-425

  ~~~
  return spdk_bdev_unmap_blocks(base_info->desc, ch, base_info->data_offset + offset_blocks,
  num_blocks, cb, cb_arg);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 683-684

  ~~~
  rc = spdk_bdev_write_zeroes_blocks(desc, ch, start_lba, num_blocks,
  nvmf_bdev_ctrlr_complete_cmd, req);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 8795-8797

  ~~~
  rc = spdk_nvme_ns_cmd_dataset_management(bio->io_path->nvme_ns->ns,
  bio->io_path->qpair->qpair,
  SPDK_NVME_DSM_ATTR_DEALLOCATE,
  ~~~

- `include/spdk/nvme.h` lines 713

  ~~~
  SPDK_STATIC_ASSERT(sizeof(struct spdk_nvme_ns_cmd_ext_io_opts) == 56, "Incorrect size");
  ~~~

- `lib/nvme/nvme_ctrlr_cmd.c` lines 120

  ~~~
  memcpy(&req->cmd, cmd, sizeof(req->cmd));
  ~~~

- `lib/bdev/bdev.c` lines 6690-6691

  ~~~
  rc = spdk_bdev_writev_blocks(bdev_io->internal.desc,
  spdk_io_channel_from_ctx(bdev_io->internal.ch),
  ~~~


### Q7d-reverse. Q7. In the other direction: how could a completion carry a 64-bit counter back from bdev_nvme through raid0 to the NVMe-oF target?

**Answer.** Today it cannot. spdk_bdev_io_get_nvme_status returns status type, status code and one 32-bit cdw0; the bdev_io has no field for DW1. bdev_nvme passes cdw0 up, also on success, but raid0 keeps only success or failure of a child, so the parent's cdw0 is 0; the bdev split copies a child's status only on failure. Merging is meaningless anyway: the children go to different owners. A route that avoids raid0: the owner's target puts its counter into DW0/DW1 (the TCP target sends a full response when either is non-zero) and the relay's bdev_nvme, which sees the whole completion, stores it per owner for the relay's target. Only the status must go up through raid0; spdk_bdev_io_set_base_io_status does that.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small work in bdev_nvme and the target, plus status propagation in the stripe layer. The 64-bit extension of the bdev API that the spec lists is not needed.

**Evidence.**

- `lib/bdev/bdev.c` lines 8359

  ~~~
  *cdw0 = bdev_io->internal.error.nvme.cdw0;
  ~~~

- `include/spdk/bdev_module.h` lines 1056-1057

  ~~~
  /** NVMe completion queue entry DW0 */
  uint32_t cdw0;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1080

  ~~~
  spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);
  ~~~

- `module/bdev/raid/raid0.c` lines 48

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_SUCCESS);
  ~~~

- `lib/bdev/bdev.c` lines 3615-3617

  ~~~
  if (!success) {
  parent_io->internal.status = bdev_io->internal.status;
  parent_io->internal.error = bdev_io->internal.error;
  ~~~

- `lib/nvmf/tcp.c` lines 2928

  ~~~
  tcp_req->rsp.cdw0 == 0 && tcp_req->rsp.cdw1 == 0) {
  ~~~


### Q8. Q8. Could the per-slice admission logic be a separate vbdev on top of each slice lvol, used by the local raid0 and by the export? What does passthru show about shape and cost?

**Answer.** Yes, as a module shaped like passthru: one io_device per vbdev, a per-thread channel holding the base channel, a per-IO context in the bdev_io, an exclusive claim on the base, removal when the base disappears and re-creation when it returns. Cost per IO: one more bdev_io on the base channel and one call each way; no copy, no thread hop. Admission needs more than passthru has: state shared by all threads (a spinlock, or one owning thread with two hops per write), parking and resuming writes on their own thread, resize (passthru ignores it), forwarding the ticket (passthru rebuilds options from four fields), and two front bdevs, because raid0 and the target each want an exclusive claim. Placed on the slice lvol it sees both paths and slice LBAs.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Feasible: a few hundred lines for the skeleton plus the admission logic itself. If every node uses bdev_nvme for every slice, admission can live on the export side only and the two-front problem disappears.

**Evidence.**

- `module/bdev/passthru/vbdev_passthru.c` lines 72-74

  ~~~
  struct pt_io_channel {
  struct spdk_io_channel *base_ch; /* IO channel of base device */
  };
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 293-294

  ~~~
  rc = spdk_bdev_writev_blocks_ext(pt_node->base_desc, pt_ch->base_ch, bdev_io->u.bdev.iovs,
  bdev_io->u.bdev.iovcnt, bdev_io->u.bdev.offset_blocks,
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 163

  ~~~
  spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 705

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, pt_node->base_desc, pt_node->pt_bdev.module);
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 225-227

  ~~~
  opts->memory_domain_ctx = bdev_io->u.bdev.memory_domain_ctx;
  opts->metadata = bdev_io->u.bdev.md_buf;
  opts->dif_check_flags_exclude_mask = ~bdev_io->u.bdev.dif_check_flags;
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 596-597

  ~~~
  default:
  SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
  ~~~


### Q9. Q9. Do raid0 or concat support adding members online? Could concat be used to grow a slice by appending raid1 groups?

**Answer.** No. The member count and member array are fixed at creation; 'add base bdev' only fills an empty slot, and for raid0 a new member would change the modulus for all existing data. What exists: raid0 grows by itself when all members grow (it takes the new minimum and notifies; old data keeps its place), and the target passes the resize to hosts. raid1 has the same resize hook; concat has none and computes its ranges once at start, so today concat cannot grow at all. Appending raid1 groups to a slice through concat needs a new online add-member operation (grow the member array, the ranges and every channel under quiesce), or delete and re-create, which pulls the bdev from under the lvstore.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Volume growth works with stock code (resize all slice lvols). Slice growth by appending groups needs new code in concat; growing the raid1 legs instead uses hooks that exist. The header of concat.c appears to name the plan's author, so extending it is realistic.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 3655-3656

  ~~~
  if (base_info == NULL) {
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  ~~~

- `module/bdev/raid/raid0.c` lines 424

  ~~~
  rc = spdk_bdev_notify_blockcnt_change(&raid_bdev->bdev, blockcnt);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2465-2466

  ~~~
  if (!raid_bdev->module->resize) {
  return;
  ~~~

- `module/bdev/raid/concat.c` lines 323-325

  ~~~
  .start = concat_start,
  .stop = concat_stop,
  .submit_rw_request = concat_submit_rw_request,
  ~~~

- `module/bdev/raid/raid1.c` lines 630

  ~~~
  .resize = raid1_resize,
  ~~~


### Q10. Q10. On which threads do child IOs run, are there cross-thread hops, and how does raid0 scale with cores?

**Answer.** Child IOs run on the thread that submitted the parent: the NVMe-oF poll group thread of the host's queue, using that group's channel. The raid channel is per thread and holds one base channel per member, created on that thread; completions come back on the same thread. The raid0 IO path has no lock, no shared mutable state and no cross-thread hop; only management (create, delete, member removal, resize, destruct) runs on the app thread. It scales linearly with cores; the cost is one more bdev_io per layer (two when split). Each thread opens its own IO queue pair to every remote controller, so inter-node connections = threads x controllers; export one subsystem per owner with many namespaces, not one per volume.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan; raid0 is not a scaling limit.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5262

  ~~~
  ch = ns_info->channel;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 287-288

  ~~~
  raid_ch->base_channel[i] = spdk_bdev_get_io_channel(
  raid_bdev->base_bdev_info[i].desc);
  ~~~

- `module/bdev/raid/raid0.c` lines 119

  ~~~
  base_ch = raid_bdev_channel_get_base_channel(raid_ch, pd_idx);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 521

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_destruct, ctx);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3746

  ~~~
  return nvme_qpair_create(nvme_ctrlr, ctrlr_ch);
  ~~~


### X4-auto-examine. Extra: can other SPDK modules read tenant-visible blocks of the raid0 bdev or the slice bdevs as their own metadata?

**Answer.** Yes, when bdev_auto_examine is on (the default). Every newly registered, unclaimed bdev is handed to each module's examine: raid looks for a superblock, lvol for an lvstore, gpt for SPDK-type partitions. The volume's raid0 bdev and the slice bdevs hold tenant data. A tenant's SPDK raid superblock that lists the volume's UUID (by default the namespace UUID the host sees) makes the node create a raid with the tenant's chosen name and claim the volume before the control plane adds the namespace; a tenant's lvstore is loaded the same way. A tenant that simply runs SPDK raid or lvol on dnv volumes triggers this. Run with auto examine off and examine only the bdevs dnv owns. Read in source, not run.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Adds configuration work (auto examine off, explicit bdev_examine for dnv's own bdevs) and a rule for the control plane. Without it tenants can block assembly of their volumes, and name clashes can reach other volumes.

**Evidence.**

- `lib/bdev/bdev.c` lines 9483

  ~~~
  bdev_examine(bdev);
  ~~~

- `lib/bdev/bdev.c` lines 724-725

  ~~~
  if (g_bdev_opts.bdev_auto_examine) {
  return true;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 4112

  ~~~
  rc = raid_bdev_examine_load_sb(bdev->name, raid_bdev_examine_cont, NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3690-3691

  ~~~
  rc = _raid_bdev_create(sb->name, (sb->strip_size * sb->block_size) / 1024, sb->num_base_bdevs,
  sb->level, true, &sb->uuid, &raid_bdev);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1774

  ~~~
  spdk_lvs_load_ext(bs_dev, &lvs_opts, cb_fn, cb_arg);
  ~~~


### X5-reset. Extra: what does a bdev reset do on the shared raid0, and who triggers one?

**Answer.** raid forwards a bdev reset to every member, and a reset on a bdev_nvme bdev reconnects the controller of each path, which all volumes behind that controller share. The target issues such resets itself: when a host disables or shuts down its controller and the IO queues have not drained after 10 seconds, it resets every namespace bdev of the subsystem. IO stuck for more than 10 seconds is plausible here (stalled inter-node link, writes parked by admission). So one tenant's host can cause a reconnect of shared inter-node controllers. lvol's own reset is a stub that just fails, so the ticket spec's 'reset the association with spdk_bdev_reset' cannot be aimed at a slice lvol.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Adds small work: the front device must answer resets itself and not forward them. Also a cross-area note for the ticket design: resetting the storage below an owner needs another mechanism than a reset of the slice lvol.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 799-800

  ~~~
  ret = spdk_bdev_reset(base_info->desc, base_ch,
  raid_base_bdev_reset_complete, raid_io);
  ~~~

- `lib/nvmf/ctrlr.c` lines 1301-1302

  ~~~
  SPDK_NOTICELOG("Ctrlr %p resetting NSID %u\n", ctrlr, ns->opts.nsid);
  spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 54

  ~~~
  #define NVMF_CC_RESET_SHN_TIMEOUT_IN_MS 10000
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3151

  ~~~
  rc = bdev_nvme_get_reset_ctrlr_fn(nvme_ctrlr, &reset_fn);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 959-961

  ~~~
  lvol_reset(struct spdk_bdev_io *bdev_io)
  {
  spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~


## Work the plan needs (reader's list)

- Decide how a node reaches a slice it owns. Evaluate first: every node attaches every slice, its own included, through bdev_nvme (TCP loopback on the owner). That needs no SPDK change, removes the double claim, keeps each volume's raid0 unchanged when a slice moves, and makes every write take the relay-to-owner hop the ticket spec is written for. Alternatives: a two-front vbdev on the lvol, or shared claims patched into raid and the target.
- Front stripe device. Either patch stock raid0 (skip the superblock probe when the superblock is off; pass the child's NVMe status up with spdk_bdev_io_set_base_io_status; forward the ticket; answer RESET locally; give unmap and write zeroes a ticket) or write an own stripe module (raid0.c has 449 lines) that splits itself, picks the per-owner ticket and sends raw commands with spdk_bdev_nvme_iov_passthru_md, which leaves bdev_nvme and lib/nvme unchanged.
- Ticket carrier from the host-facing target to the stripe device: a new field in spdk_bdev_ext_io_opts and in the bdev_io (include/spdk/bdev.h, include/spdk/bdev_module.h), copied in lib/bdev/bdev.c (ext write call, split children, internally created writes) and filled in lib/nvmf/ctrlr_bdev.c; option-taking variants of unmap and write zeroes. With stock raid0 also module/bdev/nvme/bdev_nvme.c and lib/nvme/nvme_ns_cmd.c.
- Design the multi-owner part that the ticket spec does not cover: one ticket per owner per host command, the member-to-owner mapping, a per-owner last_seen stored by bdev_nvme from each completion, and how the relay's target reads it.
- Owner side: write the counter into DW0/DW1 of completions for relay hosts (lib/nvmf/ctrlr.c), read CDW2/CDW3/CDW14 for relay host NQNs, and issue the sync command from inside bdev_nvme or by RPC.
- Error mapping on the relay: next-hop loss and ticket refusal must reach the host as a path-related status or the spec's refusal status instead of Internal Device Error.
- Admission as a filter vbdev on each slice lvol (passthru-shaped, plus shared state, parking, resize, reset handling, ticket forwarding); two front bdevs unless the loopback layout is chosen.
- Control plane: identical raid0 parameters (uuid, member order, strip) and explicit NSID, NGUID, UUID and cntlid ranges on every node; detect an offline raid0 and rebuild raid0 plus namespace; move a slice by adding the new bdev_nvme path before removing the old one; reconnect-for-ever settings for inter-node controllers.
- Application settings: bdev_auto_examine off and explicit bdev_examine for dnv's own lvstore bdevs; mask write zeroes, copy and fused compare-and-write (and at first DSM) on the host-facing transport until tickets cover them; zcopy off.
- Growth: volume growth by resizing all slice lvols works with stock code; for slice growth either grow the raid1 legs (resize hooks exist) or add an online add-member operation to concat.
- Tests on real hosts: identical identity over three targets with Linux multipath, member loss, slice move, strip-crossing writes where one owner refuses, and a host controller reset while IO is stuck.

## Risks (reader's list)

- Fork cost: the ticket plumbing changes hot-path core files and two size-asserted public structs (bdev.h, nvme.h) and must be re-applied at each SPDK upgrade. The ticket spec was checked against another SPDK commit (v27.01-pre) than this tree (26.09.0).
- Host-visible IO errors: until status propagation and mapping exist, any trouble between a relay and an owner reaches hosts as Internal Device Error on that path, which does not make a host switch paths; bdev_retry_count=0 removes the cushion.
- Teardown cascade: in the stock layout one vanished member bdev takes every volume's raid0 offline on that node and removes all those namespaces; recovery is delete, create and re-add per volume, all on the app thread.
- Tenant data read as SPDK metadata: raid's superblock probe at create, and with auto examine also raid, lvol and gpt. This can block assembly of a volume and create tenant-named bdevs inside the node.
- Reset fan-out: a host controller reset or shutdown with IO stuck for 10 seconds makes the target reset the namespace bdevs; raid0 forwards this to shared inter-node controllers.
- Durability: flush and FUA do not travel through raid, lvol and bdev_nvme; correctness after power loss then rests on the disk nodes alone.
- A strip-crossing write is split over owners and is not atomic across them; with tickets one part can be accepted and written while another is refused.
- Namespace sizes can differ between nodes for a moment during a volume resize, because each raid0 grows only when its own view of all members has grown.
- Unsupported sequences are guarded by asserts only (an IO crossing a strip, adding a member to an offline raid0). In a release build they are undefined behaviour if the control plane ever issues them.
- Connection count: each reactor thread opens its own queue pair to every remote controller; one export subsystem per volume would multiply connections by the number of volumes.

## Questions the reader could not settle

- Does an NVMe/TCP loopback inside one SPDK process (bdev_nvme attached to the same application's target) work reliably, and what does it cost per IO? Nothing was built or run here.
- Linux host facts that are not in this tree: whether NOIOB is honoured, the exact reaction to Internal Device Error, when CC.EN or CC.SHN is written during reset or disconnect, and how a capacity mismatch between paths is handled.
- The ticket spec has one admission node and one disk node. How are per-owner tickets, per-owner last_seen and the rule 'result unknown until the association is re-established' defined when the storage below an owner is an lvol on a three-leg raid1 (lvol's reset is a stub)?
- Is the number of slices always equal to the number of active controller nodes? What is the raid0 member list when one node owns two slices or after a standby takes over, and do standbys pre-build raid0 devices and namespaces?
- How much do the extra bdev_io layers (target, raid0, filter, lvol, raid1, bdev_nvme) and the admission lock cost per IO? Not measured.
- Is losing flush and FUA acceptable given the disk nodes' hardware and the blobstore's metadata handling? This needs the lvol and disk-node areas.
- Does the plan need exact volume sizes? raid0 over equal lvols gives sizes in steps of member count x cluster.
