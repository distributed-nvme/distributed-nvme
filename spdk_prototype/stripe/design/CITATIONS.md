<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Citations

Every SPDK reference of this folder, with a quote that is an exact substring of the cited line (or
of one line in the cited range). Paths are relative to the spdk_prototype folder, whose `spdk-26.09`
is SPDK v26.09 (`0bbb7fe4`), the clone that `scripts/bootstrap.sh` makes. `make check-citations`
runs `mirror/design/tools/check_citations.py` on this folder: it checks every row against the tree,
and that every inline reference in the other Markdown files of the folder has a row here. Re-run it
before relying on a reference, and after moving to another SPDK release.

| Reference | Quote | What it shows |
|---|---|---|
| `spdk-26.09/include/spdk/bdev.h:42` | "SPDK_BDEV_EVENT_REMOVE," | The remove event |
| `spdk-26.09/include/spdk/bdev.h:43` | "SPDK_BDEV_EVENT_RESIZE," | The resize event |
| `spdk-26.09/include/spdk/bdev.h:494-497` | "the descriptor will have to be manually closed to make the bdev unregister" | Events come on the opening thread; after REMOVE the opener closes |
| `spdk-26.09/include/spdk/bdev.h:502` | "int spdk_bdev_open_ext(const char *bdev_name, bool write, spdk_bdev_event_cb_t event_cb," | Opening a member (for writing) or a view's source (read-only) |
| `spdk-26.09/include/spdk/bdev.h:574-579` | "Must be called on the same thread that the spdk_bdev_open_ext()" | Close on the opening thread |
| `spdk-26.09/include/spdk/bdev.h:928` | "bool spdk_bdev_has_write_cache(const struct spdk_bdev *bdev);" | Whether a member reports a volatile write cache |
| `spdk-26.09/include/spdk/bdev.h:1375` | "int spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Read sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1576` | "int spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1889` | "int spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write Zeroes piece sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1963` | "int spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Unmap piece sent to a member |
| `spdk-26.09/include/spdk/bdev.h:2280-2284` | "This function must only be called immediately after one of the" | io_wait only right after -ENOMEM |
| `spdk-26.09/include/spdk/bdev.h:2297` | "int spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch," | Queueing a retry after -ENOMEM |
| `spdk-26.09/include/spdk/bdev_module.h:37` | "#define SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE 5" | Recommended reset drain time (seconds) |
| `spdk-26.09/include/spdk/bdev_module.h:114` | "void (*examine_config)(struct spdk_bdev *bdev);" | First examine callback (the stripe has none) |
| `spdk-26.09/include/spdk/bdev_module.h:122` | "void (*examine_disk)(struct spdk_bdev *bdev);" | Second examine callback (the stripe has none) |
| `spdk-26.09/include/spdk/bdev_module.h:189` | "SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE," | The claim type on members |
| `spdk-26.09/include/spdk/bdev_module.h:192-194` | "SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE," | The claim of a view on its source, and of a clone on its view: any number of readers, no writer |
| `spdk-26.09/include/spdk/bdev_module.h:240-241` | "The claim is released as the descriptor is" | Closing releases the claim |
| `spdk-26.09/include/spdk/bdev_module.h:254` | "int spdk_bdev_module_claim_bdev_desc(struct spdk_bdev_desc *desc," | Claiming a member or a source through its descriptor |
| `spdk-26.09/include/spdk/bdev_module.h:300-304` | "for the bdev is asynchronous, return 1 from this function, and" | Asynchronous destruct |
| `spdk-26.09/include/spdk/bdev_module.h:384-389` | "It may not be returned for RESET I/O." | NOMEM is not allowed for a reset |
| `spdk-26.09/include/spdk/bdev_module.h:441` | "int write_cache;" | The write cache flag |
| `spdk-26.09/include/spdk/bdev_module.h:450` | "uint32_t io_type_supported;" | The registered bitmap of supported types |
| `spdk-26.09/include/spdk/bdev_module.h:471-479` | "uint32_t split_on_optimal_io_boundary : 1;" | Split reads and writes at the boundary |
| `spdk-26.09/include/spdk/bdev_module.h:476-477` | "UNMAP, WRITE_ZEROES or FLUSH I/O." | The flag does not split Unmap or Write Zeroes |
| `spdk-26.09/include/spdk/bdev_module.h:531-534` | "uint32_t optimal_io_boundary;" | The boundary, in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:662-679` | "If all I/O completes prior to this time out, the reset will be skipped." | Reset drain behaviour |
| `spdk-26.09/include/spdk/bdev_module.h:704-705` | "must not read or write to these fields." | A bdev's internal fields are not for modules to read |
| `spdk-26.09/include/spdk/bdev_module.h:741` | "enum spdk_bdev_claim_type claim_type;" | The claim type is one of those internal fields |
| `spdk-26.09/include/spdk/bdev_module.h:856` | "#define SPDK_BDEV_IO_NUM_CHILD_IOV 32" | At most 32 child iovs per round of a split |
| `spdk-26.09/include/spdk/bdev_module.h:1354` | "void spdk_bdev_io_get_buf(struct spdk_bdev_io *bdev_io, spdk_bdev_io_get_buf_cb cb, uint64_t len);" | Getting a read buffer |
| `spdk-26.09/include/spdk/bdev_module.h:1459-1460` | "enum spdk_bdev_io_status spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a member's status without completing |
| `spdk-26.09/include/spdk/bdev_module.h:1468` | "void spdk_bdev_io_complete_base_io_status(struct spdk_bdev_io *bdev_io," | Completing with a member's status |
| `spdk-26.09/include/spdk/nvme_spec.h:1651` | "SPDK_NVME_SC_CAPACITY_EXCEEDED" | Capacity Exceeded 0x81 |
| `spdk-26.09/include/spdk/rpc.h:118-121` | "#define SPDK_RPC_REGISTER(method, func, state_mask)" | RPC registration |
| `spdk-26.09/include/spdk/thread.h:688` | "void spdk_io_device_register(void *io_device, spdk_io_channel_create_cb create_cb," | Each stripe and view is an io_device, with a channel context size of its own |
| `spdk-26.09/include/spdk/thread.h:695-702` | "The actual unregistration might be deferred until all active I/O channels are" | Unregistering waits for every channel |
| `spdk-26.09/lib/bdev/bdev.c:553-565` | "res = RB_FIND(bdev_name_tree, &g_bdev_mgr.bdev_names, &find);" | A lookup by name searches the name tree, which holds aliases too |
| `spdk-26.09/lib/bdev/bdev.c:715-729` | "return bdev_in_examine_allowlist(bdev);" | With auto-examine off, a new bdev is examined only if it is allow-listed |
| `spdk-26.09/lib/bdev/bdev.c:2590-2598` | "spdk_bdev_unregister(bdev, bdev_finish_unregister_bdevs_iter, bdev);" | At shutdown the layer unregisters every unclaimed bdev itself |
| `spdk-26.09/lib/bdev/bdev.c:2727-2732` | "entry->cb_fn(entry->cb_arg);" | `spdk_bdev_free_io` runs the thread's waiting io_wait entries at once |
| `spdk-26.09/lib/bdev/bdev.c:3108-3125` | "if (start_stripe != end_stripe) {" | A read or write crossing the boundary is split |
| `spdk-26.09/lib/bdev/bdev.c:3152-3178` | "if (bdev_io->u.bdev.num_blocks > bdev_io->bdev->max_write_zeroes) {" | Unmap and Write Zeroes are split only by size |
| `spdk-26.09/lib/bdev/bdev.c:3396-3397` | "child_iovcnt < SPDK_BDEV_IO_NUM_CHILD_IOV) {" | A round of a read or write split stops when the child iovs are used up |
| `spdk-26.09/lib/bdev/bdev.c:3398` | "to_next_boundary = _to_next_boundary(current_offset, io_boundary);" | Each child of a split read or write ends at the next boundary |
| `spdk-26.09/lib/bdev/bdev.c:3615-3617` | "parent_io->internal.error = bdev_io->internal.error;" | A split copies each failed child's status and detail into the parent: the last failure wins |
| `spdk-26.09/lib/bdev/bdev.c:3618-3620` | "If any child I/O failed, stop further splitting process." | A split stops after a failure |
| `spdk-26.09/lib/bdev/bdev.c:3628` | "if (parent_io->internal.split.outstanding != 0) {" | The next round of a split starts only once every child of the round has ended |
| `spdk-26.09/lib/bdev/bdev.c:4133-4140` | "The bdev layer will emulate write zeroes as long as write is supported." | The public check reports emulated Write Zeroes |
| `spdk-26.09/lib/bdev/bdev.c:5119-5122` | "Bdev name %s already exists" | A name or alias in use fails with -EEXIST |
| `spdk-26.09/lib/bdev/bdev.c:5776` | "spdk_thread_send_msg(desc->thread, event_notify_fn, desc);" | Events go to the descriptor's thread |
| `spdk-26.09/lib/bdev/bdev.c:5801-5803` | "bdev->blockcnt > size) {" | A shrink is refused while descriptors are open |
| `spdk-26.09/lib/bdev/bdev.c:7079-7081` | "if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH))) {" | Flush refused when not advertised |
| `spdk-26.09/lib/bdev/bdev.c:7132-7137` | "Skipping reset for underlying device of bdev: %s - no outstanding I/O." | Reset skipped when the IO drained |
| `spdk-26.09/lib/bdev/bdev.c:7280-7298` | "bdev_start_reset(bdev_io);" | spdk_bdev_reset does not check the type |
| `spdk-26.09/lib/bdev/bdev.c:7864` | "struct spdk_bdev_mgmt_channel *mgmt_ch = channel->shared_resource->mgmt_ch;" | An io_wait entry waits on the thread's management channel |
| `spdk-26.09/lib/bdev/bdev.c:7885-7965` | "case SPDK_BDEV_IO_TYPE_UNMAP:" | iostat counts read, write, unmap, zcopy and copy; there is no Write Zeroes case |
| `spdk-26.09/lib/bdev/bdev.c:8009` | "assert(spdk_get_thread() == spdk_bdev_io_get_thread(bdev_io));" | Completion on the submitting thread |
| `spdk-26.09/lib/bdev/bdev.c:8159` | "bdev_io->internal.status = status;" | Completion stores only the status |
| `spdk-26.09/lib/bdev/bdev.c:8182` | "_bdev_io_handle_no_mem(bdev_io, BDEV_IO_RETRY_STATE_SUBMIT)" | NOMEM completions are retried by the layer |
| `spdk-26.09/lib/bdev/bdev.c:8416-8444` | "spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying NVMe, SCSI or AIO detail |
| `spdk-26.09/lib/bdev/bdev.c:8416-8453` | "spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a base IO's status |
| `spdk-26.09/lib/bdev/bdev.c:8523-8524` | "spdk_uuid_generate(&bdev->uuid);" | A missing UUID is generated |
| `spdk-26.09/lib/bdev/bdev.c:8528-8536` | "ret = spdk_bdev_alias_add(bdev, uuid);" | Registration adds the bdev's UUID as an alias |
| `spdk-26.09/lib/bdev/bdev.c:8539-8542` | "bdev->io_type_supported |= (1u << (uint32_t)io_type);" | Types fixed at registration |
| `spdk-26.09/lib/bdev/bdev.c:8564-8567` | "if (spdk_bdev_get_buf_align(bdev) > 1) {" | An alignment above 1 caps max_rw_size at the iobuf large buffer |
| `spdk-26.09/lib/bdev/bdev.c:8574-8575` | "bdev->phys_blocklen = spdk_bdev_get_data_block_size(bdev);" | A phys_blocklen of 0 becomes the block size |
| `spdk-26.09/lib/bdev/bdev.c:8700-8706` | "event_notify(desc, _remove_notify);" | Unregister sends REMOVE to every opener |
| `spdk-26.09/lib/bdev/bdev.c:8799` | "assert(spdk_thread_is_app_thread(NULL));" | Unregister only on the app thread |
| `spdk-26.09/lib/bdev/bdev.c:8943-8946` | "bdev->internal.status == SPDK_BDEV_STATUS_REMOVING) {" | No new open while a bdev is being unregistered |
| `spdk-26.09/lib/bdev/bdev.c:8949-8952` | "if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {" | A write open of a claimed bdev fails (-EPERM) |
| `spdk-26.09/lib/bdev/bdev.c:9419` | "assert(desc->thread == spdk_get_thread());" | Close is checked to be on the opening thread |
| `spdk-26.09/lib/bdev/bdev.c:9672-9678` | "Cannot obtain read-write-once claim while " | A read-write-once claim fails (-EPERM) while another writer is open |
| `spdk-26.09/lib/bdev/bdev.c:9704-9712` | "Cannot obtain read-only-many claim while " | A read-many-write-none claim is refused while a writer is open |
| `spdk-26.09/lib/bdev/bdev.c:10140-10143` | "rc = bdev_write_blocks_with_md(bdev_io->internal.desc," | Emulated Write Zeroes is a child WRITE |
| `spdk-26.09/lib/blob/blobstore.c:3271` | "bs_allocate_and_copy_cluster(blob, _ch, offset, op);" | A write or Write Zeroes to an unallocated cluster allocates it first |
| `spdk-26.09/lib/blob/blobstore.c:3284-3287` | "bs_io_units_per_cluster(blob) == length) {" | Unmap frees a cluster only when its piece is the whole cluster, of a thin blob with no parent |
| `spdk-26.09/lib/blob/blobstore.c:3378-3380` | "if (offset + length > bs_cluster_to_lba(blob->bs, blob->active.num_clusters)) {" | A blob request past the blob's end fails (-EINVAL) |
| `spdk-26.09/lib/blob/blobstore.c:3382-3388` | "if (length <= bs_num_io_units_to_cluster_boundary(blob, offset)) {" | A blob request is cut at cluster boundaries |
| `spdk-26.09/lib/blob/blobstore.c:7952-7958` | "is not an integer multiple of " | `spdk_bs_blob_set_external_parent` (an external parent set on an existing blob, not the clone path) also needs a device of whole clusters |
| `spdk-26.09/lib/lvol/lvol.c:1251-1256` | "is not an integer multiple of " | An esnap clone's size must be a whole number of clusters |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:95-101` | "response->status.sct = sct;" | Target copies the bdev's sct/sc; no DNR |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:212-215` | "nsdata->noiob = spdk_min(spdk_bdev_get_optimal_io_boundary(bdev), max_num_blocks);" | The namespace's optimal IO boundary comes from its bdev's |
| `spdk-26.09/lib/thread/thread.c:2709-2712` | "has a pending unregister" | No visit starts once an io_device unregister is pending |
| `spdk-26.09/module/bdev/aio/bdev_aio.c:1090-1092` | "fdisk->disk.required_alignment = spdk_u32log2(block_size);" | An AIO bdev declares its block size as buffer alignment (so an lvol store on it, and its lvols, cap reads and writes at 32 blocks) |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:35-36` | ".examine_config = vbdev_lvs_examine_config," | The lvol module's examine callbacks |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1338` | "rc = spdk_bdev_open_ext(esnap_name, false, ignore_bdev_event_cb, NULL, &desc);" | bdev_lvol_clone_bdev opens the external device read-only |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1346` | "rc = spdk_uuid_fmt_lower(bdev_uuid, sizeof(bdev_uuid), spdk_bdev_get_uuid(bdev));" | The clone's external snapshot ID is the device's UUID |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1366` | "rc = spdk_lvol_create_esnap_clone(bdev_uuid, sizeof(bdev_uuid), sz, lvs, clone_name," | The clone is created with that UUID and the device's size |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1651-1660` | "if (spdk_lvs_notify_hotplug(uuid_str, sizeof(uuid_str), vbdev_lvs_hotplug, bdev)) {" | A missing esnap device is found only through examine_config |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1912-1917` | "received unsupported event type %d" | Events on an esnap device, REMOVE included, are only logged |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1956-1957` | "rc = spdk_bdev_create_bs_dev(uuid_str, false, NULL, 0," | A clone's device is opened read-only by its UUID |
| `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1962` | "rc = spdk_bs_bdev_claim(bs_dev, &g_lvol_if);" | ... and claimed |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:403-406` | "return sizeof(struct nvme_bdev_io);" | bdev_nvme's per-IO context size |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:3207` | "Reset all nvme_ctrlrs of a bdev controller sequentially." | A reset of a bdev_nvme bdev resets its controllers, which the controller's other bdevs share |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163` | "spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);" | Passthru passes the base status |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:286-289` | "spdk_bdev_io_get_buf(bdev_io, pt_read_get_buf_cb," | Passthru gets a read buffer first |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:576-584` | "spdk_bdev_unregister(&pt_node->pt_bdev, NULL, NULL);" | Passthru unregisters itself when its base goes |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:799` | "ret = spdk_bdev_reset(base_info->desc, base_ch," | Raid passes a reset to every member |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:1054-1068` | "raid_bdev_io_type_supported(void *ctx, enum spdk_bdev_io_type io_type)" | Raid advertises no Write Zeroes |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:1497` | ".examine_disk = raid_bdev_examine," | Raid assembles at examine |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:2028-2031` | "spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);" | Raid goes offline and unregisters |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:2334-2337` | "This raid bdev does not tolerate removing a base bdev." | A raid level without redundancy (raid0, concat) is deconfigured when a member goes |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:3600` | "check for existing superblock when using a new bdev" | Raid reads a new member's superblock when it configures the member, at create too |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:4043` | "rc = raid_bdev_load_base_bdev_superblock(ctx->desc, ctx->ch, raid_bdev_examine_load_sb_done, ctx);" | Raid's examine reads a superblock from every bdev it is offered |
| `spdk-26.09/module/bdev/raid/bdev_raid_sb.c:312` | "rc = spdk_bdev_read(desc, ch, ctx->buf, 0, ctx->buf_size, raid_bdev_read_sb_cb, ctx);" | The superblock is read from byte 0 of the bdev |
| `spdk-26.09/module/bdev/raid/raid0.c:49-50` | "raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);" | raid0 completes a failed member read or write with a plain failure |
| `spdk-26.09/module/bdev/raid/raid0.c:177-260` | "_raid0_split_io_range(struct raid_bdev_io_range *io_range, uint8_t disk_idx," | raid0 computes one range per member for a request without payload |
| `spdk-26.09/module/bdev/raid/raid0.c:276-279` | "SPDK_BDEV_IO_STATUS_FAILED);" | ... and completes its failed pieces with a plain failure too |
| `spdk-26.09/module/bdev/raid/raid0.c:374` | "base_bdev_data_size = (min_blockcnt >> raid_bdev->strip_size_shift) << raid_bdev->strip_size_shift;" | raid0 cuts every member to the smallest member's whole strips |
| `spdk-26.09/module/bdev/raid/raid0.c:391-392` | "raid_bdev->bdev.split_on_optimal_io_boundary = true;" | raid0 relies on the layer's split at the strip |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:54-64` | "bserrno = -EIO;" | The store's device makes every failure -EIO |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:346-348` | "claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :" | A read-only bs_dev (an esnap device) is claimed read-many-write-none; a store's device read-many-write-one |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:452-455` | "bdev_blob_is_zeroes(struct spdk_bs_dev *dev, uint64_t lba, uint64_t lba_count)" | A bdev used as a blob's device (an esnap) never reads as zeros, so a Write Zeroes to an unallocated cluster of an esnap clone allocates |
| `spdk-26.09/test/common/lib/ut_multithread.c:50` | "allocate_threads(int num_threads)" | Simulated threads for unit tests |
