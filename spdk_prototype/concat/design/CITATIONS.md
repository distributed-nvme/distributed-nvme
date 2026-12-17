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
| `spdk-26.09/include/spdk/bdev.h:502` | "int spdk_bdev_open_ext(const char *bdev_name, bool write, spdk_bdev_event_cb_t event_cb," | Opening a member |
| `spdk-26.09/include/spdk/bdev.h:574-579` | "Must be called on the same thread that the spdk_bdev_open_ext()" | Close on the opening thread |
| `spdk-26.09/include/spdk/bdev.h:928` | "bool spdk_bdev_has_write_cache(const struct spdk_bdev *bdev);" | Whether a member reports a volatile write cache |
| `spdk-26.09/include/spdk/bdev.h:1181-1183` | "struct spdk_io_channel *spdk_bdev_get_io_channel(struct spdk_bdev_desc *desc);" | A member's channel; NULL on failure |
| `spdk-26.09/include/spdk/bdev.h:1375` | "int spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Read sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1576` | "int spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1889` | "int spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write Zeroes piece sent to a member |
| `spdk-26.09/include/spdk/bdev.h:1963` | "int spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Unmap piece sent to a member |
| `spdk-26.09/include/spdk/bdev.h:2280-2284` | "This function must only be called immediately after one of the" | io_wait only right after -ENOMEM |
| `spdk-26.09/include/spdk/bdev.h:2297` | "int spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch," | Queueing a retry after -ENOMEM |
| `spdk-26.09/include/spdk/bdev_module.h:37` | "#define SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE 5" | Recommended reset drain time (seconds) |
| `spdk-26.09/include/spdk/bdev_module.h:114` | "void (*examine_config)(struct spdk_bdev *bdev);" | First examine callback (the concat has none) |
| `spdk-26.09/include/spdk/bdev_module.h:122` | "void (*examine_disk)(struct spdk_bdev *bdev);" | Second examine callback (the concat has none) |
| `spdk-26.09/include/spdk/bdev_module.h:189` | "SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE," | The claim type on members |
| `spdk-26.09/include/spdk/bdev_module.h:240-241` | "The claim is released as the descriptor is" | Closing releases the claim |
| `spdk-26.09/include/spdk/bdev_module.h:254` | "int spdk_bdev_module_claim_bdev_desc(struct spdk_bdev_desc *desc," | Claiming a member through its descriptor |
| `spdk-26.09/include/spdk/bdev_module.h:300-304` | "for the bdev is asynchronous, return 1 from this function, and" | Asynchronous destruct |
| `spdk-26.09/include/spdk/bdev_module.h:384-389` | "It may not be returned for RESET I/O." | NOMEM is not allowed for a reset |
| `spdk-26.09/include/spdk/bdev_module.h:441` | "int write_cache;" | The write cache flag |
| `spdk-26.09/include/spdk/bdev_module.h:450` | "uint32_t io_type_supported;" | The registered bitmap of supported types |
| `spdk-26.09/include/spdk/bdev_module.h:471-479` | "uint32_t split_on_optimal_io_boundary : 1;" | Split reads and writes at the boundary |
| `spdk-26.09/include/spdk/bdev_module.h:476-477` | "UNMAP, WRITE_ZEROES or FLUSH I/O." | The flag does not split Unmap or Write Zeroes |
| `spdk-26.09/include/spdk/bdev_module.h:520-525` | "bdev layer will automatically double buffer any spdk_bdev_io that violates this" | A misaligned buffer is bounced by the layer |
| `spdk-26.09/include/spdk/bdev_module.h:531-534` | "uint32_t optimal_io_boundary;" | The boundary, in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:662-679` | "If all I/O completes prior to this time out, the reset will be skipped." | Reset drain behaviour |
| `spdk-26.09/include/spdk/bdev_module.h:704-705` | "must not read or write to these fields." | A bdev's internal fields are not for modules to read |
| `spdk-26.09/include/spdk/bdev_module.h:741` | "enum spdk_bdev_claim_type claim_type;" | The claim type is one of those internal fields |
| `spdk-26.09/include/spdk/bdev_module.h:1354` | "void spdk_bdev_io_get_buf(struct spdk_bdev_io *bdev_io, spdk_bdev_io_get_buf_cb cb, uint64_t len);" | Getting a read buffer |
| `spdk-26.09/include/spdk/bdev_module.h:1459-1460` | "enum spdk_bdev_io_status spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a member's status without completing |
| `spdk-26.09/include/spdk/bdev_module.h:1468` | "void spdk_bdev_io_complete_base_io_status(struct spdk_bdev_io *bdev_io," | Completing with a member's status |
| `spdk-26.09/include/spdk/bdev_module.h:1505-1515` | "int spdk_bdev_notify_blockcnt_change(struct spdk_bdev *bdev, uint64_t size);" | Announcing the new size |
| `spdk-26.09/include/spdk/rpc.h:118-121` | "#define SPDK_RPC_REGISTER(method, func, state_mask)" | RPC registration |
| `spdk-26.09/include/spdk/thread.h:688` | "void spdk_io_device_register(void *io_device, spdk_io_channel_create_cb create_cb," | The concat is an io_device with per-thread channels |
| `spdk-26.09/include/spdk/thread.h:695-702` | "The actual unregistration might be deferred until all active I/O channels are" | Unregistering waits for every channel |
| `spdk-26.09/include/spdk/thread.h:795-796` | "Called on the thread that spdk_for_each_channel was initially called" | A visit's end runs on the calling thread |
| `spdk-26.09/include/spdk/thread.h:798` | "void spdk_for_each_channel(void *io_device, spdk_channel_msg fn, void *ctx," | Visiting every channel |
| `spdk-26.09/lib/bdev/bdev.c:2014-2032` | "alignment = spdk_bdev_get_buf_align(bdev);" | The alignment bounce lives in spdk_bdev_io_get_buf, which the module calls |
| `spdk-26.09/lib/bdev/bdev.c:2590-2598` | "spdk_bdev_unregister(bdev, bdev_finish_unregister_bdevs_iter, bdev);" | At shutdown the layer unregisters every unclaimed bdev itself |
| `spdk-26.09/lib/bdev/bdev.c:2727-2732` | "entry->cb_fn(entry->cb_arg);" | `spdk_bdev_free_io` runs the thread's waiting io_wait entries at once |
| `spdk-26.09/lib/bdev/bdev.c:3079-3091` | "io_boundary = bdev->optimal_io_boundary;" | The split boundary for reads and writes |
| `spdk-26.09/lib/bdev/bdev.c:3108-3125` | "if (start_stripe != end_stripe) {" | A read or write crossing the boundary is split |
| `spdk-26.09/lib/bdev/bdev.c:3152-3178` | "if (bdev_io->u.bdev.num_blocks > bdev_io->bdev->max_write_zeroes) {" | Unmap and Write Zeroes are split only by size |
| `spdk-26.09/lib/bdev/bdev.c:3615-3617` | "parent_io->internal.error = bdev_io->internal.error;" | A split keeps the failed child's status and detail |
| `spdk-26.09/lib/bdev/bdev.c:3618-3620` | "If any child I/O failed, stop further splitting process." | A split stops after a failure |
| `spdk-26.09/lib/bdev/bdev.c:4133-4140` | "The bdev layer will emulate write zeroes as long as write is supported." | The public check reports emulated Write Zeroes |
| `spdk-26.09/lib/bdev/bdev.c:5776` | "spdk_thread_send_msg(desc->thread, event_notify_fn, desc);" | Events go to the descriptor's thread |
| `spdk-26.09/lib/bdev/bdev.c:5801-5803` | "bdev->blockcnt > size) {" | Only a shrink with open descriptors is refused |
| `spdk-26.09/lib/bdev/bdev.c:5806-5808` | "event_notify(desc, _resize_notify);" | The new size is announced to every opener |
| `spdk-26.09/lib/bdev/bdev.c:5854` | "if (offset_blocks + num_blocks > bdev->blockcnt) {" | IO is admitted by the current block count |
| `spdk-26.09/lib/bdev/bdev.c:6929-6940` | "bdev_write_zero_buffer(bdev_io);" | Write Zeroes emulated with writes when not native |
| `spdk-26.09/lib/bdev/bdev.c:7006-7049` | "spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Unmap is sent without a support check |
| `spdk-26.09/lib/bdev/bdev.c:7079-7081` | "if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH))) {" | Flush refused when not advertised |
| `spdk-26.09/lib/bdev/bdev.c:7120-7124` | "bdev_io_submit_reset(bdev_io);" | Reset sent on after the drain time |
| `spdk-26.09/lib/bdev/bdev.c:7132-7137` | "Skipping reset for underlying device of bdev: %s - no outstanding I/O." | Reset skipped when the IO drained |
| `spdk-26.09/lib/bdev/bdev.c:7246` | "spdk_bdev_for_each_channel(bdev, bdev_reset_freeze_channel, bdev_io," | A reset freezes every channel of the bdev |
| `spdk-26.09/lib/bdev/bdev.c:7280-7298` | "bdev_start_reset(bdev_io);" | spdk_bdev_reset does not check the type |
| `spdk-26.09/lib/bdev/bdev.c:7864` | "struct spdk_bdev_mgmt_channel *mgmt_ch = channel->shared_resource->mgmt_ch;" | An io_wait entry waits on the thread's management channel |
| `spdk-26.09/lib/bdev/bdev.c:7885-7965` | "case SPDK_BDEV_IO_TYPE_UNMAP:" | iostat counts read, write, unmap, zcopy and copy; there is no Write Zeroes case |
| `spdk-26.09/lib/bdev/bdev.c:8159` | "bdev_io->internal.status = status;" | Completion stores only the status |
| `spdk-26.09/lib/bdev/bdev.c:8182` | "_bdev_io_handle_no_mem(bdev_io, BDEV_IO_RETRY_STATE_SUBMIT)" | NOMEM completions are retried by the layer |
| `spdk-26.09/lib/bdev/bdev.c:8416-8444` | "spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying NVMe, SCSI or AIO detail |
| `spdk-26.09/lib/bdev/bdev.c:8523-8524` | "spdk_uuid_generate(&bdev->uuid);" | A missing UUID is generated |
| `spdk-26.09/lib/bdev/bdev.c:8539-8542` | "bdev->io_type_supported |= (1u << (uint32_t)io_type);" | Types fixed at registration |
| `spdk-26.09/lib/bdev/bdev.c:8564-8567` | "if (spdk_bdev_get_buf_align(bdev) > 1) {" | An alignment above 1 caps max_rw_size at the iobuf large buffer |
| `spdk-26.09/lib/bdev/bdev.c:8574-8575` | "bdev->phys_blocklen = spdk_bdev_get_data_block_size(bdev);" | A phys_blocklen of 0 becomes the block size |
| `spdk-26.09/lib/bdev/bdev.c:8645-8660` | "rc = bdev->fn_table->destruct(bdev->ctxt);" | Destruct on the app thread |
| `spdk-26.09/lib/bdev/bdev.c:8655` | "spdk_spin_destroy(&bdev->internal.spinlock);" | The bdev's spinlock is destroyed before destruct |
| `spdk-26.09/lib/bdev/bdev.c:8660` | "rc = bdev->fn_table->destruct(bdev->ctxt);" | Destruct is called after that |
| `spdk-26.09/lib/bdev/bdev.c:8700-8706` | "event_notify(desc, _remove_notify);" | Unregister sends REMOVE to every opener |
| `spdk-26.09/lib/bdev/bdev.c:8746` | "bdev_channel_abort_queued_ios(bdev_ch);" | Unregister aborts only the layer's queued IO |
| `spdk-26.09/lib/bdev/bdev.c:8799` | "assert(spdk_thread_is_app_thread(NULL));" | Unregister only on the app thread |
| `spdk-26.09/lib/bdev/bdev.c:8943-8946` | "bdev->internal.status == SPDK_BDEV_STATUS_REMOVING) {" | No new open while a bdev is being unregistered |
| `spdk-26.09/lib/bdev/bdev.c:8949-8952` | "if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {" | A write open of a claimed bdev fails (-EPERM) |
| `spdk-26.09/lib/bdev/bdev.c:9419` | "assert(desc->thread == spdk_get_thread());" | Close is checked to be on the opening thread |
| `spdk-26.09/lib/bdev/bdev.c:9672-9678` | "Cannot obtain read-write-once claim while " | A read-write-once claim fails (-EPERM) while another writer is open |
| `spdk-26.09/lib/bdev/bdev.c:10140-10143` | "rc = bdev_write_blocks_with_md(bdev_io->internal.desc," | Emulated Write Zeroes is a child WRITE |
| `spdk-26.09/lib/bdev/part.c:581` | "part->internal.bdev.write_cache = base->bdev->write_cache;" | A part bdev (the error bdev) copies its base's write cache flag |
| `spdk-26.09/lib/thread/thread.c:245-256` | "g_spin_abort_fn(err);" | A spinlock assertion aborts the process |
| `spdk-26.09/lib/thread/thread.c:2315-2320` | "dev->pending_unregister = true;" | io_device unregister waits for running visits |
| `spdk-26.09/lib/thread/thread.c:2709-2712` | "has a pending unregister" | No visit starts once an io_device unregister is pending |
| `spdk-26.09/lib/thread/thread.c:3262` | "SPIN_ASSERT_LOG_STACKS(!sspin->destroyed, SPIN_ERR_DESTROYED, sspin);" | Locking a destroyed spinlock is such an assertion |
| `spdk-26.09/module/bdev/aio/bdev_aio.c:730-744` | "get the aligned buffer from the pool by calling spdk_bdev_io_get_buf." | AIO bounces misaligned reads and writes itself |
| `spdk-26.09/module/bdev/aio/bdev_aio.c:1049` | "fdisk->disk.write_cache = 1;" | An AIO bdev reports a write cache |
| `spdk-26.09/module/bdev/malloc/bdev_malloc.c:957` | "mdisk->disk.write_cache = 1;" | A malloc bdev reports a write cache |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:126-137` | "Close the underlying bdev on its same opened thread." | Passthru closes its base, then unregisters its io_device |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163` | "spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);" | Passthru passes the base status |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:286-289` | "spdk_bdev_io_get_buf(bdev_io, pt_read_get_buf_cb," | Passthru gets a read buffer first |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:316-318` | "rc = spdk_bdev_reset(pt_node->base_desc, pt_ch->base_ch," | Passthru passes a reset down |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:365-370` | "return spdk_bdev_io_type_supported(pt_node->base_bdev, io_type);" | A forwarding module answers with its base's public check |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:576-584` | "spdk_bdev_unregister(&pt_node->pt_bdev, NULL, NULL);" | Passthru unregisters itself when its base goes |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:674` | "pt_node->pt_bdev.write_cache = bdev->write_cache;" | Passthru copies its base's write cache flag |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:1054-1068` | "raid_bdev_io_type_supported(void *ctx, enum spdk_bdev_io_type io_type)" | Raid advertises no Write Zeroes |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:1497` | ".examine_disk = raid_bdev_examine," | Raid assembles at examine |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:2028-2031` | "spdk_bdev_unregister(&raid_bdev->bdev, cb_fn, cb_arg);" | Raid goes offline and unregisters |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:2334-2337` | "This raid bdev does not tolerate removing a base bdev." | Losing a concat member deconfigures raid |
| `spdk-26.09/module/bdev/raid/bdev_raid.c:3656` | "no empty slot found in raid bdev" | A member only fills an empty slot |
| `spdk-26.09/module/bdev/raid/bdev_raid.h:179` | "num_base_bdevs;" | Member count fixed at create |
| `spdk-26.09/module/bdev/raid/concat.c:39-43` | "raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);" | Raid concat turns member errors into plain failures |
| `spdk-26.09/module/bdev/raid/concat.c:286-289` | "uint64_t pd_block_cnt = strip_cnt << raid_bdev->strip_size_shift;" | Raid concat cuts members to whole strips |
| `spdk-26.09/module/bdev/raid/concat.c:319-326` | ".submit_rw_request = concat_submit_rw_request," | Raid concat has no resize |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:54-64` | "bserrno = -EIO;" | The store's device makes every failure -EIO |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:346-348` | "claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :" | An lvol store claims its device (read-many-write-one) |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:498-515` | "b->bs_dev.write_zeroes = bdev_blob_write_zeroes;" | The store's device operations: no flush |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:509-511` | "b->bs_dev.copy = bdev_blob_copy;" | Copy used only if the bdev supports it |
| `spdk-26.09/test/common/lib/ut_multithread.c:50` | "allocate_threads(int num_threads)" | Simulated threads for unit tests |
