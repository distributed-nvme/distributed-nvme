# bdev-nvme: working notes (SPDK 26.09.0 tree)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Tree: spdk-26.09 (VERSION = 26.09.0).
All paths below are relative to that root. Line numbers are as in this tree.
Read-only work; nothing was built or run.

Legend: [V] = verified in source, [I] = inferred from source, [M] = from memory, not checkable here.

---------------------------------------------------------------------------

## 0. Defaults (module/bdev/nvme/bdev_nvme.c:271-303) [V]

    action_on_timeout      = SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE
    keep_alive_timeout_ms  = 10000 (line 174)
    timeout_us             = 0
    timeout_admin_us       = 0
    transport_retry_count  = 4      (not used by the TCP initiator, see 3.4)
    bdev_retry_count       = 3
    ctrlr_loss_timeout_sec = 0
    reconnect_delay_sec    = 0
    fast_io_fail_timeout_sec = 0
    transport_ack_timeout  = 0
    enable_flush           = false
    multipath policy       = active_passive, selector round_robin, min_io 1
    nvme_adminq_poll_period_us = 10000 (10 ms)
    tcp_connect_timeout_ms = 0 (lib/nvme/nvme_transport.c:33, "0 = no timeout", include/spdk/nvme.h:5035)

Scope of the options:
- GLOBAL (one value for the whole SPDK process, all attached controllers):
  action_on_timeout, timeout_us, timeout_admin_us, keep_alive_timeout_ms,
  transport_ack_timeout, bdev_retry_count, enable_flush, tcp_connect_timeout_ms.
  spdk_bdev_nvme_create() copies them from g_opts for every attach
  (bdev_nvme.c:7009-7011).
- PER CONTROLLER (given at bdev_nvme_attach_controller): ctrlr_loss_timeout_sec,
  reconnect_delay_sec, fast_io_fail_timeout_sec, hostnqn, multipath mode/policy.
- Global options can only be changed while no controller is attached:
  bdev_nvme.c:6468-6470 "if (g_bdev_nvme_init_done && !TAILQ_EMPTY(&g_nvme_bdev_ctrlrs)) return -EPERM;"
  RPC text: bdev_nvme_rpc.c:103-104 "RPC not permitted with nvme controllers already attached".

Consequence for the plan [I]: the legs under raid1 (CN->DN) and the slice
imports under raid0 (CN->CN) live in the same process and therefore share one
bdev_retry_count, one timeout policy, one keep-alive, one ack timeout. If the
two uses need different retry behaviour (they do: see 3 and 11), that is a
source change (make bdev_retry_count and the timeout action per controller).

---------------------------------------------------------------------------

## 1. Q1 - how fast is a silent or dead target noticed

### 1.1 Keep-alive does NOT detect a dead target on the initiator [V]
- Sent every keep_alive_timeout_ms/2: lib/nvme/nvme_ctrlr.c:3312
  "keep_alive_interval_us = ctrlr->opts.keep_alive_timeout_ms * 1000 / 2;"
- The completion callback is empty: nvme_ctrlr.c:5032-5036
  "nvme_keep_alive_completion(...) { /* Do nothing */ }"
- It is sent from spdk_nvme_ctrlr_process_admin_completions() (5092-5093), i.e.
  from the adminq poller, which bdev_nvme registers on the app thread
  (bdev_nvme.c:6132, nvme_ctrlr_create asserts app thread at 6023).
- KATO given to the target in Connect is the same value: lib/nvme/nvme_fabric.c:536
  "cmd.kato = ctrlr->opts.keep_alive_timeout_ms;"
- So keep-alive is the TARGET's way to notice a dead initiator. A missing
  keep-alive completion is only noticed if command timeouts are enabled
  (timeout_us > 0), see 1.3.

### 1.2 transport_ack_timeout [V]
- include/spdk/nvme.h:262-266: "TCP: ... affects the time that qpair waits for
  transport layer acknowledgement until connection is closed forcefully. ...
  2^(transport_ack_timeout) msec."
- lib/nvme/nvme_tcp.c:2573-2575: "opts.ack_timeout = 1ULL << ctrlr->opts.transport_ack_timeout;"
- lib/sock/sock.c:472-475: "setsockopt(fd, IPPROTO_TCP, TCP_USER_TIMEOUT, &to, sizeof(to));"
- Default 0 = not set (nvme_internal.h:210-211). Range 0-31.
  10 -> 1.024 s, 11 -> 2.048 s, 12 -> 4.096 s, 13 -> 8.192 s.
- It only acts when there is unacknowledged data on the socket. On the admin
  socket the keep-alive command (every 5 s by default) provides that; on an I/O
  socket any in-flight command does.
- No SO_KEEPALIVE anywhere in lib/sock or module/sock (grep: no hits).

### 1.3 timeout_us / action_on_timeout [V]
- Callback is registered only when timeout_us > 0: bdev_nvme.c:6152-6159
  "if (g_opts.timeout_us > 0) { ... spdk_nvme_ctrlr_register_timeout_callback(...)".
  With the default 0 there is no I/O timeout at all (schema: "If 0, don't track timeouts").
- Check: lib/nvme/nvme_tcp.c:2325-2365 nvme_tcp_qpair_check_timeout(), called
  every poll for qpairs with outstanding requests (3080-3084) and for the admin
  qpair (2404-2406).
- lib/nvme/nvme.c:427-430: for the admin queue, a Keep Alive command times out
  after keep_alive_timeout_ms ("if (req->cmd.opc == SPDK_NVME_OPC_KEEP_ALIVE &&
  ctrlr->opts.keep_alive_timeout_ms) timeout_ticks = ...keep_alive_timeout_ms...").
  So with timeouts enabled a silent target is noticed at the latest
  keep_alive/2 + keep_alive_timeout_ms after it went silent (15 s with defaults),
  earlier if an I/O is outstanding (timeout_us).
- timeout_cb (bdev_nvme.c:4966-5024):
    NONE  -> debug log only ("No action for nvme controller timeout.")
    RESET -> bdev_nvme_reset_ctrlr_async()
    ABORT -> spdk_nvme_ctrlr_cmd_abort(); if it cannot be sent, or admin timeout
             (qpair == NULL) -> falls through to RESET. nvme_abort_cpl (4951-4964):
             abort failed or "cpl->cdw0 & 0x1" (not aborted) -> reset.
- A request times out once only (nvme.c:451 "req->timed_out = true").

### 1.4 What fires first over TCP
- Defaults (timeout_us 0, ack timeout 0, action none): nothing in SPDK fires.
  Only the kernel TCP retransmission limit ends the connection. [V that nothing
  in SPDK fires; M: Linux default tcp_retries2=15 is about 924 s].
  doc/nvme_multipath.md:50-51 says the same in words: "By default, error
  detection on a qpair is very slow for TCP and RDMA transports. For fast error
  detection, a global option, transport_ack_timeout, is useful."
- Target process dies but its kernel lives: FIN/RST arrives, noticed at the next
  poll (nvme_tcp_read_pdu error -> nvme_tcp_qpair_process_completions fail path,
  nvme_tcp.c:2434-2445).
- With transport_ack_timeout = N: socket closed by the kernel 2^N ms after the
  first unacked byte; with timeout_us: at timeout_us after submit. Whichever is
  smaller.

### 1.5 Status of the I/Os in flight [V]
- Any disconnect of a TCP qpair completes all its outstanding requests locally:
  lib/nvme/nvme_tcp.c:1268-1287
  "cpl.status.sc = SPDK_NVME_SC_ABORTED_SQ_DELETION; cpl.status.sct = SPDK_NVME_SCT_GENERIC; cpl.status.dnr = dnr;"
  called from nvme_tcp_ctrlr_disconnect_qpair (475).
- dnr = qpair->abort_dnr. It is 1 only when the disconnect is part of a RESET
  (bdev_nvme.c:2487-2489 "if (nvme_qpair->ctrlr->dont_retry) spdk_nvme_qpair_set_abort_dnr(qpair, true);";
  dont_retry is set in bdev_nvme_get_reset_ctrlr_fn, 2707-2709, and in disable).
  For a transport-detected disconnect / failover it is 0.
- Timeout + abort where the target did abort: target answers the command with
  ABORTED_BY_REQUEST (lib/nvmf/tcp.c:3579); bdev status ABORTED.

---------------------------------------------------------------------------

## 2. Q2 - reconnect

### 2.1 Meaning (schema/schema.yaml:1933-1941, 2080-2088) [V]
- ctrlr_loss_timeout_sec: "Time to wait until ctrlr is reconnected before deleting ctrlr. -1 means infinite reconnects. 0 means no reconnect."
- reconnect_delay_sec: "Time to delay a reconnect trial. 0 means no reconnect."
- fast_io_fail_timeout_sec: "Time to wait until ctrlr is reconnected before failing I/O to ctrlr. 0 means no such timeout."
- Allowed combinations: bdev_nvme.c:6810-6849. loss=0 -> the other two must be 0.
  loss=-1 or >0 -> reconnect_delay != 0; fast_io_fail (if set) in [reconnect_delay, loss].

### 2.2 Queued or failed while reconnecting [V]
- Submit with no usable path: bdev_nvme.c:3547-3551 -> bdev_nvme_io_complete(-ENXIO).
- bdev_nvme.c:1755-1766: if retry budget allows and any_io_path_may_become_available()
  -> "bdev_nvme_queue_retry_io(nbdev_ch, bio, 1000ULL);" (re-tried every second,
  retry_count is NOT incremented here). Otherwise SPDK_BDEV_IO_STATUS_FAILED.
- any_io_path_may_become_available (1359-1380) is true when some path's qpair is
  connected or its ctrlr is "not failed".
- nvme_ctrlr_is_failed (1177-1209):
    destruct -> failed; fast_io_fail_timedout -> failed;
    resetting -> "if (nvme_ctrlr->opts.reconnect_delay_sec != 0) return false; else return true;"
    reconnect_is_delayed -> not failed; disabled -> failed; else driver flag.
- So: reconnect_delay_sec != 0 -> new I/O is QUEUED (1 s re-drive) until
  fast_io_fail_timedout or controller deletion. reconnect_delay_sec == 0
  (default) -> new I/O FAILS at once while the controller is resetting/failed.
- fast_io_fail_timedout is only evaluated when a reconnect attempt ends in
  failure (2416-2420). An attempt against a silent node is bounded only by the
  TCP connect (tcp_connect_timeout_ms, default none), the ICReq timeout (10 s,
  nvme_tcp.c:33) and the fabrics connect timeout; the admin-queue connect state
  itself has NVME_TIMEOUT_INFINITE (nvme_ctrlr.c:4526-4530). [V]
  => with tcp_connect_timeout_ms = 0 a queued I/O can wait a kernel SYN timeout
  per attempt, whatever fast_io_fail_timeout_sec says. [I]

### 2.3 After the controller loss timeout [V]
- bdev_nvme_check_op_after_reset (2302-2326) -> OP_DESTRUCT ->
  bdev_nvme_start_ctrlr_destruct (6236-6267) -> nvme_ctrlr_depopulate_namespaces
  -> nvme_ctrlr_depopulate_namespace (5248-5292):
  "nbdev->ref--; if (nbdev->ref == 0) { spdk_bdev_unregister(&nbdev->disk, NULL, NULL); }"
  else only that path's io_paths are removed and the bdev stays.
- So yes: for a single-path bdev the bdev is unregistered -> SPDK_BDEV_EVENT_REMOVE
  to whoever has it open (raid: module/bdev/raid/bdev_raid.c:2505-2518).
- raid consequence (raid area, quoted for the link): bdev_raid.c:2334-2337
  "else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
   /* This raid bdev does not tolerate removing a base bdev. */ ... raid_bdev_deconfigure(...)"
  -> a raid0 loses its whole bdev when one member bdev is unregistered.

### 2.4 Defaults at the first disconnect [V, cross-checked with the unit test]
1. Socket error on an I/O qpair -> outstanding requests completed locally with
   ABORTED_SQ_DELETION, dnr 0.
2. bdev_nvme_io_complete_nvme_status: not DNR, retry_count 0 < 3 ->
   bdev_nvme_check_retry_io: aborted-sq-deletion counts as a path problem ->
   retry queued with delay 0 if a path "may become available".
3. bdev_nvme_disconnected_qpair_cb (1884-1937) -> bdev_nvme_failover_ctrlr_async
   -> full reset sequence (disconnect all qpairs, disconnect admin, reconnect
   admin, re-init, reconnect I/O qpairs; doc/nvme_multipath.md:39-43).
4. While resetting with reconnect_delay_sec == 0 the controller counts as
   failed -> the re-driven I/O fails (FAILED) at its next attempt, within 0..1 s.
   If the whole reset succeeds before that attempt, the I/O is RE-SENT on the
   new connection.
5. If the reset fails: bdev_nvme_reset_ctrlr_complete(false):
   op_after_reset = OP_NONE (2306-2320: "if (success || nvme_ctrlr->opts.reconnect_delay_sec == 0)").
   No timer, no deletion. The controller stays attached in state "failed"; the
   bdev stays registered; every I/O fails immediately.
6. BUT the adminq poller keeps running and re-triggers a reset on every poll:
   bdev_nvme.c:2011-2022 "rc = spdk_nvme_ctrlr_process_admin_completions(...);
   if (rc < 0) { ... else { bdev_nvme_failover_ctrlr(nvme_ctrlr); } }" and
   lib/nvme/nvme_qpair.c:875-883 returns -ENXIO for a failed controller.
   So with the defaults there IS a reconnect loop: one attempt after another,
   every nvme_adminq_poll_period_us (10 ms) plus the attempt's own duration, no
   back-off, for ever. The words "0 means no reconnect" are not what the code
   does. The unit test agrees: test/unit/lib/bdev/nvme/bdev_nvme.c/bdev_nvme_ut.c:4505-4527
   ("/* Path 2 recovers */ ctrlr2->fail_reset = false; poll_threads(); spdk_delay_us(g_opts.nvme_adminq_poll_period_us); poll_threads(); CU_ASSERT(ctrlr2->is_failed == false);").
   With reconnect_delay_sec != 0 the adminq poller is paused during the delay
   (2363) and the timer drives the retries.

---------------------------------------------------------------------------

## 3. Q3 - retry

### 3.1 Rules (bdev_nvme.c:1656-1737) [V]
- 1716-1719: "if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||
  (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) { goto complete; }"
- 1723-1725: an I/O with an accel sequence is never retried.
- bdev_nvme_check_retry_io (1656-1694):
  * path error (SCT 3h), ABORTED_SQ_DELETION, io_path not available, or ctrlr not
    available -> clear path cache, retry with delay 0 if a path may become
    available. retry_count is NOT incremented -> unlimited.
  * any other error without DNR -> "bio->retry_count++", delay = CRD*100 ms
    (cdata->crdt[crd]) or 0. Limited by bdev_retry_count.
- doc/nvme_multipath.md:81-83: "The bdev_retry_count is not directly used but is
  required to be non-zero for the process of multipath mode failing over to a
  different path because the retry count is checked first always".
- -1 = infinite (schema 1927-1929).

### 3.2 Can a write be sent twice? YES [V]
- The first copy was completed LOCALLY (ABORTED_SQ_DELETION) when the connection
  went away; nothing tells the initiator whether the target got or executed it.
- The re-drive goes to bdev_nvme_retry_io (1382-1394) -> bdev_nvme_submit_request
  -> bdev_nvme_writev on whatever path is available: the same controller after a
  reconnect, or another path in multipath mode. No wait for the old connection
  to be gone at the target, no fencing.
- This is the same fact the ticket spec lists ("SPDK's bdev_nvme initiator
  resends failed I/O after reconnect by default").

### 3.3 bdev_retry_count = 0 [V]
- 1716-1719: 0 >= 0 -> every error completes at once (path errors and ANA
  errors included). 1756: -ENXIO is not queued either.
- => each bdev I/O is put on the wire at most once. No failover retry in
  multipath mode. No queueing during reconnect even with reconnect_delay_sec.
- Side effect: bdev_nvme.c:3721-3731 - an I/O channel (qpair) for a controller
  that is currently disconnected cannot be created:
  "if (nvme_ctrlr->opts.reconnect_delay_sec == 0 || g_opts.bdev_retry_count == 0) { nvme_qpair_delete(nvme_qpair); return rc; }"
  -> spdk_get_io_channel() on that nvme bdev fails on a thread that has no
  channel yet while the controller is down.

### 3.4 transport_retry_count [V]
- grep in lib/nvme: used by PCIe (nvme_pcie_common.c:148, 729-744) and RDMA CM
  (nvme_rdma.c:1344). Not referenced in nvme_tcp.c. Over TCP the only retry
  layer is bdev_nvme.

---------------------------------------------------------------------------

## 4. Q4 - multipath

### 4.1 Two modes (doc/nvme_multipath.md:5-10) [V]
- failover: ONE nvme_ctrlr with a list of alternate trids (nvme_ctrlr->trids);
  only the active one is connected. Adding a trid: connect_set_failover_cb ->
  bdev_nvme_add_secondary_trid (bdev_nvme.c:6706-6735): it connects to the new
  address once, compares the namespaces, then detaches again ("it is
  disconnected until failover occurs"). Same subnqn required (6630-6635).
  Switch = bdev_nvme_failover_trid (2162-2225) + reconnect.
- multipath: one nvme_ctrlr per path, grouped by controller NAME into one
  nvme_bdev_ctrlr; one nvme_bdev with a list of nvme_ns; per channel an io_path
  list. Policy active_passive (default) or active_active (round_robin /
  queue_depth, rr_min_io). All paths of a name must use the same mode and the
  same policy (5963-5985).
- RPC default mode: code says multipath (bdev_nvme_rpc.c:220
  "req->multipath = RPC_BDEV_NVME_MULTIPATH_MODE_MULTIPATH;"), schema text says
  "Default is failover" (schema.yaml:2076). Always pass it explicitly.

### 4.2 ANA honoured [V]
- nvme_ns_is_accessible (1126-1142): only OPTIMIZED and NON_OPTIMIZED are usable.
- _bdev_nvme_find_io_path (1249-1283): optimized first, non-optimized only if no
  optimized path.
- ANA log page read at attach (6174-6179), on ANA-change AEN (5741-5758) and on
  an ANA error completion (1672-1674).
- INACCESSIBLE/CHANGE starts a timer of ANATT seconds (4550-4560); after it
  "ana_transition_timedout" and queued I/O fails (1369). The SPDK target reports
  anatt = 10 (lib/nvmf/ctrlr.c:35, 3504).
- doc/nvme_multipath.md:116-120 says the same.

### 4.3 Path switch [V]
- Error completion that is a path error / aborted-sq-deletion / path unavailable:
  bdev_nvme_check_retry_io clears the cached path, sets bio->io_path = NULL and
  queues the I/O with delay 0; the retry poller calls bdev_nvme_submit_request,
  which picks another available path. So: retried on another path at once.
- Only if bdev_retry_count != 0.
- NOT for a timeout-driven RESET: reset sets dont_retry -> aborted I/O carries
  DNR -> completed upward as an error, no failover (2487-2489, 2707-2709). NOT
  for a successful Abort either (ABORTED_BY_REQUEST is never retried, 1716).
- A path that is merely silent keeps its I/O until one of the detectors of Q1
  fires; multipath does not shorten that.

### 4.4 Adding a path at run time with the bdev staying in place: YES [V]
- bdev_nvme_attach_controller with the SAME name and multipath mode ->
  connect_attach_cb -> nvme_ctrlr_create -> nvme_bdev_ctrlr_create (5947-6005)
  -> populate: nvme_ctrlr_populate_namespace (5198-5219):
  "bdev = nvme_bdev_ctrlr_get_bdev(nvme_ctrlr->nbdev_ctrlr, nvme_ns->id); if (bdev == NULL) { rc = nvme_bdev_create(...) } else { rc = nvme_bdev_add_ns(bdev, nvme_ns);"
- nvme_bdev_add_ns (5159-5196) adds an io_path to every existing channel
  ("Add nvme_io_path to nvme_bdev_channels dynamically."). The spdk_bdev object,
  its name and UUID do not change; nothing is reported to raid.
- Conditions checked by the code:
  1. same subnqn as the existing controller of that name (bdev_nvme_rpc.c:400-408);
  2. same hostnqn (410-416) - NOTE the code compares the hostnqn of the request
     (process default if omitted) with the existing one, so a custom hostnqn
     must be passed again, although schema.yaml:2009-2010 says it "must not be
     specified";
  3. not the identical network path (389-398);
  4. controller reports multi-controller capability and a cntlid different from
     every other controller of that name (5917-5944 "cntlid %u are duplicated.");
     two SPDK targets serving the same NQN both start at cntlid 1 unless given
     disjoint ranges (lib/nvmf/subsystem.c:418-419, set_cntlid_range 2946);
  5. same NSID (lookup is by nsid, 5208) and the namespace is shareable and
     identical: 5167-5179 "if (!nsdata->nmic.shrns) ... Namespace cannot be shared",
     "Namespaces are not identical." ; identical = NGUID, EUI64, UUID, CSI equal
     (4910-4926). The SPDK target sets shrns = 1 (lib/nvmf/ctrlr.c:3737, 3747) and
     mctrs = 1 (3467).
  6. same multipath policy/selector/min_io (5975-5985).
- Removing the old path: bdev_nvme_detach_controller with name + trid ->
  _bdev_nvme_delete (7231-7270) -> that nvme_ctrlr is destructed; the bdev
  survives while another nvme_ns is attached (ref > 0).
- ORDER MATTERS: add the new path first. If the last path goes (detach, or
  ctrlr_loss_timeout expiry) the bdev is unregistered and the raid0 above is
  deconfigured (2.3). So the slice imports need ctrlr_loss_timeout_sec = -1.
- A path can be added while the old one is dead: the comparison uses the cached
  identify data of the first nvme_ns (5173-5176). [I]
- The same mechanism also allows "pre-attached standby path in ANA inaccessible
  state" and a switch by ANA change AEN, if the standby can export a namespace
  with the same identity before it owns the slice. [I]

### 4.5 Namespace changes on an attached controller [V]
- nvme_ctrlr_ns_attr_changed_cb (5760-5767) -> populate: new NSIDs become new
  bdevs "<name>n<nsid>" (4721), removed NSIDs are depopulated (bdev unregister
  if last path). This is what makes "one subsystem per node pair, one namespace
  per leg / per slice lvol" workable.
- Edge: after a reconnect the rescan does not depopulate (5424-5433: "Do not
  depopulate inactive namespaces during this phase, as doing so triggers a bdev
  unregistration that disrupts upper layers"); a namespace that vanished while
  disconnected leaves a registered bdev with ns == NULL (5328-5331). I/O to it
  finds no path but the qpair is connected, so with bdev_retry_count != 0 it is
  re-queued every second with no upper bound (1373-1376). [I]

---------------------------------------------------------------------------

## 5. Q5 - host identity [V]

- Default host ID: lib/nvme/nvme.c:575 "spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);"
  (driver init, i.e. random per process start).
- Default host NQN is derived from it: nvme.c:1689-1690
  "nqn.2014-08.org.nvmexpress:uuid:%s".
- Both are copied into the Connect data: lib/nvme/nvme_fabric.c:556-557
  "memcpy(nvmf_data->hostid, ctrlr->opts.extended_host_id, ...); snprintf(nvmf_data->hostnqn, ..., ctrlr->opts.hostnqn);"
- hostnqn can be set per attach: RPC parameter "hostnqn" (schema.yaml:2049-2051,
  bdev_nvme_rpc.c:330-339).
- Host ID: the driver option exists (include/spdk/nvme.h:204 "uint8_t extended_host_id[16];")
  and a C caller of spdk_bdev_nvme_create() can set it in drv_opts, but the RPC
  bdev_nvme_attach_controller has NO parameter for it (parameter list
  schema.yaml:2024-2110). Via RPC every controller presents the process-random
  host ID, and it changes at every restart of the SPDK app.
- Why it matters: (a) the target's duplicate-host check and reservations key on
  the host ID (lib/nvmf/subsystem.c:3008-3018 "Host ID is already attached to a
  different controller id"); (b) the ticket spec 10.5 requires "a stable host
  NQN and host ID ... across reconnects and restarts" and lists "A way to give B
  a fixed host ID" as missing. Confirmed missing in this tree (RPC level).

---------------------------------------------------------------------------

## 6. Q6 - queues and threads [V]

- doc/nvme_multipath.md:26-28: "A single admin qpair is created and is shared by
  all SPDK threads. ... for each SPDK thread, an I/O qpair is created as a
  dynamic context of an I/O channel for an NVMe-oF controller."
- Code: bdev_nvme_create_ctrlr_channel_cb -> nvme_qpair_create ->
  bdev_nvme_create_qpair (bdev_nvme.c:2076-2134, 3677-3747): one qpair per
  (controller, thread), created when that thread first gets a channel.
- Each TCP qpair is one socket (nvme_tcp.c:2586 "tqpair->sock = spdk_sock_connect(...)").
- Count: L controllers, T threads that do I/O: L admin + up to L*T I/O
  connections = L*(T+1). In multipath mode each path is its own controller.
- A raid bdev opens channels to all its members on each thread that uses it, so
  the upper bound is reached in practice. [I]
- The admin queue of every controller is polled every 10 ms on the app thread
  (6130-6133); for TCP that is a socket flush + read per controller per poll
  (nvme_tcp.c:2397-2406, 2416). With L in the thousands this is the app thread's
  load, and the app thread also sends the keep-alives. [I]
- Each I/O qpair allocates DMA memory for num_entries+2 PDUs and a request pool
  (nvme_tcp.c:346-356). Not quantified.
- Design lever: one controller can carry many namespaces (4.5), so "one
  subsystem per (DN, CN) pair" makes L = number of peer nodes instead of number
  of legs.

---------------------------------------------------------------------------

## 7. Q7 - flush [V]

- bdev_nvme.c:3440-3448:
  "case SPDK_BDEV_IO_TYPE_FLUSH: /* No need to send flush if Volatile Write Cache is disabled */
   if (!bdev->write_cache || !g_opts.enable_flush) { bdev_nvme_io_complete(nbdev_io, 0); return; }"
  -> completed with SUCCESS on the spot, nothing sent.
- FLUSH is always advertised as supported (3627-3631).
- write_cache attribute: 4726-4730 "disk->write_cache = 0; if (cdata->vwc.present) { disk->write_cache = 1; }"
  - taken from the remote CONTROLLER's identify data (one bit per controller).
- CHANGELOG.md:610-612 (v25.09): flush support "is optional and can be enabled
  using the new enable_flush parameter".
- New in v26.09 (CHANGELOG.md:167-168): the SPDK target reports VWC from its
  backing bdevs: lib/nvmf/ctrlr.c:3487 "cdata->vwc.present = subsystem->vwc_present ? 1 : 0;",
  lib/nvmf/subsystem.c:2216-2237 (true only if some namespace bdev has
  write_cache, or the subsystem is empty).
- Which bdevs have write_cache in the plan's stack:
  * lvol: never sets it (no "write_cache" in module/bdev/lvol) -> 0.
  * raid: module/bdev/raid/bdev_raid.c:1634 "raid_bdev_gen->write_cache = 0;".
  * bdev_nvme: from the remote controller as above.
- And FLUSH support: lvol does not support FLUSH (module/bdev/lvol/vbdev_lvol.c:842-860,
  default: return false). The target answers a Flush for such a bdev with
  success without doing anything: lib/nvmf/ctrlr_bdev.c:709-713
  "if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) { ... SPDK_NVME_SC_SUCCESS; return ...COMPLETE; }".
- Chain in the plan [I]:
  DN: raw SSD (write_cache 1 if the SSD has a volatile cache) -> lvstore -> lvol
  (write_cache 0, no FLUSH) -> target reports "no VWC" -> CN bdev_nvme leg bdev
  write_cache 0 -> a flush stops at the CN even with enable_flush = true; and if
  it were sent the DN would answer success without flushing the SSD.
  CN: raid1 / lvol / raid0 all write_cache 0 -> the host is told "no volatile
  write cache" -> a Linux host sends no flushes at all [M for the host part].
  => No flush ever reaches a physical disk. Durability of an acknowledged write
  rests entirely on the SSDs having power-loss protection (or the volatile cache
  being off). With the kernel stack, dm/md/nvmet pass flush and FUA down [M].
  The ticket spec section 17 ("Set enable_flush on B, C and D") is not enough in
  this stack: the lvol layer is the blocker, not the option.

---------------------------------------------------------------------------

## 8. Q8 - unmap and write zeroes toward an SPDK target exporting an lvol [V]

Initiator:
- Supported flags from ONCS: bdev_nvme.c:3642-3648
  "case SPDK_BDEV_IO_TYPE_UNMAP: ... return cdata->oncs.nvmdsmsv; case SPDK_BDEV_IO_TYPE_WRITE_ZEROES: ... return cdata->oncs.nvmwzsv;"
- UNMAP -> Dataset Management deallocate (8757-8802); WRITE_ZEROES -> Write
  Zeroes (8804-8818, max 65536 blocks).
- Limits: bdev_nvme_set_nvm_limits (4616-4657): max_unmap = DMRSL,
  max_unmap_segments = DMRL, max_write_zeroes from WZSL. The bdev layer splits
  bigger requests (lib/bdev/bdev.c:3156-3174, 3510, 3538).
Target:
- lib/nvmf/ctrlr.c:3493-3495: "cdata->oncs.nvmdsmsv = ctrlr->cdata.oncs.nvmdsmsv && nvmf_ctrlr_dsm_supported(ctrlr); cdata->oncs.nvmwzsv = ... && nvmf_ctrlr_write_zeroes_supported(ctrlr);"
  = every namespace bdev of the subsystem supports the io type
  (lib/nvmf/ctrlr_bdev.c:26-62).
- lvol: module/bdev/lvol/vbdev_lvol.c:847-851 "case SPDK_BDEV_IO_TYPE_WRITE: case SPDK_BDEV_IO_TYPE_UNMAP: case SPDK_BDEV_IO_TYPE_WRITE_ZEROES: return !spdk_blob_is_read_only(lvol->blob);"
- Reported limits: lib/nvmf/ctrlr.c:3643-3651 (wzsl, dmrl = 1, dmrsl) from
  subsystem opts, defaults lib/nvmf/subsystem.c:303-305 (dmrsl 2097152 blocks,
  wzsl 12).
=> For a single hop bdev_nvme -> SPDK target -> lvol: both are supported end to
   end, bdev reports UNMAP and WRITE_ZEROES, max_unmap 2097152 blocks in one
   range, max_write_zeroes = 2^12 pages (16 MiB).
Caveats outside this area but on the path [V, raid area]:
- raid advertises only READ, WRITE, FLUSH, RESET, UNMAP
  (module/bdev/raid/bdev_raid.c:1053-1071); WRITE_ZEROES is not in the list, so
  above a raid the bdev layer turns write zeroes into ordinary writes of zero
  buffers. UNMAP passes only if every member supports it.
- A snapshot (read-only blob) in a subsystem turns DSM/WZ off for that whole
  subsystem (io type must be supported by every namespace). [I]

---------------------------------------------------------------------------

## 9. Q9 - can a timed-out, locally aborted write still execute at the target? YES

- action reset: the write is completed locally with ABORTED_SQ_DELETION + DNR.
  Nothing is sent to the target about that command. [V]
- action abort: an Abort admin command is sent. Target side for a command that
  is already executing: lib/nvmf/tcp.c:3599-3607 -> nvmf_ctrlr_abort_request ->
  spdk_bdev_abort(); lib/bdev/bdev.c:7832-7834 "if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) { return -ENOTSUP; }".
  lvol does not support ABORT (vbdev_lvol.c:842-860), so the answer is "not
  aborted" (cdw0 bit 0 stays 1, lib/nvmf/ctrlr.c:4169) and the initiator resets
  the controller (bdev_nvme.c:4960-4963). The write keeps running in the target. [V]
- If the target is silent, the Abort itself gets no answer -> admin timeout ->
  reset (4996-5015). [V]
- The SPDK posix socket is closed with plain close(), no SO_LINGER (grep: none);
  bytes already handed to the kernel can still be delivered after the local
  abort. [V no linger; M kernel behaviour]
- So after a local timeout the fate of the write is unknown until the old
  association is known to be gone at the target. bdev_nvme has no such wait.
  This is exactly ticket spec rule 10.3 ("Any non-success completion ... MUST be
  treated as result unknown").
- Blast radius of action reset [I]: a reset disconnects every qpair of the
  controller, so one slow command fails all in-flight I/O of all namespaces
  behind that controller (with DNR). With raid1 above, every leg on that
  controller is ejected at once.

---------------------------------------------------------------------------

## 10. Q10 - error mapping

- bdev_nvme passes the NVMe status up unchanged: bdev_nvme.c:1079-1080
  "spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);" [V]
- bdev layer mapping: lib/bdev/bdev.c:8301-8307: success -> SUCCESS;
  generic/ABORTED_BY_REQUEST -> ABORTED; everything else -> NVME_ERROR with
  sct/sc kept in bdev_io->internal.error.nvme. [V]
- Failures with no NVMe completion (no path, submit error): bdev_nvme.c:1748-1778
  -> SPDK_BDEV_IO_STATUS_FAILED (or NOMEM). [V]
- So a consumer CAN tell them apart with spdk_bdev_io_get_nvme_status():
    local path loss      -> generic 0h / ABORTED_SQ_DELETION 08h, or plain FAILED
    ANA / path errors    -> SCT 3h
    target-reported      -> whatever the target sent (media error 2h, vendor 7h ...)
  Only cdw0 of the completion is carried, not DW1 (8325-8360). [V]
- raid does not look: module/bdev/raid/raid1.c:51-70
  "if (!success) { ... raid_bdev_fail_base_bdev(base_info); }" then part status
  SUCCESS/FAILED. Any failed write, whatever the cause, ejects the leg. [V]
- raid0: module/bdev/raid/raid0.c:27-54 "raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);" [V]
- What then leaves the node toward the host: lib/bdev/bdev.c:8354-8357 maps a
  plain FAILED to generic / INTERNAL_DEVICE_ERROR (lib/nvmf/ctrlr_bdev.c:95-100
  uses it). Not a path status. A Linux host retries such a status on the same
  path and then reports an I/O error [M; the ticket spec section 17/18 states
  the same as verified for Linux].
- Ticket spec fit: TICKET_REJECTED (SCT 7h, DNR 1) from B reaches bdev_nvme's
  caller intact, but raid0 flattens it to FAILED. raid would have to use
  spdk_bdev_io_complete_base_io_status() (bdev.c:8446-8453 exists) or similar.

---------------------------------------------------------------------------

## 11. Q11 - stall of a raid1 write when one disk node goes silent

raid1 completes a write only when all member writes have completed (raid area).
The member write to the silent DN completes only when bdev_nvme completes it.

Defaults: nothing in SPDK times out (1.4). The write hangs until the kernel
gives up on TCP retransmission - about 15 minutes with Linux defaults [M]. Then
ABORTED_SQ_DELETION -> re-drive -> controller "failed" -> FAILED to raid1 -> leg
ejected -> host write completes.

Settings that bound it:
  detection   = min( 2^transport_ack_timeout ms , timeout_us [action reset|abort] )
                (idle controller: keep_alive_timeout_ms/2 + 2^N ms, or
                 keep_alive/2 + keep_alive_timeout_ms with timeouts on)
  + hand-over = 0            if bdev_retry_count = 0 or the detector was a reset (DNR)
                0..1 s       if bdev_retry_count != 0 and reconnect_delay_sec = 0
                up to fast_io_fail_timeout_sec (+ one connect attempt, bounded by
                tcp_connect_timeout_ms) if reconnect_delay_sec != 0
                unbounded    if reconnect_delay_sec != 0, ctrlr_loss = -1 and
                             fast_io_fail_timeout_sec = 0
Examples: transport_ack_timeout 11 + bdev_retry_count 0 -> about 2-3 s;
timeout_us 5 s + reset -> about 5 s. So the 9-10 s of the kernel stack can be
matched or beaten, but only with non-default settings, and the lower the value
the more often a slow DN gets a leg ejected (each ejection = a rebuild).

---------------------------------------------------------------------------

## 12. Fit with the ticket spec (bdev_nvme side only)

Spec claims re-checked in THIS tree (the spec cites commit 5e718ba, v27.01-pre):
- bdev_retry_count default 3, path errors/local aborts resent without counting,
  0 = nothing resent: confirmed (3.1, 3.3).
- random host ID per process start: confirmed (5).
- spdk_bdev_io_get_nvme_status() returns cdw0, sct, sc only: confirmed (bdev.c:8325).
- "passthrough" subsystem option exists: confirmed (include/spdk/nvmf.h:228-229),
  BUT lib/nvmf/subsystem.c:2636-2637 "Only bdev_nvme namespaces can be added to a
  passthrough subsystem."
- enable_flush default off: confirmed; but see 7 (not sufficient here).

Mismatch with the plan as the reviewer reads it:
- The spec's relay C is "target -> bdev_nvme" and forwards the raw host command
  with the ticket in CDW2/CDW3/CDW14 through the passthrough path.
- In the plan every CN exports a raid0 over (local lvol + bdev_nvme imports).
  raid accepts only READ/WRITE/FLUSH/RESET/UNMAP (bdev_raid.c:1053-1071), not
  NVMe passthru, and a raid0 bdev cannot be a namespace of a passthrough
  subsystem.
- The ordinary write path of bdev_nvme can carry only: io flags in CDW12
  (directive type), CDW13, PI tags (bdev_nvme.c:8616-8627; lib/nvme/nvme_ns_cmd.c:226-239;
  include/spdk/nvme.h:688-712). CDW2/CDW3 are not reachable, CDW14 is the PI
  reference tag. The raid modules do not forward nvme_cdw12/13 either (no
  reference in module/bdev/raid).
- So the ticket needs new plumbing: a per-I/O field in spdk_bdev_ext_io_opts,
  carried by raid0 into each child I/O, put on the wire by bdev_nvme, read by
  the owner's target; and the owner's counter must come back (cdw0 only today).
- The spec has ONE admission node B with one counter. In the plan every CN is B
  for its own slice and C for the others, and one host write can be split by
  raid0 over several owners. The slot table of a host queue must then hold one
  ticket per owner. Not covered by the spec. (Design gap, not a bdev_nvme fact.)
- The spec's B->D is one bdev_nvme association with "reset the association, then
  the write's fate is final". In the plan B->D is raid1 over three DNs, which
  ejects a leg on the first error instead; the single-writer rule 10.5 then has
  to hold per leg, and a late write may land on an ejected leg during or after
  its rebuild unless that leg's old association is known to be gone first.

---------------------------------------------------------------------------

## 12a. Late additions

- Hung target process, live kernel [I + M]: TCP_USER_TIMEOUT only fires on
  unacknowledged data. If the target node's kernel keeps ACKing while the SPDK
  target app is stuck, transport_ack_timeout never fires. Only timeout_us (I/O)
  or the keep-alive-as-admin-timeout (needs timeout_us > 0) catches it. So the
  plan needs BOTH options, not one of them.
- Reconnect loop with defaults: each attempt logs errors; against a node that
  refuses connections an attempt is short, so about 100 attempts per second per
  dead controller on the app thread. Use reconnect_delay_sec > 0. [I]
- The unit test cited in 2.4 uses default controller options
  (bdev_nvme_ut.c:4265 "spdk_bdev_nvme_get_default_ctrlr_opts(&bdev_opts);"), so
  the recovery it asserts is the adminq-poller loop, not a delay timer. [V]
- Channel creation, full chain [V]:
  bdev_nvme.c:1056-1064 - if the controller channel of ANY path cannot be
  created, the whole nvme bdev channel fails (even if another path is healthy).
  module/bdev/raid/bdev_raid.c:287-291 - "if (!raid_ch->base_channel[i]) { SPDK_ERRLOG("Unable to create io channel for base bdev\n"); goto err; }"
  -> the raid channel fails too. With bdev_retry_count = 0 (or
  reconnect_delay_sec = 0) a thread that has no channel yet cannot open a raid
  whose member's controller is down at that moment. Affects e.g. adding a new
  volume while one slice owner is down.
- raid1 write result [V, raid area]: raid1.c:285-287 sets remaining =
  num_base_bdevs and default status FAILED; bdev_raid.c:702-714: one successful
  part makes the write successful, and it completes only when remaining == 0.
  Hence the stall of Q11 = time until bdev_nvme completes the write to the
  silent leg.
- App thread [I]: all admin queues are polled there and all keep-alives are sent
  from there (nvme_ctrlr.c:5092-5093). A long stall of the app thread (longer
  than keep_alive_timeout_ms) lets every target drop this node's controllers at
  once (KATO), i.e. all legs fail together.
- No notifications for controller state: lib/bdev/bdev.c:2416-2418 registers only
  bdev_register / bdev_unregister / bdev_resize; module/bdev/nvme has no
  spdk_notify call. State is visible by polling bdev_nvme_get_controllers
  (states in bdev_nvme.c:4085-4101: deleting, failed, resetting,
  reconnect_is_delayed, disabled, enabled) and bdev_nvme_get_io_paths. [V]
- Test hook: RPC bdev_nvme_add_error_injection (schema.yaml:5332-5365): per
  opcode, inject sct/sc, or hold a command without submitting it
  (do_not_submit + timeout_in_us). [V]

## 13. Things searched and not found
- A per-attach host ID RPC parameter: not in schema.yaml:2024-2110, not in
  bdev_nvme_rpc.c (searched "hostid", "extended_host_id", "host_id").
- SO_KEEPALIVE / TCP_KEEPIDLE / SO_LINGER in lib/sock, module/sock: none.
- Any use of transport_retry_count in lib/nvme/nvme_tcp.c: none.
- "write_cache" in module/bdev/lvol: none.
- Any wait-for-old-association or fencing step in bdev_nvme before a re-send: none.

## 14. Not settled here
- Exact kernel times (tcp_retries2 ~ 924 s, SYN timeout ~ 127 s, how exactly
  TCP_USER_TIMEOUT is rounded): from memory.
- Linux host reaction to INTERNAL_DEVICE_ERROR vs path status: from memory / the
  ticket spec's own "verified" list.
- Per-qpair memory in bytes; app-thread cost of thousands of admin queues: needs
  a measurement.
- Whether raid can re-create a channel when a member's bdev_nvme channel
  creation fails (3.3 side effect): raid area.
- Real reconnect time of a healthy target after a TCP reset (decides how often
  a default-config I/O is re-sent instead of failed): needs a lab run.
