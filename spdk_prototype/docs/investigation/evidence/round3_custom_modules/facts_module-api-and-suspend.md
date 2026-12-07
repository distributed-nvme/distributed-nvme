# Out-of-tree bdev modules, and suspend/resume built on SPDK's quiesce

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

Both modules can live outside the SPDK tree, linked statically into a dnv-built target. Everything a mirror and a suspend/re-base pass-through need is public and exported: claims (also keyed shared-writer claims), open by name or UUID, base events, channels, ENOMEM wait, NVMe status both ways, quiesce, resize, timeout, abort, own threads. Correction to the established facts: in 26.09 the in-tree RPC files and the external example use a generated internal header; write decoders by hand. SPDK promises no ABI across releases; rebuild per release.

The pass-through can be built as described: stock raid already quiesces, drops base channels on every thread, releases its claim and later opens another base. But spdk_bdev_quiesce has no timeout and no cancel; parked IO cannot be failed or aborted, keeps a bdev_io from the shared pool, and blocks deletion. I read two defects, not run: reads pass on channels created meanwhile, and emulated write-zeroes can deadlock. A module cannot send DNR, and lvol flattens any chosen status.

Opinion: hold at the top of a volume, swap below while idle. Under an lvstore a hold can only wait, never fail, so the author's offline mirror replacement should be one in-process operation with a deadline well under the host's 30 s timeout. Nothing here forces a fork.

SPDK paths are relative to spdk-26.09.

## Findings

### Q1-build. Q1: How is a bdev module with its own JSON-RPC methods built outside the tree and linked into an application?

**Answer.** Compile the module against the installed public headers into its own .a or .so, then link an application of your own with the SPDK libraries that pkg-config lists (spdk_event, spdk_event_bdev, spdk_env_dpdk, plus --static spdk_syslibs). The module and its RPC methods register through constructors (SPDK_BDEV_MODULE_REGISTER, SPDK_RPC_REGISTER), so a static link must wrap the module and the SPDK archives in -Wl,--whole-archive, and a shared link needs -Wl,--no-as-needed. test/external_code builds and runs a passthru copy both ways (SPDK configured --with-shared, then --without-shared). The application is your own main; app/spdk_tgt/spdk_tgt.c is 106 lines. rpc.py reaches outside methods with --plugin. I found nothing about loading a module into the stock spdk_tgt.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Both modules can live in a dnv repository and be linked into a dnv-built target binary. Static linking against one pinned SPDK release is simplest; a later core patch changes only which SPDK tree is linked.

**Evidence.**

- `doc/pkgconfig.md` lines 23-24

  ~~~
  Note that SPDK libraries use constructor functions liberally, so you must surround
  the library list with extra linker options to ensure these functions are not dropped
  ~~~

- `test/external_code/hello_world/Makefile` lines 40-42

  ~~~
  -Wl,--whole-archive,-Bstatic -lpassthru_external $(SPDK_DPDK_LIB)
  ~~~

- `include/spdk/rpc.h` lines 118-122

  ~~~
  static void __attribute__((constructor(1000))) rpc_register_##func(void)
  ~~~

- `doc/bdev_module.md` lines 145

  ~~~
  A User can build their own bdev module and application on top of existing SPDK libraries.
  ~~~


### Q1-internal-headers. Q1: Do the in-tree raid and passthru modules need anything from spdk_internal headers that an outside module could not get?

**Answer.** Yes in 26.09, so the established fact needs a correction, but nothing an outside module needs. The RPC files of passthru, raid and the external example include spdk_internal/rpc_autogen.h, which the build generates from schema/schema.yaml; only include/spdk is installed. bdev_raid.c also includes spdk_internal/trace_defs.h for its trace IDs. Outside the tree: write the decoders by hand with spdk/json.h, spdk/jsonrpc.h and spdk/rpc.h, and skip the tracepoints. The data-path code of both modules uses public headers only and touches no internal field. The external example's RPC file includes the generated header and also defines the same decoder arrays by hand; I expect it not to build against an installed SPDK (not built here).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Do not copy the 26.09 example's RPC file. Hand-written decoders keep the modules independent of SPDK's schema generator, which covers only SPDK's own methods.

**Evidence.**

- `test/external_code/passthru/vbdev_passthru_rpc.c` lines 12

  ~~~
  #include "spdk_internal/rpc_autogen.h"
  ~~~

- `include/Makefile` lines 9

  ~~~
  HEADERS := $(shell find $(SPDK_ROOT_DIR)/include/spdk/ -name '*.h')
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 16

  ~~~
  #include "spdk_internal/trace_defs.h"
  ~~~

- `include/spdk_internal/rpc_autogen.h.jinja2` lines 7-9

  ~~~
   * WARNING: This file is auto-generated.
   * Do NOT edit this file manually.
   * Generated by scripts/genrpc.py.
  ~~~


### Q1-stability. Q1: What does SPDK promise about bdev_module.h between releases, and how often did the module-facing API change?

**Answer.** No binary promise: 'no guarantees ... of ABI compatibility between two major SPDK releases'; only point releases of an LTS keep the ABI. libspdk_bdev is at SO_VER 20. A removal needs a deprecation notice of at least one release; there are three releases a year. struct spdk_bdev and struct spdk_bdev_io are public and compiled into the module, so rebuild for every release. From v23.01 to v26.09 the bdev sections are mostly additions. Changes that touch a virtual bdev's source: v23.05 removed ext_opts from spdk_bdev_io, v26.01 removed spdk_bdev_io_get_aux_buf, v26.05 enforces register and unregister on the app thread and moved in-tree RPC decoders to generated code, v27.01 will remove get_memory_domains.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Staying out of tree costs a rebuild and a few small edits per release, far less than carrying raid patches on a branch. Pin an LTS release if point-release ABI stability matters.

**Evidence.**

- `doc/libraries.md` lines 134

  ~~~
  There are currently no guarantees in SPDK of ABI compatibility between two major SPDK releases.
  ~~~

- `deprecation.md` lines 13

  ~~~
  ABI cannot be removed without providing deprecation notice for at least single SPDK release.
  ~~~

- `CHANGELOG.md` lines 1399-1400

  ~~~
  Removed `spdk_bdev_ext_io_opts` from `spdk_bdev_io` and replaced it with fields that were missing in
  `spdk_bdev_io`.
  ~~~

- `CHANGELOG.md` lines 496

  ~~~
  Removed the deprecated `spdk_bdev_io_get_aux_buf()` and `spdk_bdev_io_put_aux_buf()` APIs.
  ~~~

- `lib/bdev/Makefile` lines 10

  ~~~
  SO_VER := 20
  ~~~


### Q2-facilities-1. Q2: Are claims, open by name/alias/UUID, base events, channels, the ENOMEM wait queue and ext IO options public and exported?

**Answer.** All public and exported. Claims: spdk_bdev_module_claim_bdev / spdk_bdev_module_release_bdev (exclusive), and spdk_bdev_module_claim_bdev_desc with READ_MANY_WRITE_ONE, READ_MANY_WRITE_NONE or READ_MANY_WRITE_SHARED plus shared_claim_key, released when the descriptor closes. So 'one exclusive write claim' is incomplete: keyed shared-writer claims exist, though no in-tree module uses them. Open by name, alias or UUID string: spdk_bdev_open_ext, spdk_bdev_open_async (the UUID is registered as an alias). REMOVE and RESIZE arrive through the open callback, on the opening thread. Channels: spdk_io_device_register, spdk_get_io_channel, spdk_for_each_channel, spdk_bdev_for_each_channel. ENOMEM: spdk_bdev_queue_io_wait. Ext options: spdk_bdev_readv_blocks_ext / spdk_bdev_writev_blocks_ext; a virtual bdev copies the base's metadata and DIF geometry at registration and passes memory domain, metadata buffer and DIF flags down, as passthru does.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror and the pass-through have the building blocks. A keyed shared claim would let several gate bdevs of one module sit on one base (per-CN gates on a disk node), but that path has only unit tests upstream.

**Evidence.**

- `include/spdk/bdev_module.h` lines 197-198

  ~~~
   * Any number of writers with matching shared_claim_key. After the first writer establishes
   * a claim, future aspiring writers should open read-only and pass the read-only descriptor.
  ~~~

- `lib/bdev/bdev.c` lines 8527-8530

  ~~~
  /* Add the UUID alias only if it's different than the name */
  ~~~

- `include/spdk/bdev.h` lines 494-495

  ~~~
   * asynchronous event such as bdev removal. This will always be called on the
   * same thread that spdk_bdev_open_ext() was called on. In case of removal event
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 224-226

  ~~~
  opts->memory_domain = bdev_io->u.bdev.memory_domain;
  opts->memory_domain_ctx = bdev_io->u.bdev.memory_domain_ctx;
  opts->metadata = bdev_io->u.bdev.md_buf;
  ~~~

- `lib/bdev/spdk_bdev.map` lines 155

  ~~~
  spdk_bdev_module_claim_bdev_desc;
  ~~~


### Q2-facilities-2. Q2: Are NVMe status read/complete, quiesce, block count change, per-descriptor timeout, abort, own threads/pollers and config hooks public and exported?

**Answer.** All public and exported. Status of a failed base IO: spdk_bdev_io_get_nvme_status (cdw0, status type, status code). Complete with a chosen status: spdk_bdev_io_complete_nvme_status; with the base IO's: spdk_bdev_io_complete_base_io_status. Quiesce: spdk_bdev_quiesce, spdk_bdev_quiesce_range and the two unquiesce calls. Block count: spdk_bdev_notify_blockcnt_change (refuses to shrink while a descriptor is open). Timeout: spdk_bdev_set_timeout, in seconds, checked by a 1 s poller; it only reports. Abort: spdk_bdev_abort, by callback argument and channel. Own thread and pollers: spdk_thread_create and SPDK_POLLER_REGISTER, as raid's rebuild does. Config: config_json in the module, write_config_json and dump_info_json per bdev.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** A mirror can read a leg's status code, bound leg IO with its own timeout, abort it, grow itself and run resync on its own thread without touching SPDK. Timeout granularity is one second; finer bounds must come from bdev_nvme.

**Evidence.**

- `lib/bdev/spdk_bdev.map` lines 203-205

  ~~~
  spdk_bdev_quiesce;
  	spdk_bdev_unquiesce;
  	spdk_bdev_quiesce_range;
  ~~~

- `lib/bdev/bdev.c` lines 5801-5803

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.open_descs) &&
  	    bdev->blockcnt > size) {
  		ret = -EBUSY;
  ~~~

- `lib/bdev/bdev.c` lines 4534

  ~~~
  desc->io_timeout_poller = SPDK_POLLER_REGISTER(bdev_poll_timeout_io, desc, SPDK_SEC_TO_USEC);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3146

  ~~~
  thread = spdk_thread_create(thread_name, NULL);
  ~~~


### Q2-missing. Q2: What would a mirror need that is internal only or does not exist?

**Answer.** Nothing a mirror needs is internal-only, but five things do not exist for any module. (1) The DNR bit: the bdev layer stores only cdw0, status type and status code. (2) A write-only range lock: bdev_lock_lba_range is static, and the public quiesce holds reads too. (3) Any hold on IO parked by a quiesce: a module cannot fail, abort, count or time it out, and cannot withdraw a quiesce that is still draining. (4) Refreshing the cached IO-type mask after registration. (5) The sender: a bdev_io carries no host identity. A mirror keeps its own region state and in-flight counts, as dm-raid1 does, so (2) costs nothing.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** From this area only DNR, and status across lvol (see the error-mode finding), would need a core patch, and only if the design wants them. The rest is module code.

**Evidence.**

- `lib/bdev/bdev.c` lines 8309-8311

  ~~~
  bdev_io->internal.error.nvme.cdw0 = cdw0;
  	bdev_io->internal.error.nvme.sct = sct;
  	bdev_io->internal.error.nvme.sc = sc;
  ~~~

- `lib/bdev/bdev.c` lines 435

  ~~~
  static int bdev_lock_lba_range(struct spdk_bdev_desc *desc, struct spdk_io_channel *_ch,
  ~~~

- `lib/bdev/bdev.c` lines 8541

  ~~~
  bdev->io_type_supported |= (1u << (uint32_t)io_type);
  ~~~


### Q3-what-is-held. Q3: Which IO types does spdk_bdev_quiesce() queue and which pass, where does queued IO wait, and what is the hot-path cost?

**Answer.** Held: READ, COMPARE, FLUSH and SEEK (for a quiesce only), WRITE, WRITE_UNCORRECTABLE, UNMAP, WRITE_ZEROES, ZCOPY, COPY, COMPARE_AND_WRITE, ZONE_APPEND, and every NVMe IO passthrough. Passing: RESET (it never goes through the check), ABORT, NVME_ADMIN, zone management, NSSR, and children of a split parent that was already admitted. Held IO waits on the bdev channel's io_locked list, above the module: it is not in io_submitted and the module's submit_request never sees it. Channels are locked one after another, so IO still flows on later channels until the iteration reaches them. With nothing quiesced the cost is one list-empty test per IO.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** A quiesce is a hold above the module, not inside it. The module gets no say over held IO, and resets still arrive, so a gate must complete a reset itself when it has no base.

**Evidence.**

- `lib/bdev/bdev.c` lines 3797-3799

  ~~~
  case SPDK_BDEV_IO_TYPE_FLUSH:
  		if (!range->quiesce) {
  			return false;
  ~~~

- `lib/bdev/bdev.c` lines 3860

  ~~~
  if (!bdev_io->internal.f.child_io && !TAILQ_EMPTY(&ch->locked_ranges)) {
  ~~~

- `lib/bdev/bdev.c` lines 3865

  ~~~
  TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
  ~~~

- `lib/bdev/bdev.c` lines 7298

  ~~~
  bdev_start_reset(bdev_io);
  ~~~


### Q3-drain. Q3: How is the drain detected, how often is it polled, and what happens when IO below never completes?

**Answer.** Per channel, on its own thread: the code walks io_submitted; if a counted IO is still there it re-arms a 100-microsecond poller, otherwise it moves to the next channel; the callback fires after the last channel. There is no timeout. If IO below never completes, the poller runs for ever and the callback never comes. The quiesce cannot be withdrawn either: unquiesce searches only ranges whose lock has finished and returns -EINVAL before that. dm can back out here: its wait is interruptible and then undone. So the bound must come from below (bdev_nvme timeouts) or from the module's own spdk_bdev_set_timeout plus abort or reset of the base.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Before either module relies on a quiesce, every base IO needs a time bound. Otherwise one silent leg freezes the mirror or the gate for good, as with stock raid.

**Evidence.**

- `lib/bdev/bdev.c` lines 10842

  ~~~
  ctx->poller = SPDK_POLLER_REGISTER(bdev_lock_lba_range_check_io, i, 100);
  ~~~

- `lib/bdev/bdev.c` lines 11165

  ~~~
  TAILQ_INSERT_TAIL(&module->internal.quiesced_ranges, range, tailq_module);
  ~~~

- `lib/bdev/bdev.c` lines 11220-11222

  ~~~
  if (range == NULL) {
  			SPDK_ERRLOG("The range to unquiesce was not found.\n");
  			return -EINVAL;
  ~~~

- `linux-7.3:drivers/md/dm.c` lines 3042-3044

  ~~~
  /* were we interrupted ? */
  	if (r < 0) {
  		dm_queue_flush(md);
  ~~~


### Q3-reset-abort-unregister. Q3: How do reset, abort and unregister behave while quiesced; may unquiesce come from another thread; what about nested or repeated quiesce?

**Answer.** Reset: it bypasses the check and reaches submit_request while quiesced; it aborts IO waiting for memory, buffers or QoS, but not parked IO; while it runs, new reads and writes from the target complete ABORTED instead of parking. Abort: it searches io_submitted only, so a parked IO is not found and the abort fails. Unregister: deferred until every range is unlocked, so a bdev left quiesced cannot be deleted and would block shutdown. Unquiesce from another thread: the code does not check, the header is silent, raid uses the app thread for both, the unit tests use one thread. A second quiesce is not nested: it is queued and its callback fires after the first unquiesce. spdk_bdev_unquiesce matches the range (0, current block count), so it fails if the size changed meanwhile.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Do both calls on the app thread, resize only after unquiesce, never nest, and unquiesce everything in the module's fini_start. A held bdev cannot be torn down, so a volume delete must resume first.

**Evidence.**

- `lib/bdev/bdev.c` lines 7209-7210

  ~~~
  bdev_abort_all_nomem_io(channel);
  	bdev_abort_all_buf_io(mgmt_channel, channel);
  ~~~

- `lib/bdev/bdev.c` lines 7807-7808

  ~~~
  /* The case the no target I/O was found is failure. */
  			parent_io->internal.status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `lib/bdev/bdev.c` lines 8766-8767

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.locked_ranges)) {
  		/* Unregister will be continued after all ranges are unlocked. */
  ~~~

- `lib/bdev/bdev.c` lines 10957

  ~~~
  TAILQ_INSERT_TAIL(&bdev->internal.pending_locked_ranges, &ctx->range, tailq);
  ~~~

- `lib/bdev/bdev.c` lines 11259

  ~~~
  return _spdk_bdev_quiesce(bdev, module, 0, bdev->blockcnt, cb_fn, cb_arg, true);
  ~~~


### Q3-pool. Q3: Where do the queued bdev_io structures come from, and what does the NVMe-oF target do when that pool runs out?

**Answer.** Each parked IO keeps its spdk_bdev_io from the single process-wide pool (default 65,535; 256 cached per thread; set with bdev_set_options). When a thread cannot get one, the submit call returns -ENOMEM; the NVMe-oF target then queues the request with spdk_bdev_queue_io_wait and resubmits it when a bdev_io is freed on that thread. It does not fail the command. While a waiter exists on a thread, nobody on that thread may take from the pool, so other bdevs served there stall behind it. One parked host command holds one bdev_io per layer down to the hold; with the TCP defaults one controller can have about 16,000 commands outstanding (127 IO queues of depth 128).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Holds must be short or the pool sized for them; a held busy volume can stall unrelated volumes on the same node. Holding in the target (namespace pause) avoids this because no bdev_io is taken.

**Evidence.**

- `lib/bdev/bdev.c` lines 42-43

  ~~~
  #define SPDK_BDEV_IO_POOL_SIZE			(64 * 1024 - 1)
  #define SPDK_BDEV_IO_CACHE_SIZE			256
  ~~~

- `lib/bdev/bdev.c` lines 2699-2700

  ~~~
   * Don't try to look for bdev_ios in the global pool if there are
  		 * waiters on bdev_ios - we don't want this caller to jump the line.
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 469-471

  ~~~
  if (rc == -ENOMEM) {
  			nvmf_bdev_ctrl_queue_io(req, bdev, ch, nvmf_ctrlr_process_io_cmd_resubmit, req);
  			return SPDK_NVMF_REQUEST_EXEC_STATUS_ASYNCHRONOUS;
  ~~~

- `lib/nvmf/tcp.c` lines 41-43

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_MAX_QPAIRS_PER_CTRLR 128
  ~~~


### Q3-defects. Q3: Are there defects in the quiesce path that a module leaning on it would meet?

**Answer.** Two, both read in the code and not run. (1) A channel created while a quiesce is active copies the range without its quiesce flag, so on that channel reads, compares, flushes and seeks are not held and may be in flight when the callback fires; writes are held. (2) If the module has no native WRITE_ZEROES, the bdev layer emulates it with writes that are not marked as children. A write-zeroes large enough to be split in more than eight parts (over 8 MiB by default) that is in flight when a quiesce starts then waits for writes the quiesce has parked, and the quiesce waits for it: neither ends. The quiesce unit tests run on one thread.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** The gate cannot trust the callback alone: it needs per-channel state and must cope with IO that reaches it while it has no base. Both modules should implement WRITE_ZEROES themselves. Stock raid lacks it, one more reason to leave it. Both fixes are small and worth sending upstream.

**Evidence.**

- `lib/bdev/bdev.c` lines 4668-4670

  ~~~
  new_range->length = range->length;
  		new_range->offset = range->offset;
  		new_range->locked_ctx = range->locked_ctx;
  ~~~

- `lib/bdev/bdev.c` lines 10889

  ~~~
  range->quiesce = ctx->range.quiesce;
  ~~~

- `lib/bdev/bdev.c` lines 4086-4087

  ~~~
  if (cb == bdev_io_split_done) {
  		bdev_io->internal.f.child_io = true;
  ~~~

- `lib/bdev/bdev.c` lines 10140-10144

  ~~~
  bdev_write_zero_buffer_done, bdev_io);
  ~~~

- `lib/bdev/bdev.c` lines 3537

  ~~~
  while (remaining && (num_children_reqs < SPDK_BDEV_MAX_CHILDREN_UNMAP_WRITE_ZEROES_REQS)) {
  ~~~


### Q4-allowed. Q4: Is there anything in the bdev layer against a registered virtual bdev closing its base descriptor and later opening another base? Which precedents exist?

**Answer.** Nothing. The bdev layer keeps no link from a virtual bdev to its base (spdk_vbdev_register was removed in v21.04); a claim sits on the base and names only the module or the descriptor. Stock raid already does it: under spdk_bdev_quiesce it drops the member's channel on every thread, releases the claim, closes the descriptor and unquiesces, and bdev_raid_add_base_bdev later opens and claims another bdev. Other precedents: bdev_nvme adds and deletes IO paths per channel under a registered bdev, and the blobstore swaps an external-snapshot device under frozen IO (spdk_blob_set_esnap_bs_dev). The stock passthru does the opposite: it unregisters itself when its base goes, which would pull the lvstore or namespace above.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The suspend, release, re-attach flow the author describes is allowed and has a working model in the tree. Start from raid's member-removal path, not from the passthru's hot-remove path.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2135-2136

  ~~~
  spdk_for_each_channel(base_info->raid_bdev, raid_bdev_channel_remove_base_bdev, base_info,
  			      raid_bdev_channels_remove_base_bdev_done);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 450-451

  ~~~
  spdk_bdev_module_release_bdev(spdk_bdev_desc_get_bdev(base_info->desc));
  	spdk_bdev_close(base_info->desc);
  ~~~

- `lib/blob/blobstore.c` lines 10448

  ~~~
  SPDK_NOTICELOG("blob 0x%" PRIx64 ": hotplugged back_bs_dev\n", blob->id);
  ~~~

- `module/bdev/passthru/vbdev_passthru.c` lines 581-582

  ~~~
  if (bdev_find == pt_node->base_bdev) {
  			spdk_bdev_unregister(&pt_node->pt_bdev, NULL, NULL);
  ~~~

- `CHANGELOG.md` lines 2511

  ~~~
  Removed the `spdk_vbdev_register` and `spdk_bdev_part_base_construct` from bdev module API.
  ~~~


### Q4-must-handle. Q4: What must be handled when the base is swapped (channels, size, block and metadata format, IO types, boundaries and maximum sizes)?

**Answer.** (1) Channels: put the base channel on every thread with spdk_for_each_channel before closing, close on the opening thread, and let channel creation work with no base. (2) Size: a bdev cannot shrink while open (-EBUSY), so the new base must be at least as large. To grow, unquiesce first, then call spdk_bdev_notify_blockcnt_change: the target tells hosts by itself; an lvstore ignores RESIZE and needs the bdev_lvol_grow_lvstore RPC. (3) Block size, metadata and DIF format: no event announces a change; refuse a base that differs. (4) IO types: cached in a bitmask at registration and never refreshed; advertise a fixed set and refuse a base that lacks one. (5) Boundaries and maximum sizes: leave the gate's fields at zero; the base's own bdev layer splits what the gate submits.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The gate should check a new base against what it advertised (size not smaller, same block and metadata format, same IO types) and refuse otherwise. A silently dropped UNMAP would break the cluster-clearing assumption thin lvols rely on.

**Evidence.**

- `lib/bdev/bdev.c` lines 8540-8541

  ~~~
  if (bdev_module_io_type_supported(bdev, io_type)) {
  			bdev->io_type_supported |= (1u << (uint32_t)io_type);
  ~~~

- `lib/nvmf/subsystem.c` lines 2354-2355

  ~~~
  /* Specify 0 for the nsid here, because we do not need to pause the namespace.
  	 * Namespaces can only be resized bigger, so there is no need to quiesce I/O.
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 164-165

  ~~~
  default:
  		SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1011-1012

  ~~~
  spdk_bdev_update_bs_blockcnt(lvs->bs_dev);
  	spdk_lvs_grow_live(lvs, rpc_bdev_lvol_grow_lvstore_cb, request);
  ~~~


### Q5-lvstore. Q5: What does an lvstore do while its base holds IO for N seconds? Is there any timeout in the blobstore?

**Answer.** Nothing times out. lib/blob, lib/lvol, module/bdev/lvol and module/blob register no poller and have no timeout; the only hit is lvol's reset_io_drain_timeout. Data IO and metadata updates of that lvstore wait, so every lvol RPC on it (create, delete, snapshot, resize) hangs until resume; other lvstores keep working because the app thread itself is not blocked. Failing the held IO is not a way out here: blob_bdev turns any base error into -EIO, lvol turns that into plain FAILED, and a failed metadata write leaves the store inconsistent with no fail-stop (established fact 3).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Under an lvstore a gate may only hold, never fail, and nothing above bounds the hold. So stop host IO at the top first; then the layers below are idle and a swap there holds nothing.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 61-63

  ~~~
  } else {
  		bserrno = -EIO;
  	}
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 871-873

  ~~~
  } else {
  			status = SPDK_BDEV_IO_STATUS_FAILED;
  		}
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1211

  ~~~
  bdev->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;
  ~~~


### Q5-target. Q5: What does the NVMe-oF target do above a held namespace bdev (keep-alive, timers on stuck IO, the 10 s reset path)?

**Answer.** Keep Alive keeps working: it is an admin command, a bdev-level hold does not touch the admin queue, and the handler refreshes last_keep_alive_tick. The target has no timer on a stuck IO. If the host resets or shuts down its controller, after 10 s the target sends spdk_bdev_reset to every namespace bdev; an lvol never passes a reset down, so nothing reaches a gate below it. Target RPCs that pause one namespace (nvmf_subsystem_remove_ns, nvmf_subsystem_set_ns_ana_group, nvmf_ns_add_host, nvmf_ns_remove_host) wait for its IO to drain, so they hang during a hold and later changes to that subsystem queue behind them; nvmf_subsystem_listener_set_ana_state pauses no namespace and still works. A queue pair is not destroyed while it has commands outstanding, so host removal would run into its timeout.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** A bdev-level hold keeps hosts connected, which a subsystem pause does not. But the control plane must not remove the namespace, change its ANA group or remove the host during a hold; flush or resume first.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 4499

  ~~~
  ctrlr->last_keep_alive_tick = spdk_get_ticks();
  ~~~

- `lib/nvmf/ctrlr.c` lines 1301-1302

  ~~~
  SPDK_NOTICELOG("Ctrlr %p resetting NSID %u\n", ctrlr, ns->opts.nsid);
  		spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 959-961

  ~~~
  lvol_reset(struct spdk_bdev_io *bdev_io)
  {
  	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/nvmf/nvmf.c` lines 2098

  ~~~
  draining = (ns_info->io_outstanding > 0);
  ~~~

- `lib/nvmf/nvmf.c` lines 1732-1733

  ~~~
  /* Check for outstanding I/O */
  	if (!TAILQ_EMPTY(&qpair->outstanding)) {
  ~~~


### Q5-host. Q5: What does a Linux host see while the switch holds IO for N seconds?

**Answer.** From the established host facts: nothing visible until the 30 s IO timeout; keep-alive goes on because the target answers it. At 30 s the host tears its connections down and reconnects 10 s later. The held commands are not cancelled; they stay in the target and run at resume, next to the copies the host sends again. Parked lists are released channel by channel, so an old copy can run after a newer write to the same blocks. This last step is my inference; dup_host_policy=restrict_per_listener would refuse the reconnect while the old controller lives. A hold must therefore end, or turn into errors, well inside 30 s.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Every hold needs a deadline well inside the host timeout, and at the deadline the held IO must be failed or released, not left. Keep dup_host_policy=restrict_per_listener as the backstop.

**Evidence.**

- `scratchpad/digest/verify2.txt` lines 66

  ~~~
  non-multipath IO waits and is re-sent after reconnect (up to 5 retries). The first reconnect attempt starts reconnect_delay (10 s) later.
  ~~~

- `lib/bdev/bdev.c` lines 11059

  ~~~
  TAILQ_SWAP(&ch->io_locked, &io_locked, spdk_bdev_io, internal.ch_link);
  ~~~


### Q6-error-mode. Q6: Can a virtual bdev complete queued and new IO with a path-related NVMe status, and does the target pass status type, status code and DNR unchanged to the host?

**Answer.** Yes for type and code, no for DNR. A module can complete any IO with spdk_bdev_io_complete_nvme_status(io, 0, SPDK_NVME_SCT_PATH, code). For IO parked by a quiesce it must first switch to its error mode and then unquiesce; the IO then reaches submit_request and is failed there. The target copies cdw0, status type and status code unchanged. DNR has no field in the bdev layer; the response starts zeroed and the target sets DNR only for its own errors; with ACRE enabled it sets CRD to 1. The status survives only through layers that copy it: lvol and stock raid0 turn it into Internal Device Error. On a CN, bdev_nvme re-sends an error that has no DNR until bdev_retry_count is used up; 0 disables that.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** An error mode with a chosen status belongs in the bdev that is the namespace, at the CN top or the DN export. Per the host facts a path status is re-sent at once without limit, so pair it with an ANA change; set bdev_retry_count to 0 on CNs so a DN's error reaches the mirror at once.

**Evidence.**

- `lib/bdev/bdev.c` lines 8317

  ~~~
  spdk_bdev_io_complete_nvme_status(struct spdk_bdev_io *bdev_io, uint32_t cdw0, int sct, int sc)
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 98-100

  ~~~
  response->cdw0 = cdw0;
  	response->status.sc = sc;
  	response->status.sct = sct;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5490-5491

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  				rsp->status.crd = 1;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1716-1717

  ~~~
  if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
  	    (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  ~~~


### Q7-existing-tools. Q7: What does SPDK already have for pausing IO above a bdev (subsystem and namespace pause, any JSON-RPC that quiesces a bdev)?

**Answer.** spdk_nvmf_subsystem_pause is public and exported but has no RPC of its own; the listener, namespace and ANA RPCs use it inside. It freezes every admin queue of the subsystem (Keep Alive and new Connect commands are queued) and, for one namespace, waits for its IO and then holds new commands in the target before any bdev_io is taken. The keep-alive poller keeps running, so a pause longer than the keep-alive timeout makes the target drop the host. spdk_nvmf_subsystem_remove_ns and spdk_nvmf_subsystem_add_ns_ext are exported too and need the paused state, so an out-of-tree RPC could re-back a namespace without any bdev module (not tried). No JSON-RPC quiesces a bdev: only the raid module calls spdk_bdev_quiesce.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** For short holds at the top (a snapshot across slices, re-backing a namespace) SPDK's own pause is enough if dnv adds an RPC around public calls. It is no tool for long holds or for anything below the target.

**Evidence.**

- `include/spdk/nvmf.h` lines 750-752

  ~~~
   * In a paused state, all admin queues are frozen across the whole subsystem. If
   * a namespace ID is provided, all commands to that namespace are quiesced and incoming
   * commands for that namespace are queued until the subsystem is resumed.
  ~~~

- `lib/nvmf/ctrlr.c` lines 5629-5631

  ~~~
  if (sgroup->state != SPDK_NVMF_SUBSYSTEM_ACTIVE) {
  			/* The subsystem is not currently active. Queue this request. */
  			TAILQ_INSERT_TAIL(&sgroup->queued, req, link);
  ~~~

- `lib/nvmf/ctrlr.c` lines 171-172

  ~~~
  if (now > keep_alive_timeout_tick) {
  		SPDK_NOTICELOG("Disconnecting host %s from subsystem %s due to keep alive timeout.\n",
  ~~~

- `lib/bdev/bdev.c` lines 11189-11191

  ~~~
  if (module != bdev->module) {
  		SPDK_ERRLOG("Bdev does not belong to specified module.\n");
  		return -EINVAL;
  ~~~

- `lib/nvmf/spdk_nvmf.map` lines 34-35, 63-64

  ~~~
  spdk_nvmf_subsystem_add_ns_ext;
  	spdk_nvmf_subsystem_remove_ns;
  ~~~


### Q7-custom-module. Q7: Is a custom module the better tool, and how small can it be if it leans on spdk_bdev_quiesce()?

**Answer.** For a hold of a few seconds at the top of a volume, the target's namespace pause wrapped in a small own RPC is enough and adds no bdev layer. A module-owned bdev is the better tool when the hold may outlast keep-alive, when a status must be chosen, or below the target (DN export, under an lvstore). Leaning on spdk_bdev_quiesce it is about the stock passthru (804 lines plus 80 of RPC) plus what raid needs to drop a member under quiesce (about 110 lines): 1,000 to 1,500 lines by my estimate, with the limits above. Two alternatives stay in public API: hand IO back with status NOMEM (the bdev layer holds it and later IO in order, retries every 10 ms, aborts it on reset, abort or unregister), or queue in the module as dm does.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Build the gate small, but choose the hold mechanism by position: at the top or on a DN export use one that can fail and abort what it holds; inside the mirror, quiesce is fine for short bounded steps.

**Evidence.**

- `include/spdk/bdev_module.h` lines 384-386

  ~~~
   * NOMEM should be returned when a bdev module cannot start an I/O because of
  	 *  some lack of resources.  It may not be returned for RESET I/O.  I/O completed
  	 *  with NOMEM status will be retried after some I/O from the same channel have
  ~~~

- `lib/bdev/bdev.c` lines 3005-3006

  ~~~
  } else {
  		bdev_queue_nomem_io_tail(shared_resource, bdev_io, BDEV_IO_RETRY_STATE_SUBMIT);
  ~~~

- `lib/bdev/bdev.c` lines 1773-1774

  ~~~
  shared_resource->nomem_poller = SPDK_POLLER_REGISTER(bdev_no_mem_poller, shared_resource,
  							10 * SPDK_MSEC_TO_USEC);
  ~~~

- `lib/bdev/bdev.c` lines 2983

  ~~~
  if (bdev_abort_queued_io(&shared_resource->nomem_io, bio_to_abort) ||
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2096-2199

  ~~~
  return spdk_bdev_quiesce(&base_info->raid_bdev->bdev, &g_raid_if,
  ~~~

- `linux-7.3:drivers/md/dm.c` lines 669-675

  ~~~
  bio_list_add(&md->deferred, bio);
  ~~~


## Advice (reader's list)

- Keep both modules out of tree: link them statically into a dnv target binary against one pinned SPDK release, write the RPC decoders by hand, and rebuild and re-run the tests at each SPDK release.
- Hold at the top, swap at the bottom. With one volume per pool, stopping host IO at the namespace (the target's pause for short holds, a top gate for longer ones) idles every layer below, including the lvstore's metadata IO (inferred). A lower layer then only has to change its base while idle, and nothing is ever held in the middle of the blobstore.
- With several slices per volume, the same top hold is what a consistent snapshot needs. Its callback fires after every in-flight write through the volume, and the cluster allocation it caused, has completed (inferred), which also avoids the snapshot-against-allocation race read in the blobstore.
- For mirror member replacement, do not drive suspend, delete, create and resume as separate control-plane RPCs. Make it one RPC that runs inside SPDK with rollback: either the mirror keeps its bdev registered and rebuilds its member set under its own quiesce (this keeps the author's single assemble path and saves a layer), or a gate and mirror pair does the same in one call.
- Never expose a bare suspend that waits for a later RPC. Each hold takes a deadline when it starts and a defined action at the deadline: fail or resume at the top of a volume; under an lvstore only a resume on the old base is safe. dnv's scope document already lists 'suspended with no timer' as a weakness of today's dm fence.
- Keep every hold well under the host's 30 s IO timeout, and bound base IO first (bdev_nvme timeouts), because a quiesce drain has no timeout and cannot be withdrawn.
- In both modules: implement WRITE_ZEROES and UNMAP natively, advertise a fixed IO-type set, keep per-channel state and in-flight counts, complete RESET locally when there is no base, change the block count only after unquiesce, release everything in fini_start, and attach bases by RPC since auto-examine must be off.
- Where held IO must be failed, aborted or counted (top gate, DN export), use the NOMEM hand-back or a module-owned queue. Keep spdk_bdev_quiesce for short internal steps of the mirror (member swap, resync windows), which is how stock raid uses it.
- Size bdev_io_pool_size for the worst simultaneous holds, run one hold at a time per node, and send upstream (or carry as two tiny patches) the quiesce flag for channels created during a quiesce and the child marking of emulated write-zeroes writes.

## Risks (reader's list)

- A hold whose resume never comes (agent crash, lost RPC): IO is held without end, the bdev cannot be deleted, and shutdown would hang. Nothing in SPDK times it out.
- A hold longer than the host IO timeout: the host reconnects and re-sends while the old commands are still parked; at resume an old write can land after a newer one (inferred).
- A stuck drain: spdk_bdev_quiesce has no timeout and no cancel, so one base IO that never completes freezes the bdev for good.
- An error mode below an lvstore: the status is flattened to Internal Device Error on the way up, and failed metadata writes hit the blobstore's weak error path (established fact 3).
- Pool pressure: a long hold of a busy volume can drain the process-wide bdev_io pool and stall other volumes on the node.
- Two bdev-layer defects, read and not run: reads slip through on channels created during a quiesce, and emulated write-zeroes can deadlock with a quiesce.
- During a bdev-level hold, target RPCs that pause that namespace hang, and host removal runs into its timeout; later changes to the subsystem queue behind them.
- Thin upstream coverage of the paths these modules would use: quiesce is called only by raid and tested on one thread, keyed shared-writer claims have no in-tree user, and the 26.09 external example leans on a generated internal header.
- No DNR from a module: per the host facts a path status makes a Linux host re-send at once without limit, and a generic status fails upward after five retries. An error mode needs an ANA change beside it.

## Questions the reader could not settle

- Which bdev is the namespace in the new stack (an lvol, a custom stripe, the gate)? It decides where an error mode and abort can work at all.
- How long may a hold last, and what should happen at its deadline at each position (top of volume, DN export, under an lvstore)?
- Does the design need DNR, toward hosts or from DN to CN? That is the only core patch this area suggests, together with status pass-through across lvol.
- On the disk node, is the fence a per-CN gate bdev (keyed shared claim on the side) or host removal in the target? The second needs no module.
- Does a Linux host keep its device when a namespace is removed and re-added with the same NSID and identifiers under one subsystem pause? The target side reads as possible; the host side was not checked.
- Does the 26.09 external passthru example build against an installed SPDK? It needs a build to settle, and I was told not to build.
- Is unquiesce from a thread other than the quiescing one safe? The code has no check, the header says nothing, and no test covers it; avoid it until tested.
