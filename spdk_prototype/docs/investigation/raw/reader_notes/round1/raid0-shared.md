# raid0-shared: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: raid0 as the shared front device on several controller nodes, and how per-IO side data
travels through the bdev stack.
Tree: spdk-26.09 (VERSION = 26.09.0). All paths below are
relative to that root. All line numbers are as in this tree. Nothing was built or run.

Legend: [V] verified in source, [I] inferred from source, [M] from memory (not checkable here).

---------------------------------------------------------------------------------------------------
## 0. The three things the reviewer should know first

1. [V] One bdev can have only ONE writer/claimer in stock SPDK. raid takes an exclusive (v1) claim
   on every member, and the NVMe-oF target takes an exclusive (v1) claim on every namespace bdev.
   So a slice lvol cannot be at the same time a member of the local raid0 AND a namespace exported
   to the other CNs. The reviewer's reading ("its own local lvol plus ..." and "exports each slice
   lvol") does not work as written. Same wall for the Q8 idea "one filter vbdev used both by the
   local raid0 and by the NVMe-oF export".
   - module/bdev/raid/bdev_raid.c:3475  `rc = spdk_bdev_open_ext(base_info->name, true, raid_bdev_event_base_bdev, NULL, &desc);`
   - module/bdev/raid/bdev_raid.c:3494  `rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);`
   - lib/nvmf/subsystem.c:2591          `rc = spdk_bdev_open_ext_v2(bdev_name, true, nvmf_ns_event, ns, &open_opts, &ns->desc);`
   - lib/nvmf/subsystem.c:2628          `rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);`
   - lib/bdev/bdev.c:8949-8952          `if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {` ... `return -EPERM;`
   - lib/bdev/bdev.c:9500-9503          `if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {` ... `return -EPERM;`
   Ways out: (a) the owner reaches its own slice through an NVMe/TCP loopback (all three raid0
   members are bdev_nvme bdevs on every CN; uniform, maps 1:1 onto the ticket spec's C->B hop; costs
   a loopback TCP hop for local IO); (b) a custom vbdev that opens the lvol once and registers two
   front bdevs (lib/bdev/part.c has no overlap check between parts - grep "overlap" finds nothing -
   so two full-size parts are possible; or write it by hand); (c) patch raid and nvmf to use a v2
   shared claim (SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED with a common key, bdev.c:9721-9762).

2. [V] The ticket spec's forwarding method (subsystem option `passthrough`, raw command C->B) cannot
   be used when the exported namespace is a raid0. A passthrough subsystem accepts only bdev_nvme
   namespaces, and raid supports only READ/WRITE/FLUSH/RESET/UNMAP.
   - lib/nvmf/subsystem.c:2636-2637  `if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {` / `SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");`
   - lib/bdev/bdev.c:5518-5521       `spdk_bdev_get_nvme_nsid` returns `bdev->nsid` (raid never sets it)
   - module/bdev/raid/bdev_raid.c:1056-1068 (io types; `default: return false;`)
   So the ticket has to travel as structured per-IO data through spdk_bdev_ext_io_opts -> bdev_io
   -> raid0 -> bdev_nvme -> lib/nvme. Nothing of that exists today (section 7).

3. [V] Stock raid probes LBA 0 of every member for an SPDK raid superblock even when the raid is
   created with superblock=false. Without a superblock data_offset is 0, so LBA 0 of member 0 is
   LBA 0 of the host's volume = tenant data. A tenant that writes a valid SPDK raid superblock at
   LBA 0 of its volume (for example a tenant that itself runs SPDK raid with `-s` on the volume)
   makes every later `bdev_raid_create` of that volume's raid0 fail.
   - module/bdev/raid/bdev_raid.c:3597-3602  `if (existing) {` ... `} else {` `/* check for existing superblock when using a new bdev */` `rc = raid_bdev_load_base_bdev_superblock(desc, base_info->app_thread_ch,`
   - module/bdev/raid/bdev_raid.c:3407-3408  `SPDK_ERRLOG("Superblock of a different raid bdev found on bdev %s\n", base_info->name);` / `status = -EEXIST;`
   - same uuid case: 3399-3404 -> raid_bdev_examine_sb -> 3852-3855 `if (raid_bdev->sb == NULL) {` `SPDK_WARNLOG("raid superblock is null\n");` `rc = -EINVAL;`
   Needs a small raid patch (skip the probe when superblock is off) or an own stripe module.
   Related: with bdev_auto_examine on (default), every bdev module's examine_disk reads tenant
   visible content of the raid0 bdev and of the slice bdevs (raid sb, lvstore/blobstore, gpt with
   SPDK partition type, ...) and may claim the bdev before the control plane does.
   - lib/bdev/bdev.c:724-728 (`if (g_bdev_opts.bdev_auto_examine) { return true; } else { return bdev_in_examine_allowlist(bdev); }`)
   - lib/bdev/bdev.c:9483 `bdev_examine(bdev);` in the register path
   - modules with examine_disk: gpt (vbdev_gpt.c:32), raid (bdev_raid.c:1497), lvol (vbdev_lvol.c:36), ftl, ocf
   - gpt only creates parts for SPDK type GUIDs: module/bdev/gpt/vbdev_gpt.c:369-381
   The data plane app should run with bdev_auto_examine=false and call bdev_examine only for the
   bdevs it owns (lib/bdev/bdev_rpc.c:36 has the option; lib/bdev/bdev.c:838-871 spdk_bdev_examine).
   Note: with auto examine off, a CONFIGURING raid no longer picks up late members by itself
   (raid_bdev_examine_no_sb is reached only through examine).

---------------------------------------------------------------------------------------------------
## Q1. raid0 state

superblock=false [V]:
- mapping = f(ordered member list, strip size, block size, min member size). raid0.c:92-107:
  `start_strip = raid_io->offset_blocks >> raid_bdev->strip_size_shift;`
  `pd_strip = start_strip / raid_bdev->num_base_bdevs;` `pd_idx = start_strip % raid_bdev->num_base_bdevs;`
  `pd_lba = (pd_strip << raid_bdev->strip_size_shift) + offset_in_strip;`
  member LBA = `base_info->data_offset + offset_blocks` (bdev_raid.h:387-388, 401).
- data_offset is only set when the superblock is enabled (bdev_raid.c:3514-3534), so it stays 0.
- nothing is written: bdev_raid.c:1972-2001 `if (raid_bdev->superblock_enabled) {` ... `raid_bdev_write_superblock(...)` `} else {` `raid_bdev_configure_cont(raid_bdev);`
- only a read of the sb area of each member at create (3601) and at examine (4112).
- uuid: bdev_raid.c:1635 `spdk_uuid_copy(&raid_bdev_gen->uuid, uuid);`; if null a random one is
  generated at register (bdev.c:8523-8525) -> every CN must pass the same uuid explicitly (or pass
  uuid/nguid explicitly to nvmf_subsystem_add_ns).
- config is saved to JSON only when there is no superblock (bdev_raid.c:1182-1185).

superblock=true [V]:
- sb at LBA 0 of each member, data_offset = 1 MiB rounded up to the member's optimal_io_boundary
  (bdev_raid.h:13, bdev_raid.c:3517-3533). The local lvol view (boundary = lvstore cluster,
  vbdev_lvol.c:1197) and the remote bdev_nvme view (boundary = NOIOB of the remote ns,
  bdev_nvme.c:4761, capped at MDTS by the target, ctrlr_bdev.c:215) of the SAME slice can round
  differently; the creator's values are stored in the sb and reused.
- every assembly rewrites the sb on all members and bumps seq_number, also when the sb was loaded
  from disk: bdev_raid.c:1998 `raid_bdev_write_superblock(raid_bdev, raid_bdev_configure_write_sb_cb, NULL);`
  bdev_raid_sb.c:432 `sb->seq_number++;` and 372 `spdk_bdev_write_blocks_with_md(base_info->desc, base_info->app_thread_ch,`
- three processes: each one reads seq N, writes N+1 (or sees mixed N/N+1 while another writes).
  examine: bdev_raid.c:3858-3871 newer seq found -> if not configuring `rc = -EBUSY`, else
  `raid_bdev_delete(raid_bdev, false, NULL, NULL);` and recreate from the newer sb. There is no
  notion of several assemblers; each process believes it owns the sb.
- with sb + auto examine, any process that attaches the members assembles the raid by itself
  (examine -> raid_bdev_examine_sb -> raid_bdev_create_from_sb 3907), also a standby that should not.
- resize writes the sb too (2477-2490).
=> superblock=false fits the plan. The control plane already knows the ordered list.
   But it needs the fix for the LBA 0 probe (section 0.3).

## Q2. Member constraints [V]
- same blocklen: bdev_raid.c:3573-3578 `if (raid_bdev->bdev.blocklen != bdev->blocklen) {` ... `rc = -EINVAL;`
- same md_len, md_interleave, dif_type, dif_check_flags, dif_is_head_of_md, dif_pi_format: 3580-3590
- DIF members only if module->dif_supported (raid0 yes raid0.c:441, concat no): 3552-3557
- size: raid0.c:371-388 min over members, rounded down to a strip multiple, times N:
  `base_bdev_data_size = (min_blockcnt >> raid_bdev->strip_size_shift) << raid_bdev->strip_size_shift;`
  `raid_bdev->bdev.blockcnt = base_bdev_data_size * raid_bdev->num_base_bdevs;`
- strip: power of two KB (bdev_raid.c:1544), >= block size (1956-1958);
  `raid_bdev->strip_size = (raid_bdev->strip_size_kb * 1024) / data_block_size;` is 32 bit math
  (strip_size_kb is uint32_t, bdev_raid.h:170) -> strips of 4 GiB and more overflow [I].
- num_base_bdevs is uint8_t (bdev_raid.h:179), fixed at create (bdev_raid.c:1598-1600).
- raid sets no required_alignment / max_rw_size / max_unmap / phys_blocklen (grep in module/bdev/raid);
  base limits are enforced when the child IO enters the base bdev.
- raid bdev always reports no write cache: bdev_raid.c:1634 `raid_bdev_gen->write_cache = 0;`
- each member is claimed exclusively (section 0.1).

## Q3. IO mapping and splitting [V]
- raid0 does not split READ/WRITE. It asks the bdev layer to: raid0.c:390-392
  `if (raid_bdev->num_base_bdevs > 1) {` `raid_bdev->bdev.optimal_io_boundary = raid_bdev->strip_size;` `raid_bdev->bdev.split_on_optimal_io_boundary = true;`
  and fails an IO that still crosses: raid0.c:95-99 `if (start_strip != end_strip && raid_bdev->num_base_bdevs > 1) {` `assert(false);` `SPDK_ERRLOG("I/O spans strip boundary!\n");`
- bdev layer: bdev.c:3109-3125 (bdev_rw_should_split: `if (start_stripe != end_stripe) { return true; }`),
  bdev.c:4086-4092 (f.split decided in bdev_io_init; children are never split again),
  bdev.c:3879-3881 `if (bdev_io->internal.f.split) {` `bdev_io_split(bdev_io);`,
  bdev.c:3347-3497 (_bdev_rw_split, child iovs live in the parent's child_iov[32],
  include/spdk/bdev_module.h:856 `#define SPDK_BDEV_IO_NUM_CHILD_IOV 32`), children are submitted to
  the same desc/channel of the raid bdev (bdev.c:3275-3285) and several are in flight at once.
- so every child is inside one strip -> exactly one member. One extra spdk_bdev_io per child.
- bdev_module.h:471-477: "the bdev layer will split READ and WRITE I/O that span the
  optimal_io_boundary ... cannot be used to force splitting of UNMAP, WRITE_ZEROES or FLUSH I/O."
- size limits: raid sets none. Child <= strip. Parent is bounded above by the NVMe-oF transport
  max_io_size/MDTS. The target reports the strip to the host as NOIOB
  (ctrlr_bdev.c:215 `nsdata->noiob = spdk_min(spdk_bdev_get_optimal_io_boundary(bdev), max_num_blocks);`),
  so a Linux host normally does not cross strips itself [M for the Linux side]; a host is not
  obliged to honour it.
- below raid0 there are two more split layers: the member bdev (lvol splits on the cluster,
  vbdev_lvol.c:1196-1197) and the NVMe driver (MDTS / stripe, nvme_ns_cmd.c:143-179, comment
  bdev_nvme.c:4737-4741 "NVMe driver will split one request into multiple requests based on MDTS
  and stripe boundary").

## Q4. Flush, unmap, write zeroes [V]
- io types: bdev_raid.c:1056-1068: READ, WRITE true; FLUSH, RESET, UNMAP only if every member
  supports it (1028-1036); everything else false (WRITE_ZEROES, COMPARE, ZCOPY, NVME_IO, ABORT, COPY).
- FLUSH/UNMAP: raid0 itself fans out, one child per involved member, each child one contiguous
  range on that member (raid0.c:296-360, _raid0_split_io_range 212-260). Completion:
  raid0.c:277-279 `raid_bdev_io_complete_part(raid_io, 1, success ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_FAILED);`
  bdev_raid.c:708-714: any failed child makes the parent FAILED, after ALL children finished. The
  other members' unmaps/flushes are applied (partial effect). No retry, no member is failed.
- the target flushes the whole device (ctrlr_bdev.c:715 `spdk_bdev_flush_blocks(desc, ch, 0, spdk_bdev_get_num_blocks(bdev),`)
  and answers success without doing anything when the bdev has no FLUSH
  (ctrlr_bdev.c:709-713). lvol has no FLUSH (vbdev_lvol.c:847-859) -> a raid0 with a local lvol
  member has no FLUSH -> host Flush is a no-op. With bdev_nvme members: bdev_nvme completes FLUSH
  locally unless `bdev->write_cache && g_opts.enable_flush` (bdev_nvme.c:3442; default false, 299).
- FUA is not forwarded: bdev_nvme takes only the directive type out of cdw12
  (bdev_nvme.c:8619 `bio->ext_opts.io_flags = flags | SPDK_NVME_IO_FLAGS_DIRECTIVE(cdw12.write.dtype);`),
  grep FORCE_UNIT_ACCESS in module/bdev/nvme, lib/bdev, lib/nvmf: nothing.
- WRITE_ZEROES: not native in raid -> bdev layer emulates with WRITEs of the 1 MiB zero buffer
  (bdev.c:6929-6937, 10126-10144; ZERO_BUFFER_SIZE 0x100000 in lib/bdev/bdev_internal.h:11),
  split into pieces of min(strip, zero buffer) (bdev.c:8582-8591), at most 8 in flight (bdev.c:61).
  The emulated WRITE has no ext opts (bdev.c:10140) and its error is flattened
  (bdev.c:10165 `parent_io->internal.status = success ? SPDK_BDEV_IO_STATUS_SUCCESS : SPDK_BDEV_IO_STATUS_FAILED;`).
  So a host Write Zeroes becomes real zero writes over the wire to the slice owner.
- UNMAP from the target: one spdk_bdev_unmap_blocks per DSM range (ctrlr_bdev.c:852), no ext opts.

## Q5. Failure handling [V]
- member IO error: raid0 just fails the parent with the generic status and stays online.
  raid0.c:49-50 `} else {` `raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);`
  raid_bdev_fail_base_bdev is only called from raid1.c (61, 91, 122, 185). The child's NVMe status
  is dropped; the target then reports Internal Device Error:
  bdev.c:8354-8356 `} else {` `*sct = SPDK_NVME_SCT_GENERIC;` `*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;`
  (ctrlr_bdev.c:95-100 copies sct/sc/cdw0 only). Not a path status -> Linux retries on the same
  path and then errors [M for Linux; the ticket spec section 18 says the same].
- bdev_nvme with bdev_retry_count=0 (required by the ticket spec) never queues: bdev_nvme.c:1716-1718
  and 1756 -> immediate failure of every IO for that member.
- member hot-removed: bdev_raid.c:2512-2513 (REMOVE event -> raid_bdev_remove_base_bdev);
  raid0 has no constraint so min_operational = num_base_bdevs (1570-1577) ->
  2334-2337 `} else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {`
  `/* This raid bdev does not tolerate removing a base bdev. */` ... `raid_bdev_deconfigure(raid_bdev, cb_fn, cb_ctx);`
  -> 2028-2031 state OFFLINE and `spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);`
- NVMe-oF namespace on top: lib/nvmf/subsystem.c:2375-2376 REMOVE -> nvmf_ns_hot_remove ->
  2330 pause -> 2313 `rc = spdk_nvmf_subsystem_remove_ns(subsystem, nsid);` The namespace is gone
  from that target. Nothing re-adds it.
- afterwards the raid object stays in the list as OFFLINE and keeps the claims on the other
  members (bdev_raid.c:495-503 only the removed member is released; 466-474 freed only when no
  member is left). SPDK's own test expects this: test/bdev/bdev_raid.sh:327-332
  `if ! has_redundancy $raid_level; then` `expected_state="offline"`.
- coming back: not automatic. raid_bdev_examine_no_sb only looks at CONFIGURING raids
  (bdev_raid.c:3729 `if (raid_bdev->state != SPDK_BDEV_RAID_STATE_CONFIGURING || raid_bdev->sb != NULL) {` `continue;`).
  bdev_raid_add_base_bdev on an OFFLINE raid0 runs into
  3344-3345 `assert(raid_bdev->process == NULL);` `assert(raid_bdev->state == SPDK_BDEV_RAID_STATE_ONLINE);` [I]
  -> delete (bdev_raid_delete) and create again, then nvmf_subsystem_add_ns again with the same
  nsid/uuid/nguid.
- when does bdev_nvme delete the bdev: only with reconnect_delay_sec != 0 and a positive
  ctrlr_loss_timeout_sec that expired: bdev_nvme.c:2232-2234 (0 and -1 never time out),
  2306-2325 (OP_DESTRUCT), 2447-2448. With -1 the bdev stays for ever.
- moving a slice without touching raid0: bdev_nvme keeps ONE bdev per (controller name, nsid) with
  several paths; the bdev is unregistered only when the last path goes
  (bdev_nvme.c:5266-5268 `nbdev->ref--;` `if (nbdev->ref == 0) {` `spdk_bdev_unregister(&nbdev->disk, NULL, NULL);`).
  A second path is accepted if NGUID/EUI64/UUID/CSI are equal (4911-4926) and the ns is shared
  (5168). So: new owner exports the same nsid + identity, relays attach it as another path under
  the same controller name, then drop the old path. raid0 never sees a remove.
  The local member is different: if the member is the local lvol, unloading the lvstore
  unregisters the lvol -> raid0 offline -> namespace removed. (With the loopback design this
  problem disappears as well.)

## Q6. Namespace identity [V]
- lib/nvmf/subsystem.c:2644-2652: `if (spdk_uuid_is_null(&opts.uuid)) {` `opts.uuid = *spdk_bdev_get_uuid(ns->bdev);`
  and `memcpy(opts.nguid, spdk_bdev_get_uuid(ns->bdev), sizeof(opts.nguid));` when nguid is zero.
  EUI64 only from the options (default zero = not reported).
- reported from ns->opts: ctrlr_bdev.c:221, 224 (identify ns), ctrlr.c:3871-3873 (id descriptors).
- RPC nvmf_subsystem_add_ns takes nsid, nguid, eui64, uuid, anagrpid: nvmf_rpc.c:1220-1248.
- raid bdev uuid is a create parameter (bdev_raid_rpc.c:131-133, bdev_raid.c:1635).
- cntlid ranges per target: nvmf_rpc.c:307-308, 374 (min_cntlid / max_cntlid).
- nsze = raid0 blockcnt (ctrlr_bdev.c:131-135) -> equal on all CNs only if all see the same
  member sizes; during a volume resize the three CNs change at different moments.
=> three independent targets can export the identical identity; every value has to be passed
   explicitly by the control plane. Nothing in SPDK coordinates it.

## Q7. Per-IO side data

What exists [V]:
- struct spdk_bdev_ext_io_opts (include/spdk/bdev.h:284-312): size, memory_domain,
  memory_domain_ctx, metadata, accel_sequence, dif_check_flags_exclude_mask, nvme_cdw12,
  nvme_cdw13. Packed, `SPDK_STATIC_ASSERT(sizeof(struct spdk_bdev_ext_io_opts) == 52, "Incorrect size");`
- the target fills (WRITE and READ only): ctrlr_bdev.c:485-490 size, memory_domain,
  memory_domain_ctx, accel_sequence; 309-323 nvme_cdw12.raw, nvme_cdw13.raw,
  dif_check_flags_exclude_mask. CDW2/CDW3/CDW14/CDW15 of the host command are not copied.
  Write Zeroes, DSM, Flush use calls without opts (ctrlr_bdev.c:683, 852, 715).
- bdev layer unpacks opts into bdev_io->u.bdev fields (bdev.c:6400-6439, 6323-6329;
  bdev_module.h:889-896).
- bdev split keeps for WRITE children: memory domain, md, dif_check_flags, has_metadata, cdw12,
  cdw13 (bdev.c:3275-3285). READ children get no cdw12/13 (3263-3271).
- raid0 forwards only four fields: raid0.c:121-124
  `io_opts.size = sizeof(io_opts);` `io_opts.memory_domain = raid_io->memory_domain;`
  `io_opts.memory_domain_ctx = raid_io->memory_domain_ctx;` `io_opts.metadata = raid_io->md_buf;`
  concat the same (concat.c:105-108). struct raid_bdev_io has no place for more (bdev_raid.h:94-131).
  So raid0 drops cdw12/cdw13 today. passthru and part do the same
  (vbdev_passthru.c:220-228, lib/bdev/part.c:280-287).
- bdev_nvme: bdev_nvme.c:3385-3396 passes cdw12/cdw13; 8616-8627: io_flags gets only the directive
  type, cdw13 raw, apptag 0, then spdk_nvme_ns_cmd_write_iov.
- lib/nvme: struct spdk_nvme_ns_cmd_ext_io_opts (include/spdk/nvme.h:688-713, 56 bytes, static
  assert) has io_flags, metadata, apptag_mask, apptag, cdw13, accel_sequence. The command is built
  in nvme_ns_cmd.c:207-240: cdw10/11 lba, cdw12, cdw13, cdw14 only for PI type 1/2, cdw15. CDW2 and
  CDW3 are never set.

What must be added to carry a ticket from the target to the wire (file by file):
1. include/spdk/bdev.h: new field(s) in spdk_bdev_ext_io_opts (static assert 52 -> new size).
   With several owners a host command needs one ticket per owner. Either carry a pointer to a
   small per-request array (it can live in struct spdk_nvmf_request, which outlives the bdev_io)
   plus let the consumer pick its element, or let raid0 pick. A pointer costs 8 bytes.
2. include/spdk/bdev_module.h: matching field in struct spdk_bdev_io_block_params (u.bdev);
   there is reserved room (reserved2[32], reserved3[40], reserved4[64], lines 1159-1177).
3. lib/bdev/bdev.c: spdk_bdev_writev_blocks_ext (6386) -> bdev_writev_blocks_with_md (6277) ->
   bdev_io; bdev_io_split_submit (3273-3286) so that split children inherit it; the write-zero
   emulation bdev_write_zero_buffer (10140); new entry points with opts for unmap and write
   zeroes (spdk_bdev_unmap_blocks / spdk_bdev_write_zeroes_blocks have none) and their split
   paths (3287-3300).
4. module/bdev/raid/raid0.c (and concat.c): copy the field into io_opts in
   raid0_submit_rw_request; carry it in the null-payload path (raid_bdev_unmap_blocks in
   bdev_raid.h:419-426 has no opts); optionally native WRITE_ZEROES. If raid0 selects the
   per-owner ticket it must know member index -> owner.
5. module/bdev/nvme/bdev_nvme.c: bdev_nvme_writev (8603), bdev_nvme_unmap (8758),
   bdev_nvme_write_zeroes (8805): put the ticket into the command.
6. lib/nvme/nvme_ns_cmd.c + include/spdk/nvme.h: extend spdk_nvme_ns_cmd_ext_io_opts and
   _nvme_ns_cmd_setup_request / _nvme_add_child_request to set cdw2, cdw3, cdw14;
   spdk_nvme_ns_cmd_write_zeroes and spdk_nvme_ns_cmd_dataset_management have no opts at all.
   Alternative without touching lib/nvme: build the raw command in bdev_nvme and send it with the
   raw IO call (as bdev_nvme_iov_passthru_md does); raw commands are not split by the driver.
7. lib/nvmf/ctrlr_bdev.c: nvmf_bdev_ctrlr_write_cmd / write_zeroes_cmd / unmap fill the field;
   on the owner's export subsystem read cdw2/cdw3/cdw14 for relay host NQNs.
   lib/nvmf/ctrlr.c: slot tables etc. (spdk_nvmf_request_exec 5749, _nvmf_request_complete 5449,
   nvmf_ctrlr_process_io_cmd 5205 exist in this tree).
8. any filter vbdev in the path (admission module, passthru-like) must forward the field too.
CDW2/CDW3/CDW14 are PI fields of the NVM write command; they are free only while the slices have
no protection information (the spec says so itself).

The other direction [V]:
- spdk_bdev_io_get_nvme_status returns sct, sc and one 32 bit cdw0: bdev.c:8325-8360,
  `*cdw0 = bdev_io->internal.error.nvme.cdw0;`. The storage is
  bdev_module.h:1055-1062 `uint32_t cdw0;` `uint8_t sct;` `uint8_t sc;` - no cdw1.
- bdev_nvme does hand cdw0 up, also on success: bdev_nvme.c:1079-1080
  `spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);`
- raid keeps nothing of a child completion but success/failure (raid0.c:28-54, bdev_raid.c:605-682);
  the parent's cdw0 stays 0 (bdev.c:4081). The bdev split copies the child's status and error
  only on failure (bdev.c:3615-3617).
- the wire can carry DW1: lib/nvmf/tcp.c:2926-2929 uses the C2H success shortcut only when
  `tcp_req->rsp.cdw0 == 0 && tcp_req->rsp.cdw1 == 0`.
- A single value cannot be merged anyway: the children of one host write go to different owners
  with different counters.
- Proposal that avoids raid0 completely [I]: on the owner, the target writes its process-wide
  counter into DW0/DW1 of completions for relay hosts (lib/nvmf/ctrlr.c completion path); on the
  relay, bdev_nvme reads cpl->cdw0/cdw1 in its completion callback (it has the full
  struct spdk_nvme_cpl there: bdev_nvme.c:8177-8189, 1697-1737) and stores it in a per-owner
  atomic "last_seen"; the relay's target reads the per-owner values when it completes the host
  command. The spec only requires that last_seen comes from the owner and is sampled before the
  completion is sent (spec 10.1), not that it comes from the same command.
- What does have to go up through raid0 is the STATUS: TICKET_REJECTED and path loss must reach
  the relay's target to be mapped (spec section 11 and 17). Today raid0 turns everything into
  Internal Device Error. Fix: in raid0_bdev_io_completion use spdk_bdev_io_set_base_io_status
  (bdev.c:8415-8444; vbdev_delay.c:197 and vbdev_passthru.c:163 show the pattern). Small.
- The spec's sync command cannot be sent "through" raid0 (no NVME_IO/NVME_ADMIN in raid) and not
  with the bdev admin passthrough on a member either: it needs a writable descriptor
  (bdev.c:7438-7440 `if (!desc->write) {` `return -EBADF;`) and the member is claimed by raid.
  It has to be issued from inside bdev_nvme (bdev_nvme_get_ctrlr, module/bdev/nvme/bdev_nvme.h:351)
  or via the bdev_nvme_send_cmd RPC.

## Q8. A filter vbdev for admission [V for the passthru facts, I for the design]
passthru shows the shape:
- one io_device per vbdev, per-thread channel that holds the base channel
  (vbdev_passthru.c:72-74, 440-448, 697-699).
- per-IO context in bdev_io->driver_ctx via get_ctx_size (79-87, 529-533).
- every IO costs one more spdk_bdev_io on the base channel and one extra call each way; no copy,
  no thread hop (293-296). -ENOMEM is handled with spdk_bdev_queue_io_wait (200-217).
- completion copies the base status including NVMe status (163 `spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);`).
- exclusive claim of the base (705), opened for write (642).
- hot remove of the base unregisters the vbdev (576-585); the vbdev is recreated when the base
  shows up again (examine_config 796-802, names kept in g_bdev_names).
- it rebuilds ext opts from four fields (220-228): cdw12/cdw13/accel_sequence are dropped.
- RESIZE of the base is not handled (596-598 "Unsupported bdev event").
What an admission filter needs beyond that: shared per-slice state used from several threads
(spinlock, or one owner thread = two thread hops per write), parking of accepted writes and
resuming them on their own thread (spdk_bdev_io_get_thread, bdev.c:8455-8459), abort/reset of
parked IO, resize, forwarding of the ticket field, and TWO front bdevs (or shared claims) because
raid0 and the target each want an exclusive claim (section 0.1). The process-wide counter/epoch
is module-global. Placing admission below raid0/the export and above the lvol is the natural spot:
both paths converge there and the LBAs are slice LBAs.

## Q9. Growth [V]
- no add-member/reshape in the raid module (grep grow|reshape: nothing). num_base_bdevs and the
  base_bdev_info array are fixed at create (bdev_raid.c:1598-1600);
  raid_bdev_add_base_bdev only fills an empty slot (3646-3659 "no empty slot found").
  Adding a member to raid0 would change `start_strip % num_base_bdevs` for all data.
- raid0 grows when ALL members grow: raid0.c:402-435 (raid0_resize, min over members,
  spdk_bdev_notify_blockcnt_change), driven by the member's RESIZE event (bdev_raid.c:2519-2520,
  2465-2472). Old data keeps its place. The target forwards the resize (subsystem.c:2378-2379).
- raid1 has resize too (raid1.c:587, 630). concat has none (concat.c:319-327) and computes its
  ranges once at start (270-307) -> concat cannot grow online in any way today.
- concat for "append a raid1 group to a slice": the mapping is append-friendly (existing ranges
  do not move), but it needs a new online add-member operation (grow base_bdev_info, block_range,
  every channel's base_channel array under quiesce, notify blockcnt). Or delete + recreate with
  N+1 members, which unregisters the bdev under the lvstore. Each member is cut down to a strip
  multiple (concat.c:286-289). concat has no DIF support.
- (the plan's author wrote concat.c: copyright line concat.c:3.)

## Q10. Threading [V]
- the target submits on the poll group thread of the host qpair with that group's channel
  (lib/nvmf/ctrlr.c:5253, 5262 `ch = ns_info->channel;`).
- raid channel per thread with one base channel per member, created on that thread
  (bdev_raid.c:258-293). Child IO: same thread (raid0.c:119, 145-148). Completion: same thread.
  No cross-thread hop, no lock, no shared mutable state in the raid0 IO path.
- app thread only for management (asserts at bdev_raid.c:382, 433, 2195, 3438) and destruct (521).
- scaling: linear with reactors; cost per IO is one more spdk_bdev_io (two with a split) and a few
  integer operations. Each thread gets its own qpair (TCP connection) to each remote controller
  -> export the slice lvols of one owner as namespaces of ONE subsystem per relay, otherwise
  connections multiply with volumes x threads [I].

---------------------------------------------------------------------------------------------------
## Other observations
- raid0 is active-active safe by construction: no parity, no shared metadata, every volume block
  maps to one block of one slice, and each slice has one owner. No cache in raid0/bdev_nvme/target.
- a write that crosses strips is not atomic across owners: one child may be accepted and written
  while another is refused. Per-block safety of the ticket rule is not hurt by that [I].
- the ticket spec was checked against SPDK 5e718ba (v27.01-pre); this tree is 26.09.0. The hook
  names it uses exist here (ctrlr.c:5205, 5449, 5749; ctrlr_bdev.c:482, 647, 884, 965;
  nvmf_cmd.h:162; bdev_nvme.c:299 enable_flush).
- the ticket spec has one disk node D below B. In the plan "D" is lvol on raid1 on three DNs.
  The "unknown result until the B-D association is re-established" rule has to be redefined for
  that stack (not my area).

---------------------------------------------------------------------------------------------------
## Added after the first pass

### Reset fan-out [V]
- raid forwards a RESET to every member: bdev_raid.c:791-800
  `for (i = raid_io->base_bdev_io_submitted; i < raid_bdev->num_base_bdevs; i++) {` ...
  `ret = spdk_bdev_reset(base_info->desc, base_ch, raid_base_bdev_reset_complete, raid_io);`
- raid reports RESET supported when all members do (bdev_raid.c:1061-1064).
- a RESET on an nvme bdev resets (reconnects) the controller of every io path
  (bdev_nvme.c:3100-3116, 3140-3151). That controller is shared by all volumes that use it.
- the target resets every namespace bdev of a subsystem when a host disables or shuts down its
  controller and the IO queues are not gone after 10 s:
  lib/nvmf/nvmf_internal.h:54 `#define NVMF_CC_RESET_SHN_TIMEOUT_IN_MS	10000`
  lib/nvmf/ctrlr.c:1375-1376 (timer armed on CC.EN 1->0), 1402-1403 (on CC.SHN),
  lib/nvmf/ctrlr.c:1301-1302 `SPDK_NOTICELOG("Ctrlr %p resetting NSID %u\n", ctrlr, ns->opts.nsid);`
  `spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);`
  (NSSR does the same but is off unless subsystem opts.enable_nssr, ctrlr.c:688-690, 1486.)
- IO stuck longer than 10 s is plausible in the plan (stalled relay->owner link, writes parked by
  admission, raid1 leg stall). One tenant's host can then cause a reconnect of the shared
  relay->owner controllers. Fix: the front module must answer RESET itself (small patch in raid or
  the own stripe/filter module).
- lvol's RESET is a stub that fails: vbdev_lvol.c:959-964
  `lvol_reset(struct spdk_bdev_io *bdev_io)` `{` `spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);`
  So the ticket spec's "reset the B-D association with spdk_bdev_reset()" cannot be done on a slice
  lvol; it has to address the raid1 legs (other areas).

### Raw passthru as the carrier for the C->B hop [V]
- include/spdk/bdev.h public call spdk_bdev_nvme_iov_passthru_md -> bdev_nvme.c:8981-9015:
  rejects more than MDTS (8996-8998), fills nsid (9010 `cmd->nsid = spdk_nvme_ns_get_id(ns);`),
  sends the caller's command unchanged
  (lib/nvme/nvme_ctrlr_cmd.c:120 `memcpy(&req->cmd, cmd, sizeof(req->cmd));`).
- so a module that sits directly on bdev_nvme members (an own stripe module, or a patched raid0)
  can put the ticket into cdw2/cdw3/cdw14 of WRITE, WRITE ZEROES and DSM without any change in
  bdev_nvme or lib/nvme. Child size is already bounded by the strip and by the host-facing MDTS.
  Stock raid0 cannot do it (it uses spdk_bdev_writev_blocks_ext).

### bdev_nvme multipath conditions for a slice move [V]
- bdev_nvme.c:5914-5916 "hostnqn and subnqn were already verified before attaching a controller.
  Hence check only the multipath capability and cntlid here."
- 5937-5939 `if (cdata->cntlid == tmp_cdata->cntlid) {` `NVME_CTRLR_ERRLOG(tmp, "cntlid %u are duplicated.\n", tmp_cdata->cntlid);`
  -> old and new owner need the same export NQN and disjoint cntlid ranges, same nsid and
  NGUID/UUID (default = the lvol's uuid, which travels with the lvstore).
- one io qpair per controller per thread: bdev_nvme.c:3746, 2099.

### Target completion [V]
- lib/nvmf/ctrlr.c:5484-5492: for errors without DNR and with ACRE on `rsp->status.crd = 1;`
  nvmf_bdev_ctrlr_complete_cmd copies only cdw0/sct/sc (ctrlr_bdev.c:95-100); DNR stays 0.

### Transports [V]
- registered target transports: tcp, fc, rdma, vfio_user (lib/nvmf/tcp.c:3918, fc.c:4004,
  rdma.c:5165, vfio_user.c:5254). No in-process loop transport. A loopback through TCP inside one
  process was NOT tested here.

### Resize [V]
- shrink of an open bdev is refused: lib/bdev/bdev.c:5801-5803
  (`if (!TAILQ_EMPTY(&bdev->internal.open_descs) && bdev->blockcnt > size) { ret = -EBUSY;`).
- lvol resize notifies (vbdev_lvol.c:1430), bdev_nvme ns resize notifies (bdev_nvme.c:5320),
  raid0 notifies (raid0.c:424), target forwards (subsystem.c:2378-2379).

### Design consequence that follows from the above [I]
If every CN reaches every slice (its own too) through bdev_nvme, then
- no double-claim problem (the slice lvol is only an NVMe-oF namespace),
- the per-volume raid0 never changes when a slice moves (only bdev_nvme paths change),
- every write takes the C->B hop, so admission lives in one place (the export side) and the ticket
  spec applies as written (its direct A->B path is not needed),
- the price is a TCP loopback hop for the local third of the IO.
If instead the local slice is used directly, a slice move forces delete + create of the raid0 of
EVERY volume on the new owner (stock raid has no member replace), with namespace remove/add for
each volume on that path.

---------------------------------------------------------------------------------------------------
## Corrections and additions (second pass)

### Write zeroes IS advertised on a raid0 namespace [V]
- lib/bdev/bdev.c:4137-4139: the public spdk_bdev_io_type_supported() answers true for WRITE_ZEROES
  when WRITE is supported ("The bdev layer will emulate write zeroes as long as write is supported.")
- lib/nvmf/ctrlr.c:3494-3495 `cdata->oncs.nvmwzsv = ctrlr->cdata.oncs.nvmwzsv &&` `nvmf_ctrlr_write_zeroes_supported(ctrlr);`
  -> advertised, executed through the emulation described under Q4.
- the other emulations in bdev.c also create writes of their own without ext options:
  compare-and-write (bdev.c:6685-6690 `rc = spdk_bdev_writev_blocks(bdev_io->internal.desc,`),
  copy (bdev.c:11445 ff).
- these commands can be masked per transport: nvmf_create_transport masked_oncs / masked_fuses
  (lib/nvmf/nvmf_rpc.c:1939, 2095-2096 `opts.oncs.raw = req->masked_oncs;` `opts.fuses.raw = req->masked_fuses;`;
  defaults all on, lib/nvmf/transport.c:862-863). The mask is per transport, so it also applies to
  the inter-node export subsystems of the same target unless a second target is used.
- raid's own member check uses the same public call only for FLUSH/RESET/UNMAP
  (bdev_raid.c:1021-1036), so "lvol has no FLUSH" -> raid0 has no FLUSH stays true.

### Auto examine, concrete flows [V, not run]
- raid: bdev.c:9483 -> bdev.c:758-771 (all modules' examine_disk for an unclaimed bdev) ->
  bdev_raid.c:4112 (read sb of the new bdev) -> 4076 raid_bdev_examine_sb -> needs the bdev's own
  UUID in the sb (3887-3896) -> 3907 raid_bdev_create_from_sb -> 3690 `_raid_bdev_create(sb->name, ...`
  (name, level, member count from the on-disk data) -> 3962 raid_bdev_configure_base_bdev(.., true, ..)
  -> 3475 open for write + 3494 claim -> with a 1-member sb the raid is configured at once
  (3365-3366) and a bdev with the tenant's name is registered; the sb is rewritten (1998).
  The volume bdev's UUID is by default what the host sees as namespace UUID/NGUID
  (subsystem.c:2644-2651). A tenant's SPDK raid over dnv volumes carries exactly those UUIDs in
  its superblocks (bdev_nvme takes the bdev uuid from the NGUID, bdev_nvme.c:4718).
- lvol: vbdev_lvol.c:1778-1799 -> 1743 spdk_bdev_create_bs_dev_ext -> 1774 spdk_lvs_load_ext for
  every new unclaimed bdev without metadata.
- gpt: only SPDK partition type GUIDs create part bdevs (vbdev_gpt.c:369-381).
- the race: examine starts at registration of the raid0 bdev; the control plane's add_ns comes
  later over RPC. Whoever opens for write first wins (bdev.c:8949-8952).
- RPCs: bdev_set_options bdev_auto_examine (lib/bdev/bdev_rpc.c:36), bdev_examine (bdev_rpc.c:108-123).

### Re-adding a member to an OFFLINE raid0 [I]
after the removal: num_base_bdevs_operational-- (bdev_raid.c:2336), discovered-- (415), slot name
freed and uuid nulled (436-440). raid_bdev_add_base_bdev finds the slot (3646-3653), configures it
(3673) and lands in raid_bdev_configure_base_bdev_cont with discovered == operational and
is_process_target == false -> 3341-3348: `assert(raid_bdev->state == SPDK_BDEV_RAID_STATE_ONLINE);`
then spdk_for_each_channel on an unregistered io_device and later raid_bdev_start_rebuild for a
level that has no process handler. Not a supported path; behaviour in a release build undefined.

### Volume size granularity [V]
lvol size = clusters x cluster size (vbdev_lvol.c:1190-1193), raid0 size = N x min member rounded
to the strip -> volume sizes come in steps of N x lcm(cluster, strip).
