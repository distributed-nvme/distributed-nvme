# Re-check: bdev_nvme claims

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

### B1.1: confirmed (confidence high)

**Claim as tested.** With bdev_nvme's default options (timeout_us 0, action_on_timeout none, transport_ack_timeout 0, ctrlr_loss_timeout_sec 0, reconnect_delay_sec 0, fast_io_fail_timeout_sec 0) nothing in SPDK detects a target that goes silent: an IO timeout callback is registered only when timeout_us > 0, and an unanswered Keep Alive by itself triggers no action on the initiator side unless timeouts are enabled. Only the operating system's TCP stack eventually ends the connection. Pointers: module/bdev/nvme/bdev_nvme.c:265-300, 6140-6160; lib/nvme/nvme_ctrlr.c:5020-5040; lib/nvme/nvme.c:400-440; lib/nvme/nvme_tcp.c:2560-2580; doc/nvme_multipath.md:40-60.

**Correction or qualification.** Confirmed for NVMe/TCP. Two precisions. (1) An unanswered Keep Alive leads to an action only when timeout_us > 0 and action_on_timeout is reset or abort; the controller is then reset after keep_alive_timeout_ms. With action none there is only a debug log. (2) SPDK reacts only to a socket error. It sets no TCP keepalive, and TCP_USER_TIMEOUT only when transport_ack_timeout is non-zero. The kernel reports an error only when sent data stays unacknowledged (dead host, cut network), after many minutes with Linux defaults (kernel behaviour, not SPDK code). If the target's kernel keeps acknowledging while the target process hangs, nothing ends the connection.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 272-274

  ~~~
  .action_on_timeout = SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE,
  .keep_alive_timeout_ms = SPDK_BDEV_NVME_DEFAULT_KEEP_ALIVE_TIMEOUT_IN_MS,
  .timeout_us = 0,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6152-6158

  ~~~
  if (g_opts.timeout_us > 0) {
  [...]
  	spdk_nvme_ctrlr_register_timeout_callback(ctrlr, g_opts.timeout_us,
  ~~~

- `lib/nvme/nvme_tcp.c` lines 2404-2406

  ~~~
  if (qpair->ctrlr->timeout_enabled) {
  	nvme_tcp_qpair_check_timeout(qpair);
  }
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 5033-5036

  ~~~
  nvme_keep_alive_completion(void *cb_ctx, const struct spdk_nvme_cpl *cpl)
  {
  	/* Do nothing */
  ~~~

- `lib/nvme/nvme.c` lines 428-429

  ~~~
  if (req->cmd.opc == SPDK_NVME_OPC_KEEP_ALIVE && ctrlr->opts.keep_alive_timeout_ms) {
  	timeout_ticks = ctrlr->opts.keep_alive_timeout_ms * spdk_get_ticks_hz() / SPDK_SEC_TO_MSEC;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5017-5018

  ~~~
  case SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE:
  	NVME_CTRLR_DEBUGLOG(nvme_ctrlr, "No action for nvme controller timeout.\n");
  ~~~

- `lib/nvme/nvme_tcp.c` lines 2573-2575

  ~~~
  if (ctrlr->opts.transport_ack_timeout) {
  	opts.ack_timeout = 1ULL << ctrlr->opts.transport_ack_timeout;
  }
  ~~~

- `lib/sock/sock.c` lines 472-475

  ~~~
  if (opts->ack_timeout) {
  [...]
  	rc = setsockopt(fd, IPPROTO_TCP, TCP_USER_TIMEOUT, &to, sizeof(to));
  ~~~

- `doc/nvme_multipath.md` lines 50-51

  ~~~
  By default, error detection on a qpair is very slow for TCP and RDMA transports. For fast error
  detection, a global option, `transport_ack_timeout`, is useful.
  ~~~


### B1.2: confirmed (confidence high)

**Claim as tested.** With the default bdev_retry_count (3), IO that failed with a path-type error (including the local ABORTED_SQ_DELETION produced when a connection is cut) is re-queued and re-sent without counting against the retry limit while a path may come back; so a write can be sent a second time after a reconnect while the first copy may still be executing at the target. With bdev_retry_count = 0 every failed IO is completed upward at once and each bdev IO goes on the wire at most once. Pointers: module/bdev/nvme/bdev_nvme.c:1650-1770, 1380-1395, 2480-2490.

**Correction or qualification.** Confirmed, with limits. (1) Only aborts from an unexpected disconnect are re-queued. When bdev_nvme itself resets the controller (timeout action, bdev reset, reset RPC) the aborts carry DNR and fail upward at once. (2) With reconnect_delay_sec 0 (default) a resetting controller counts as failed, so on a single path the write is re-sent only if the reconnect has finished when the retry (0 s, then 1 s) fires; otherwise it fails. With reconnect_delay_sec > 0, or a second connected path (re-send without delay), re-sending is systematic. (3) 'At most once' holds for TCP and RDMA; the driver's own re-submit exists only for PCIe. (4) bdev_retry_count 0 also stops in-flight IO from moving to another path.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1666-1668

  ~~~
  if (spdk_nvme_cpl_is_path_error(cpl) ||
      spdk_nvme_cpl_is_aborted_sq_deletion(cpl) ||
      !nvme_io_path_is_available(io_path) ||
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1676-1682

  ~~~
  if (!any_io_path_may_become_available(nbdev_ch)) { return false; }
  *_delay_ms = 0;
  } else { bio->retry_count++;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1716-1718

  ~~~
  if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
      (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  	goto complete;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1756-1763

  ~~~
  if (g_opts.bdev_retry_count == -1 || bio->retry_count < g_opts.bdev_retry_count) {
  [...]
  		bdev_nvme_queue_retry_io(nbdev_ch, bio, 1000ULL);
  ~~~

- `lib/nvme/nvme_tcp.c` lines 1275-1277

  ~~~
  cpl.status.sc = SPDK_NVME_SC_ABORTED_SQ_DELETION;
  cpl.status.sct = SPDK_NVME_SCT_GENERIC;
  cpl.status.dnr = dnr;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2487-2489

  ~~~
  if (nvme_qpair->ctrlr->dont_retry) {
  	spdk_nvme_qpair_set_abort_dnr(qpair, true);
  }
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1188-1190

  ~~~
  if (nvme_ctrlr->resetting) {
  	if (nvme_ctrlr->opts.reconnect_delay_sec != 0) {
  		return false;
  ~~~

- `lib/nvmf/nvmf.c` lines 1732-1735

  ~~~
  /* Check for outstanding I/O */
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  	qpair->state_cb = _nvmf_qpair_destroy;
  ~~~

- `lib/nvme/nvme_pcie_common.c` lines 729-730

  ~~~
  retry = error && nvme_completion_is_retry(cpl) &&
  	req->retries < pqpair->retry_count;
  ~~~

- `test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c` lines 5030-5032

  ~~~
  /* I/O is submitted to io_path1, but qpair of io_path1 was disconnected
   * and deleted. Hence the I/O was aborted. But io_path2 is available.
   * So after a retry, I/O is submitted to io_path2 and should succeed.
  ~~~

- `doc/nvme_multipath.md` lines 81-83

  ~~~
  NOTE: The `bdev_retry_count` is not directly used but is required to be non-zero for the process
  of multipath mode failing over to a different path because the retry count is checked first always
  when an I/O is returned with error.
  ~~~


### B1.3: confirmed (confidence high)

**Claim as tested.** A second path to the same subsystem (another network address, same subsystem NQN, same namespace identity, a controller ID not used by another path) can be attached at run time under the same controller name in multipath mode; the existing bdev object is kept and gets an additional IO path, so a consumer such as a raid bdev is not disturbed; the old path can then be detached by address. Pointers: module/bdev/nvme/bdev_nvme.c:5160-5270, 5925-5945, 4915-4925; module/bdev/nvme/bdev_nvme_rpc.c:300-420; doc/nvme_multipath.md.

**Correction or qualification.** Confirmed, with conditions the claim leaves out. The namespace must have the same NSID on both paths: the bdev is found by NSID, then NGUID, EUI64, UUID and command set are compared. Both controllers must report multi-controller support and the namespace must be shareable (SPDK targets do). Host NQN, multipath mode and policy/selector/min_io must equal the first path's; no PI options. On a namespace mismatch the attach RPC still succeeds, without adding a path. Detaching the old path aborts IO in flight on it: with bdev_retry_count 3 it is re-sent on the other path, with 0 it fails up to the raid bdev. Detach fields left out act as wildcards.

**Evidence.**

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 220

  ~~~
  req->multipath = RPC_BDEV_NVME_MULTIPATH_MODE_MULTIPATH;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5937-5939

  ~~~
  if (cdata->cntlid == tmp_cdata->cntlid) {
  	NVME_CTRLR_ERRLOG(tmp, "cntlid %u are duplicated.\n", tmp_cdata->cntlid);
  	return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5208-5212

  ~~~
  bdev = nvme_bdev_ctrlr_get_bdev(nvme_ctrlr->nbdev_ctrlr, nvme_ns->id);
  [...] } else {
  	rc = nvme_bdev_add_ns(bdev, nvme_ns);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 478-480

  ~~~
  TAILQ_FOREACH(nbdev, &nbdev_ctrlr->bdevs, tailq) {
  	if (nbdev->nsid == nsid) {
  		break;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5168-5170

  ~~~
  if (!nsdata->nmic.shrns) {
  	NVME_NS_ERRLOG(nvme_ns, "Namespace cannot be shared.\n");
  	return -EINVAL;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5176-5178

  ~~~
  if (tmp_ns->ns != NULL && !bdev_nvme_compare_ns(nvme_ns->ns, tmp_ns->ns)) {
  	NVME_NS_ERRLOG(nvme_ns, "Namespaces are not identical.\n");
  	return -EINVAL;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5189-5191

  ~~~
  /* Add nvme_io_path to nvme_bdev_channels dynamically. */
  nvme_bdev_for_each_channel(nbdev,
  			   bdev_nvme_add_io_path,
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 410-411

  ~~~
  if (strncmp(ctrlr_opts.hostnqn, mp_ctrlr_opts->hostnqn, SPDK_NVMF_NQN_MAX_LEN) != 0) {
  	/* Different HOSTNQN is not allowed when specifying the same controller name. */
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 7263-7265

  ~~~
  if (!TAILQ_NEXT(p, link)) {
  	/* The current path is the only path. */
  	return bdev_nvme_start_ctrlr_destruct(nvme_ctrlr, false);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5267-5269

  ~~~
  if (nbdev->ref == 0) {
  	spdk_bdev_unregister(&nbdev->disk, NULL, NULL);
  } else {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 7106-7107

  ~~~
   * Match a caller-supplied path id against an internal path using a "match any"
   * model: any field left zeroed in path_id matches any value. The two structs are
  ~~~

- `test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c` lines 3749-3751

  ~~~
  /* Attach 2nd ctrlr, whose max number of namespaces is 5, and 1st, 2nd, and 4th
   * namespaces are populated. The uuid of 4th namespace is different, and hence
   * adding 4th namespace to a bdev should fail.
  ~~~


### B1.4: partly_correct (confidence high)

**Claim as tested.** The options keep_alive_timeout_ms, transport_ack_timeout, timeout_us, action_on_timeout, bdev_retry_count and enable_flush are process-wide (set by bdev_nvme_set_options) and cannot be changed while any NVMe controller is attached; only ctrlr_loss_timeout_sec, reconnect_delay_sec, fast_io_fail_timeout_sec, hostnqn and the multipath settings are per controller. Pointers: module/bdev/nvme/bdev_nvme.c:6440-6480, 7000-7015; module/bdev/nvme/bdev_nvme_rpc.c:60-110, 300-420.

**Correction or qualification.** The first half is confirmed: the six options sit in one process-wide structure, are copied or read from it at attach or at use, and bdev_nvme_set_options returns EPERM once any NVMe controller exists (local PCIe ones included). The 'only' list is incomplete. bdev_nvme_attach_controller also takes, per controller: hdgst, ddgst, fabrics_connect_timeout_us, num_io_queues, psk, dhchap keys, hostaddr/hostsvcid, priority, PI checks, allow_unrecognized_csi, disable_sq_flow_control. Multipath policy, selector and min_io are fixed at creation and must be identical for all paths under one name. The three per-controller timeouts are set at attach only; no RPC changes them afterwards.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 6468-6470

  ~~~
  if (g_bdev_nvme_init_done && !TAILQ_EMPTY(&g_nvme_bdev_ctrlrs)) {
  	return -EPERM;
  }
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 102-104

  ~~~
  if (rc == -EPERM) {
  	spdk_jsonrpc_send_error_response(request, -EPERM,
  				 "RPC not permitted with nvme controllers already attached");
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 7009-7011

  ~~~
  ctx->drv_opts.transport_retry_count = g_opts.transport_retry_count;
  ctx->drv_opts.transport_ack_timeout = g_opts.transport_ack_timeout;
  ctx->drv_opts.keep_alive_timeout_ms = g_opts.keep_alive_timeout_ms;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4994

  ~~~
  switch (g_opts.action_on_timeout) {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3442

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) {
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 253-255

  ~~~
  ctrlr_opts.header_digest = req->hdgst;
  ctrlr_opts.data_digest = req->ddgst;
  ctrlr_opts.fabrics_connect_timeout_us = req->fabrics_connect_timeout_us;
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 257-259

  ~~~
  bdev_opts.ctrlr_loss_timeout_sec = req->ctrlr_loss_timeout_sec;
  bdev_opts.reconnect_delay_sec = req->reconnect_delay_sec;
  bdev_opts.fast_io_fail_timeout_sec = req->fast_io_fail_timeout_sec;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5975-5977

  ~~~
  if (nctrlr->opts.multipath_policy != bdev_opts->multipath_policy ||
      nctrlr->opts.multipath_selector != bdev_opts->multipath_selector ||
      nctrlr->opts.multipath_min_io != bdev_opts->multipath_min_io) {
  ~~~

- `schema/schema.yaml` lines 1879-1880

  ~~~
  Parameters, ctrlr_loss_timeout_sec, reconnect_delay_sec, and fast_io_fail_timeout_sec, are for I/O error resiliency.
  They can be overridden if they are given by the RPC bdev_nvme_attach_controller.
  ~~~


### B1.5: confirmed (confidence high)

**Claim as tested.** The NVMe-oF Host ID that the SPDK initiator presents is a UUID generated once per process start, and the bdev_nvme_attach_controller RPC has a parameter for the host NQN but none for the Host ID. Pointers: lib/nvme/nvme.c:565-580; lib/nvme/nvme_ctrlr.c:180-190; lib/nvme/nvme_fabric.c:550-560; module/bdev/nvme/bdev_nvme_rpc.c:300-420; schema/schema.yaml (bdev_nvme_attach_controller).

**Correction or qualification.** Confirmed. The UUID is generated in nvme_driver_init, once per primary process, and copied into every controller's default options; bdev_nvme never changes it. The default host NQN is built from the same UUID, so it too changes at every start unless hostnqn is given. Only the RPC lacks a Host ID parameter: a program that calls the C function spdk_bdev_nvme_create() itself can set drv_opts.extended_host_id, which bdev_nvme and the driver pass on unchanged. The target uses the Host ID for reservations and for its dup_host_policy check.

**Evidence.**

- `lib/nvme/nvme.c` lines 575

  ~~~
  spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);
  ~~~

- `lib/nvme/nvme.c` lines 505-507

  ~~~
  if (g_spdk_nvme_driver != NULL) {
  	pthread_mutex_unlock(&g_init_mutex);
  	return 0;
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 186-188

  ~~~
  if (FIELD_OK(extended_host_id)) {
  	memcpy(opts->extended_host_id, &g_spdk_nvme_driver->default_extended_host_id,
  	       sizeof(opts->extended_host_id));
  ~~~

- `lib/nvme/nvme_fabric.c` lines 556-557

  ~~~
  memcpy(nvmf_data->hostid, ctrlr->opts.extended_host_id, sizeof(nvmf_data->hostid));
  snprintf(nvmf_data->hostnqn, sizeof(nvmf_data->hostnqn), "%s", ctrlr->opts.hostnqn);
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 330-338

  ~~~
  if (req->hostnqn) {
  [...]
  	memcpy(ctrlr_opts.hostnqn, req->hostnqn, len + 1);
  ~~~

- `schema/schema.yaml` lines 2049-2051

  ~~~
  - name: hostnqn
    type: string
    description: NVMe-oF target hostnqn
  ~~~

- `lib/nvme/nvme.c` lines 1689-1690

  ~~~
  spdk_uuid_fmt_lower(uuid, sizeof(uuid), &g_spdk_nvme_driver->default_extended_host_id);
  rc = snprintf(buf, len, "nqn.2014-08.org.nvmexpress:uuid:%s", uuid);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 7008

  ~~~
  memcpy(&ctx->drv_opts, drv_opts, sizeof(*drv_opts));
  ~~~

- `lib/nvme/nvme.c` lines 908

  ~~~
  memcpy(opts, requested_opts, sizeof(*opts));
  ~~~


### B1.6: confirmed (confidence high)

**Claim as tested.** When a write times out (timeout_us with action reset or abort) and is completed locally, the target may still execute it later: the initiator cannot cancel a write that was already sent to an SPDK target whose namespace bdev is an lvol (the lvol bdev does not support ABORT), and bdev_nvme does not wait for the old association to end at the target before it reports the failure or reconnects. Pointers: module/bdev/nvme/bdev_nvme.c:4940-5020; lib/nvmf/ctrlr.c:4060-4175; lib/bdev/bdev.c:7820-7840; module/bdev/lvol/vbdev_lvol.c:840-862.

**Correction or qualification.** Confirmed. Precisions: with action abort, the SPDK target answers 'not aborted' for a write executing in an lvol (spdk_bdev_abort returns ENOTSUP; raid bdevs lack ABORT too) and bdev_nvme then resets; only a write still waiting for a buffer in the target's TCP transport can be aborted. The reset closes the I/O connections, fails outstanding IO locally with DNR (no retry), then disconnects and reconnects the admin queue at once, while the target lets IO of the old queue pairs run to completion. The target option dup_host_policy=restrict_per_listener (default off) refuses a new controller for the same Host ID on that listener until the old one is gone.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 5003-5004

  ~~~
  rc = spdk_nvme_ctrlr_cmd_abort(ctrlr, qpair, cid,
  			       nvme_abort_cpl, nvme_ctrlr);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4960-4962

  ~~~
  } else if (cpl->cdw0 & 0x1) {
  	NVME_CTRLR_WARNLOG(nvme_ctrlr, "Specified command could not be aborted.\n");
  	bdev_nvme_reset_ctrlr_async(nvme_ctrlr);
  ~~~

- `lib/nvmf/ctrlr.c` lines 4169

  ~~~
  rsp->cdw0 = 1U; /* Command not aborted */
  ~~~

- `lib/nvmf/tcp.c` lines 3600-3603

  ~~~
  case TCP_REQUEST_STATE_EXECUTING:
  [...]
  	rc = nvmf_ctrlr_abort_request(req);
  ~~~

- `lib/bdev/bdev.c` lines 7832-7834

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) {
  	return -ENOTSUP;
  }
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 847-858

  ~~~
  switch (io_type) {
  case SPDK_BDEV_IO_TYPE_WRITE: [...] case SPDK_BDEV_IO_TYPE_SEEK_HOLE: return true;
  default: return false;
  ~~~

- `lib/nvmf/tcp.c` lines 3609-3611

  ~~~
  case TCP_REQUEST_STATE_NEED_BUFFER:
  	nvmf_tcp_request_get_buffers_abort(tcp_req_to_abort);
  	nvmf_tcp_req_set_abort_status(req, tcp_req_to_abort);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2708-2709

  ~~~
  nvme_ctrlr->resetting = true;
  nvme_ctrlr->dont_retry = true;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2642-2644

  ~~~
  } else {
  	nvme_ctrlr_disconnect(nvme_ctrlr, bdev_nvme_reconnect_ctrlr);
  }
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 1791-1792

  ~~~
  ctrlr->adminq->transport_failure_reason = SPDK_NVME_QPAIR_FAILURE_LOCAL;
  nvme_transport_ctrlr_disconnect_qpair(ctrlr, ctrlr->adminq);
  ~~~

- `lib/nvmf/nvmf.c` lines 1732-1735

  ~~~
  /* Check for outstanding I/O */
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  	qpair->state_cb = _nvmf_qpair_destroy;
  ~~~

- `lib/nvmf/subsystem.c` lines 3012-3014

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
      spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  	SPDK_ERRLOG("Host ID is already attached to a different controller id 0x%04x\n",
  ~~~


## Other findings of this reader

- With timeout_us set on NVMe-oF, an I/O-queue timeout first reads CSTS by a synchronous Property Get on the admin queue (module/bdev/nvme/bdev_nvme.c:4984-4985, lib/nvme/nvme_fabric.c:146, lib/nvme/nvme.c:303-316). Against a target that answers nothing, this spins the calling SPDK thread for up to admin_timeout_ms (30 s default, lib/nvme/nvme_internal.h:190) per timed-out request before the reset is requested. Admin and Keep Alive timeouts skip this read.
- A target-side fence exists since v26.05: nvmf_set_config dup_host_policy=restrict_per_listener (default allow) rejects a new controller with the same Host ID on the same listener while the old controller exists, i.e. until its in-flight IO has drained (include/spdk/nvmf.h:66-78, lib/nvmf/subsystem.c:3008-3016, lib/nvmf/nvmf.c:1732-1739, CHANGELOG.md:392-402). It does not cover another listener or node, nor an initiator that restarted with a new Host ID.
- Resets started by bdev_nvme itself (timeout action, bdev reset, reset RPC) set dont_retry: all IO in flight on that controller is aborted with DNR and failed upward even with bdev_retry_count 3 (module/bdev/nvme/bdev_nvme.c:2708-2709, 2487-2489, 1716-1719). A raid1 leg therefore gets write errors from a timeout-triggered reset. Resets that follow an unexpected disconnect (bdev_nvme.c:3275-3277) do not set it.
- With reconnect_delay_sec 0 (default) IO is not held during a reset (module/bdev/nvme/bdev_nvme.c:1188-1193) and the controller is never deleted (bdev_nvme.c:2232-2235). After a failed reconnect the admin poller starts the next reset as soon as admin-queue processing returns an error again (bdev_nvme.c:2011-2022, lib/nvme/nvme_ctrlr.c:1936-1938), so reconnect attempts repeat back to back.
- bdev_retry_count 0 has side effects: in-flight IO does not fail over to a second path (doc/nvme_multipath.md:81-83), IO in flight on a path being detached fails upward (module/bdev/nvme/bdev_nvme.c:3787 with 1716-1719), and an IO channel cannot be created while the connection is down (bdev_nvme.c:3728-3731).
- For a second path the namespace must be offered under the same NSID (module/bdev/nvme/bdev_nvme.c:478-480, 5208-5212). If its identity differs, the attach RPC still returns success and the new controller stays attached without adding a path (bdev_nvme.c:5176-5179; test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c:3749-3767, 3788). The schema text says the default mode is failover (schema/schema.yaml:2076), but the code defaults to multipath (module/bdev/nvme/bdev_nvme_rpc.c:220).
