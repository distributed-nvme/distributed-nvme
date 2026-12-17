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
| `spdk-26.09/include/spdk/bdev.h:42` | "SPDK_BDEV_EVENT_REMOVE," | The remove event of the base |
| `spdk-26.09/include/spdk/bdev.h:43` | "SPDK_BDEV_EVENT_RESIZE," | The resize event (ignored) |
| `spdk-26.09/include/spdk/bdev.h:494-497` | "the descriptor will have to be manually closed to make the bdev unregister" | Events come on the opening thread; after REMOVE the opener closes |
| `spdk-26.09/include/spdk/bdev.h:502` | "int spdk_bdev_open_ext(const char *bdev_name, bool write, spdk_bdev_event_cb_t event_cb," | Opening the base |
| `spdk-26.09/include/spdk/bdev.h:574-579` | "Must be called on the same thread that the spdk_bdev_open_ext()" | Close on the opening thread |
| `spdk-26.09/include/spdk/bdev.h:1375` | "int spdk_bdev_readv_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Read sent to the base |
| `spdk-26.09/include/spdk/bdev.h:1576` | "int spdk_bdev_writev_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write sent to the base |
| `spdk-26.09/include/spdk/bdev.h:1889` | "int spdk_bdev_write_zeroes_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Write Zeroes sent to the base |
| `spdk-26.09/include/spdk/bdev.h:1963` | "int spdk_bdev_unmap_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Unmap sent to the base |
| `spdk-26.09/include/spdk/bdev.h:2013` | "int spdk_bdev_flush_blocks(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Flush sent to the base |
| `spdk-26.09/include/spdk/bdev.h:2032` | "int spdk_bdev_reset(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | Reset sent to the base |
| `spdk-26.09/include/spdk/bdev.h:2266` | "dep_unblock;" | An io_wait entry that asks for the queue's head |
| `spdk-26.09/include/spdk/bdev.h:2280-2284` | "This function must only be called immediately after one of the" | io_wait only right after -ENOMEM |
| `spdk-26.09/include/spdk/bdev.h:2297` | "int spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch," | Queueing a retry after -ENOMEM |
| `spdk-26.09/include/spdk/bdev_module.h:114` | "void (*examine_config)(struct spdk_bdev *bdev);" | First examine callback (the adapter has none) |
| `spdk-26.09/include/spdk/bdev_module.h:122` | "void (*examine_disk)(struct spdk_bdev *bdev);" | Second examine callback (the adapter has none) |
| `spdk-26.09/include/spdk/bdev_module.h:189` | "SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE," | The claim the adapter takes on its base |
| `spdk-26.09/include/spdk/bdev_module.h:240-241` | "The claim is released as the descriptor is" | Closing the descriptor drops the claim |
| `spdk-26.09/include/spdk/bdev_module.h:254` | "int spdk_bdev_module_claim_bdev_desc(struct spdk_bdev_desc *desc," | The v2 claim call |
| `spdk-26.09/include/spdk/bdev_module.h:300-306` | "then call spdk_bdev_destruct_done() once the async work is" | An asynchronous destruct returns 1, then calls destruct_done |
| `spdk-26.09/include/spdk/bdev_module.h:384-389` | "It may not be returned for RESET I/O." | A reset is never completed with NOMEM |
| `spdk-26.09/include/spdk/bdev_module.h:450` | "uint32_t io_type_supported;" | The registered bitmap of a bdev's own (native) types |
| `spdk-26.09/include/spdk/bdev_module.h:456-468` | "uint32_t split_on_write_unit : 1;" | The write unit as a split boundary for writes |
| `spdk-26.09/include/spdk/bdev_module.h:470-479` | "uint32_t split_on_optimal_io_boundary : 1;" | The optimal boundary as a split boundary for reads and writes |
| `spdk-26.09/include/spdk/bdev_module.h:514-515` | "uint32_t write_unit_size;" | The write unit, in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:520-527` | "uint8_t required_alignment;" | Buffer alignment, log2 of bytes |
| `spdk-26.09/include/spdk/bdev_module.h:531-534` | "uint32_t optimal_io_boundary;" | Optimal boundary, in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:536-549` | "Size in blocks of the preferred write alignment for the backend" | The preferred sizes, in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:551-560` | "Max io size in bytes of a single segment" | Segment size in bytes, and the number of segments |
| `spdk-26.09/include/spdk/bdev_module.h:562-566` | "Maximum unmap in unit of logical block" | Unmap limit in blocks, and its ranges |
| `spdk-26.09/include/spdk/bdev_module.h:568-569` | "Maximum write zeroes in unit of logical block" | Write Zeroes limit in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:571-575` | "Maximum copy size in unit of logical block" | Copy limit in blocks |
| `spdk-26.09/include/spdk/bdev_module.h:577-581` | "Maximum number of blocks in a single read/write I/O." | Read and write limit in blocks; the layer splits above it |
| `spdk-26.09/include/spdk/bdev_module.h:662-679` | "A value of 0 is special and will always send resets immediately, even" | Reset drain time 0: the reset goes down at once |
| `spdk-26.09/include/spdk/bdev_module.h:1459` | "enum spdk_bdev_io_status spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a base IO's status and detail into an IO, without completing it |
| `spdk-26.09/include/spdk/bdev_module.h:1468` | "void spdk_bdev_io_complete_base_io_status(struct spdk_bdev_io *bdev_io," | Completing with the base IO's status and detail |
| `spdk-26.09/include/spdk/rpc.h:118-121` | "#define SPDK_RPC_REGISTER(method, func, state_mask)" | Registering a runtime RPC (constructor rpc_register_<func>) |
| `spdk-26.09/lib/bdev/bdev.c:2732` | "entry->cb_fn(entry->cb_arg);" | A free runs the thread's io_wait entries |
| `spdk-26.09/lib/bdev/bdev.c:3083-3085` | "if (io_type == SPDK_BDEV_IO_TYPE_WRITE && bdev->split_on_write_unit) {" | The split boundary: write unit for writes, else the optimal boundary |
| `spdk-26.09/lib/bdev/bdev.c:3143` | "if (bdev_io->u.bdev.num_blocks > max_size) {" | Reads and writes above max_rw_size are split |
| `spdk-26.09/lib/bdev/bdev.c:3160` | "if (num_unmap_segments > bdev_io->bdev->max_unmap_segments) {" | Unmap split by max_unmap and its ranges |
| `spdk-26.09/lib/bdev/bdev.c:3174` | "if (bdev_io->u.bdev.num_blocks > bdev_io->bdev->max_write_zeroes) {" | Write Zeroes split by max_write_zeroes |
| `spdk-26.09/lib/bdev/bdev.c:3368` | "max_child_iovcnt = max_child_iovcnt ? spdk_min(max_child_iovcnt, SPDK_BDEV_IO_NUM_CHILD_IOV) :" | A split child has at most 32 iovecs |
| `spdk-26.09/lib/bdev/bdev.c:3417` | "iov_len = spdk_min(iov_len, max_segment_size);" | A split cuts an iovec at the segment size |
| `spdk-26.09/lib/bdev/bdev.c:3464` | "The first child io was less than a block size" | A split whose first child holds less than a block fails |
| `spdk-26.09/lib/bdev/bdev.c:4085` | "bdev_io->internal.waitq_entry.dep_unblock = false;" | A new IO clears only the layer's own io_wait entry, not driver_ctx |
| `spdk-26.09/lib/bdev/bdev.c:4091` | "bdev_io->internal.f.split = bdev_io_should_split(bdev_io);" | Every IO is split by the limits of the bdev it is sent to |
| `spdk-26.09/lib/bdev/bdev.c:4139` | "supported = bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_WRITE);" | spdk_bdev_io_type_supported says yes to Write Zeroes for any bdev that writes |
| `spdk-26.09/lib/bdev/bdev.c:5476` | "max_write_blocks = aligned_length / _bdev_get_block_size_with_md(bdev);" | The largest write one buffer holds, in blocks |
| `spdk-26.09/lib/bdev/bdev.c:5854` | "if (offset_blocks + num_blocks > bdev->blockcnt) {" | An IO past the block count is refused |
| `spdk-26.09/lib/bdev/bdev.c:6215-6218` | "bdev_io->u.bdev.iovs[0].iov_base = buf;" | A write from one buffer is one iovec |
| `spdk-26.09/lib/bdev/bdev.c:6937` | "bdev_write_zero_buffer(bdev_io);" | Write Zeroes without native support is emulated with writes |
| `spdk-26.09/lib/bdev/bdev.c:7079` | "if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH))) {" | Flush without native support is refused (-ENOTSUP) |
| `spdk-26.09/lib/bdev/bdev.c:7280` | "spdk_bdev_reset(struct spdk_bdev_desc *desc, struct spdk_io_channel *ch," | The reset call (it checks no type) |
| `spdk-26.09/lib/bdev/bdev.c:7876-7880` | "if (entry->dep_unblock) {" | An entry with dep_unblock goes to the head of the thread's queue, else to the tail |
| `spdk-26.09/lib/bdev/bdev.c:8182` | "if (spdk_unlikely(_bdev_io_handle_no_mem(bdev_io, BDEV_IO_RETRY_STATE_SUBMIT))) {" | A NOMEM completion is retried inside the base's layer |
| `spdk-26.09/lib/bdev/bdev.c:8416-8418` | "spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a base IO's status and detail |
| `spdk-26.09/lib/bdev/bdev.c:8523-8525` | "spdk_uuid_generate(&bdev->uuid);" | A bdev registered without a UUID gets a random one |
| `spdk-26.09/lib/bdev/bdev.c:8540` | "if (bdev_module_io_type_supported(bdev, io_type)) {" | The types are sampled once, at registration |
| `spdk-26.09/lib/bdev/bdev.c:8566` | "bdev_get_max_write(bdev, iobuf_opts.large_bufsize));" | max_rw_size capped at one large buffer for a bdev that needs aligned buffers |
| `spdk-26.09/lib/bdev/bdev.c:8587` | "bdev->max_write_zeroes = spdk_min(write_boundary, zero_buffer_num_blocks);" | The layer sets max_write_zeroes of a bdev without native Write Zeroes |
| `spdk-26.09/lib/bdev/bdev.c:8660` | "rc = bdev->fn_table->destruct(bdev->ctxt);" | Destruct, called once the bdev is unregistered and closed |
| `spdk-26.09/lib/bdev/bdev.c:8706` | "event_notify(desc, _remove_notify);" | Unregister sends REMOVE to every open descriptor |
| `spdk-26.09/lib/bdev/bdev.c:8746` | "bdev_channel_abort_queued_ios(bdev_ch);" | Unregister aborts the IO the layer queued |
| `spdk-26.09/lib/bdev/bdev.c:8950` | "LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);" | A write open of a claimed bdev fails (-EPERM) |
| `spdk-26.09/lib/bdev/bdev.c:9419` | "assert(desc->thread == spdk_get_thread());" | Close asserts the opening thread |
| `spdk-26.09/lib/bdev/bdev.c:9664` | "LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);" | A READ_MANY_WRITE_ONE claim of a claimed bdev fails (-EPERM) |
| `spdk-26.09/lib/bdev/bdev.c:11567` | "emulate it using regular read and write requests otherwise." | COPY without native support is emulated with reads and writes |
| `spdk-26.09/lib/nvme/nvme_ctrlr.c:2143-2144` | "ctrlr->min_page_size * (1 << ctrlr->cdata.mdts));" | The transfer limit: 2^MDTS minimum memory pages |
| `spdk-26.09/lib/nvme/nvme_ctrlr.c:2164` | "if (ctrlr->cdata.sgls.supported && !(ctrlr->quirks & NVME_QUIRK_NOT_USE_SGL)) {" | SGL support comes from the controller's SGLS field |
| `spdk-26.09/lib/nvme/nvme_ctrlr.c:4896-4899` | "ctrlr->page_size = ctrlr->min_page_size;" | The driver's memory page is the controller's minimum, 4 KiB << CAP.MPSMIN |
| `spdk-26.09/lib/nvme/nvme_ns.c:75-76` | "ns->sectors_per_stripe = nsdata->noiob;" | The NVMe driver takes the namespace's NOIOB as a stripe |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:162` | "lba_count = sectors_per_max_io - (lba & sector_mask);" | Split pieces counted from the IO's start (MDTS) or from block 0 (stripe) |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:165-167` | "io_flags, apptag_mask, apptag, cdw13, req, true);" | Each piece of an MDTS or stripe split is checked again for its buffer layout |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:471` | "_nvme_ns_cmd_split_request_prp_iov(struct spdk_nvme_ns *ns," | The split of an iovec payload by buffer layout for PRP lists |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:501-510` | "_is_page_aligned(address + sge_length, page_size);" | It cuts only where an iovec inside the IO ends or the next starts off a page |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:778-781` | "} else if (lba_count > sectors_per_max_io) {" | The driver splits at the transfer limit |
| `spdk-26.09/lib/nvme/nvme_ns_cmd.c:790-798` | "return _nvme_ns_cmd_split_request_prp_iov(ns, qpair, lba, lba_count, opc, io_flags," | Without SGL support an iovec payload is split by buffer layout for PRP lists |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:178-182` | "nsdata->nawupf = nsdata->npwg;" | The target's atomic write unit follows the physical block size |
| `spdk-26.09/lib/nvmf/tcp.c:2847-2854` | "req->iovcnt = 1;" | In-capsule data is one iovec |
| `spdk-26.09/lib/nvmf/transport.c:207-210` | "transport->large_bufsize = opts_iobuf.large_bufsize;" | The transport's buffer sizes are iobuf's |
| `spdk-26.09/lib/nvmf/transport.c:899-944` | "iov_len = spdk_min(io_unit_size, length);" | The target fills a request with whole iobuf buffers, the last holding the rest |
| `spdk-26.09/lib/thread/iobuf.c:16` | "#define IOBUF_ALIGNMENT" | iobuf's alignment, 4096 |
| `spdk-26.09/lib/thread/iobuf.c:152` | "node->large_pool_base = spdk_malloc(opts->large_bufsize * opts->large_pool_count, IOBUF_ALIGNMENT," | A pool's base is aligned to 4096 |
| `spdk-26.09/lib/thread/iobuf.c:161-168` | "buf = node->large_pool_base + i * opts->large_bufsize;" | Each buffer sits at a multiple of the buffer size from the base |
| `spdk-26.09/lib/thread/iobuf.c:220-221` | "opts->large_bufsize = SPDK_ALIGN_CEIL(opts->large_bufsize, IOBUF_ALIGNMENT);" | Buffer sizes are rounded up to 4096 |
| `spdk-26.09/module/bdev/aio/bdev_aio.c:1088-1093` | "fdisk->disk.required_alignment = spdk_u32log2(block_size);" | An AIO bdev on a file needs buffers aligned to its block size |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:291` | ".generate_uuids = false," | bdev_nvme does not generate namespace UUIDs by default |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:3440-3446` | "/* No need to send flush if Volatile Write Cache is disabled */" | bdev_nvme completes a flush at once without a volatile cache |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:4643-4644` | "disk->max_unmap = nvm_cdata->dmrsl;" | bdev_nvme takes the Unmap limits from DMRL and DMRSL, without checking Dataset Management |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:4705-4716` | "} else if (g_opts.generate_uuids) {" | A namespace's UUID: its NGUID, else its UUID, else generated only with generate_uuids |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:4734` | "disk->max_segment_size = spdk_nvme_ctrlr_get_max_xfer_size(ctrlr);" | bdev_nvme's segment size is the controller's transfer limit |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:4782` | "disk->phys_blocklen = spdk_min(phys_bs, atomic_bs);" | bdev_nvme's physical block: the smaller of physical and atomic |
| `spdk-26.09/module/bdev/nvme/bdev_nvme.c:8626` | "rc = spdk_nvme_ns_cmd_write_iov(ns, qpair, lba, lba_count, bdev_nvme_writev_done, bio, iov, iovcnt," | bdev_nvme writes an iovec payload |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:115-140` | "vbdev_passthru_destruct(void *ctx)" | Passthru's destruct closes the base before its channels are gone |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163` | "spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);" | Passthru passes the base's status up |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:316-319` | "rc = spdk_bdev_reset(pt_node->base_desc, pt_ch->base_ch," | Passthru passes a reset to its base |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:364-370` | "return spdk_bdev_io_type_supported(pt_node->base_bdev, io_type);" | Passthru reports its base's public answer, emulation included |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:575-585` | "spdk_bdev_unregister(&pt_node->pt_bdev, NULL, NULL);" | Passthru unregisters itself when its base goes |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:657-671` | "/* Generate UUID based on namespace UUID + base bdev UUID. */" | Passthru derives its UUID from the base's |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:673-676` | "/* Copy some properties from the underlying base bdev. */" | Passthru copies write cache, alignment and boundary |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:673-687` | "/* Copy some properties from the underlying base bdev. */" | Everything passthru copies: no max_* field |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:131` | "rc = spdk_bdev_write_blocks(__get_desc(dev), channel, payload, lba," | A store's write of one buffer (its metadata) is a write of one buffer below |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:240-264` | "Blobstore does not rely on unmap zeroing" | A store skips Unmap on a bdev without it |
| `spdk-26.09/module/blob/bdev/blob_bdev.c:509-511` | "if (spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_COPY)) {" | A store uses COPY only when advertised |
| `spdk-26.09/test/common/lib/ut_multithread.c:50` | "allocate_threads(int num_threads)" | SPDK's simulated threads for unit tests |
