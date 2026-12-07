# SPDK bdev_nvme initiator: legs to disk nodes and links between controller nodes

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

bdev_nvme can carry both links, and much of what the plan needs exists: ANA-aware multipath, adding a path at run time without disturbing the bdev (so a slice can move to a standby under a raid0), per-controller reconnect policy, I/O timeouts, fast TCP failure detection, unmap toward an lvol target. But the defaults are wrong for this use and several facts cut against the plan as read. With defaults a silent disk node stalls a raid1 write until kernel TCP gives up (about 15 minutes, from memory); keep-alive detects nothing on the initiator. With settings the stall can be 2-5 s, better than the kernel's 9-10 s. Detection and retry options are process-wide and frozen once a controller is attached, so legs and slice imports cannot differ without a patch. bdev_nvme re-sends writes after reconnect by default and can never cancel a sent write; fencing must come from elsewhere. No flush reaches an SSD in this stack (lvol has neither flush nor a write-cache flag). raid0 turns every relay failure into a generic error and disappears if an import bdev is unregistered. The host ID is random per process and not settable by RPC. The ticket spec's forwarding path (passthrough, CDW2/3/14) cannot pass through a raid0; new plumbing is needed.

## Findings

### Q1-defaults-keepalive. Q1. With defaults, what detects a silent or dead target, and what does keep-alive do on the initiator?

**Answer.** Nothing in SPDK. Defaults: keep_alive_timeout_ms 10000, timeout_us 0, action_on_timeout none, transport_ack_timeout 0. Keep Alive is sent every keep_alive_timeout_ms/2 (5 s), but its completion callback is empty, so a missing answer triggers nothing; keep-alive only lets the TARGET drop a dead initiator (the same value is sent as KATO). An I/O timeout exists only if timeout_us > 0; with 0 no callback is registered. Unanswered commands and keep-alives just stay outstanding or queue. Only the kernel's TCP retransmission limit ends the connection, roughly 15 minutes with Linux defaults (that figure is from memory). SPDK's own doc calls default detection 'very slow'.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small but mandatory work: the defaults are unusable for this plan; the agent must set detection options before the first attach.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 272-274

  ~~~
  .action_on_timeout = SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE,
  .keep_alive_timeout_ms = SPDK_BDEV_NVME_DEFAULT_KEEP_ALIVE_TIMEOUT_IN_MS,
  .timeout_us = 0,
  ~~~

- `lib/nvme/nvme_ctrlr.c` lines 5033-5035

  ~~~
  nvme_keep_alive_completion(void *cb_ctx, const struct spdk_nvme_cpl *cpl)
  {
  /* Do nothing */
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6152

  ~~~
  if (g_opts.timeout_us > 0) {
  ~~~

- `doc/nvme_multipath.md` lines 50-51

  ~~~
  By default, error detection on a qpair is very slow for TCP and RDMA transports. For fast error
  detection, a global option, `transport_ack_timeout`, is useful.
  ~~~


### Q1-ack-timeout. Q1. What does transport_ack_timeout do over TCP, and which detector fires first?

**Answer.** transport_ack_timeout = N sets TCP_USER_TIMEOUT = 2^N ms on every qpair socket (11 -> 2 s, 12 -> 4 s, 13 -> 8 s; default 0 = not set). The kernel then closes a connection whose sent data stays unacknowledged that long. An in-flight I/O supplies such data on an I/O socket; the 5 s keep-alive does on the admin socket. It cannot catch a target whose kernel still ACKs while the SPDK app hangs (inferred; TCP behaviour from memory); that case needs timeout_us. No SO_KEEPALIVE is set anywhere. With both set, the shorter one fires first. A target process that dies on a live kernel is noticed at the next poll (FIN/RST).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports: detection can be made faster than the kernel stack's 9-10 s. The plan must set both the ack timeout and an I/O timeout.

**Evidence.**

- `include/spdk/nvme.h` lines 264-266

  ~~~
  * until connection is closed forcefully.
  * The value of ACK timeout is calculated according to the formula
  * 2^(transport_ack_timeout) msec.
  ~~~

- `lib/nvme/nvme_tcp.c` lines 2573-2574

  ~~~
  if (ctrlr->opts.transport_ack_timeout) {
  opts.ack_timeout = 1ULL << ctrlr->opts.transport_ack_timeout;
  ~~~

- `lib/sock/sock.c` lines 475

  ~~~
  rc = setsockopt(fd, IPPROTO_TCP, TCP_USER_TIMEOUT, &to, sizeof(to));
  ~~~


### Q1-timeout-action. Q1. What do timeout_us and action_on_timeout (none, reset, abort) do?

**Answer.** With timeout_us > 0 every outstanding request is checked on each poll; the callback fires once per request. none: a debug log, the I/O stays outstanding. reset: full controller reset. abort: sends an NVMe Abort for that command; if it cannot be sent, fails, or the target answers 'not aborted', the controller is reset. An admin timeout, including a Keep Alive unanswered for keep_alive_timeout_ms (checked only when timeouts are enabled), ends in a reset for both reset and abort. So with timeouts on, an idle silent target is noticed after at most keep_alive/2 + keep_alive_timeout_ms (15 s with the default keep-alive).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports. Use reset; abort cannot cancel anything on an lvol-backed target (see Q9-late-write).

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 5017-5018

  ~~~
  case SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE:
  NVME_CTRLR_DEBUGLOG(nvme_ctrlr, "No action for nvme controller timeout.\n");
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4960-4962

  ~~~
  } else if (cpl->cdw0 & 0x1) {
  NVME_CTRLR_WARNLOG(nvme_ctrlr, "Specified command could not be aborted.\n");
  bdev_nvme_reset_ctrlr_async(nvme_ctrlr);
  ~~~

- `lib/nvme/nvme.c` lines 428-429

  ~~~
  if (req->cmd.opc == SPDK_NVME_OPC_KEEP_ALIVE && ctrlr->opts.keep_alive_timeout_ms) {
  timeout_ticks = ctrlr->opts.keep_alive_timeout_ms * spdk_get_ticks_hz() / SPDK_SEC_TO_MSEC;
  ~~~


### Q1-inflight-status. Q1. What status do I/Os in flight complete with when the target is declared dead?

**Answer.** Every disconnect of a TCP qpair completes all its outstanding requests locally with generic status ABORTED_SQ_DELETION (08h). DNR is 0 when the transport noticed the loss (socket error, ack timeout) and 1 when the disconnect is part of a reset (timeout action, reset RPC, bdev reset). With DNR 0 the bdev retry logic applies; with DNR 1 it does not. What the layer above finally sees is bdev status NVME_ERROR carrying 0h/08h, or plain FAILED when a re-driven I/O found no path. A command the target really aborted comes back as ABORTED_BY_REQUEST and is reported as bdev status ABORTED.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Neutral: all of these mean 'result unknown' and must be handled that way, as the ticket spec requires.

**Evidence.**

- `lib/nvme/nvme_tcp.c` lines 1275-1277

  ~~~
  cpl.status.sc = SPDK_NVME_SC_ABORTED_SQ_DELETION;
  cpl.status.sct = SPDK_NVME_SCT_GENERIC;
  cpl.status.dnr = dnr;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2487-2488

  ~~~
  if (nvme_qpair->ctrlr->dont_retry) {
  spdk_nvme_qpair_set_abort_dnr(qpair, true);
  ~~~


### Q2-meaning. Q2. What do ctrlr_loss_timeout_sec, reconnect_delay_sec and fast_io_fail_timeout_sec mean, and are new I/Os queued or failed while reconnecting?

**Answer.** All three are per controller (attach parameters; defaults 0/0/0). ctrlr_loss_timeout_sec: how long to keep trying before the controller is deleted (-1 = for ever). reconnect_delay_sec: pause between attempts. fast_io_fail_timeout_sec: after this long, stop queueing and fail I/O. Rule: loss = 0 forces the other two to 0. New I/O with no usable path is queued (re-driven every 1 s, not counted against the retry limit) only if bdev_retry_count != 0 and the controller counts as 'not failed', which during a reset is true only when reconnect_delay_sec != 0. Otherwise it fails at once. fast_io_fail is evaluated only when a reconnect attempt ends; an attempt against a silent node has no timeout unless tcp_connect_timeout_ms is set (default 0).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small work: pick values per link type, and set tcp_connect_timeout_ms, or fast_io_fail_timeout_sec is no real bound against a silent node.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1188-1190

  ~~~
  if (nvme_ctrlr->resetting) {
  if (nvme_ctrlr->opts.reconnect_delay_sec != 0) {
  return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1762-1763

  ~~~
  if (any_io_path_may_become_available(nbdev_ch)) {
  bdev_nvme_queue_retry_io(nbdev_ch, bio, 1000ULL);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2418-2419

  ~~~
  if (bdev_nvme_check_fast_io_fail_timeout(nvme_ctrlr)) {
  nvme_ctrlr->fast_io_fail_timedout = true;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6844

  ~~~
  SPDK_ERRLOG("Both reconnect_delay_sec and fast_io_fail_timeout_sec must be 0 if ctrlr_loss_timeout_sec is 0.\n");
  ~~~

- `include/spdk/nvme.h` lines 5035

  ~~~
  * Time in msec to wait until connection is done (0 = no timeout).
  ~~~


### Q2-defaults-first-disconnect. Q2. What happens with the defaults at the first disconnect?

**Answer.** In-flight I/O is aborted locally and re-driven; because reconnect_delay_sec = 0 the controller counts as failed while it resets, so the I/O fails upward within about a second, unless the reset has already succeeded, in which case it is sent again. New I/O fails at once. If the reset fails, nothing is scheduled and nothing is deleted: the controller stays attached in state 'failed' and the bdev stays registered. But the admin poller (every 10 ms) gets an error from the failed controller and starts another reset each time, so there is an endless reconnect loop without back-off. The RPC text '0 means no reconnect' does not describe the code; a unit test with default options relies on this recovery.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Mostly supports raid1 legs (fail fast, self-recovering) but adds agent work: a recovered leg comes back silently and must be re-added and rebuilt. Use reconnect_delay_sec > 0 to avoid the tight loop.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 2306

  ~~~
  if (success || nvme_ctrlr->opts.reconnect_delay_sec == 0) {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2020-2022

  ~~~
  } else {
  bdev_nvme_failover_ctrlr(nvme_ctrlr);
  }
  ~~~

- `lib/nvme/nvme_qpair.c` lines 875-876

  ~~~
  if (spdk_unlikely(qpair->ctrlr->is_failed &&
  nvme_qpair_get_state(qpair) != NVME_QPAIR_DISCONNECTING)) {
  ~~~

- `test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c` lines 4520-4521

  ~~~
  /* Path 2 recovers */
  ctrlr2->fail_reset = false;
  ~~~

- `test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c` lines 4526

  ~~~
  CU_ASSERT(ctrlr2->is_failed == false);
  ~~~


### Q2-loss-timeout. Q2. After the controller loss timeout, is the bdev unregistered (a hot-remove event to raid)?

**Answer.** Yes. When ctrlr_loss_timeout_sec expires the controller is destructed and its namespaces are depopulated. If that was the bdev's last path, the bdev is unregistered, which is a hot-remove event for whoever has it open. In multipath mode with another path left, only that path's I/O paths go away and the bdev stays. raid reacts to the remove event: raid1 loses the leg; a raid0, having no redundancy, is deconfigured as a whole (raid code, quoted for the link). So the slice imports under raid0 must never lose their last path: ctrlr_loss_timeout_sec = -1 there, and a new path must be added before the old one is removed.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds a hard rule for the relay links: never let an import bdev be unregistered, or the volume's raid0 disappears on that relay CN.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 2321-2322

  ~~~
  } else if (bdev_nvme_check_ctrlr_loss_timeout(nvme_ctrlr)) {
  return OP_DESTRUCT;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5266-5268

  ~~~
  nbdev->ref--;
  if (nbdev->ref == 0) {
  spdk_bdev_unregister(&nbdev->disk, NULL, NULL);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 2334-2335

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
  /* This raid bdev does not tolerate removing a base bdev. */
  ~~~


### Q3-rules. Q3. What is the bdev_retry_count default and which errors are retried?

**Answer.** Default 3 (-1 = infinite). Never retried: DNR set, ABORTED_BY_REQUEST, I/O with an accel sequence. Path-type failures (status type 3h including ANA, the local ABORTED_SQ_DELETION, path or controller unavailable) are retried with zero delay and WITHOUT counting, as long as some path may come back. Any other error without DNR is retried up to bdev_retry_count times, delayed by the target's command retry delay. A submit that finds no path is re-driven every second, also uncounted. transport_retry_count (default 4) is not used by the TCP initiator at all (grep: no reference in nvme_tcp.c), so over TCP bdev_nvme is the only retry layer.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Neutral fact; with the default the layer below raid hides errors and re-sends, which neither raid1 legs nor the ticket spec want.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1716-1718

  ~~~
  if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
  (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) {
  goto complete;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1666-1668

  ~~~
  if (spdk_nvme_cpl_is_path_error(cpl) ||
  spdk_nvme_cpl_is_aborted_sq_deletion(cpl) ||
  !nvme_io_path_is_available(io_path) ||
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1680-1682

  ~~~
  *_delay_ms = 0;
  } else {
  bio->retry_count++;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 285

  ~~~
  .bdev_retry_count = 3,
  ~~~


### Q3-resend. Q3. Can a write be sent again after a reconnect while the first copy may still be executing on the target?

**Answer.** Yes. The first copy was completed locally when the connection was cut; the initiator does not know whether the target received it or is still executing it. The re-drive clears the path and submits the same write on whatever path is available: the same controller after a reconnect, or another path in multipath mode. bdev_nvme has no wait for the old association to end at the target and no fencing step. It happens whenever retries are on: with a delayed reconnect (I/O is held, then re-sent), with multipath (re-sent at once), and even with the defaults if the reset finishes before the 1 s re-drive. This is the fact the ticket spec starts from; it holds in this tree.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Confirms the stale-write problem exists inside the plan's own CN-to-CN and CN-to-DN hops, not only on the host paths; the ticket mechanism or fencing is required, not optional.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1670-1671

  ~~~
  bdev_nvme_clear_current_io_path(nbdev_ch);
  bio->io_path = NULL;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1391-1392

  ~~~
  ch = spdk_io_channel_from_ctx(nbdev_ch);
  bdev_nvme_submit_request(ch, bdev_io);
  ~~~


### Q3-retry-zero. Q3. What changes with bdev_retry_count = 0?

**Answer.** The first check is then always true, so every error completes at once, path and ANA errors included, and a submit without a path fails instead of queueing. Each bdev I/O goes on the wire at most once. Multipath no longer re-sends a failed I/O on another path (the doc says so); new I/O still picks a healthy path. Nothing is held during a reconnect. Side effect: a thread cannot create an I/O channel for a controller that is down, and a raid channel fails if any member channel fails, so a raid with a member whose controller is down cannot be opened by a new thread at that moment.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds medium work. Zero is what the ticket spec needs, but it removes the relay's ability to hold I/O during an owner failover and can block new channels during an outage; see X1-global-options for the per-controller patch.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1756

  ~~~
  if (g_opts.bdev_retry_count == -1 || bio->retry_count < g_opts.bdev_retry_count) {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3728

  ~~~
  if (nvme_ctrlr->opts.reconnect_delay_sec == 0 || g_opts.bdev_retry_count == 0) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 289-291

  ~~~
  if (!raid_ch->base_channel[i]) {
  SPDK_ERRLOG("Unable to create io channel for base bdev\n");
  goto err;
  ~~~

- `doc/nvme_multipath.md` lines 81-83

  ~~~
  NOTE: The `bdev_retry_count` is not directly used but is required to be non-zero for the process
  of multipath mode failing over to a different path because the retry count is checked first always
  when an I/O is returned with error.
  ~~~


### Q4-modes-ana. Q4. How does multipath inside bdev_nvme work (modes, policies, ANA, path switch)?

**Answer.** Two modes. failover: one controller with a list of alternate addresses, only one connected; a switch is a reconnect, and the doc warns of delays and failed I/O. multipath: one controller per path under one name, one bdev, a path list per thread; policy active_passive (default) or active_active (round robin or queue depth). ANA is honoured: only optimized and non-optimized paths are used, optimized first; the ANA log is read at attach, on ANA-change events and on ANA errors; with only inaccessible paths I/O waits up to ANATT (10 s from an SPDK target), then fails. On a path error the I/O is re-queued with zero delay and goes to another path at once (needs bdev_retry_count != 0). Not after a timeout-driven reset or abort: those are failed upward.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports: an ANA-aware standby path between CNs is available without new code.

**Evidence.**

- `doc/nvme_multipath.md` lines 5-7

  ~~~
  The NVMe bdev module supports two modes: failover and multipath. In failover mode, only one
  active connection is maintained and alternate paths are connected only during the switch-over.
  This can lead to delays and failed I/O reported to upper layers, but it does reduce the number
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1133-1135

  ~~~
  switch (nvme_ns->ana_state) {
  case SPDK_NVME_ANA_OPTIMIZED_STATE:
  case SPDK_NVME_ANA_NON_OPTIMIZED_STATE:
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 1672-1673

  ~~~
  if (spdk_nvme_cpl_is_ana_error(cpl)) {
  nvme_ctrlr_request_ana_update(nvme_ctrlr, io_path->nvme_ns);
  ~~~


### Q4-add-path. Q4. When a slice moves to a standby CN, can a new path be added at run time so that the bdev stays in place and the raid0 above is not disturbed?

**Answer.** Yes. Attaching again with the same controller name in multipath mode creates a second controller, matches its namespace to the existing bdev by NSID and adds an I/O path to every open channel. The bdev object, name and UUID stay; raid0 sees nothing. Conditions enforced: same subsystem NQN and host NQN (the host NQN must be passed again, despite the RPC text), a different network address, a cntlid not used by another path of that name (two SPDK targets both start at 1 unless given disjoint ranges), a shareable namespace with equal NGUID/EUI64/UUID, the same multipath options. The old path may be dead while the new one is added (inferred). Then detach the old path by address. Pass 'multipath' explicitly: code default and RPC text disagree.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the standby takeover for relays. Adds small work: disjoint cntlid ranges per CN, identical namespace identity on old and new owner, and the add-before-remove order in the agent.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 5210-5212

  ~~~
  rc = nvme_bdev_create(nvme_ctrlr, nvme_ns);
  } else {
  rc = nvme_bdev_add_ns(bdev, nvme_ns);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5189-5190

  ~~~
  /* Add nvme_io_path to nvme_bdev_channels dynamically. */
  nvme_bdev_for_each_channel(nbdev,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5937-5938

  ~~~
  if (cdata->cntlid == tmp_cdata->cntlid) {
  NVME_CTRLR_ERRLOG(tmp, "cntlid %u are duplicated.\n", tmp_cdata->cntlid);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5176-5177

  ~~~
  if (tmp_ns->ns != NULL && !bdev_nvme_compare_ns(nvme_ns->ns, tmp_ns->ns)) {
  NVME_NS_ERRLOG(nvme_ns, "Namespaces are not identical.\n");
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 410

  ~~~
  if (strncmp(ctrlr_opts.hostnqn, mp_ctrlr_opts->hostnqn, SPDK_NVMF_NQN_MAX_LEN) != 0) {
  ~~~


### Q5-identity. Q5. Which host NQN and host ID does the initiator present, and is the default host ID random per process?

**Answer.** Host NQN: the default is 'nqn.2014-08.org.nvmexpress:uuid:<host ID>'; it can be set per attach with the RPC parameter hostnqn. Host ID: a UUID generated once when the NVMe driver initialises, so yes, it is random per process start, and it is the same for every controller of that process. Both are copied into the Connect data of every qpair. The target side uses the host ID for its duplicate-host check and for reservations (nvmf area).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small work: pass hostnqn on every attach. A host ID that changes at each restart breaks any DN-side rule keyed on it (ticket spec rule 10.5).

**Evidence.**

- `lib/nvme/nvme.c` lines 575

  ~~~
  spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);
  ~~~

- `lib/nvme/nvme_fabric.c` lines 556-557

  ~~~
  memcpy(nvmf_data->hostid, ctrlr->opts.extended_host_id, sizeof(nvmf_data->hostid));
  snprintf(nvmf_data->hostnqn, sizeof(nvmf_data->hostnqn), "%s", ctrlr->opts.hostnqn);
  ~~~

- `schema/schema.yaml` lines 2049-2051

  ~~~
  - name: hostnqn
  type: string
  description: NVMe-oF target hostnqn
  ~~~


### Q5-hostid-rpc. Q5. Can the host ID be set per attach?

**Answer.** Not by RPC. The driver has the option (extended_host_id) and a C caller of spdk_bdev_nvme_create() can fill it, but bdev_nvme_attach_controller has no parameter for it and I found no application-level option. Searched for 'hostid', 'host_id', 'extended_host_id' in schema/schema.yaml, module/bdev/nvme, lib and app: only the driver defaults and the Connect code use the field; 'hostid' inside bdev_nvme means host address and port. The ticket spec lists 'a way to give B a fixed host ID' as missing; that is confirmed for this tree.

**Basis:** `not_found`. **Confidence:** high.

**What it means for the plan.** Adds a small source patch (one RPC field copied into the controller options).

**Evidence.**

- `include/spdk/nvme.h` lines 204

  ~~~
  uint8_t extended_host_id[16];
  ~~~

- `schema/schema.yaml` lines 2024-2110

  ~~~
  - name: hostnqn
  type: string
  description: NVMe-oF target hostnqn
  ~~~


### Q6-queues. Q6. Is there one I/O queue pair per controller per SPDK thread, and how many connections does a node with T threads and L controllers hold?

**Answer.** Yes: one admin qpair per controller shared by all threads, plus one I/O qpair per controller per SPDK thread, created when that thread first opens a channel to a bdev of that controller. Over TCP each qpair is one socket. Upper bound: L x (T + 1) connections; a raid bdev opens every member on each thread that uses it, so the bound is reached. In multipath mode each path is its own controller. All admin queues are polled every 10 ms on the app thread, which also sends the keep-alives. One controller can carry many namespaces, and namespaces added or removed later appear or vanish as bdevs through the namespace-change event.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds design work: export one subsystem per node pair with a namespace per leg or slice, not one subsystem per leg, or connections and app-thread polling grow with the number of legs.

**Evidence.**

- `doc/nvme_multipath.md` lines 26-28

  ~~~
  I/O and admin qpairs are necessary to access an NVMe-oF controller. A single admin qpair is created
  and is shared by all SPDK threads. To submit I/O without taking locks, for each SPDK thread, an I/O
  qpair is created as a dynamic context of an I/O channel for an NVMe-oF controller.
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3746

  ~~~
  return nvme_qpair_create(nvme_ctrlr, ctrlr_ch);
  ~~~

- `lib/nvme/nvme_tcp.c` lines 2586

  ~~~
  tqpair->sock = spdk_sock_connect(ctrlr->trid.traddr, port, &opts,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6132-6133

  ~~~
  nvme_ctrlr->adminq_timer_poller = SPDK_POLLER_REGISTER(bdev_nvme_poll_adminq, nvme_ctrlr,
  period);
  ~~~


### Q7-flush. Q7. What happens to a flush with enable_flush off, how is the write cache attribute reported upward, and what does it mean for durability?

**Answer.** A FLUSH bdev I/O is completed with success on the spot, never sent, unless the bdev has write_cache AND enable_flush is on. write_cache comes from the remote controller's volatile-write-cache bit. In this tree the SPDK target sets that bit only if a namespace bdev has write_cache; lvol never sets it and raid forces it to 0. lvol also does not support FLUSH, and the target answers a Flush for such a bdev with success without doing anything. So in the plan's stack no flush reaches a physical SSD: not from the host (it is told there is no volatile cache), not from CN to DN, even with enable_flush = true. An acknowledged write is durable only if the SSDs have power-loss protection or their cache is off.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the stated durability goal on SSDs with a volatile cache until fixed: implement FLUSH in lvol/blobstore and propagate write_cache through lvol and raid (medium work), or require power-loss-protected SSDs.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 3442-3444

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) {
  bdev_nvme_io_complete(nbdev_io, 0);
  return;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4726-4727

  ~~~
  disk->write_cache = 0;
  if (cdata->vwc.present) {
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  response->status.sct = SPDK_NVME_SCT_GENERIC;
  response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 856-858

  ~~~
  return true;
  default:
  return false;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~


### Q8-unmap-wz. Q8. Are unmap and write zeroes supported end to end toward an SPDK target that exports an lvol, and what does the bdev report?

**Answer.** For a single hop (bdev_nvme -> SPDK target -> lvol): yes. The target sets the Dataset Management and Write Zeroes bits when every namespace bdev of the subsystem supports UNMAP / WRITE_ZEROES; lvol does unless the blob is read-only. bdev_nvme then reports both io types, sends DSM deallocate and Write Zeroes, and takes the limits from the target (defaults: one range of 2097152 blocks per unmap, write zeroes 2^12 pages); the bdev layer splits larger requests. Caveats: a read-only lvol (snapshot) in the same subsystem turns both bits off for all its namespaces (inferred); and raid sits in between in the plan: raid advertises UNMAP but not WRITE_ZEROES, so above a raid, write zeroes become ordinary writes of zeros.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports space reclaim across one hop. Note for the plan: write zeroes does not survive a raid layer as a command, and read-only lvols should not share a subsystem with namespaces that need unmap.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 3642-3644

  ~~~
  case SPDK_BDEV_IO_TYPE_UNMAP:
  cdata = spdk_nvme_ctrlr_get_data(ctrlr);
  return cdata->oncs.nvmdsmsv;
  ~~~

- `lib/nvmf/ctrlr.c` lines 3493-3495

  ~~~
  cdata->oncs.nvmdsmsv = ctrlr->cdata.oncs.nvmdsmsv && nvmf_ctrlr_dsm_supported(ctrlr);
  cdata->oncs.nvmwzsv = ctrlr->cdata.oncs.nvmwzsv &&
  nvmf_ctrlr_write_zeroes_supported(ctrlr);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 849-851

  ~~~
  case SPDK_BDEV_IO_TYPE_UNMAP:
  case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
  return !spdk_blob_is_read_only(lvol->blob);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1061-1063

  ~~~
  case SPDK_BDEV_IO_TYPE_FLUSH:
  case SPDK_BDEV_IO_TYPE_RESET:
  case SPDK_BDEV_IO_TYPE_UNMAP:
  ~~~


### Q9-late-write. Q9. Can a write that timed out and was aborted locally still execute at the target later?

**Answer.** Yes. With action reset the write is completed locally (ABORTED_SQ_DELETION + DNR); the target is told nothing about that command. With action abort, the target can cancel an executing command only if its bdev supports ABORT; lvol does not, so the answer is 'not aborted' and the initiator resets instead. Bytes already given to the kernel socket may still be delivered (plain close, no linger option; kernel behaviour from memory). So after a local timeout the write's fate is unknown until the old association is gone at the target; bdev_nvme has no such wait. Also, a reset cuts every qpair of the controller: one slow command fails all in-flight I/O of all namespaces behind it, and raid1 would eject every leg on that controller.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: a fencing step for a failed leg at the disk node before it is rebuilt or re-added (dnv has this today with the kernel stack). Trade-off against Q6-queues: fewer controllers means a bigger blast radius per reset.

**Evidence.**

- `lib/bdev/bdev.c` lines 7832-7833

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) {
  return -ENOTSUP;
  ~~~

- `lib/nvmf/ctrlr.c` lines 4169

  ~~~
  rsp->cdw0 = 1U; /* Command not aborted */
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 4960-4962

  ~~~
  } else if (cpl->cdw0 & 0x1) {
  NVME_CTRLR_WARNLOG(nvme_ctrlr, "Specified command could not be aborted.\n");
  bdev_nvme_reset_ctrlr_async(nvme_ctrlr);
  ~~~


### Q10-error-map. Q10. What status do raid1 and raid0 see for path errors and for errors reported by the target, and does bdev_nvme tell them apart?

**Answer.** bdev_nvme passes the NVMe status up unchanged (plus cdw0 only). The bdev layer keeps status type and code for NVME_ERROR, maps ABORTED_BY_REQUEST to ABORTED, and uses plain FAILED when there was no completion (no path). So a caller CAN tell a local path loss (generic 08h or FAILED), a path/ANA status (type 3h) and a target-reported error apart with spdk_bdev_io_get_nvme_status(). The raid modules do not look: raid1 fails the base bdev on any unsuccessful write; raid0 completes the parent as FAILED. A FAILED parent leaves the node as generic Internal Device Error, not a path status; a Linux host retries that on the same path and then reports an I/O error (host part from memory and the ticket spec).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds medium work: raid0 must pass the base status up and the relay must answer 'owner unreachable' with a path status, or each owner failover becomes host I/O errors. raid1 ejecting a leg on one transient error means a rebuild each time.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 1079-1080

  ~~~
  if (cpl) {
  spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);
  ~~~

- `lib/bdev/bdev.c` lines 8303-8306

  ~~~
  } else if (sct == SPDK_NVME_SCT_GENERIC && sc == SPDK_NVME_SC_ABORTED_BY_REQUEST) {
  status = SPDK_BDEV_IO_STATUS_ABORTED;
  } else {
  status = SPDK_BDEV_IO_STATUS_NVME_ERROR;
  ~~~

- `module/bdev/raid/raid1.c` lines 59-61

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  if (base_info) {
  raid_bdev_fail_base_bdev(base_info);
  ~~~

- `module/bdev/raid/raid0.c` lines 49-50

  ~~~
  } else {
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/bdev/bdev.c` lines 8354-8356

  ~~~
  } else {
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~


### Q11-stall. Q11. With defaults, how long does a write to a 3-member raid1 stall when one disk node goes silent, and which settings bound that time?

**Answer.** raid1 completes a write only when every member write has completed, so the stall is the time bdev_nvme needs to fail the write to the silent node. Defaults: nothing in SPDK times out; the write hangs until kernel TCP gives up, about 15 minutes (from memory), then fails within a second. Bounds: detection = min(2^transport_ack_timeout ms, timeout_us with action reset). Then: nothing more if bdev_retry_count = 0 or the detector was a reset; up to 1 s with retries and reconnect_delay_sec = 0; up to fast_io_fail_timeout_sec plus one connect attempt (tcp_connect_timeout_ms) with a delayed reconnect; no bound with ctrlr_loss -1 and no fast_io_fail. Example: ack timeout 11, or timeout_us 3 s, with retry count 0 gives about 2-3 s against the kernel stack's 9-10 s.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Supports the plan's main claim (we control the behaviour), but only with non-default settings; lower values mean more leg ejections and rebuilds.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 285-286

  ~~~
  if (raid_io->base_bdev_io_submitted == 0) {
  raid_io->base_bdev_io_remaining = raid_bdev->num_base_bdevs;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 712-713

  ~~~
  if (raid_io->base_bdev_io_remaining == 0) {
  raid_bdev_io_complete(raid_io, raid_io->base_bdev_io_status);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 285-289

  ~~~
  .bdev_retry_count = 3,
  .ctrlr_loss_timeout_sec = 0,
  .reconnect_delay_sec = 0,
  ~~~


### X1-global-options. Extra. Which of these options are per controller and which are process-wide, and can they be changed on a running node?

**Answer.** keep_alive_timeout_ms, transport_ack_timeout, timeout_us, action_on_timeout, bdev_retry_count, enable_flush and tcp_connect_timeout_ms are process-wide: every attach copies them from the global options. They can be set only while no controller is attached; otherwise the RPC returns -EPERM. Only ctrlr_loss_timeout_sec, reconnect_delay_sec, fast_io_fail_timeout_sec, hostnqn and the multipath settings are per controller. So the two uses in the plan (legs under raid1, slice imports under raid0) share one retry count and one timeout policy, and changing any of them later means detaching every controller, that is, stopping the node's data plane.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds medium work: a patch to make retry count and timeout action per controller. This is the kind of change the plan says SPDK makes possible.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 7009-7011

  ~~~
  ctx->drv_opts.transport_retry_count = g_opts.transport_retry_count;
  ctx->drv_opts.transport_ack_timeout = g_opts.transport_ack_timeout;
  ctx->drv_opts.keep_alive_timeout_ms = g_opts.keep_alive_timeout_ms;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6468-6469

  ~~~
  if (g_bdev_nvme_init_done && !TAILQ_EMPTY(&g_nvme_bdev_ctrlrs)) {
  return -EPERM;
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 103-104

  ~~~
  spdk_jsonrpc_send_error_response(request, -EPERM,
  "RPC not permitted with nvme controllers already attached");
  ~~~


### X2-ticket-fit. Extra. Can bdev_nvme carry the ticket spec's C-to-B messages in the layout the reviewer reads from the plan?

**Answer.** Three facts. (1) The spec's relay forwards the host's raw command, ticket in CDW2/CDW3/CDW14, through a 'passthrough' subsystem. That option accepts only bdev_nvme namespaces, and raid accepts only read, write, flush, reset and unmap; in the reviewer's reading every CN exports a raid0, so that path is closed. (2) The ordinary write path of bdev_nvme can set only flag bits of CDW12, CDW13 and PI tags; CDW2/CDW3 are out of reach and raid forwards no per-I/O NVMe field. (3) Upward only cdw0 and the status reach the caller, and raid0 flattens even that. So the ticket and the owner's counter need new plumbing through bdev ext opts, raid0, bdev_nvme and the driver. The spec's own bdev_nvme claims hold in this tree.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds large work and shows a design gap: the ticket spec cannot be applied as written to a raid0-on-every-CN layout; it needs new plumbing through four layers or a different relay structure, and it describes one admission node, not one per slice.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2636-2637

  ~~~
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 233-236

  ~~~
  cmd->cdw12 = lba_count - 1;
  cmd->cdw12 |= (io_flags & SPDK_NVME_IO_FLAGS_CDW12_MASK);
  cmd->cdw13 = cdw13;
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1057-1059

  ~~~
  case SPDK_BDEV_IO_TYPE_READ:
  case SPDK_BDEV_IO_TYPE_WRITE:
  return true;
  ~~~

- `lib/bdev/bdev.c` lines 8325

  ~~~
  spdk_bdev_io_get_nvme_status(const struct spdk_bdev_io *bdev_io, uint32_t *cdw0, int *sct, int *sc)
  ~~~


### X3-agent-notes. Extra. What should the Go agent know about observing and testing this layer?

**Answer.** Three smaller points. (1) Controller state changes are not announced: SPDK notifications exist only for bdev register, unregister and resize, so the agent must poll bdev_nvme_get_controllers and bdev_nvme_get_io_paths (states: enabled, failed, resetting, reconnect_is_delayed, disabled, deleting). (2) bdev_nvme_add_error_injection can inject a status or hold a command per opcode, a test hook that needs no network fault. (3) After a reconnect, namespaces that vanished meanwhile are deliberately not removed; the bdev stays registered without a namespace, and with retries enabled I/O to it is re-queued every second with no limit (inferred).

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Adds small agent work (polling, cleanup of dead bdevs); supports testing.

**Evidence.**

- `lib/bdev/bdev.c` lines 2416-2418

  ~~~
  spdk_notify_type_register("bdev_register");
  spdk_notify_type_register("bdev_unregister");
  spdk_notify_type_register("bdev_resize");
  ~~~

- `schema/schema.yaml` lines 5332-5333

  ~~~
  - name: bdev_nvme_add_error_injection
  description: Add a NVMe command error injection for a bdev nvme controller.
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5427-5429

  ~~~
  /* After a controller reconnect, inactive namespaces may soon become
  * active again. Do not depopulate inactive namespaces during this
  * phase, as doing so triggers a bdev unregistration that disrupts
  ~~~


## Work the plan needs (reader's list)

- Set the process-wide bdev_nvme options before the first attach on every node: transport_ack_timeout (2-4 s), timeout_us with action reset, keep_alive_timeout_ms, tcp_connect_timeout_ms, bdev_retry_count. They cannot be changed later without detaching every controller.
- Patch bdev_nvme so that bdev_retry_count and the timeout action are per controller (legs under raid1 need 'send once, fail fast'; slice imports under raid0 may need to hold I/O during an owner failover). Small to medium C change.
- Patch bdev_nvme_attach_controller to accept a host ID (copy it into the controller options), and always pass an explicit hostnqn and an explicit multipath mode. Small.
- Slice-move procedure for relays: same subsystem NQN, NSID and NGUID/UUID on old and new owner, disjoint cntlid ranges per CN, attach the new address under the same controller name in multipath mode first, then detach the old address; ctrlr_loss_timeout_sec = -1 on imports so the bdev under raid0 is never unregistered.
- Error mapping: make raid0 pass the base I/O's NVMe status up and make the relay answer 'owner unreachable' with a path-related status; today the host would get Internal Device Error.
- Ticket plumbing: a per-I/O ticket field through spdk_bdev_ext_io_opts, raid0, bdev_nvme and the NVMe driver (the spec's passthrough path is not usable under raid0), plus a way to return the owner's counter (only cdw0 comes back). Also extend the spec from one admission node to one per slice.
- Flush: either implement FLUSH in lvol/blobstore and propagate write_cache through lvol and raid, then turn enable_flush on; or state power-loss-protected SSDs as a hard requirement.
- Fencing of a failed leg at the disk node before it is rebuilt or re-added, and of an old slice owner before relays use the new one; bdev_nvme cannot cancel a write that was already sent.
- Agent work: poll bdev_nvme_get_controllers / bdev_nvme_get_io_paths (no notifications for controller state), re-add recovered legs to raid1, clean up bdevs whose namespace vanished, map NSIDs to bdev names (<name>n<nsid>).
- Export layout that bounds connections: one subsystem per node pair with one namespace per leg or slice lvol instead of one subsystem per leg; budget L x (T+1) TCP connections and the app-thread polling load.
- A fault-injection test set for this layer (bdev_nvme_add_error_injection, network cuts, a stopped target process) that measures the raid1 stall and proves that no write is sent twice with the chosen settings.

## Risks (reader's list)

- A node left on the defaults stalls writes for minutes on a silent peer; nothing warns about it.
- Duplicate or late writes: bdev_nvme re-sends by default and can never cancel a write that was sent; after any timeout the write may still land on the leg or at the old slice owner.
- Short timeouts trade stall time for rebuilds: raid1 ejects a leg on the first failed write, and a reset fails all in-flight I/O of every namespace behind that controller.
- transport_ack_timeout alone does not catch a hung target process on a live kernel; an I/O timeout is needed as well.
- raid0 over imports is fragile: one unregistered import bdev deconfigures it, and any relay error reaches the host as a non-path error that can end as a host I/O error.
- No flush reaches the SSDs: a power loss on all three disk nodes can lose acknowledged writes unless the SSDs have power-loss protection.
- All admin work (keep-alives, resets, ANA, every admin queue) runs on the SPDK app thread; a long app-thread stall lets peers drop this node's controllers (keep-alive timeout), failing many legs at once; the load grows with the number of controllers.
- With retries enabled I/O can queue without limit (ctrlr_loss -1 without fast_io_fail; a namespace that vanished during a reconnect).
- With bdev_retry_count = 0 a thread without a channel cannot open a raid whose member controller is down at that moment (for example exporting a new volume during a CN outage).
- Process-wide options cannot be tuned on a live node.
- The default reconnect has no back-off (a new attempt about every 10 ms): log and CPU noise per dead peer.
- RPC text and code disagree in places (multipath default, hostnqn when adding a path, '0 means no reconnect'); an agent written from the documentation alone will misbehave.

## Questions the reader could not settle

- Real times on the lab kernel: when TCP gives up on retransmission (about 15 minutes?), the SYN timeout, and how TCP_USER_TIMEOUT is rounded. The raid1 stall with the chosen settings needs a measurement.
- How a Linux host reacts to Internal Device Error from a relay versus a path status. Stated from memory and from the ticket spec; not checkable in this tree.
- How long a full reset and reconnect to a healthy SPDK target takes; it decides whether I/O in the default configuration is re-sent or failed.
- Whether the SPDK target ends the old association promptly and reliably enough that 'stable host ID + dup_host_policy' fences a leg (nvmf area).
- Memory per I/O qpair and app-thread cost with hundreds or thousands of controllers; not quantified here.
- How raid1 and raid0 behave when a member bdev fails but stays registered, and whether a recovered leg can be re-added without a full rebuild (raid area).
- Whether the ticket design can be extended to one admission node per slice, with host writes split across owners by raid0 (design question, not a source fact).
- Whether a bdev whose namespace vanished during a reconnect is ever cleaned up without an explicit detach; I found no such path but did not prove its absence.
