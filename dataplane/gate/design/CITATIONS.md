<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Citations

Every SPDK reference of this folder, with a quote that is an exact substring of the cited line (or
of one line in the cited range). Paths are relative to the dataplane folder, whose `spdk-26.09`
is SPDK v26.09 (`0bbb7fe4`), the clone that `scripts/bootstrap.sh` makes. `make check-citations`
runs `mirror/design/tools/check_citations.py` on this folder: it checks every row against the tree,
and that every inline reference in the other Markdown files of the folder has a row here. Re-run it
before relying on a reference, and after moving to another SPDK release.

| Reference | Quote | What it shows |
|---|---|---|
| `spdk-26.09/include/spdk/bdev.h:510-514` | "same thread that spdk_bdev_open_ext() was called on. In case of removal event" | Events arrive on the opening thread; after REMOVE the owner closes |
| `spdk-26.09/include/spdk/bdev.h:574-579` | "Must be called on the same thread that the spdk_bdev_open_ext()" | Close on the opening thread |
| `spdk-26.09/include/spdk/bdev.h:780-781` | "int spdk_bdev_set_timeout(struct spdk_bdev_desc *desc, uint64_t timeout_in_sec," | IO timeouts exist only for a descriptor that asks |
| `spdk-26.09/include/spdk/bdev.h:928` | "bool spdk_bdev_has_write_cache(const struct spdk_bdev *bdev);" | Whether a base reports a volatile write cache |
| `spdk-26.09/include/spdk/bdev.h:2283-2284` | "This function must only be called immediately after one of the" | io_wait only right after -ENOMEM |
| `spdk-26.09/include/spdk/bdev.h:2297-2298` | "int spdk_bdev_queue_io_wait(struct spdk_bdev *bdev, struct spdk_io_channel *ch," | Queueing a retry after -ENOMEM |
| `spdk-26.09/include/spdk/bdev_module.h:101` | "int (*get_ctx_size)(void);" | Per-IO context size of a module |
| `spdk-26.09/include/spdk/bdev_module.h:173-203` | "enum spdk_bdev_claim_type {" | Claim types |
| `spdk-26.09/include/spdk/bdev_module.h:186-187` | "The descriptor passed with this claim request is the only writer. Other claimless readers" | READ_MANY_WRITE_ONE admits claimless readers |
| `spdk-26.09/include/spdk/bdev_module.h:196-202` | "future aspiring writers should open read-only and pass the read-only descriptor." | READ_MANY_WRITE_SHARED: writers of one key; a later one opens read-only and is upgraded |
| `spdk-26.09/include/spdk/bdev_module.h:214-218` | "Used with SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED claims. Any non-zero value is considered" | Any non-zero value is a shared claim's key |
| `spdk-26.09/include/spdk/bdev_module.h:239-258` | "Claim the bdev referenced by the open descriptor. The claim is released as the descriptor is" | A descriptor claim is released at close |
| `spdk-26.09/include/spdk/bdev_module.h:384-389` | "some lack of resources.  It may not be returned for RESET I/O.  I/O completed" | NOMEM never for a reset |
| `spdk-26.09/include/spdk/bdev_module.h:441` | "int write_cache;" | The bdev's write-cache flag |
| `spdk-26.09/include/spdk/bdev_module.h:450` | "uint32_t io_type_supported;" | The registered bitmap of supported types |
| `spdk-26.09/include/spdk/bdev_module.h:662-679` | "Upon receiving a reset request, this is the amount of time in seconds" | reset_io_drain_timeout |
| `spdk-26.09/include/spdk/bdev_module.h:1899-1916` | "int spdk_bdev_quiesce(struct spdk_bdev *bdev, struct spdk_bdev_module *module," | Quiesce: no timeout, no cancel parameter |
| `spdk-26.09/include/spdk/env.h:620` | "uint64_t spdk_get_ticks(void);" | Monotonic tick counter for deadlines |
| `spdk-26.09/include/spdk/nvme_spec.h:1596-1603` | "SPDK_NVME_SCT_PATH" | Status code types (path is 3) |
| `spdk-26.09/include/spdk/nvme_spec.h:1615-1616` | "SPDK_NVME_SC_ABORTED_BY_REQUEST" | Internal Device Error 0x06, Aborted By Request 0x07 |
| `spdk-26.09/include/spdk/nvme_spec.h:1651` | "SPDK_NVME_SC_CAPACITY_EXCEEDED" | Capacity Exceeded 0x81 |
| `spdk-26.09/include/spdk/nvme_spec.h:1747-1756` | "SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE" | Path status codes (ANA Inaccessible 0x02) |
| `spdk-26.09/include/spdk/nvmf.h:228-229` | "Use NVMe passthrough for I/O commands and namespace-directed admin commands." | The passthrough subsystem option |
| `spdk-26.09/include/spdk/nvmf.h:1702-1726` | "int (*ptpl_store)(const struct spdk_nvmf_ns *ns, const struct spdk_nvmf_reservation_info *info);" | Custom reservation hooks: persistence only, synchronous |
| `spdk-26.09/include/spdk/rpc.h:118-121` | "#define SPDK_RPC_REGISTER(method, func, state_mask)" | RPC registration |
| `spdk-26.09/include/spdk/thread.h:243` | "struct spdk_thread *spdk_thread_get_app_thread(void);" | The app thread |
| `spdk-26.09/include/spdk/thread.h:705-718` | "its reference is returned rather than creating a new I/O channel." | Getting a channel where one exists returns it with one more reference |
| `spdk-26.09/include/spdk/thread.h:720-730` | "This must be called on the same thread that called spdk_get_io_channel()" | A channel is put on its own thread |
| `spdk-26.09/include/spdk/thread.h:783-799` | "to 'fn' will not overlap in time. After 'fn' has been called, call" | Channel walk: serial calls, completion on the starting thread |
| `spdk-26.09/include/spdk/thread.h:838-844` | "for non 0 status remaining iterations are terminated." | A non-zero status ends a walk |
| `spdk-26.09/include/spdk/thread.h:1057-1071` | "void spdk_spin_lock(struct spdk_spinlock *sspin);" | SPDK spinlock |
| `spdk-26.09/lib/bdev/bdev.c:42` | "#define SPDK_BDEV_IO_POOL_SIZE" | bdev IO pool: 64K - 1 |
| `spdk-26.09/lib/bdev/bdev.c:3000-3003` | "bdev_io_increment_outstanding(bdev_ch, shared_resource);" | An IO submitted to a module counts as outstanding |
| `spdk-26.09/lib/bdev/bdev.c:3745-3746` | "_bdev_io_complete_in_submit(bdev_ch, bdev_io, SPDK_BDEV_IO_STATUS_ABORTED);" | New IO aborted while a reset runs |
| `spdk-26.09/lib/bdev/bdev.c:4133-4140` | "The bdev layer will emulate write zeroes as long as write is supported." | The public check reports emulated Write Zeroes |
| `spdk-26.09/lib/bdev/bdev.c:4347` | "spdk_put_io_channel(ch->channel);" | Destroying a bdev channel releases the module's channel |
| `spdk-26.09/lib/bdev/bdev.c:4356` | "assert(ch->io_outstanding == 0);" | A destroyed bdev channel must have no IO outstanding |
| `spdk-26.09/lib/bdev/bdev.c:4711-4730` | "spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_ABORTED);" | The layer aborts its queued IO with ABORTED |
| `spdk-26.09/lib/bdev/bdev.c:6290-6292` | "if (spdk_unlikely(!desc->write)) {" | Write: -EBADF on a read-only descriptor |
| `spdk-26.09/lib/bdev/bdev.c:6894-6896` | "return -EBADF;" | Write Zeroes: -EBADF on a read-only descriptor |
| `spdk-26.09/lib/bdev/bdev.c:6923-6937` | "or emulate it using regular write request otherwise." | Write Zeroes emulated with writes without native support |
| `spdk-26.09/lib/bdev/bdev.c:7172-7180` | "if (bdev->reset_io_drain_timeout == 0) {" | With drain timeout 0 the reset is sent at once |
| `spdk-26.09/lib/bdev/bdev.c:7192-7212` | "bdev_abort_all_nomem_io(channel);" | Reset freezes channels and aborts queued IO |
| `spdk-26.09/lib/bdev/bdev.c:7280-7299` | "bdev_io->type = SPDK_BDEV_IO_TYPE_RESET;" | spdk_bdev_reset does not check io_type_supported |
| `spdk-26.09/lib/bdev/bdev.c:7832-7834` | "if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) {" | Abort needs the ABORT type |
| `spdk-26.09/lib/bdev/bdev.c:8009` | "assert(spdk_get_thread() == spdk_bdev_io_get_thread(bdev_io));" | Completion on the submitting thread |
| `spdk-26.09/lib/bdev/bdev.c:8160-8165` | "spdk_bdev_for_each_channel(bdev, bdev_unfreeze_channel, bdev_io," | Reset completion unfreezes channels |
| `spdk-26.09/lib/bdev/bdev.c:8180-8184` | "if (spdk_unlikely(_bdev_io_handle_no_mem(bdev_io, BDEV_IO_RETRY_STATE_SUBMIT))) {" | NOMEM completions are requeued by the layer |
| `spdk-26.09/lib/bdev/bdev.c:8283-8294` | "if (bdev_io->internal.status == SPDK_BDEV_IO_STATUS_AIO_ERROR) {" | A status read as an AIO errno |
| `spdk-26.09/lib/bdev/bdev.c:8297-8322` | "spdk_bdev_io_complete_nvme_status(struct spdk_bdev_io *bdev_io, uint32_t cdw0, int sct, int sc)" | Completing with an NVMe status |
| `spdk-26.09/lib/bdev/bdev.c:8345-8357` | "*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;" | bdev status to NVMe status at the target |
| `spdk-26.09/lib/bdev/bdev.c:8416-8453` | "spdk_bdev_io_set_base_io_status(struct spdk_bdev_io *bdev_io," | Copying a base IO's status |
| `spdk-26.09/lib/bdev/bdev.c:8539-8542` | "bdev->io_type_supported |= (1u << (uint32_t)io_type);" | Types fixed at registration |
| `spdk-26.09/lib/bdev/bdev.c:8949-8952` | "if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {" | A claimed bdev refuses a new writer |
| `spdk-26.09/lib/bdev/bdev.c:9375-9377` | "bdev_desc_release_claims(desc);" | Close releases the descriptor's claims |
| `spdk-26.09/lib/bdev/bdev.c:9419` | "assert(desc->thread == spdk_get_thread());" | Close asserts the opening thread |
| `spdk-26.09/lib/bdev/bdev.c:9663-9678` | "Cannot obtain read-write-once claim while " | Read-many-write-one refused if claimed or another writer is open |
| `spdk-26.09/lib/bdev/bdev.c:9721-9762` | "LOG_ALREADY_CLAIMED_ERROR("already claimed with another key", bdev);" | A shared claim: refused with another key, or unclaimed beside a writer without a claim |
| `spdk-26.09/lib/bdev/bdev.c:9796-9798` | "if (!desc->write && claim_type_promotes_to_write(type)) {" | The claim promotes a read-only descriptor to read-write |
| `spdk-26.09/lib/bdev/bdev.c:9827-9832` | "bdev->internal.claim_type != type) {" | A claim of another type is refused |
| `spdk-26.09/lib/bdev/bdev.c:11189-11192` | "SPDK_ERRLOG("Bdev does not belong to specified module.\n");" | Quiesce only by the registering module |
| `spdk-26.09/lib/bdev/part.c:581` | "part->internal.bdev.write_cache = base->bdev->write_cache;" | A part bdev (the error bdev) copies its base's write cache flag |
| `spdk-26.09/lib/nvmf/ctrlr.c:489` | "cdata->oncs.reservs = transport->opts.oncs.reservs;" | A controller reports reservations as its transport's ONCS says |
| `spdk-26.09/lib/nvmf/ctrlr.c:1276-1305` | "spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);" | Target resets namespace bdevs after the CC timeout |
| `spdk-26.09/lib/nvmf/ctrlr.c:4169` | "rsp->cdw0 = 1U; /* Command not aborted */" | Abort preset: not aborted |
| `spdk-26.09/lib/nvmf/ctrlr.c:4220-4232` | "return SPDK_NVME_SC_ASYMMETRIC_ACCESS_INACCESSIBLE;" | ANA state to path status |
| `spdk-26.09/lib/nvmf/ctrlr.c:5240-5248` | "response->status.sct = SPDK_NVME_SCT_PATH;" | Target fails IO itself in an ANA state other than optimized and non-optimized |
| `spdk-26.09/lib/nvmf/ctrlr.c:5254-5258` | "if (nvmf_ns_reservation_request_check(ns_info, ctrlr, req)) {" | Reservation conflicts checked in the target |
| `spdk-26.09/lib/nvmf/ctrlr.c:5280-5283` | "if (ctrlr->subsys->opts.passthrough) {" | Passthrough subsystem sends IO as raw NVMe |
| `spdk-26.09/lib/nvmf/ctrlr.c:5320-5328` | "spdk_thread_send_msg(ctrlr->subsys->thread, nvmf_ns_reservation_request, req);" | Reservation commands run on the subsystem thread |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:53-62` | "return nvmf_subsystem_bdev_io_type_supported(ctrlr->subsys, SPDK_BDEV_IO_TYPE_WRITE_ZEROES);" | DSM and Write Zeroes need every namespace bdev |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:95-101` | "response->status.sct = sct;" | Target copies the bdev's sct/sc; no DNR |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:705-713` | "which can't support FLUSH command." | Flush answered by the target without FLUSH |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:965-971` | "rc = spdk_bdev_nvme_iov_passthru_md(desc, ch, &req->cmd->nvme_cmd, req->iov, req->iovcnt," | Passthrough IO as an NVMe IO bdev request |
| `spdk-26.09/lib/nvmf/ctrlr_bdev.c:1058-1065` | "rc = spdk_bdev_abort(desc, ch, req_to_abort, nvmf_bdev_ctrlr_complete_abort_cmd, req);" | Host Abort mapped to spdk_bdev_abort |
| `spdk-26.09/lib/nvmf/nvmf.c:2079-2101` | "nvmf_sgroup_pause_ns(struct spdk_nvmf_subsystem_poll_group *sgroup, uint32_t nsid)" | Pausing marks namespaces and checks their IO |
| `spdk-26.09/lib/nvmf/nvmf.c:2146-2152` | "draining = nvmf_sgroup_pause_ns(sgroup, nsid);" | A pause waits for the namespace's IO |
| `spdk-26.09/lib/nvmf/nvmf_internal.h:54` | "#define NVMF_CC_RESET_SHN_TIMEOUT_IN_MS" | CC reset/shutdown timeout 10 s |
| `spdk-26.09/lib/nvmf/nvmf_rpc.c:1136-1137` | "if (_rpc_nvmf_subsystem_pause(request, ereq->req.tgt_name, ereq->req.nqn, 0," | Listener ANA RPC pauses with nsid 0 |
| `spdk-26.09/lib/nvmf/subsystem.c:2216-2236` | "if (spdk_bdev_has_write_cache(ns->bdev)) {" | VWC from the namespace bdevs |
| `spdk-26.09/lib/nvmf/subsystem.c:2247-2250` | "subsystem->state == SPDK_NVMF_SUBSYSTEM_PAUSED)) {" | Removing a namespace needs a paused subsystem |
| `spdk-26.09/lib/nvmf/subsystem.c:2769-2770` | "nvmf_subsystem_refresh_vwc_present(subsystem);" | VWC recomputed only with no controller |
| `spdk-26.09/lib/nvmf/subsystem.c:3008-3018` | "Host ID is already attached to a different controller id 0x%04x" | restrict_per_listener refuses a second controller of one host on a listener |
| `spdk-26.09/lib/nvmf/subsystem.c:4565-4566` | "subsystem->state == SPDK_NVMF_SUBSYSTEM_PAUSED);" | Setting the listener ANA state needs a pause |
| `spdk-26.09/lib/nvmf/tcp.c:41-43` | "#define SPDK_NVMF_TCP_DEFAULT_MAX_QPAIRS_PER_CTRLR 128" | TCP defaults: 128 queues of depth 128 |
| `spdk-26.09/lib/nvmf/transport.c:862` | "opts_local.oncs.raw = UINT16_MAX;" | A transport's default ONCS has every bit set, reservations included |
| `spdk-26.09/lib/nvmf/transport.c:932` | "buffer = spdk_iobuf_get(group->buf_cache, iov_len, entry," | Target data buffers come from iobuf |
| `spdk-26.09/lib/thread/iobuf.c:14-15` | "#define IOBUF_DEFAULT_LARGE_POOL_SIZE" | iobuf default pools |
| `spdk-26.09/lib/thread/iobuf.c:16` | "#define IOBUF_ALIGNMENT" | iobuf buffers are 4 KiB aligned |
| `spdk-26.09/lib/thread/thread.c:2655-2673` | "i->ch = thread_get_io_channel(i->cur_thread, i->dev);" | A walk looks up the thread's channel on arrival |
| `spdk-26.09/lib/thread/thread.c:2664-2672` | "spdk_for_each_channel_continue(i, 0);" | A walk passes a thread whose channel went before its message ran |
| `spdk-26.09/lib/thread/thread.c:2682-2687` | "SPDK_ERRLOG("Unable to allocate iterator\n");" | A walk's iterator that cannot be allocated: logged, asserted, and no completion |
| `spdk-26.09/lib/thread/thread.c:2715-2719` | "spdk_thread_send_msg(i->cur_thread, _call_channel, i);" | A walk's first hop is a message to the first thread |
| `spdk-26.09/lib/thread/thread.c:2751-2770` | "thread = io_dev_get_next_thread(i->dev, i->cur_thread);" | The next thread is chosen at continue |
| `spdk-26.09/lib/thread/thread.c:2766-2769` | "spdk_thread_send_msg(i->cur_thread, _call_channel, i);" | Each later hop is a message to the next thread |
| `spdk-26.09/module/bdev/aio/bdev_aio.c:1049` | "fdisk->disk.write_cache = 1;" | An AIO bdev reports a write cache |
| `spdk-26.09/module/bdev/error/vbdev_error.c:374-382` | "case SPDK_BDEV_ERROR_TYPE_PENDING:" | Error bdev: NVMe statuses and pending IO |
| `spdk-26.09/module/bdev/error/vbdev_error_rpc.c:159` | "SPDK_RPC_REGISTER("bdev_error_resume_pending", rpc_bdev_error_resume_pending," | Releasing pending IO by RPC |
| `spdk-26.09/module/bdev/malloc/bdev_malloc.c:957` | "mdisk->disk.write_cache = 1;" | Malloc reports a write cache |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:147-164` | "spdk_bdev_io_complete_base_io_status(orig_io, bdev_io);" | Passthru completes with the base status |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:212` | "rc = spdk_bdev_queue_io_wait(bdev_io->bdev, pt_ch->base_ch, &io_ctx->bdev_io_wait);" | Passthru's -ENOMEM retry |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:365-370` | "return spdk_bdev_io_type_supported(pt_node->base_bdev, io_type);" | Passthru takes IO types from its base |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:440-445` | "pt_ch->base_ch = spdk_bdev_get_io_channel(pt_node->base_desc);" | Channel create takes a base channel |
| `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:674` | "pt_node->pt_bdev.write_cache = bdev->write_cache;" | Passthru copies its base's write cache flag |
| `spdk-26.09/test/common/lib/test_env.c:545-548` | "spdk_delay_us(unsigned int us)" | Simulated time in unit tests |
| `spdk-26.09/test/common/lib/ut_multithread.c:38-172` | "poll_threads(void)" | Simulated threads in unit tests |
