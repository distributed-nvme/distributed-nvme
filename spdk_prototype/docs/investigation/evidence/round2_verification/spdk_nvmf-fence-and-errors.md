# Re-check: NVMe-oF target fence and error claims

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

### N1.1: partly_correct (confidence high)

**Claim as tested.** The nvmf_subsystem_remove_host RPC removes the host NQN from the allow list (new connects refused), starts disconnecting that host's existing queue pairs, and replies only when no controller of that host NQN remains in the subsystem or a timeout passes. A queue pair is destroyed only after its outstanding requests have completed (the target does not cancel IO already given to the bdev layer). So a successful reply means no write of that host is in flight on that subsystem and none can arrive later. Check the RPC handler, what it waits for, the default timeout, what the reply is on timeout, and whether IO already in the bdev layer can still complete after a success reply. Pointers: lib/nvmf/nvmf_rpc.c:1640-1715; lib/nvmf/subsystem.c:1380-1460; lib/nvmf/nvmf.c:1540-1570, 1690-1745; lib/nvmf/ctrlr.c:5355-5370.

**Correction or qualification.** The mechanism is as claimed, but the conclusion needs two conditions the claim leaves out. (1) The subsystem must not allow any host: with allow_any_host set, the removed NQN can connect again at once. (2) The NQN must be on the list: otherwise (also on a second call after a timeout) the RPC fails at once with "Internal error" and disconnects nothing. The default wait is 15 s, checked every 5 ms. On timeout the reply is JSON-RPC error -32603 "Timeout reached during host removal"; the NQN stays off the list and IO still draining can complete later. After a success reply none can, as far as this process sees.

**Evidence.**

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1695-1697

  ~~~
  rc = spdk_nvmf_subsystem_remove_host(subsystem, ctx->host);
  if (rc != 0) {
  spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INTERNAL_ERROR, "Internal error");
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1314-1316

  ~~~
  if (host == NULL) {
  pthread_mutex_unlock(&subsystem->mutex);
  return -ENOENT;
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1703-1705

  ~~~
  rc = spdk_nvmf_subsystem_disconnect_host(subsystem, ctx->host,
  rpc_nvmf_subsystem_remove_host_done,
  ctx, ctx->timeout_ms);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1442-1443

  ~~~
  if (!nvmf_subsystem_has_ctrlr(ctx->subsystem, ctx->hostnqn)) {
  nvmf_subsystem_disconnect_host_complete(ctx, 0);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1546

  ~~~
  ctx->timeout_ms = timeout_ms == 0 ? NVMF_CTRLR_RESET_SHN_TIMEOUT_IN_MS : timeout_ms;
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_internal.h` lines 54-55

  ~~~
  #define NVMF_CC_RESET_SHN_TIMEOUT_IN_MS 10000
  #define NVMF_CTRLR_RESET_SHN_TIMEOUT_IN_MS (NVMF_CC_RESET_SHN_TIMEOUT_IN_MS + 5000)
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1649-1651

  ~~~
  if (status == -ETIMEDOUT) {
  spdk_jsonrpc_send_error_response(ctx->request, SPDK_JSONRPC_ERROR_INTERNAL_ERROR,
  "Timeout reached during host removal");
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1733-1735

  ~~~
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  SPDK_DTRACE_PROBE2_TICKS(nvmf_poll_group_drain_qpair, qpair, spdk_thread_get_id(group->thread));
  qpair->state_cb = _nvmf_qpair_destroy;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5363-5365

  ~~~
  if (TAILQ_EMPTY(&qpair->outstanding)) {
  qpair->state_cb(qpair->state_cb_arg, 0);
  }
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1562-1563

  ~~~
  count = spdk_bit_array_count_set(ctrlr->qpair_mask);
  if (count == 0) {
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1567

  ~~~
  spdk_thread_send_msg(ctrlr->subsys->thread, _nvmf_ctrlr_destruct, ctrlr);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1600-1602

  ~~~
  if (subsystem->allow_any_host) {
  pthread_mutex_unlock(&subsystem->mutex);
  return true;
  ~~~

- `spdk-26.09/test/nvmf/target/host_management.sh` lines 168-169

  ~~~
  # Remove host with timeout = 1000ms, expected fail
  run_io_and_calculate_remove_time fail --timeout-ms 1000
  ~~~


### N1.2: confirmed (confidence high)

**Claim as tested.** The target option dup_host_policy = restrict_per_listener makes the target refuse a new controller whose Host ID equals that of a controller that still exists in the same subsystem on the same listener; it is set through the startup-only RPC nvmf_set_config. Pointers: lib/nvmf/subsystem.c:2995-3040; module/event/subsystems/nvmf/nvmf_rpc.c:100-210; lib/nvmf/nvmf.c:515-570.

**Correction or qualification.** The check compares only the Host ID (not the host NQN) and the listener, covers NVMe subsystems only, and runs at the admin CONNECT, which is answered with Internal Device Error. nvmf_set_config sets it for the default target; the private runtime RPC nvmf_create_target also accepts dup_host_policy for further targets. An SPDK initiator's Host ID is a random UUID made at each process start and bdev_nvme has no parameter for it, so the policy does not hold back a restarted SPDK initiator.

**Evidence.**

- `spdk-26.09/lib/nvmf/subsystem.c` lines 3008-3009

  ~~~
  if (subsystem->opts.type == SPDK_NVMF_SUBTYPE_NVME &&
  subsystem->tgt->dup_host_policy == SPDK_NVMF_SUBSYSTEM_DUP_HOST_POLICY_RESTRICT_PER_LISTENER) {
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 3012-3013

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
  spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 3016

  ~~~
  return -EEXIST;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 460-461

  ~~~
  if (nvmf_subsystem_add_ctrlr(ctrlr->subsys, ctrlr)) {
  SPDK_ERRLOG("Unable to add controller to subsystem\n");
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 464

  ~~~
  rsp->status.sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `spdk-26.09/module/event/subsystems/nvmf/nvmf_rpc.c` lines 155

  ~~~
  {"dup_host_policy", offsetof(struct spdk_nvmf_tgt_conf, opts.dup_host_policy), rpc_decode_nvmf_dup_host_policy, true},
  ~~~

- `spdk-26.09/module/event/subsystems/nvmf/nvmf_rpc.c` lines 180

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_config", rpc_nvmf_set_config, SPDK_RPC_STARTUP)
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 567

  ~~~
  tgt->dup_host_policy = opts.dup_host_policy;
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1832

  ~~~
  opts.dup_host_policy = (enum spdk_nvmf_subsystem_dup_host_policy)ctx.dup_host_policy;
  ~~~

- `spdk-26.09/lib/nvme/nvme.c` lines 575

  ~~~
  spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);
  ~~~

- `spdk-26.09/test/nvmf/target/dup_host_policy.sh` lines 31

  ~~~
  $rpc_py nvmf_set_config --dup-host-policy restrict_per_listener
  ~~~


### N1.3: confirmed (confidence high)

**Claim as tested.** nvmf_ns_remove_host, for a namespace added with no_auto_visible, pauses the subsystem for that namespace ID, waits until IO outstanding on that namespace has drained, then hides the namespace from that host's controllers, so that after the RPC returns no IO of that host is in flight on that namespace and later commands fail. Pointers: lib/nvmf/nvmf_rpc.c:1445-1580; lib/nvmf/subsystem.c:1100-1140, 2355-2365; lib/nvmf/nvmf.c:2080-2110.

**Correction or qualification.** The drain covers the IO of every host on that namespace and every admin and fabrics command of the subsystem, in each poll group. While it lasts, new IO to that namespace, all admin commands (Keep Alive too) and new connects are queued. There is no timeout. Afterwards that host's commands to the namespace fail with Invalid Namespace or Format with Do Not Retry set, and the host gets a namespace-changed event; its controller and other namespaces stay. The host is matched by host NQN. The code requires no_auto_visible true; the schema text wrongly says false.

**Evidence.**

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1573-1574

  ~~~
  if (_rpc_nvmf_subsystem_pause(request, req->tgt_name, req->nqn, req->nsid,
  rpc_nvmf_ns_remove_host_paused, req, NULL, NULL)) {
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 2096-2098

  ~~~
  ns_info = &sgroup->ns_info[nsid - 1];
  ns_info->state = SPDK_NVMF_SUBSYSTEM_PAUSING;
  draining = (ns_info->io_outstanding > 0);
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 2149-2151

  ~~~
  if (sgroup->mgmt_io_outstanding > 0 || draining) {
  nvmf_sgroup_arm_completion(sgroup, cb_fn, cb_arg);
  return;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5665-5667

  ~~~
  if (spdk_unlikely(ns_info->state != SPDK_NVMF_SUBSYSTEM_ACTIVE)) {
  /* The namespace is not currently active. Queue this request. */
  TAILQ_INSERT_TAIL(&sgroup->queued, req, link);
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5629-5631

  ~~~
  if (sgroup->state != SPDK_NVMF_SUBSYSTEM_ACTIVE) {
  /* The subsystem is not currently active. Queue this request. */
  TAILQ_INSERT_TAIL(&sgroup->queued, req, link);
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_rpc.c` lines 1533

  ~~~
  ret = spdk_nvmf_ns_remove_host(subsystem, req->nsid, req->host, 0);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1133-1135

  ~~~
  if (ns->always_visible) {
  /* No individual host control */
  return -EPERM;
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1155-1157

  ~~~
  nvmf_ctrlr_ns_set_visible(ctrlr, nsid, visible);
  send_async_event_ns_notice(ctrlr);
  nvmf_ctrlr_ns_changed(ctrlr, nsid);
  ~~~

- `spdk-26.09/lib/nvmf/nvmf_internal.h` lines 632

  ~~~
  return ns && nvmf_ctrlr_ns_is_visible(ctrlr, nsid) ? ns : NULL;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5232-5233

  ~~~
  ns = nvmf_ctrlr_get_ns(ctrlr, nsid);
  if (spdk_unlikely(ns == NULL || ns->bdev == NULL)) {
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5236-5237

  ~~~
  response->status.sc = SPDK_NVME_SC_INVALID_NAMESPACE_OR_FORMAT;
  response->status.dnr = 1;
  ~~~

- `spdk-26.09/schema/schema.yaml` lines 4000-4001

  ~~~
  Note: the namespace must have been added to the subsystem with
  no_auto_visible = false (see @ref rpc_nvmf_subsystem_add_ns).
  ~~~

- `spdk-26.09/test/nvmf/target/ns_masking.sh` lines 110-111

  ~~~
  # hot detach ns2 should not work, since ns2 is auto-visible
  NOT $rpc_py nvmf_ns_remove_host $SUBSYSNQN 2 $HOSTNQN1
  ~~~


### N1.4: confirmed (confidence high)

**Claim as tested.** When a bdev IO under a namespace fails with the plain bdev status FAILED, the host receives NVMe generic status Internal Device Error without the Do Not Retry bit (not a path-related status); and raid0 completes a parent IO with plain FAILED whenever a member IO fails, discarding the member's NVMe status. Pointers: lib/bdev/bdev.c:8300-8360; lib/nvmf/ctrlr_bdev.c:70-105; module/bdev/raid/raid0.c:25-55.

**Correction or qualification.** The same mapping applies to every bdev status other than success, NVMe error, aborted and miscompare. If the host enabled ACRE, the target also sets CRD to 1. raid0 does the same for flush and unmap as for read and write.

**Evidence.**

- `spdk-26.09/lib/bdev/bdev.c` lines 8354-8356

  ~~~
  } else {
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 98-100

  ~~~
  response->cdw0 = cdw0;
  response->status.sc = sc;
  response->status.sct = sct;
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 459

  ~~~
  memset(&tcp_req->rsp, 0, sizeof(tcp_req->rsp));
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5490-5491

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  rsp->status.crd = 1;
  ~~~

- `spdk-26.09/module/bdev/raid/raid0.c` lines 49-51

  ~~~
  } else {
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  }
  ~~~

- `spdk-26.09/module/bdev/raid/raid0.c` lines 277-279

  ~~~
  raid_bdev_io_complete_part(raid_io, 1, success ?
  SPDK_BDEV_IO_STATUS_SUCCESS :
  SPDK_BDEV_IO_STATUS_FAILED);
  ~~~


### N1.5: confirmed (confidence high)

**Claim as tested.** Both the NVMe-oF target (for a namespace's bdev) and the raid module (for each member bdev) open the bdev for write and take an exclusive write claim, and a second write open or claim of a claimed bdev fails; so within one SPDK process one bdev cannot be at once a raid member and an NVMe-oF namespace, nor a namespace in two subsystems. Check exactly which claim type each takes and whether any shared-claim option exists for either. Pointers: lib/nvmf/subsystem.c:2580-2632; module/bdev/raid/bdev_raid.c:3465-3500; lib/bdev/bdev.c:8940-8955, 9480-9515.

**Correction or qualification.** Both call spdk_bdev_module_claim_bdev(), the legacy claim of type SPDK_BDEV_CLAIM_EXCL_WRITE (exclusive_write); nvmf passes its descriptor, raid passes NULL. Neither has an option for a shared claim; the shared type READ_MANY_WRITE_SHARED exists in the bdev library, but no module in the tree uses it. Read-only opens of a claimed bdev still succeed. The limit holds per SPDK process.

**Evidence.**

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2591

  ~~~
  rc = spdk_bdev_open_ext_v2(bdev_name, true, nvmf_ns_event, ns, &open_opts, &ns->desc);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3475

  ~~~
  rc = spdk_bdev_open_ext(base_info->name, true, raid_bdev_event_base_bdev, NULL, &desc);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3494-3496

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  if (rc != 0) {
  SPDK_ERRLOG("Unable to claim this bdev as it is already claimed\n");
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8949

  ~~~
  if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8950-8952

  ~~~
  LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  spdk_spin_unlock(&bdev->internal.spinlock);
  return -EPERM;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 9500-9501

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 9510-9511

  ~~~
  bdev->internal.claim_type = SPDK_BDEV_CLAIM_EXCL_WRITE;
  bdev->internal.claim.v1.module = module;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 9827-9828

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE &&
  bdev->internal.claim_type != type) {
  ~~~

- `spdk-26.09/include/spdk/bdev_module.h` lines 202

  ~~~
  SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED
  ~~~


### N1.6: confirmed (confidence high)

**Claim as tested.** The NVMe/TCP initiator has no interrupt-mode support, and bdev_nvme refuses to attach such a controller when the application runs in interrupt mode; so a node that needs bdev_nvme over TCP (every controller node in the plan) cannot run its reactors in interrupt mode and must busy-poll. The NVMe-oF TCP target itself supports interrupt mode. Pointers: lib/nvme/nvme_transport.c:165-190; lib/nvme/nvme_tcp.c (search for interrupt, get_fd); module/bdev/nvme/bdev_nvme.c:6070-6090; doc/nvme_interrupt_mode.md; doc/nvmf_interrupt_mode.md; doc/interrupt_mode.md.

**Correction or qualification.** bdev_nvme refuses by transport type before it connects: in interrupt mode it accepts only PCIe and RDMA and returns -ENOTSUP for TCP. 'Must busy-poll' needs one softening: without app interrupt mode the dynamic scheduler still moves idle threads to the main core and switches reactors that hold no thread to interrupt mode, so at least the main core spins, not necessarily every core. The TCP target's interrupt mode needs the POSIX sock implementation, not uring.

**Evidence.**

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 7017-7019

  ~~~
  if (spdk_interrupt_mode_is_enabled()) {
  if (trid->trtype == SPDK_NVME_TRANSPORT_PCIE ||
  trid->trtype == SPDK_NVME_TRANSPORT_RDMA) {
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 7022-7024

  ~~~
  SPDK_ERRLOG("Interrupt mode is only supported with PCIe and RDMA transports\n");
  free_nvme_async_probe_ctx(ctx);
  return -ENOTSUP;
  ~~~

- `spdk-26.09/lib/nvme/nvme_transport.c` lines 179-180

  ~~~
  if (transport->ops.ctrlr_enable_interrupts != NULL) {
  return transport->ops.ctrlr_enable_interrupts(ctrlr);
  ~~~

- `spdk-26.09/lib/nvme/nvme_transport.c` lines 183

  ~~~
  return -ENOTSUP;
  ~~~

- `spdk-26.09/lib/nvme/nvme_tcp.c` lines 3089-3091

  ~~~
  /*
   * Handle disconnected qpairs when interrupt support gets added.
   */
  ~~~

- `spdk-26.09/lib/nvme/nvme_rdma.c` lines 4242

  ~~~
  .ctrlr_enable_interrupts = nvme_rdma_ctrlr_enable_interrupts,
  ~~~

- `spdk-26.09/doc/nvme_interrupt_mode.md` lines 29-30

  ~~~
  * Not all transports support interrupt-capable queue pairs. For the initiator
    side, PCIe and RDMA support interrupt mode.
  ~~~

- `spdk-26.09/doc/nvmf_interrupt_mode.md` lines 3

  ~~~
  The NVMe-oF target supports interrupt mode for the vfio-user, TCP, and RDMA transports.
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 1700-1701

  ~~~
  if (spdk_interrupt_mode_is_enabled()) {
  tgroup->intr = SPDK_INTERRUPT_REGISTER_FOR_EVENTS(spdk_sock_group_get_interruptfd(
  ~~~

- `spdk-26.09/doc/scheduler.md` lines 96-97

  ~~~
  When a reactor has no scheduled `spdk_thread`s it is switched into interrupt
  mode and stops actively polling. After enough threads become active, the
  ~~~


## Other findings of this reader

- N1.1 (paths in these notes are under spdk-26.09): the RPC cannot be repeated. After a timeout or a lost reply, a second call fails at once with -32603 "Internal error" (NQN no longer on the list) and starts no disconnect or wait (lib/nvmf/nvmf_rpc.c:1695-1701). The caller must poll nvmf_subsystem_get_controllers, which shows hostnqn.
- N1.1, N1.3: "not in flight" is local to one SPDK process. When its connection is torn down, the SPDK TCP initiator completes its outstanding requests itself as aborted (lib/nvme/nvme_tcp.c:475, 1268-1286), while the remote target only drains what its bdev already has. A fence on a controller node can succeed while a write it passed on still runs on a disk node.
- N1.3: Keep Alive is queued with all admin commands during the pause (lib/nvmf/ctrlr.c:5629-5632), and only an executed Keep Alive refreshes the timer (lib/nvmf/ctrlr.c:4499), so a drain longer than KATO can disconnect every host of the subsystem. After the hide an SPDK initiator unregisters the bdev (module/bdev/nvme/bdev_nvme.c:5325-5327): a raid member is hot-removed, not only failed.
- Identity: the two fence RPCs match the host NQN, dup_host_policy the Host ID. bdev_nvme's default host NQN comes from the same per-process random UUID (lib/nvme/nvme.c:1689-1690), so fencing by NQN needs an explicit hostnqn on every attach. An IO-queue CONNECT's host NQN is checked against the allow list but not against the controller it joins, which is found by CNTLID alone (lib/nvmf/ctrlr.c:899).
- N1.4: an SPDK initiator re-submits a command that failed with a non-path status and without DNR up to bdev_retry_count (default 3) times on the same path (module/bdev/nvme/bdev_nvme.c:285, 1681-1682, 1716-1717). lvol also turns every blobstore error but ENOMEM into FAILED (module/bdev/lvol/vbdev_lvol.c:868-873). raid1 acknowledges a write if any member succeeded and removes the members whose write failed (module/bdev/raid/raid1.c:56-62, 288).
- Ticket design: nothing NVMe-specific passes through raid. nvmf gives the bdev layer only CDW12 and CDW13 of a write (lib/nvmf/ctrlr_bdev.c:309-312); raid0 and raid1 forward neither (module/bdev/raid/raid0.c:121-124, raid1.c:43-47); a raid parent's completion CDW0 stays 0 (lib/bdev/bdev.c:4081); raid bdevs do not support the NVMe passthrough IO type (module/bdev/raid/bdev_raid.c:1056-1068).
