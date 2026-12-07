# The ticket spec's SPDK code map checked against 26.09, and the plumbing the plan would need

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

All 19 code-map items of the ticket spec hold in SPDK 26.09: every named function and option exists with the stated behaviour, and the spec's own list of missing pieces is accurate. Things it does not mention: nvmf_set_crdt and dup_host_policy are startup-only RPCs; the I/O entry function runs again after -ENOMEM; the TCP transport sends some completions without the completion hook; DSM, Write Zeroes, Copy and fused commands can be masked by configuration.

The trouble is the topology, not the code map. The spec assumes one admission node, a relay that forwards raw commands through a passthrough subsystem, and one NVMe device below that can be reset. The plan has none of these. A passthrough subsystem refuses a raid0 bdev. Stock raid0 drops per-command options on the way down and reduces every result to success or failure on the way up. The NVMe driver cannot set CDW2/3/14 on a normal write. A reset on a thin lvol just fails. One bdev cannot be both a raid0 member and an exported namespace, which the plan needs for every slice. Each slice has its own owner, so a slot needs one ticket per owner.

The design can be built, but as a fork: about 18 existing SPDK files in four libraries plus a new admission module, after a second version of the spec.

## Findings

### A-a. spdk_nvmf_request_exec() in lib/nvmf/ctrlr.c, and where a request joins qpair->outstanding.

**Answer.** Exists at lib/nvmf/ctrlr.c:5749. The request joins qpair->outstanding at 5768, after the subsystem-active and queue-active checks. It is transport independent (called from tcp.c, rdma.c, fc.c, vfio_user.c). Three things the spec does not say: (1) three early-error paths add to the list themselves and complete at once (5644, 5659, 5742); (2) a request parked while a subsystem is paused (5631, 5667) is passed to spdk_nvmf_request_exec() again on resume (nvmf.c:2200), so the hook must sit at 5768, not at the top of the function; (3) on TCP the call comes only after all write data has arrived (tcp.c:3232), so a duplicate-CID check placed there fires late.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the spec's hook point. Adds small care items (hook position, early-error paths). No extra cost beyond the planned target patch.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5767-5768

  ~~~
  /* Place the request on the outstanding list so we can keep track of it */
  TAILQ_INSERT_TAIL(&qpair->outstanding, req, link);
  ~~~

- `lib/nvmf/nvmf.c` lines 2194-2200

  ~~~
  /* Release all queued requests */
  TAILQ_FOREACH_SAFE(req, &sgroup->queued, link, tmp) {
  ~~~

- `lib/nvmf/tcp.c` lines 3232

  ~~~
  spdk_nvmf_request_exec(&tcp_req->req);
  ~~~


### A-b. _nvmf_request_complete(): sets rsp->cid, runs on the queue's thread before the transport sends; where CRD is set when ACRE is on.

**Answer.** Exists at ctrlr.c:5449. It sets rsp->cid at 5463, sets CRD = 1 at 5490-5492 for every error without DNR when ACRE is on, and only then calls nvmf_transport_req_complete() at 5549. It runs on the queue's thread (spdk_thread_exec_msg at 5602). Connect completions pass here too. Two additions: it also runs for the zero-copy start phase, when nothing is sent to the host (5530-5536); and the TCP transport builds some completions itself without calling it (nvmf_tcp_req_set_cpl, tcp.c:2229-2235, used for a bad transfer type, a failed fused pair, a digest error). Those leave the slot unrefreshed, which is safe: an older ticket stays valid. The CRD override needs a small patch at 5490.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports. The spec's statement, including 'CRD = 1 on every error without DNR', is exact in this tree. Small patch.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5463

  ~~~
  rsp->cid = req->cmd->nvme_cmd.cid;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5490-5492

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  	rsp->status.crd = 1;
  ~~~

- `lib/nvmf/ctrlr.c` lines 5602

  ~~~
  spdk_thread_exec_msg(qpair->group->thread, _nvmf_request_complete, req);
  ~~~


### A-c. nvmf_ctrlr_process_io_cmd(): the order of the ANA check, the reservation check and the opcode switch.

**Answer.** Order at ctrlr.c:5205: controller enabled (5225), namespace lookup (5232), ANA (5241-5249), reservation (5254-5258), fused commands (5264-5278), passthrough-subsystem branch (5280-5284), KV (5290), zero-copy (5294-5296), opcode switch (5298). The spec's hook point is right; for a passthrough subsystem it must be before 5280. One pitfall the spec misses: when the bdev layer returns -ENOMEM the request is queued and the whole function runs again for the same request (nvmf_ctrlr_process_io_cmd_resubmit, ctrlr_bdev.c:371-388). An admission hook here must remember that the request was already admitted, or the second run refuses the write against its own seq.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports, with one new pitfall to add to the spec's list. In the plan this function can host the admission check only for relayed writes (see B-4).

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5254

  ~~~
  if (nvmf_ns_reservation_request_check(ns_info, ctrlr, req)) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 5280-5283

  ~~~
  if (ctrlr->subsys->opts.passthrough) {
  	nvmf_request_set_passthru_nsid(req, ns->passthru_nsid);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 384

  ~~~
  rc = nvmf_ctrlr_process_io_cmd(req);
  ~~~


### A-d. The write handlers in lib/nvmf/ctrlr_bdev.c (write, write zeroes, dsm).

**Answer.** All three exist: write at 482, write zeroes at 647, dsm at 884. Only the write handler passes an options struct to the bdev layer (struct spdk_bdev_ext_io_opts, 485-490, call at 520). Write zeroes calls spdk_bdev_write_zeroes_blocks() with no options (683). DSM issues one spdk_bdev_unmap_blocks() per range with no options (852), so the spec's 'accept with one seq or refuse as a whole' cannot be done below the target. Copy (900) and fused compare-and-write (581) also exist. This tree can hide features per transport by configuration: nvmf_create_transport masked_oncs and masked_fuses. That covers Copy and fused, and can hide DSM and Write Zeroes from hosts as well.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Write is the easy case. Write Zeroes and DSM add work at every layer (no options parameter anywhere); masking them first is the cheap route, at the cost of no discard for hosts.

**Evidence.**

- `lib/nvmf/ctrlr_bdev.c` lines 683-684

  ~~~
  rc = spdk_bdev_write_zeroes_blocks(desc, ch, start_lba, num_blocks,
  					   nvmf_bdev_ctrlr_complete_cmd, req);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 852-853

  ~~~
  rc = spdk_bdev_unmap_blocks(desc, ch, lba, lba_count,
  					    nvmf_bdev_ctrlr_unmap_cpl, unmap_ctx);
  ~~~

- `schema/schema.yaml` lines 3634

  ~~~
  description: 'Comma-separated list of ONCS features to mask (disable). Available options: all, nvmcmps, nvmdsmsv, nvmwzsv, reservs, nvmcpys'
  ~~~


### A-e. nvmf_bdev_ctrlr_complete_cmd(), and what spdk_bdev_io_get_nvme_status() returns (cdw0 only?).

**Answer.** nvmf_bdev_ctrlr_complete_cmd() is at ctrlr_bdev.c:71. It copies cdw0, status type and status code from spdk_bdev_io_get_nvme_status() into the response (95-100); DNR and CRD are not taken from the bdev IO. spdk_bdev_io_get_nvme_status() (bdev.c:8325) returns exactly cdw0, sct and sc; the bdev IO stores nothing else (bdev_module.h:1055-1061). No cdw1. cdw0 comes back on success too (8359), and bdev_nvme fills it from the wire (bdev_nvme.c:1080). So the spec's statement is correct. Note: a target sitting directly on a bdev_nvme bdev copies the next hop's cdw0 into the host's completion; the relay must clear it.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Spec statement confirmed. In the plan raid0 sits between target and bdev_nvme and this return channel is lost (see B-5).

**Evidence.**

- `lib/nvmf/ctrlr_bdev.c` lines 95

  ~~~
  spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc);
  ~~~

- `lib/bdev/bdev.c` lines 8359

  ~~~
  *cdw0 = bdev_io->internal.error.nvme.cdw0;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1080

  ~~~
  spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);
  ~~~


### A-f. Subsystem option 'passthrough', nvmf_bdev_ctrlr_nvme_passthru_io(), spdk_bdev_nvme_iov_passthru_md(); does it split large IO; what bdevs does a passthrough subsystem accept; can the spec's passthrough route be used when the relay exports a raid0 bdev?

**Answer.** The option exists (nvmf.h:228-229, RPC parameter 'passthrough'). With it every I/O command is forwarded raw (ctrlr.c:5280-5284, ctrlr_bdev.c:965-971, bdev.c:7551), and namespace-directed admin commands too (ctrlr.c:4598). No split: bdev_nvme returns -EINVAL above the transfer limit (bdev_nvme.c:8996-8999). Restriction: the namespace bdev must report an NVMe namespace ID (subsystem.c:2635-2639); only bdev_nvme sets one (bdev_nvme.c:4736). A raid bdev has none and supports neither raw NVMe I/O nor admin commands (bdev_raid.c:1053-1071). Plainly: the spec's passthrough route cannot be used on the plan's relaying node, because the host-facing namespace there is a raid0 bdev.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the spec's relay design as written. The relay hop must be rebuilt: ticket carried through bdev layer, raid0 and bdev_nvme, or an own striping module. Substantial extra work (B-1 to B-3).

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2635-2637

  ~~~
  ns->passthru_nsid = spdk_bdev_get_nvme_nsid(ns->bdev);
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  	SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4736

  ~~~
  disk->nsid = spdk_nvme_ns_get_id(ns);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 8996-8998

  ~~~
  if (nbytes > max_xfer_size) {
  	NVME_QPAIR_ERRLOG(bio->io_path->qpair, "nbytes is greater than MDTS %" PRIu32 ".\n", max_xfer_size);
  	return -EINVAL;
  ~~~


### A-g. spdk_nvmf_set_custom_admin_cmd_hdlr(), and the bdev admin passthrough API an initiator-side module would use to send a private admin command.

**Answer.** spdk_nvmf_set_custom_admin_cmd_hdlr() exists (ctrlr.c:5783-5787, nvmf_cmd.h:162); dispatch at ctrlr.c:4586-4593. The handler table is one array for the whole process (ctrlr.c:47), so the handler also answers on host-facing subsystems and must check the host NQN itself. Initiator API: spdk_bdev_nvme_admin_passthru() (bdev.c:7429) to bdev_nvme_admin_passthru() (bdev_nvme.c:8887). It needs a write descriptor (bdev.c:7438). In the plan the bdev_nvme bdev is a raid0 member: raid holds the exclusive claim (bdev_raid.c:3494), a second write open fails (bdev.c:8949-8953), and raid0 passes no admin commands. So the sync command needs another route (my suggestion): inside bdev_nvme, through the NVMe driver handle, or the bdev_nvme_send_cmd RPC.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Both APIs exist. The initiator route in the spec does not work behind raid0; a small detour is needed. Minor extra work.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 47

  ~~~
  static struct spdk_nvmf_custom_admin_cmd g_nvmf_custom_admin_cmd_hdlrs[SPDK_NVME_MAX_OPC + 1];
  ~~~

- `lib/bdev/bdev.c` lines 7438-7440

  ~~~
  if (!desc->write) {
  	return -EBADF;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~


### A-h. spdk_bdev_reset() on an NVMe bdev: what bdev_nvme does (disconnect and reconnect, failover).

**Answer.** Confirmed for an NVMe bdev: bdev_nvme_reset_io() (bdev_nvme.c:3226) freezes the channels and, per controller, destroys the I/O queues, disconnects, reconnects and recreates the queues (2674-2686, 2643, 2620). A reset that arrives during another is queued (3158) and completed with the result (2414). After a failed reconnect it tries an alternate address (2393-2397), so B must have exactly one path to D. But in the plan the device under the admission point is a thin lvol, and lvol_reset() simply fails (vbdev_lvol.c:958-964); the bdev layer even reports success without touching the device when I/O drains within 5 s (bdev.c:7132-7137). A reset never reaches raid1 or the NVMe controllers.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** The spec's step 'any failure = result unknown, reset the association to D, then resolve' has no direct equivalent under raid1 + lvstore. It must be redesigned. Adds design work, size unknown.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 2643

  ~~~
  nvme_ctrlr_disconnect(nvme_ctrlr, bdev_nvme_reconnect_ctrlr);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 959-961

  ~~~
  lvol_reset(struct spdk_bdev_io *bdev_io)
  {
  	spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/bdev/bdev.c` lines 7134-7137

  ~~~
  "Skipping reset for underlying device of bdev: %s - no outstanding I/O.\n",
  ~~~


### A-i. nvmf_tcp_send_r2t_pdu() in lib/nvmf/tcp.c, and the TCP in-capsule data size default (items i and o).

**Answer.** Both confirmed. nvmf_tcp_send_r2t_pdu() is at lib/nvmf/tcp.c:2094 and is called from the request state machine at 3136 and 3172. The in-capsule data size default is 4096 bytes (tcp.c:44, applied at 3874).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports. Only matters for the optional R2T ticket source.

**Evidence.**

- `lib/nvmf/tcp.c` lines 2093-2094

  ~~~
  static void
  nvmf_tcp_send_r2t_pdu(struct spdk_nvmf_tcp_qpair *tqpair,
  ~~~

- `lib/nvmf/tcp.c` lines 44

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_IN_CAPSULE_DATA_SIZE 4096
  ~~~


### A-j. bdev_nvme options: bdev_retry_count (default; 'path errors and local aborts are resent without counting while a path may come back; with the count at 0 nothing is resent'), timeout_us, action_on_timeout.

**Answer.** Confirmed. bdev_retry_count defaults to 3 (bdev_nvme.c:285). For a path error, an abort by queue deletion or an unavailable path the I/O is requeued without raising the count while any path may come back (1666-1680; the increment is only at 1682). With the count at 0 the check at 1716-1719 completes the I/O at once, and a submit-time 'no path' is not requeued either (1756). The NVMe driver's own retry is PCIe only (nvme_pcie_common.c:729-730), so it does not resend on TCP. timeout_us defaults to 0 and action_on_timeout to none (272-274); the reset action calls bdev_nvme_reset_ctrlr_async() (5014-5015).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports; configuration only. With count 0 a lost link becomes a plain failure that raid0 passes to hosts as a generic error (see B-5).

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 285

  ~~~
  .bdev_retry_count = 3,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1716-1717

  ~~~
  if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
      (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5014-5015

  ~~~
  case SPDK_BDEV_NVME_TIMEOUT_ACTION_RESET:
  	bdev_nvme_reset_ctrlr_async(nvme_ctrlr);
  ~~~


### A-k. The zcopy transport option and how the zero-copy write path bypasses the normal write handler; the transport option disable_command_passthru (items k and s).

**Answer.** zcopy is a transport option (nvmf.h:132). It takes effect only with a bdev that has the ZCOPY I/O type (ctrlr.c:5155, 5176). The zero-copy write takes its buffers through ctrlr.c:5294-5296 before the data arrives and is committed by spdk_nvmf_request_zcopy_end() (tcp.c:3246), never passing the opcode switch or the write handler. Confirmed. In the plan it cannot trigger: raid and lvol do not implement ZCOPY (only malloc, passthru, delay and part do). disable_command_passthru exists (nvmf.h:106), defaults to false (transport.c:859) and is enforced at ctrlr.c:5339-5341.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports; configuration only.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5294-5296

  ~~~
  if (spdk_nvmf_request_using_zcopy(req)) {
  	assert(req->zcopy_phase == NVMF_ZCOPY_PHASE_INIT);
  	return nvmf_bdev_ctrlr_zcopy_start(bdev, desc, ch, req);
  ~~~

- `lib/nvmf/tcp.c` lines 3246

  ~~~
  spdk_nvmf_request_zcopy_end(&tcp_req->req, true);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5339-5340

  ~~~
  if (spdk_unlikely(qpair->transport->opts.disable_command_passthru)) {
  	goto invalid_opcode;
  ~~~


### A-l. The nvmf_set_crdt RPC.

**Answer.** Exists: module/event/subsystems/nvmf/nvmf_rpc.c:183-208. It sets three target-wide values that reach Identify Controller (ctrlr.c:3520-3522). It is a startup-only RPC (SPDK_RPC_STARTUP), like nvmf_set_config, which carries dup_host_policy (same file, lines 155 and 180). Both must be sent before the framework starts (application started with --wait-for-rpc) or come from the JSON configuration file. The spec does not mention this.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports. The Go agent's start-up sequence for the data-plane app must include these two calls before framework start. Small work.

**Evidence.**

- `module/event/subsystems/nvmf/nvmf_rpc.c` lines 208

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_crdt", rpc_nvmf_set_crdt, SPDK_RPC_STARTUP)
  ~~~

- `module/event/subsystems/nvmf/nvmf_rpc.c` lines 180

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_config", rpc_nvmf_set_config, SPDK_RPC_STARTUP)
  ~~~


### A-m. dup_host_policy = restrict_per_listener: the exact rule; is it enough for the spec's rule 10.5?

**Answer.** Rule (subsystem.c:2998-3037): a new fabrics controller in an NVMe subsystem is refused if a controller of that subsystem has the same listener and the same 16-byte host ID. Host NQN is not compared. The refused Connect gets a generic Internal Device Error (ctrlr.c:460-466). The first counts as gone when it leaves the subsystem's list, which happens only after its last queue is destroyed (nvmf.c:1560-1567), and a queue is destroyed only after its outstanding I/O drained. My judgement: enough for rule 10.5 if B keeps one fixed host ID, uses exactly one listener and has no alternate address. It does not cover a change of owner (other host ID); for that, nvmf_subsystem_remove_host waits until the removed host's controllers are gone (subsystem.c:1437-1455).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports rule 10.5 under three conditions. Standby promotion needs the second primitive too. The policy is target-wide and startup-only, so it also binds customer hosts on the same process.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 3012-3013

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
      spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  ~~~

- `lib/nvmf/nvmf.c` lines 1562-1563

  ~~~
  count = spdk_bit_array_count_set(ctrlr->qpair_mask);
  if (count == 0) {
  ~~~

- `lib/nvmf/subsystem.c` lines 1442-1443

  ~~~
  if (!nvmf_subsystem_has_ctrlr(ctx->subsystem, ctx->hostnqn)) {
  	nvmf_subsystem_disconnect_host_complete(ctx, 0);
  ~~~


### A-n. The initiator's host ID: random at process start? Can bdev_nvme_attach_controller set a host NQN and a host ID?

**Answer.** Yes, random: a UUID is generated at driver start (lib/nvme/nvme.c:575), copied into the default controller options (nvme_ctrlr.c:186-188) and sent in Connect (nvme_fabric.c:556). The default host NQN is built from the same UUID (nvme.c:1689-1690). bdev_nvme_attach_controller can set hostnqn, hostaddr and hostsvcid (schema.yaml:2049-2055, bdev_nvme_rpc.c:330-338). It has no host ID parameter, and nothing in module/bdev/nvme touches extended_host_id. The driver option exists (include/spdk/nvme.h:204), so the fix is one new RPC parameter: about 30 lines plus the schema.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Small patch, but required: without a fixed host ID the duplicate-host rule protects nothing.

**Evidence.**

- `lib/nvme/nvme.c` lines 575

  ~~~
  spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);
  ~~~

- `lib/nvme/nvme_fabric.c` lines 556

  ~~~
  memcpy(nvmf_data->hostid, ctrlr->opts.extended_host_id, sizeof(nvmf_data->hostid));
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 338

  ~~~
  memcpy(ctrlr_opts.hostnqn, req->hostnqn, len + 1);
  ~~~


### A-p. Does the target check for a command ID that is still outstanding being used again?

**Answer.** No such check. I searched lib/nvmf for COMMAND_ID_CONFLICT, 'duplicate', and every comparison on a command ID. The status code is defined (nvme_spec.h:1612) but used only in lib/bdev/scsi_nvme.c:90 and lib/nvme/nvme_qpair.c:326 and 590, not in the target. The target looks up outstanding requests by command ID only for Abort and reservations (ctrlr.c:4084-4087). The spec is right: the detection must be written.

**Basis:** `not_found`. **Confidence:** high.

**What it means for the plan.** Adds a small piece of work in the target (open-slot tracking), as the spec already says.

**Evidence.**

- `lib/nvme/nvme_qpair.c` lines 326

  ~~~
  { SPDK_NVME_SC_COMMAND_ID_CONFLICT, "COMMAND ID CONFLICT" },
  ~~~

- `lib/nvmf/ctrlr.c` lines 4084-4087

  ~~~
  TAILQ_FOREACH(req, &qpair->outstanding, link) {
  	cmd = &req->cmd->nvme_cmd;
  ~~~


### A-q. 'The target waits for outstanding I/O when a queue disconnects; it does not cancel it. A controller is freed after its last queue.'

**Answer.** Confirmed. spdk_nvmf_qpair_disconnect() (nvmf.c:1691) sets the queue to deactivating and, if the outstanding list is not empty, only stores a callback and returns (1732-1739). It releases zero-copy buffers and AERs and cancels no bdev I/O. Destruction continues when the list empties (ctrlr.c:5363-5364). The controller is destroyed when its last queue bit is cleared (nvmf.c:1560-1567). Requests still inside the transport are dropped without execution (tcp.c:3050-3055). Nuance: a request waiting for memory after -ENOMEM is still submitted to the bdev after the host has gone (ctrlr_bdev.c:384).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports rule 10.5, and confirms that the stale-write problem is real with SPDK as the data plane: a write from a dead path is still applied.

**Evidence.**

- `lib/nvmf/nvmf.c` lines 1732-1733

  ~~~
  /* Check for outstanding I/O */
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 5363-5364

  ~~~
  if (TAILQ_EMPTY(&qpair->outstanding)) {
  	qpair->state_cb(qpair->state_cb_arg, 0);
  ~~~

- `lib/nvmf/nvmf.c` lines 1565

  ~~~
  SPDK_DEBUGLOG(nvmf, "Last qpair %u, destroy ctrlr 0x%hx\n", qpair_ctx->qid, ctrlr->cntlid);
  ~~~


### A-r. bdev_nvme enable_flush: default and meaning.

**Answer.** Default false (bdev_nvme.c:299). Meaning: Flush is completed locally with success unless the option is on and the remote namespace reports a write cache (3440-3445). Added in v25.09 (CHANGELOG.md:609-612). In the plan a host Flush stops even earlier: lvol has no Flush type (vbdev_lvol.c:843-860), raid supports Flush only if every member does (bdev_raid.c:1021-1038), and the target answers success for a bdev without Flush (ctrlr_bdev.c:705-713). So a host Flush is a no-op on every controller node unless this is changed.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Outside the ticket mechanism, but a durability gap the plan must settle (the goal is durability like Ceph or OpenEBS with 3 replicas).

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 3441-3443

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  if (!bdev->write_cache || !g_opts.enable_flush) {
  	bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 709

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1033-1034

  ~~~
  if (spdk_bdev_io_type_supported(spdk_bdev_desc_get_bdev(base_info->desc), io_type) == false) {
  	return false;
  ~~~


### B-1. Code points for attaching the ticket taken from the host queue's slot to the bdev IO in the target.

**Answer.** Capture: spdk_nvmf_request_exec(), ctrlr.c:5768. Keep it on struct spdk_nvmf_request (nvmf_transport.h:80-128, size-asserted). Slot table on struct spdk_nvmf_qpair (same header, 149). Hand-over: nvmf_bdev_ctrlr_write_cmd() fills struct spdk_bdev_ext_io_opts (ctrlr_bdev.c:485-490; struct at bdev.h:284-312, size-asserted 52). The bdev layer copies options into the bdev IO in spdk_bdev_writev_blocks_ext() and bdev_writev_blocks_with_md() (bdev.c:6385-6440, 6276-6334; fields in bdev_module.h:858-931). nvme_cdw12 and nvme_cdw13 already travel this way and are the model; no ticket field exists. Write Zeroes on a raid0 namespace is emulated as plain writes without options (bdev.c:6929-6937, 10125-10156).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: three public headers and three internal files for Write alone. Feasible; there is a pattern to copy.

**Evidence.**

- `include/spdk/bdev.h` lines 312

  ~~~
  SPDK_STATIC_ASSERT(sizeof(struct spdk_bdev_ext_io_opts) == 52, "Incorrect size");
  ~~~

- `lib/bdev/bdev.c` lines 6328-6329

  ~~~
  bdev_io->u.bdev.nvme_cdw12.raw = nvme_cdw12_raw;
  bdev_io->u.bdev.nvme_cdw13.raw = nvme_cdw13_raw;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 485-486

  ~~~
  struct spdk_bdev_ext_io_opts opts = {
  	.size = SPDK_SIZEOF(&opts, nvme_cdw13),
  ~~~


### B-2. Code points for carrying the ticket through raid0 into the child IO.

**Answer.** The bdev layer first cuts a host write at the strip boundary (raid0.c:390-392) in bdev_io_split_submit(); WRITE children inherit only cdw12 and cdw13 (bdev.c:3273-3285). raid_bdev_submit_request() and raid_bdev_io_init() copy no NVMe fields (bdev_raid.c:966-974, 927-953). raid0_submit_rw_request() builds a fresh options struct with memory domain and metadata only (raid0.c:78, 121-124), so stock raid0 drops even cdw12/cdw13. Unmap and flush children use calls without options (raid0.c:330-338). Needed: a field in struct raid_bdev_io (bdev_raid.h:94-131), filled in raid_bdev_io_init(), copied in raid0.c, plus the bdev split helper. raid0 knows the member index (raid0.c:103) and must pick that owner's ticket.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work in lib/bdev/bdev.c and three raid files. Stock raid0 is not transparent to per-command data in either direction.

**Evidence.**

- `module/bdev/raid/raid0.c` lines 121-123

  ~~~
  io_opts.size = sizeof(io_opts);
  io_opts.memory_domain = raid_io->memory_domain;
  io_opts.memory_domain_ctx = raid_io->memory_domain_ctx;
  ~~~

- `lib/bdev/bdev.c` lines 3283-3284

  ~~~
  bdev_io->u.bdev.nvme_cdw12.raw,
  bdev_io->u.bdev.nvme_cdw13.raw,
  ~~~

- `module/bdev/raid/raid0.c` lines 391-392

  ~~~
  raid_bdev->bdev.optimal_io_boundary = raid_bdev->strip_size;
  raid_bdev->bdev.split_on_optimal_io_boundary = true;
  ~~~


### B-3. Code points for placing the ticket into the outgoing NVMe write command in bdev_nvme and the NVMe driver; are CDW2, CDW3, CDW14 reachable?

**Answer.** bdev_nvme: WRITE case at bdev_nvme.c:3384-3397, then bdev_nvme_writev() (8602-8633), which calls spdk_nvme_ns_cmd_write_iov() (not writev_ext; both exist, nvme_ns_cmd.c:1516, 1527). The command is built in _nvme_ns_cmd_setup_request() (nvme_ns_cmd.c:206-240): it writes cdw10 to cdw13 and cdw15, and cdw14 only for protection types 1 and 2; never cdw2 or cdw3. struct spdk_nvme_ns_cmd_ext_io_opts has no such fields (nvme.h:688-713, size-asserted 56). So CDW2, CDW3 and CDW14 are not reachable on the normal write path without patching nvme.h and nvme_ns_cmd.c. They are reachable on the raw path, which copies the whole command (nvme_ctrlr_cmd.c:120), but that path does not split. The Write Zeroes and DSM builders take no options (nvme_ns_cmd.c:1536, 1625).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: either patch the NVMe driver (public header nvme.h plus nvme_ns_cmd.c) and bdev_nvme, or send raw Write commands from an own module through the public passthrough call.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 8626-8627

  ~~~
  rc = spdk_nvme_ns_cmd_write_iov(ns, qpair, lba, lba_count, bdev_nvme_writev_done, bio, iov, iovcnt,
  					&bio->ext_opts);
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 222-226

  ~~~
  if (ns->flags & SPDK_NVME_NS_DPS_PI_SUPPORTED) {
  	switch (ns->pi_type) {
  ~~~

- `lib/nvme/nvme_ctrlr_cmd.c` lines 120

  ~~~
  memcpy(&req->cmd, cmd, sizeof(req->cmd));
  ~~~


### B-4. Code points for reading the ticket in the owning node's target and handing it to an admission layer above the slice lvol.

**Answer.** Reading is easy: cdw2, cdw3, cdw14 and the host NQN (ctrlr.c:659) are at hand in nvmf_ctrlr_process_io_cmd(). The admission state must live in a new bdev module on top of the slice lvol, because a direct host write reaches the slice through raid0's own descriptor (bdev_raid.h:412-413), never through a per-slice namespace. New blocker: one bdev cannot be both a raid0 member and an NVMe-oF namespace. raid opens members for write and claims them (bdev_raid.c:3475, 3494); the target does the same (subsystem.c:2591, 2628); a second claim or write open returns -EPERM (bdev.c:9500-9503, 8949-8953). So the admission module must register two bdevs over one lvol (precedent: lib/bdev/part.c:646-666), or the owner must reach its own slice through its own export.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the reviewer's reading as stated (each slice lvol used as local raid0 member and as export). Solvable with the new admission module, which the ticket design needs anyway. Medium to large new code.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `lib/bdev/bdev.c` lines 9500-9503

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  	LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~

- `module/bdev/raid/bdev_raid.h` lines 412-413

  ~~~
  return spdk_bdev_writev_blocks_ext(base_info->desc, ch, iov, iovcnt,
  					   remapped_offset_blocks, num_blocks, cb, cb_arg, opts);
  ~~~


### B-5. Code points for returning the owner's counter in the completion (cdw0, cdw1) through bdev_io completion, through raid0, to the target on the relaying node.

**Answer.** Owner side works almost as is: a bdev module can complete with any NVMe status and a 32-bit cdw0 (spdk_bdev_io_complete_nvme_status, bdev_module.h:1407); the target copies them (ctrlr_bdev.c:95-100) and can stamp cdw1 itself; the TCP capsule carries the whole entry (tcp.c:2044). On the relay, bdev_nvme sees the full completion (bdev_nvme.c:8177-8189) but passes up cdw0 and status only (1080), and raid0 reduces everything to success or failure (raid0.c:33-51). The target then answers Internal Device Error for a refusal and for a lost link alike (bdev.c:8354-8356). Split parents and local completions report cdw0 = 0 (nvme_internal.h:1859-1866, 1882), which makes the spec's 32-bit rebuild option unsafe. Cheapest fix (my suggestion): track a 64-bit counter inside bdev_nvme; make raid0 forward the child's status.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small patches (bdev_nvme, raid0, target mapping). Status forwarding is required anyway: without it hosts get a generic error instead of a path error when a relay loses an owner.

**Evidence.**

- `module/bdev/raid/raid0.c` lines 48-50

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_SUCCESS);
  } else {
  	raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/bdev/bdev.c` lines 8355-8356

  ~~~
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `lib/nvme/nvme_internal.h` lines 1859-1860

  ~~~
  if (spdk_nvme_cpl_is_error(cpl)) {
  	memcpy(&parent->parent_status, cpl, sizeof(*cpl));
  ~~~


### B-6. Which SPDK source files must be modified for the ticket design in the plan's topology (public API or internal), how big is the patch set, and what does that mean for carrying a fork?

**Answer.** Public headers: include/spdk/nvmf_transport.h, bdev.h, bdev_module.h, nvme.h. Internal: lib/nvmf/ctrlr.c, ctrlr_bdev.c, nvmf.c, nvmf_internal.h, nvmf_rpc.c; lib/bdev/bdev.c; module/bdev/raid/bdev_raid.h, bdev_raid.c, raid0.c; module/bdev/nvme/bdev_nvme.c, bdev_nvme_rpc.c; lib/nvme/nvme_ns_cmd.c, nvme_internal.h; schema/schema.yaml. New: admission module, sync handler, tests. My estimate, not measured: 1,300 to 2,100 changed lines in about 18 files, plus 2,000 to 3,000 new lines, plus tests. These are SPDK's largest files (bdev.c 11,631 lines, bdev_nvme.c 9,702, ctrlr.c 5,937) and the structs carry size asserts. v26.09 alone changed struct spdk_nvmf_request and the function the spec hooks. Expect a real rebase at every four-month release. An own striping module using the raw passthrough call would spare lib/nvme, raid and most of bdev.c.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** The plan's stated benefit (we can modify SPDK) is real, but it is paid for with a standing fork across four libraries. Good sign: every function the spec names for 27.01-pre exists under the same name in 26.09.

**Evidence.**

- `CHANGELOG.md` lines 133-134

  ~~~
  larger MSDBD on HCAs that support more SGL entries, at the cost of a larger
  `struct spdk_nvmf_request`.
  ~~~

- `CHANGELOG.md` lines 165

  ~~~
  Added NVMe Key Value namespace support through NVMe passthru to backing bdevs.
  ~~~

- `include/spdk/nvmf_transport.h` lines 132-133

  ~~~
  SPDK_STATIC_ASSERT(sizeof(struct spdk_nvmf_request) ==
  		   752 + (SPDK_NVMF_MAX_SGL_ENTRIES - 16) * 2 * sizeof(struct iovec),
  ~~~


### B-7. Does the spec's single admission node fit the plan's topology?

**Answer.** No. The spec has one admission node with one counter, and a slot holds a single ticket (spec lines 76 and 154). The plan has one admission node per slice; each controller node is owner for its slice and relay for the others. raid0 sends each strip to another member (raid0.c:102-103) and the bdev layer cuts one host write across members (raid0.c:390-392). So a slot needs one ticket per owner; last-seen value, epoch and sync become per owner; one host write can be accepted by one owner and refused by another; a promoted standby is a new epoch that every relay must learn, and that epoch must be unique over all owners a slice ever had. None of this is in the spec.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** The spec cannot be applied as written. It needs a second version, with its correctness argument redone, before any code. Significant design work; the result is unproven.

**Evidence.**

- `docs/investigation/context/ticket-admission-spec.md` lines 154

  ~~~
  The counter is B-wide, not per namespace, because one queue can carry commands for several namespaces and a slot holds a single ticket.
  ~~~

- `module/bdev/raid/raid0.c` lines 102-103

  ~~~
  pd_strip = start_strip / raid_bdev->num_base_bdevs;
  pd_idx = start_strip % raid_bdev->num_base_bdevs;
  ~~~


## Work the plan needs (reader's list)

- Write version 2 of the ticket spec for the plan's topology: one admission node per slice, one ticket per owner in each slot, per-owner last-seen value, epoch and sync, partial acceptance when a write spans slices, owner change at standby promotion, epoch issued by the control plane.
- Build a new admission bdev module above each slice lvol: recent-writes index, floor, in-flight ordering, hold timer, epoch and counter, modes, statistics, RPCs. It must present two bdevs over one lvol (raid0 member and exported namespace), or the owner must reach its own slice through its own export.
- Patch the target (lib/nvmf): slot tables per host queue, ticket capture in spdk_nvmf_request_exec(), slot update and start ticket in _nvmf_request_complete(), detection of a reused outstanding command ID, CRD override, relay host list, host profiles, counter stamp in completions to relays, and a flag so the -ENOMEM re-run does not admit twice.
- Build the forward path for Write: a new field in spdk_bdev_ext_io_opts and in the bdev IO, in the bdev split children, in raid0 (carry it and pick the member's ticket), in bdev_nvme and in the NVMe driver's command builder. Alternative: replace stock raid0 by an own striping module that sends raw Write commands.
- Decide Write Zeroes and Dataset Management: hide them from hosts at first with masked_oncs, or add option-carrying variants at four layers (target, bdev, raid0, bdev_nvme and driver).
- Build the return path: a 64-bit per-owner counter tracked inside bdev_nvme (ignoring local and split-parent completions), raid0 forwarding the child's NVMe status, and target mapping of a refusal to a retryable host status and of a lost link to a path-related status; clear cdw0 toward hosts.
- Sync command: a vendor admin handler on owners that checks the host NQN, and an initiator route that does not go through the raid0 bdev.
- Add a host ID parameter to bdev_nvme_attach_controller and give every controller node a fixed host NQN and host ID.
- Target setup on disk nodes and owners: allow-list, dup_host_policy = restrict_per_listener, one listener, no alternate addresses; use nvmf_subsystem_remove_host (it waits until the host's controllers are gone) to fence an old owner at promotion.
- Replace the spec's 'reset the association to D' step by a rule that fits raid1 + lvstore; a reset on an lvol does nothing useful.
- Agent start-up sequence: send the startup-only RPCs (nvmf_set_crdt, nvmf_set_config) before framework start; zcopy off; bdev_retry_count 0 where the spec asks.
- Unit tests and the fault-injection tests of spec section 15, adapted to three owners.
- A fork routine: rebase and retest the SPDK patches at every SPDK release.

## Risks (reader's list)

- A standing fork in SPDK's largest and busiest files and in size-asserted public structs; a rebase with conflicts at every four-month release.
- The spec is 'design only, nothing built or tested' and written for one admission node. The plan needs an extended version that nobody has proven. A mistake there is silent data corruption.
- Without status forwarding in raid0, a lost link between controller nodes and a ticket refusal both reach the host as Internal Device Error. Linux does not fail over on that status and can end in I/O errors.
- The spec's option to rebuild the 64-bit counter from DW0 is unsafe here: split parents and locally made completions carry DW0 = 0, which the formula can turn into a counter value the owner has not reached.
- More refusals than in the spec's two-path case: a relay's knowledge of an owner it rarely writes to is old; every owner change invalidates tickets on every relay; with the standard slot key a Linux host can end in I/O errors (spec section 19).
- A host write that spans two slices can be half applied when one owner accepts and the other refuses.
- Rule 10.5 is voided silently by a random host ID, a second listener or an alternate address. dup_host_policy is target-wide and startup-only, so it also binds customer hosts.
- Memory: the slot table grows with the number of owners (about 2.4 MB per host queue for three owners with the standard key).
- Hot-path cost on the owner: a lock and an interval-map update per write (spec section 19), on top of an extra network hop for two thirds of the writes.
- Host Flush is a no-op on every controller node with the stack as it stands (lvol has no Flush type, raid0 then has none, the target answers success).

## Questions the reader could not settle

- Counter and epoch scope: per controller-node process (as in the spec) or per pool or slice? It decides how many tickets a slot holds and what a promotion invalidates.
- What replaces 'result unknown, reset, resolve' under raid1 + lvstore? Is any failed write on the slice lvol simply the end of that node's ownership?
- Admission module with two bdevs, loopback through the owner's own export, or shared claims patched into raid and target?
- Stock raid0 with ticket plumbing (more SPDK patches) or an own striping module with raw passthrough (fewer SPDK patches, more own code)?
- Will hosts get Write Zeroes and discard in the first version?
- I could not measure upstream churn per file: the tree has no git history. The patch sizes are my estimates, not measurements.
- Not read here: when a thin lvol reports a write complete relative to its cluster-allocation metadata; the RDMA transport; side effects of presenting a home-made bdev as an NVMe namespace to a passthrough subsystem.
- The Linux host facts in spec section 18 cannot be checked in this tree.
