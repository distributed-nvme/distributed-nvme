# Re-check: ticket plumbing claims

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 2: adversarial re-check of round 1 claims against SPDK 26.09 source |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-wf_0ad4a0ba-950.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## Verdicts

### T1.1: confirmed (confidence high)

**Claim as tested.** An NVMe-oF subsystem created with the "passthrough" option accepts only namespace bdevs that report an NVMe namespace ID, which only bdev_nvme bdevs do; a raid bdev supports neither NVMe IO passthrough nor NVMe admin passthrough IO types. So a node whose host-facing namespace is a raid0 bdev cannot forward raw NVMe commands with the passthrough subsystem option. Pointers: lib/nvmf/subsystem.c:2630-2640; module/bdev/nvme/bdev_nvme.c:4730-4740; module/bdev/raid/bdev_raid.c:1050-1072; lib/nvmf/ctrlr.c:5275-5285.

**Correction or qualification.** Holds as worded. Two qualifications. (1) The gate is the bdev's nsid field, not the module type; in this tree only bdev_nvme sets it, so an out-of-tree bdev module could pass. (2) Separately from the subsystem option, the target forwards any I/O opcode it does not handle itself as a raw command to the namespace bdev, unless the transport sets disable_command_passthru. That path also needs the bdev to report NVME_IO, which raid does not, so a raid0 namespace returns Invalid Opcode there too. The conclusion for raid0 stands on both paths.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2635-2637

  ~~~
  ns->passthru_nsid = spdk_bdev_get_nvme_nsid(ns->bdev);
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  	SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `lib/bdev/bdev.c` lines 5518-5520

  ~~~
  spdk_bdev_get_nvme_nsid(struct spdk_bdev *bdev)
  {
  	return bdev->nsid;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4736

  ~~~
  disk->nsid = spdk_nvme_ns_get_id(ns);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1057-1059

  ~~~
  case SPDK_BDEV_IO_TYPE_READ:
  case SPDK_BDEV_IO_TYPE_WRITE:
  	return true;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1066-1067

  ~~~
  default:
  	return false;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5280-5283

  ~~~
  if (ctrlr->subsys->opts.passthrough) {
  	nvmf_request_set_passthru_nsid(req, ns->passthru_nsid);
  	return nvmf_bdev_ctrlr_nvme_passthru_io(bdev, desc, ch, req);
  ~~~

- `lib/bdev/bdev.c` lines 7573-7574

  ~~~
  } else if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_NVME_IO))) {
  	return -ENOTSUP;
  ~~~

- `lib/bdev/bdev.c` lines 7442-7443

  ~~~
  if (spdk_unlikely(!bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_NVME_ADMIN))) {
  	return -ENOTSUP;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5339-5341

  ~~~
  if (spdk_unlikely(qpair->transport->opts.disable_command_passthru)) {
  	goto invalid_opcode;
  }
  ~~~


### T1.2: confirmed (confidence high)

**Claim as tested.** There is no existing carrier for per-write side data from the NVMe-oF target to the NVMe command sent by bdev_nvme through a raid0: (a) struct spdk_bdev_ext_io_opts has only memory domain, metadata, accel sequence, a DIF mask and nvme_cdw12/nvme_cdw13; (b) the target fills cdw12/cdw13 from the host command but not CDW2/CDW3/CDW14; (c) raid0 builds the child IO's options from the memory domain, its context and metadata only, so even cdw12/cdw13 are dropped there; (d) the NVMe driver's normal write path never sets CDW2 or CDW3 and sets CDW14 only for protection information. Pointers: include/spdk/bdev.h:280-312; lib/nvmf/ctrlr_bdev.c:480-525; module/bdev/raid/raid0.c:70-130; lib/bdev/bdev.c:3265-3290; lib/nvme/nvme_ns_cmd.c:200-245; include/spdk/nvme.h:685-715; module/bdev/nvme/bdev_nvme.c:8600-8635.

**Correction or qualification.** Holds for a raid0 namespace. Qualifications: the struct also has size and memory_domain_ctx. With the namespace directly on a bdev_nvme bdev (no raid0, no lvol) a write does carry the host's directive type (4 bits of CDW12) and the whole CDW13 into the outgoing command; reads carry neither. lvol and raid1 drop cdw12/cdw13 just as raid0 does, while the bdev layer's own split keeps them. A whole raw command, CDW2/CDW3/CDW14 included, travels only on the NVMe passthru IO types, which raid and lvol do not support.

**Evidence.**

- `include/spdk/bdev.h` lines 310-312

  ~~~
  union spdk_bdev_nvme_cdw13 nvme_cdw13;
  } __attribute__((packed));
  SPDK_STATIC_ASSERT(sizeof(struct spdk_bdev_ext_io_opts) == 52, "Incorrect size");
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 309-312

  ~~~
  opts->nvme_cdw12.raw = from_le32(&cmd->cdw12);
  /* Get CDW13 values */
  opts->nvme_cdw13.raw = from_le32(&cmd->cdw13);
  ~~~

- `module/bdev/raid/raid0.c` lines 78

  ~~~
  struct spdk_bdev_ext_io_opts	io_opts = {};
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

- `module/bdev/nvme/bdev_nvme.c` lines 8619-8623

  ~~~
  bio->ext_opts.io_flags = flags | SPDK_NVME_IO_FLAGS_DIRECTIVE(cdw12.write.dtype);
  bio->ext_opts.cdw13 = cdw13.raw;
  ~~~

- `include/spdk/nvme.h` lines 706-707

  ~~~
  /** Command dword 13 specific field. */
  uint32_t cdw13;
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 224-226

  ~~~
  case SPDK_NVME_FMT_NVM_PROTECTION_TYPE1:
  case SPDK_NVME_FMT_NVM_PROTECTION_TYPE2:
  	cmd->cdw14 = (uint32_t)lba;
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 233-236

  ~~~
  cmd->cdw12 = lba_count - 1;
  cmd->cdw12 |= (io_flags & SPDK_NVME_IO_FLAGS_CDW12_MASK);
  cmd->cdw13 = cdw13;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 950-952

  ~~~
  lvol_io->ext_io_opts.size = sizeof(lvol_io->ext_io_opts);
  lvol_io->ext_io_opts.memory_domain = bdev_io->u.bdev.memory_domain;
  lvol_io->ext_io_opts.memory_domain_ctx = bdev_io->u.bdev.memory_domain_ctx;
  ~~~


### T1.3: confirmed (confidence high)

**Claim as tested.** In the completion direction, spdk_bdev_io_get_nvme_status() exposes only cdw0, the status code type and the status code (no cdw1); raid0 keeps only success or failure of member IOs and does not pass a member's cdw0 or NVMe status to the parent. Pointers: lib/bdev/bdev.c:8320-8362; include/spdk/bdev_module.h:1050-1062; module/bdev/raid/raid0.c:25-55; module/bdev/nvme/bdev_nvme.c:1070-1085.

**Correction or qualification.** Holds as worded. What follows from it: through raid0 any member error reaches the host as Generic / Internal Device Error with cdw0 0. No bdev, bdev_nvme included, carries DNR or CRD upward, and the target copies only cdw0, sct and sc into its response. The bdev layer's own split copies a child's status and cdw0 to the parent only when the child fails, so a successful child's cdw0 is lost there too. lvol reduces every result to success, no-memory or failed. Only a namespace placed directly on a bdev_nvme bdev returns the remote cdw0, sct and sc to the host.

**Evidence.**

- `lib/bdev/bdev.c` lines 8325

  ~~~
  spdk_bdev_io_get_nvme_status(const struct spdk_bdev_io *bdev_io, uint32_t *cdw0, int *sct, int *sc)
  ~~~

- `include/spdk/bdev_module.h` lines 1057-1061

  ~~~
  uint32_t cdw0;
  uint8_t sct;
  uint8_t sc;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1080

  ~~~
  spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);
  ~~~

- `module/bdev/raid/raid0.c` lines 48-50

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_SUCCESS);
  } else {
  	raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 680

  ~~~
  spdk_bdev_io_complete(bdev_io, status);
  ~~~

- `lib/bdev/bdev.c` lines 8354-8356

  ~~~
  } else {
  	*sct = SPDK_NVME_SCT_GENERIC;
  	*sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `lib/bdev/bdev.c` lines 3615-3617

  ~~~
  if (!success) {
  	parent_io->internal.status = bdev_io->internal.status;
  	parent_io->internal.error = bdev_io->internal.error;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 98-100

  ~~~
  response->cdw0 = cdw0;
  response->status.sc = sc;
  response->status.sct = sct;
  ~~~


### T1.4: confirmed (confidence high)

**Claim as tested.** A reset submitted to an lvol bdev does not reach the bdevs below it: the lvol module's reset handler just completes the request as failed, and the bdev layer may complete a reset without calling the module when outstanding IO drains in time. So "reset the association to the storage below" cannot be done by spdk_bdev_reset() on a slice lvol. Pointers: module/bdev/lvol/vbdev_lvol.c:950-970 and the submit_request switch near 1000-1100; lib/bdev/bdev.c:7100-7145.

**Correction or qualification.** Holds as worded. Detail: lvol bdevs set a 5 second drain time. If no IO is outstanding on the lvol's channels, at once or within 5 seconds, the bdev layer completes the reset as success without calling the module. If IO is still outstanding after 5 seconds it calls the lvol handler, which fails the reset. Neither path touches the lvstore's base bdev, and the blobstore device interface (struct spdk_bs_dev) has no reset operation. By contrast a raid bdev does send a reset to every member, and bdev_nvme resets its controllers.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 959-961

  ~~~
  lvol_reset(struct spdk_bdev_io *bdev_io)
  {
  	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 990-991

  ~~~
  case SPDK_BDEV_IO_TYPE_RESET:
  	lvol_reset(bdev_io);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1211

  ~~~
  bdev->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;
  ~~~

- `include/spdk/bdev_module.h` lines 37

  ~~~
  #define SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE 5
  ~~~

- `lib/bdev/bdev.c` lines 7134-7137

  ~~~
  "Skipping reset for underlying device of bdev: %s - no outstanding I/O.\n",
  /* Mark the completion status as a SUCCESS and complete the reset. */
  spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_SUCCESS);
  ~~~

- `lib/bdev/bdev.c` lines 7122-7124

  ~~~
  /* If outstanding IOs are still present and reset_io_drain_timeout
   * seconds passed, start the reset. */
  bdev_io_submit_reset(bdev_io);
  ~~~

- `lib/bdev/bdev.c` lines 7176-7178

  ~~~
  if (bdev->reset_io_drain_timeout == 0) {
  	bdev_io_submit_reset(bdev_io);
  	return;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 799-800

  ~~~
  ret = spdk_bdev_reset(base_info->desc, base_ch,
  		      raid_base_bdev_reset_complete, raid_io);
  ~~~


### T1.5: partly_correct (confidence high)

**Claim as tested.** When a host's queue pair disconnects, the target does not cancel requests already submitted to the bdev layer; it waits for them, and they are applied. The target has no check for a command identifier that is still outstanding on a queue being used again. Pointers: lib/nvmf/nvmf.c:1690-1745; lib/nvmf/ctrlr.c:5355-5370, 5749-5781, 4075-4090; search lib/nvmf for COMMAND_ID_CONFLICT.

**Correction or qualification.** True for a plain disconnect: the target defers destroying the qpair until qpair->outstanding is empty, never calls spdk_bdev_abort, and (TCP) frees each request without a response, so submitted writes run on. Missing: (1) after a host-requested controller reset or shutdown, if I/O qpairs have not drained in 10 s and the admin queue is still connected, the target sends spdk_bdev_reset to every namespace bdev. (2) There is no command identifier check, but one queue cannot be used again while its old commands are outstanding: an I/O Connect for a (cntlid, qid) still in the controller's qpair_mask is re-checked once after 1 ms, then rejected, and the bit clears only after the old qpair has drained. A new association gets a new controller; only the optional dup_host_policy (off by default) refuses that.

**Evidence.**

- `lib/nvmf/nvmf.c` lines 1733-1735

  ~~~
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  	SPDK_DTRACE_PROBE2_TICKS(nvmf_poll_group_drain_qpair, qpair, spdk_thread_get_id(group->thread));
  	qpair->state_cb = _nvmf_qpair_destroy;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5363-5364

  ~~~
  if (TAILQ_EMPTY(&qpair->outstanding)) {
  	qpair->state_cb(qpair->state_cb_arg, 0);
  ~~~

- `lib/nvmf/tcp.c` lines 3049-3054

  ~~~
  /* If the qpair is not active, we need to abort the outstanding requests. */
  if (!spdk_nvmf_qpair_is_active(&tqpair->qpair)) {
  	nvmf_tcp_req_set_state(tcp_req, TCP_REQUEST_STATE_COMPLETED);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 1058

  ~~~
  rc = spdk_bdev_abort(desc, ch, req_to_abort, nvmf_bdev_ctrlr_complete_abort_cmd, req);
  ~~~

- `lib/nvmf/ctrlr.c` lines 1301-1302

  ~~~
  SPDK_NOTICELOG("Ctrlr %p resetting NSID %u\n", ctrlr, ns->opts.nsid);
  spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);
  ~~~

- `lib/nvmf/ctrlr.c` lines 1375-1376

  ~~~
  ctrlr->cc_timeout_timer = SPDK_POLLER_REGISTER(nvmf_ctrlr_cc_timeout, ctrlr,
  			  NVMF_CC_RESET_SHN_TIMEOUT_IN_MS * 1000);
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 54

  ~~~
  #define NVMF_CC_RESET_SHN_TIMEOUT_IN_MS	10000
  ~~~

- `lib/nvmf/ctrlr.c` lines 299-304

  ~~~
  if (spdk_bit_array_get(ctrlr->qpair_mask, qpair->qid)) {
  	SPDK_ERRLOG("Got I/O connect with duplicate QID %u (cntlid:%u)\n",
  	rsp->status.sc = SPDK_NVME_SC_INVALID_QUEUE_IDENTIFIER;
  ~~~

- `lib/nvmf/nvmf.c` lines 1560

  ~~~
  spdk_bit_array_clear(ctrlr->qpair_mask, qpair_ctx->qid);
  ~~~

- `lib/nvmf/subsystem.c` lines 3012-3016

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
      spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  	return -EEXIST;
  ~~~

- `lib/nvmf/tcp.c` lines 1896

  ~~~
  tcp_req = nvmf_tcp_req_get(tqpair);
  ~~~

- `lib/nvme/nvme_qpair.c` lines 326

  ~~~
  { SPDK_NVME_SC_COMMAND_ID_CONFLICT, "COMMAND ID CONFLICT" },
  ~~~


### T1.6: confirmed (confidence high)

**Claim as tested.** The functions and options the ticket spec names for its implementation exist in this tree with the described roles: spdk_nvmf_request_exec() (request joins qpair->outstanding), _nvmf_request_complete() (sets rsp->cid before the transport sends; sets CRD=1 for errors without DNR when ACRE is enabled), nvmf_ctrlr_process_io_cmd() (ANA check, then reservation check, then dispatch), spdk_nvmf_set_custom_admin_cmd_hdlr(), the nvmf_set_crdt RPC (startup-only), the transport option disable_command_passthru, and bdev_nvme's bdev_retry_count (default 3) and enable_flush (default false). Pointers: lib/nvmf/ctrlr.c:5195-5300, 5449-5550, 5749-5790; module/event/subsystems/nvmf/nvmf_rpc.c:180-210; lib/nvmf/transport.c:850-865; module/bdev/nvme/bdev_nvme.c:280-300.

**Correction or qualification.** All exist as described. Qualifications: _nvmf_request_complete() is static and nvmf_ctrlr_process_io_cmd() is internal to lib/nvmf, so changing them means patching the library; the only public command hook is the admin handler, one process-wide table per opcode, with none for I/O commands. CRD is set only if the host enabled ACRE with Set Features; SPDK's own initiator never does, so an SPDK relay gets no CRD. disable_command_passthru does not affect passthrough subsystems. enable_flush only matters when the remote controller reports a write cache. spdk_nvmf_request_exec() adds to outstanding only after the subsystem and qpair state checks; requests for a paused namespace go to sgroup->queued instead.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5767-5768

  ~~~
  /* Place the request on the outstanding list so we can keep track of it */
  TAILQ_INSERT_TAIL(&qpair->outstanding, req, link);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5448-5449

  ~~~
  static void
  _nvmf_request_complete(void *ctx)
  ~~~

- `lib/nvmf/ctrlr.c` lines 5463

  ~~~
  rsp->cid = req->cmd->nvme_cmd.cid;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5490-5492

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  	rsp->status.crd = 1;
  }
  ~~~

- `lib/nvmf/ctrlr.c` lines 5549

  ~~~
  nvmf_transport_req_complete(req);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5241-5242

  ~~~
  ana_state = nvmf_ctrlr_get_ana_state(ctrlr, ns->anagrpid);
  if (spdk_unlikely(ana_state != SPDK_NVME_ANA_OPTIMIZED_STATE &&
  ~~~

- `lib/nvmf/ctrlr.c` lines 5254

  ~~~
  if (nvmf_ns_reservation_request_check(ns_info, ctrlr, req)) {
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 492

  ~~~
  int nvmf_ctrlr_process_io_cmd(struct spdk_nvmf_request *req);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5784-5786

  ~~~
  spdk_nvmf_set_custom_admin_cmd_hdlr(uint8_t opc, spdk_nvmf_custom_cmd_hdlr hdlr)
  {
  	g_nvmf_custom_admin_cmd_hdlrs[opc].hdlr = hdlr;
  ~~~

- `module/event/subsystems/nvmf/nvmf_rpc.c` lines 208

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_crdt", rpc_nvmf_set_crdt, SPDK_RPC_STARTUP)
  ~~~

- `lib/nvmf/transport.c` lines 859

  ~~~
  opts_local.disable_command_passthru = false;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5339-5341

  ~~~
  if (spdk_unlikely(qpair->transport->opts.disable_command_passthru)) {
  	goto invalid_opcode;
  }
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 285

  ~~~
  .bdev_retry_count = 3,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 299

  ~~~
  .enable_flush = false,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3442-3443

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) {
  	bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `lib/nvmf/ctrlr.c` lines 2217-2218

  ~~~
  } else if (host_behavior->acre == 1) {
  	ctrlr->acre_enabled = true;
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 1071

  ~~~
  if (!ctrlr->cdata.ctratt.elbas) {
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 1089

  ~~~
  host->lbafee = 1;
  ~~~


## Other findings of this reader

- Raw commands can reach a namespace bdev without the subsystem passthrough option: nvmf_ctrlr_process_io_cmd() sends every I/O opcode it does not handle itself (and every command of a KV namespace) whole, all CDWs included, to the bdev via spdk_bdev_nvme_iov_passthru_md() (lib/nvmf/ctrlr.c:5338-5345, lib/nvmf/ctrlr_bdev.c:970). The bdev must report NVME_IO; in-tree only bdev_nvme and kvmalloc do. KV commands already carry their key in CDW2/3/14/15 this way (lib/nvme/nvme_kv.c:27-31). A purpose-built bdev module, not raid0 or lvol, could receive a ticketed vendor opcode unchanged.
- Retry delay between two SPDK nodes does not work as shipped. SPDK's NVMe driver never enables ACRE: it sends Host Behavior Support only when the controller reports ELBAS and sets only lbafee (lib/nvme/nvme_ctrlr.c:1071-1089), and the SPDK target does not report ELBAS. So the target never sets CRD for an SPDK initiator. bdev_nvme also reads the delay as cdata->crdt[cpl->status.crd] (module/bdev/nvme/bdev_nvme.c:1687), so CRD=1 selects the value configured as crdt2, not crdt1 (the unit test sets crdt[1] for crd=1).
- One host write is not one wire command. The bdev layer splits writes at raid0 strip and lvol cluster boundaries (module/bdev/raid/raid0.c:390-392, module/bdev/lvol/vbdev_lvol.c:1196-1197). The NVMe driver can split again, giving every child the same cdw13 and keeping a child's completion only on error (lib/nvme/nvme_ns_cmd.c:165-167, lib/nvme/nvme_internal.h:1859-1861). bdev_nvme resubmits the same IO on retry (module/bdev/nvme/bdev_nvme.c:1729-1731). A per-write ticket or a per-write counter in the completion has no one-to-one home.
- A submitted write cannot be cancelled on these stacks. spdk_bdev_abort() returns -ENOTSUP unless the namespace bdev reports ABORT (lib/bdev/bdev.c:7832-7833), and raid and lvol do not, so even a host Abort command cannot stop it. Reservation Preempt-and-Abort likewise only waits, up to 10 s, for the preempted host's outstanding IO and then fails with Command Interrupted (lib/nvmf/subsystem.c:4296-4297, 4336-4338, 4355-4361).
- Flush does not pass an lvol. lvol bdevs do not report FLUSH (module/bdev/lvol/vbdev_lvol.c:847-859), a raid bdev reports it only if every member does (module/bdev/raid/bdev_raid.c:1028-1035), and the target answers a host Flush with success when the namespace bdev lacks it (lib/nvmf/ctrlr_bdev.c:709-712). lib/blob/*.c and module/blob/bdev/blob_bdev.c contain no flush call at all. Turning on bdev_nvme's enable_flush therefore does not make a host Flush reach remote namespaces through an lvol or a raid0 with an lvol member.
- raid1 treats any failed member write as a dead member: raid1_write_bdev_io_completion() calls raid_bdev_fail_base_bdev() without looking at the status (module/bdev/raid/raid1.c:56-62), which removes the member (module/bdev/raid/bdev_raid.c:2404-2409). An error status used as a deliberate rejection, for example a refused ticket, below a raid1 would eject that member.
