# SPDK NVMe-oF target: host front end and fence point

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

The SPDK 26.09 target can do what the plan needs as a host front end and, better than expected, as a fence point. Several independent processes can serve one subsystem: NQN, serial, NSID, UUID/NGUID, ANA groups and disjoint controller-ID ranges are plain RPC parameters, but nothing is coordinated between processes, so dnv's control plane must keep them consistent. For fencing there are three target-side primitives where success means "the old writer's I/O has drained and no more gets in": nvmf_subsystem_remove_host (waits for controller teardown), nvmf_ns_remove_host (per-namespace pause and drain) and reservation preempt-and-abort; dup_host_policy adds one association per host. All are under a year old, and none can cancel I/O stuck below the target. Blocking or costly points: a bdev can be claimed only once, so a slice lvol cannot be both a local raid0 member and an exported namespace; the ticket spec's relay method (passthrough subsystem) cannot sit on a raid0, and the spec assumes a single admission node; no flush reaches the disks through lvol and raid; bdev failures reach hosts as generic errors, which Linux does not fail over on; CNs cannot use interrupt mode because the NVMe/TCP initiator has none. TLS is experimental; DH-HMAC-CHAP is available.

## Findings

### Q1-identity. Q1. Several independent SPDK processes serving one subsystem: what identity must match and how is it set by RPC?

**Answer.** Nothing is shared or checked between target processes; each reports what its RPCs said. Subsystem: `nqn`, `serial_number` (default twenty zeros), `model_number`; the multi-controller and multi-port bits are always set and namespaces are always reported shared. Namespace (`nvmf_subsystem_add_ns`): `nsid` (if omitted SPDK takes the first free slot), `uuid` and `nguid` (both default to the bdev's own UUID), `eui64` (none unless given). A raid0 built separately on each CN has its own bdev UUID, so dnv must pass the same nsid, uuid, nguid, serial, model and `max_namespaces` on every CN and keep sizes equal. What Linux compares (NQN, unique controller ID, multi-controller bit, NSID plus UUID/NGUID/EUI64) is from my memory, not checked in this tree.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. Adds small control-plane work: every identity value must be passed explicitly and identically on all CNs; defaults would make each CN look like a different namespace.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2644-2652

  ~~~
  memcpy(opts.nguid, spdk_bdev_get_uuid(ns->bdev), sizeof(opts.nguid));
  ~~~

- `lib/nvmf/subsystem.c` lines 2528-2538

  ~~~
  for (opts.nsid = 1; opts.nsid <= subsystem->max_nsid; opts.nsid++) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 3466-3467

  ~~~
  cdata->cmic.mctrs = 1;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 217

  ~~~
  nsdata->nmic.shrns = 1;
  ~~~

- `lib/nvmf/ctrlr.c` lines 3871-3873

  ~~~
  ADD_ID_DESC(SPDK_NVME_NIDT_NGUID, ns->opts.nguid, sizeof(ns->opts.nguid));
  ~~~


### Q1-cntlid-ana. Q1. How are controller ID ranges kept apart, and what does ana_reporting do?

**Answer.** Controller IDs are allocated per process, round robin inside [`min_cntlid`, `max_cntlid`] (allowed 1..0xFFEF), skipping IDs in use. The range is a parameter of `nvmf_create_subsystem` and can only be set while the subsystem is inactive, so it is fixed at creation. SPDK knows nothing about other processes: dnv must hand out disjoint ranges per CN and persist them. `ana_reporting` (also creation-time) turns on the ANA log page, the ANA capability bits and ANA-change events, ANAGRPID in Identify Namespace, the per-listener ANA check on every I/O, and the rule that I/O queues connect through the same listener as the admin queue. Without it all paths count as optimized and the set-ANA-state RPC fails.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. dnv must allocate, store and never overlap controller-ID ranges; a range cannot be changed without recreating the subsystem on that CN.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2944-2996

  ~~~
  if (subsystem->state != SPDK_NVMF_SUBSYSTEM_INACTIVE) {
  return -EAGAIN;
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 27-29

  ~~~
  #define NVMF_MAX_CNTLID 0xFFEF
  ~~~

- `lib/nvmf/ctrlr.c` lines 2564-2566

  ~~~
  if (!ctrlr->subsys->opts.ana_reporting) {
  return SPDK_NVME_ANA_OPTIMIZED_STATE;
  ~~~

- `lib/nvmf/ctrlr.c` lines 916-930

  ~~~
  if (listener != ctrlr->listener) {
  ~~~


### Q2-ana. Q2. ANA: states, per-listener and per-group setting, host notification, the transition state, anything against all targets reporting optimized?

**Answer.** Settable states: optimized, non_optimized, inaccessible. The transition ('change') and persistent-loss states are rejected. State is kept per listener and per ANA group; `nvmf_subsystem_listener_set_ana_state` takes an optional `anagrpid` (absent means all groups). Each namespace has an `anagrpid`, default equal to its NSID. Hosts learn of a change through an ANA-change event sent to every controller that connected through that listener; I/O to an unusable group gets a path-related ANA status. A new listener starts optimized and no process knows the others, so nothing stops every CN reporting optimized. Note: the RPC quiesces only admin commands; I/O already in flight still completes against the bdev. ANA steers traffic; it is not a fence.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports 'all active cntlrs report optimized'. Promotion and demotion must not rely on an ANA change to stop writes; a real fence at the next hop is still needed.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 4574-4583

  ~~~
  /* ANA Change state is not used, ANA Persistent Loss state
   * is not supported yet.
  ~~~

- `lib/nvmf/subsystem.c` lines 4610-4615

  ~~~
  listener->ana_state[i - 1] = ana_state;
  ~~~

- `lib/nvmf/nvmf_rpc.c` lines 1136-1138

  ~~~
  if (_rpc_nvmf_subsystem_pause(request, ereq->req.tgt_name, ereq->req.nqn, 0,
  ~~~

- `lib/nvmf/ctrlr.c` lines 5241-5249

  ~~~
  response->status.sc = _nvme_ana_state_to_path_status(ana_state);
  ~~~

- `lib/nvmf/subsystem.c` lines 1772

  ~~~
  SET_FIELD(ana_state, SPDK_NVME_ANA_OPTIMIZED_STATE);
  ~~~


### Q3-remove-host. Q3. nvmf_subsystem_remove_host: are controllers disconnected at once, is in-flight I/O cancelled, what is guaranteed when the RPC returns?

**Answer.** `nvmf_subsystem_remove_host` (a) takes the NQN off the allow list, so new CONNECTs are refused; (b) on every poll group starts disconnect of that host's queues; (c) polls every 5 ms until no controller with that host NQN is left, or `timeout_ms` (default 15 s) passes. A disconnecting queue executes nothing new (generic layer rejects, TCP drops). I/O already in the bdev layer is not cancelled: a queue is destroyed only when its outstanding list is empty, the controller after its last queue. So when the RPC returns true, no write of that host is in flight or can still arrive. If it returns the timeout error, submitted writes may still be running, and the RPC cannot be repeated (the host is already off the list); poll `nvmf_subsystem_get_controllers`.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan strongly: a first-class 'remove and wait until drained' fence replaces the kernel debugfs workaround. Adds agent work for the timeout case. Needs allow_any_host off.

**Evidence.**

- `lib/nvmf/nvmf_rpc.c` lines 1695-1705

  ~~~
  rc = spdk_nvmf_subsystem_disconnect_host(subsystem, ctx->host,
  ~~~

- `lib/nvmf/subsystem.c` lines 1438-1455

  ~~~
  if (!nvmf_subsystem_has_ctrlr(ctx->subsystem, ctx->hostnqn)) {
  ~~~

- `lib/nvmf/nvmf.c` lines 1732-1740

  ~~~
  /* Check for outstanding I/O */
  ~~~

- `lib/nvmf/ctrlr.c` lines 5684-5745

  ~~~
  if (spdk_likely(qpair->state == SPDK_NVMF_QPAIR_ENABLED)) {
  ~~~

- `lib/nvmf/tcp.c` lines 3049-3055

  ~~~
  /* If the qpair is not active, we need to abort the outstanding requests. */
  ~~~

- `CHANGELOG.md` lines 360-363

  ~~~
  function will invoke the callback only after all disconnect operations have completed or the
  ~~~


### Q3-ns-masking. Q3. nvmf_ns_add_host / nvmf_ns_remove_host and nvmf_subsystem_allow_any_host as a fence?

**Answer.** There is also a per-namespace fence. For a namespace added with `no_auto_visible=true`, `nvmf_ns_remove_host` pauses the subsystem for that NSID: every poll group stops admitting I/O to the namespace and waits until its outstanding count is zero; then the namespace is hidden from that host's existing and future controllers; after resume its commands fail with Invalid Namespace (do-not-retry). When the RPC returns, nothing of that host is in flight on that namespace and nothing more gets in; the connection and other namespaces stay up. Caveats: the pause has no timeout; `nvmf_subsystem_allow_any_host false` disconnects nobody; the schema text says the namespace must be added with `no_auto_visible = false`, but the code requires true.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: fits 'fence the old owner of one side' when a DN exports many sides as namespaces of one subsystem. The documentation error can mislead an implementer.

**Evidence.**

- `lib/nvmf/nvmf_rpc.c` lines 1573-1574

  ~~~
  if (_rpc_nvmf_subsystem_pause(request, req->tgt_name, req->nqn, req->nsid,
  ~~~

- `lib/nvmf/nvmf.c` lines 2094-2099

  ~~~
  draining = (ns_info->io_outstanding > 0);
  ~~~

- `lib/nvmf/subsystem.c` lines 1133-1136

  ~~~
  /* No individual host control */
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 626-633

  ~~~
  return ns && nvmf_ctrlr_ns_is_visible(ctrlr, nsid) ? ns : NULL;
  ~~~

- `schema/schema.yaml` lines 4000-4001

  ~~~
  no_auto_visible = false (see @ref rpc_nvmf_subsystem_add_ns).
  ~~~


### Q3-dup-host. Q3 (related). Can the target refuse a second association from the same host while the old one still exists (ticket spec rule 10.5)?

**Answer.** Yes. Target option `dup_host_policy = restrict_per_listener` refuses a new controller whose Host ID equals that of a controller still present on the same listener. A controller disappears only after its queues have drained, so a reconnecting CN cannot get a second association while writes of the old one are still in the bdev layer. This is the single-association rule the ticket spec (section 10.5) requires on D, and it exists in 26.09. It is set with the startup-only RPC `nvmf_set_config`, so SPDK must be started with `--wait-for-rpc`. The key is the Host ID from CONNECT, so every CN needs a fixed, unique Host ID, and one listener per path.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the ticket spec's D-side requirement without new target code. Adds work: stable Host IDs for the SPDK initiator on every CN and a start-up sequence with startup RPCs.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 3002-3019

  ~~~
  spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  ~~~

- `CHANGELOG.md` lines 401-402

  ~~~
  Restricting duplicate hostids is a basic IO fencing mechanism that ensures any previous
  controller has disconnected at the target side before it can connect again.
  ~~~

- `module/event/subsystems/nvmf/nvmf_rpc.c` lines 180

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_config", rpc_nvmf_set_config, SPDK_RPC_STARTUP)
  ~~~


### Q4-teardown. Q4. On TCP disconnect or keep-alive timeout: what happens to requests already in the bdev layer, when is the controller freed, how long until a dead peer is cleaned up?

**Answer.** On TCP error or close, keep-alive expiry or host removal the queue stops taking commands. Requests already given to the bdev are waited for, never aborted, and the wait has no timeout; the socket is closed and the controller freed only after its last queue has drained. Keep-alive is refreshed only by the Keep Alive command. The requested timeout is raised to `min_kato` (default 10 s) and rounded to `kas` (default 10 s); the check runs once per timeout period, so a silent peer that asked for 10 s or less is dropped 10 to 20 s after its last Keep Alive (a timeout of 0 disables it; TCP_USER_TIMEOUT is off by default). A host-initiated controller reset or shutdown that has not drained after 10 s makes the target reset every namespace bdev of that subsystem.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Matches what the ticket spec assumes (I/O finishes, is not cancelled). Adds work: tune kas/min_kato and initiator keep-alive, and put I/O timeouts in every bdev below a target, or teardown never ends.

**Evidence.**

- `lib/nvmf/nvmf.c` lines 1732-1740

  ~~~
  qpair->state_cb = _nvmf_qpair_destroy;
  ~~~

- `lib/nvmf/ctrlr.c` lines 169-172, 208-209

  ~~~
  if (now > keep_alive_timeout_tick) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 602-609

  ~~~
  } else if (connect_cmd->kato <= transport->opts.min_kato) {
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 33-34

  ~~~
  #define NVMF_DEFAULT_KAS 100
  #define NVMF_DEFAULT_MIN_KATO 10000
  ~~~

- `lib/nvmf/ctrlr.c` lines 1295-1303

  ~~~
  spdk_bdev_reset(ns->desc, ns_info->channel, nvmf_bdev_complete_reset, NULL);
  ~~~

- `lib/nvmf/nvmf.c` lines 1553-1570

  ~~~
  spdk_thread_send_msg(ctrlr->subsys->thread, _nvmf_ctrlr_destruct, ctrlr);
  ~~~


### Q5-reservations. Q5. Persistent reservations: supported, per process, PTPL file, usable as a fence on DN exports, what does preempt-and-abort do to in-flight I/O?

**Answer.** Persistent reservations are implemented, including preempt-and-abort; at most 16 registrants per namespace. State is per process and per namespace, keyed by Host ID, with a copy per poll group checked on each I/O; without a held reservation nobody is blocked. Persistence is an optional JSON file per namespace (`ptpl_file`), rewritten with fopen/fwrite/fclose, no fsync or rename, so not crash-safe (custom store hooks exist). Preempt-and-abort aborts nothing: the new state is pushed to all poll groups, then the command is held until the preempted hosts' outstanding I/O on that namespace has completed, at most 10 s; on timeout it returns Command Interrupted although the preemption already took effect. So it can fence a DN export if the new owner holds a registrants-only or exclusive reservation.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** An optional third fence; more moving parts than host removal or namespace masking (commands must be sent through the CN initiator, Host IDs, weak persistence). On the front end, per-process state means host reservations must be hidden or made cluster-wide.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 4296-4297

  ~~~
  #define NS_RESERVATION_IO_WAIT_CHECK_INTERVAL 100
  #define NS_RESERVATION_IO_WAIT_TIMEOUT_S 10
  ~~~

- `lib/nvmf/subsystem.c` lines 2114-2119

  ~~~
  q_req->reservation_waiting = 1;
  ~~~

- `lib/nvmf/subsystem.c` lines 4336-4338

  ~~~
  req->rsp->nvme_cpl.status.sc = SPDK_NVME_SC_COMMAND_INTERRUPTED;
  ~~~

- `lib/nvmf/subsystem.c` lines 3288-3304

  ~~~
  fd = fopen(file, "w");
  ~~~

- `lib/nvmf/ctrlr.c` lines 4986-4989

  ~~~
  /* No valid reservation */
  ~~~


### Q6-security. Q6. DH-HMAC-CHAP and TLS/PSK for TCP: present, experimental, how configured?

**Answer.** DH-HMAC-CHAP in-band authentication is present for the target and the SPDK initiator and is not marked experimental (built only when OpenSSL provides EVP_MAC). It is configured per host and subsystem: `nvmf_subsystem_add_host` with `dhchap_key` and optional `dhchap_ctrlr_key`, re-keying with `nvmf_subsystem_set_keys`, allowed digests and groups in `nvmf_set_config`; keys are keyring entries. TLS 1.3 with pre-shared keys for TCP is present but documented as experimental (listener `secure_channel`, host `psk`); it excludes `allow_any_host`, and in-band authentication over a TLS listener is not supported. Without authentication, host NQN and Host ID are unverified claims, and an I/O-queue CONNECT is tied to its controller only by the controller ID.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** A gain over today's dnv (which has neither). Authentication is usable now; encryption on the wire is experimental. Adds key distribution work if adopted.

**Evidence.**

- `doc/nvmf.md` lines 295-297

  ~~~
  of the TLS protocol is supported. This feature is considered experimental.
  ~~~

- `doc/nvmf.md` lines 366

  ~~~
  The NVMe-oF driver and NVMe-oF target both support in-band authentication using the DH-HMAC-CHAP
  ~~~

- `doc/nvmf.md` lines 418-419

  ~~~
  establishing a secure channel (e.g. TLS).  However, that isn't supported currently, so in order to
  ~~~

- `lib/nvmf/Makefile` lines 17

  ~~~
  C_SRCS-$(CONFIG_HAVE_EVP_MAC) += auth.c
  ~~~

- `lib/nvmf/ctrlr.c` lines 895-905

  ~~~
  ctrlr = nvmf_subsystem_get_ctrlr(subsystem, data->cntlid);
  ~~~


### Q7-discovery. Q7. Can dnv keep its own discovery service? What are the target's own discovery subsystem and referrals?

**Answer.** Confirmed: nothing in the target ties hosts to SPDK's own discovery. The application always creates one discovery subsystem (well-known NQN, any host allowed). Its log page lists only local subsystems that allow the asking host NQN, one entry per listener that passes the `discovery_filters`, plus referrals added with `nvmf_discovery_add_referral` (address, optional subsystem NQN); it sends change events to persistent discovery controllers. dnv's discovery service is a separate endpoint and is unaffected. One thing to know: the built-in discovery subsystem still accepts connections on any listener address of the target (a deprecated fallback), so a host that probes a CN or DN port gets that node's local view.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** No obstacle. No work needed beyond keeping allow_any_host off on internal (CN-CN, CN-DN) subsystems so the built-in discovery does not show them to hosts.

**Evidence.**

- `module/event/subsystems/nvmf/nvmf_tgt.c` lines 340-357

  ~~~
  subsystem = spdk_nvmf_subsystem_create_ext(g_spdk_nvmf_tgt, SPDK_NVMF_DISCOVERY_NQN,
  ~~~

- `lib/nvmf/ctrlr_discovery.c` lines 165-167

  ~~~
  if (!spdk_nvmf_subsystem_host_allowed(subsystem, hostnqn)) {
  ~~~

- `lib/nvmf/subsystem.c` lines 1974-1981

  ~~~
  if (!strcmp(subsystem->subnqn, SPDK_NVMF_DISCOVERY_NQN)) {
  ~~~

- `schema/schema.yaml` lines 4033-4054

  ~~~
  Add a discovery service referral to an NVMe-oF target. If a referral with the given
  ~~~


### Q8-live-ns. Q8. Do namespace add/remove pause the subsystem, how does a bdev size change reach hosts, what are the add_ns options?

**Answer.** Yes. Adding or removing a namespace, namespace masking, listener and ANA changes, and even the query RPCs for controllers, queues and listeners pause and resume the subsystem. A pause queues all admin commands of the subsystem (Keep Alive and new CONNECTs included); I/O is stopped and drained only for the NSID named in the call, other namespaces keep running. Pauses have no timeout and are serialized per subsystem, so one stuck namespace blocks all later changes; a pause longer than the keep-alive timeout would get hosts dropped (my inference). A bdev resize causes an admin-only pause and a namespace-changed event; the code assumes growth. Bdev removal removes the namespace automatically. `add_ns` options: nsid, bdev_name, nguid, eui64, uuid, ptpl_file, anagrpid (default nsid), no_auto_visible.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports live volume create, delete and grow. Adds design work: subsystem layout (how many volumes share one subsystem and thus one pause queue) and agent handling of hung pauses; the agent must re-add namespaces after a bdev comes back.

**Evidence.**

- `lib/nvmf/nvmf_rpc.c` lines 1296-1297

  ~~~
  if (_rpc_nvmf_subsystem_pause(request, req->tgt_name, req->nqn, req->namespace.nsid,
  ~~~

- `lib/nvmf/ctrlr.c` lines 5627-5633

  ~~~
  /* The subsystem is not currently active. Queue this request. */
  ~~~

- `lib/nvmf/subsystem.c` lines 2354-2357

  ~~~
   * Namespaces can only be resized bigger, so there is no need to quiesce I/O.
  ~~~

- `lib/nvmf/subsystem.c` lines 2555-2557

  ~~~
  opts.anagrpid = opts.nsid;
  ~~~

- `lib/nvmf/subsystem.c` lines 994-998

  ~~~
  if (ctx != TAILQ_FIRST(&subsystem->state_changes)) {
  ~~~


### X-claim. Extra. Can a slice lvol be at the same time a member of the local raid0 and a namespace exported to the other CNs (the reviewer's reading)?

**Answer.** No. A namespace takes an exclusive write claim on its bdev, and the raid module takes the same exclusive claim on every member; a second claim fails with EPERM. So on the owning CN a slice lvol cannot be at once a member of the local per-volume raid0 and a namespace exported to the other CNs; one bdev also cannot back two namespaces. The reviewer's reading does not work as written. Ways out: the owner attaches its own export through bdev_nvme (loopback hop), or a small new virtual bdev that presents one base bdev twice, or changing raid and the target to shared claims. Such a virtual bdev would also be the one place that sees both the local and the relayed writes.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the multi-active layout as the reviewer read it, until one of the workarounds is built. Small to medium new code, but it decides where write admission lives.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~

- `lib/bdev/bdev.c` lines 9495-9510

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  ~~~


### Q9-hooks. Q9. Hook points for a modified target: request entry, outstanding list, completion, I/O dispatch, zero-copy, Abort; is a reused outstanding command ID detected?

**Answer.** All hook points named in the ticket spec exist in 26.09. Entry: `spdk_nvmf_request_exec` checks pause and queue state, links the request into the queue's `outstanding` list and dispatches. I/O dispatch: `nvmf_ctrlr_process_io_cmd` (namespace visibility, ANA, reservation, then passthrough or the opcode switch). Completion: `_nvmf_request_complete` sets the command ID, sets CRD=1 on retryable errors when ACRE is on, unlinks the request and hands it to the transport. Vendor admin opcodes can be registered with `spdk_nvmf_set_custom_admin_cmd_hdlr`. Zero-copy (transport option, off by default) commits writes without passing the dispatch. Abort is implemented. Not present: any check for a command ID that is still outstanding. Also, error completions produced by the TCP transport itself bypass both hooks.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports modifying the target: the per-queue slot table, reused-ID check and refusal status have clear, transport-independent places. The spec's lib/nvmf facts (written for v27.01-pre) hold in 26.09.

**Evidence.**

- `lib/nvmf/ctrlr.c` lines 5749-5781

  ~~~
  /* Place the request on the outstanding list so we can keep track of it */
  ~~~

- `lib/nvmf/ctrlr.c` lines 5490-5492

  ~~~
  if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 5549

  ~~~
  nvmf_transport_req_complete(req);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5195-5202

  ~~~
  nvmf_bdev_ctrlr_zcopy_end(req, commit);
  ~~~

- `lib/nvmf/tcp.c` lines 2230-2235

  ~~~
  treq->req.rsp->nvme_cpl.cid = treq->req.cmd->nvme_cmd.cid;
  ~~~

- `lib/nvmf/tcp.c` lines 1975-1983

  ~~~
  tcp_req = &tqpair->reqs[h2c_data->ttag - 1];
  ~~~


### Q9-ticket-fit. Q9 (related). Does the ticket spec's implementation map fit the plan's topology (raid0 front end, every CN both owner and relay)?

**Answer.** Not as written. The spec forwards the raw command from C to B with the subsystem `passthrough` option; in 26.09 such a subsystem accepts only bdev_nvme namespaces, and the plan's front-end namespace is a raid0. The raid bdev handles only read, write, flush, unmap and reset, reports a member failure as a plain failure and passes nothing of the member's completion upward, and the target hands only two command words to the bdev layer. So tickets going down and counters coming back need changes in the bdev I/O options, raid0 and bdev_nvme. The spec also assumes one admission node; here every CN admits for its own slice and relays for the others, and raid0 can split one host write across owners, so each slot needs a ticket per owner.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds large work and design risk: 'use the ticket spec' is not a drop-in step. The spec must be generalized (several admission nodes, ticket transport through the bdev layer) before it protects this layout.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2635-2639

  ~~~
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1054-1071

  ~~~
  return _raid_bdev_io_type_supported(ctx, io_type);
  ~~~

- `module/bdev/raid/raid0.c` lines 49-50

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 485-490

  ~~~
  .size = SPDK_SIZEOF(&opts, nvme_cdw13),
  ~~~

- `module/bdev/raid/raid0.c` lines 390-392

  ~~~
  raid_bdev->bdev.split_on_optimal_io_boundary = true;
  ~~~


### Q10-flush. Q10. What does the target report about a volatile write cache, and how is a host FLUSH handled?

**Answer.** The target reports a volatile write cache per subsystem: present if any namespace bdev declares one (or the subsystem was still empty), frozen while controllers are attached, and it cannot be switched off. A host FLUSH becomes a whole-device bdev flush only if the bdev supports flush; otherwise the target answers success and does nothing. In the plan's stack, raid bdevs always declare no write cache, lvol bdevs declare none and do not support flush, raid supports flush only if all members do, and bdev_nvme completes flush locally unless `enable_flush` is set (default off). So hosts are normally told there is no volatile cache, and in no case does a flush reach a DN disk. Durability then rests on drives with power-loss protection.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work or a hardware requirement. Without a flush path through lvol and raid, 'durability like Ceph or OpenEBS 3 replica' holds only on drives without volatile cache; this should be stated in the plan.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2216-2237

  ~~~
  subsystem->vwc_present = !any_ns || present;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 705-713

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 842-860

  ~~~
  case SPDK_BDEV_IO_TYPE_WRITE:
  case SPDK_BDEV_IO_TYPE_UNMAP:
  case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3440-3445

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) {
  ~~~


### Q11-limits-memory. Q11. Limits on subsystems, namespaces, controllers, queues; what drives memory use?

**Answer.** Per target: 1024 subsystems by default (`nvmf_set_max_subsystems`, startup only). Per subsystem: 32 namespaces by default (`max_namespaces` at creation; NSIDs and ANA group IDs must not exceed it), 16 listeners, controller IDs 1..0xFFEF, 16 reservation registrants per namespace. TCP defaults: 127 I/O queues plus the admin queue per controller, queue depth 128, in-capsule data 4096 bytes, largest I/O 128 KiB. Memory: every TCP connection preallocates queue-depth requests, queue-depth in-capsule buffers and twice that many PDUs, roughly 0.9 MiB at defaults (my estimate from the structures), mostly hugepage memory; each poll group keeps an entry per possible subsystem, per subsystem an entry per possible namespace, and one bdev channel per namespace; data buffers come from shared pools.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** No blocker. Adds sizing work: hugepage memory grows with hosts x CPUs x CNs; max_namespaces and max_subsystems must be chosen up front (creation-time and startup-time values).

**Evidence.**

- `lib/nvmf/nvmf.c` lines 24

  ~~~
  #define SPDK_NVMF_DEFAULT_MAX_SUBSYSTEMS 1024
  ~~~

- `lib/nvmf/subsystem.c` lines 32

  ~~~
  #define NVMF_SUBSYSTEM_DEFAULT_NAMESPACES 32
  ~~~

- `lib/nvmf/tcp.c` lines 41-45

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_MAX_QPAIRS_PER_CTRLR 128
  ~~~

- `lib/nvmf/tcp.c` lines 1362-1382

  ~~~
  tqpair->bufs = spdk_zmalloc(tqpair->resource_count * in_capsule_data_size, 0x1000,
  ~~~

- `lib/nvmf/nvmf.c` lines 431-432

  ~~~
  group->sgroups = calloc(tgt->max_subsystems, sizeof(struct spdk_nvmf_subsystem_poll_group));
  ~~~

- `lib/nvmf/nvmf_internal.h` lines 362

  ~~~
  #define NVMF_MAX_LISTENERS_PER_SUBSYSTEM	16
  ~~~


### Q11-threading-interrupt. Q11. Poll-group threading model and the status of interrupt mode for the TCP target?

**Answer.** The application runs one poll-group thread per core. A connection stays on one poll group for life, and each poll group has its own bdev channel per namespace, so the I/O path takes no locks. Each subsystem has a home thread (in practice the RPC thread); every CONNECT, pause and reservation change passes through it. Interrupt mode is documented as supported for the TCP target (POSIX sockets only). The NVMe/TCP initiator, however, has no interrupt support (only PCIe and RDMA implement it) and bdev_nvme refuses to attach a controller in interrupt mode without it. So a DN could sleep when idle, but a CN, which needs bdev_nvme over TCP, must busy-poll: one fully used core per reactor, also in the lab VMs.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** A standing cost of the plan compared with the kernel data plane: dedicated, always-busy cores on every CN. Not a blocker, but it changes sizing and the lab setup.

**Evidence.**

- `module/event/subsystems/nvmf/nvmf_tgt.c` lines 211-231

  ~~~
  thread = spdk_thread_create(thread_name, g_poll_groups_mask);
  ~~~

- `doc/nvmf_interrupt_mode.md` lines 3

  ~~~
  The NVMe-oF target supports interrupt mode for the vfio-user, TCP, and RDMA transports.
  ~~~

- `doc/nvme_interrupt_mode.md` lines 29-30

  ~~~
  side, PCIe and RDMA support interrupt mode.
  ~~~

- `lib/nvme/nvme_transport.c` lines 173-184

  ~~~
  if (transport->ops.ctrlr_enable_interrupts != NULL) {
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6079-6084

  ~~~
  if (spdk_interrupt_mode_is_enabled() && ctx != NULL && !ctx->drv_opts.enable_interrupts) {
  ~~~

- `lib/nvmf/ctrlr.c` lines 1082

  ~~~
  spdk_thread_send_msg(subsystem->thread, _nvmf_ctrlr_add_io_qpair, req);
  ~~~


### X-error-mapping. Extra. What status does a host get when the bdev under a front-end namespace fails, for example when a CN has lost a slice owner?

**Answer.** The target passes on the status carried by the bdev I/O. A plain bdev failure becomes Generic / Internal Device Error without the do-not-retry bit (plus CRD=1 when ACRE is on), and raid0 turns any member failure into that plain failure. Linux native multipath fails over only on path-related status (from memory; the ticket spec says the same). So a CN that has lost its link to another CN's slice makes hosts retry on the same path and finally report an I/O error, instead of moving to a healthy CN. The plan needs a mapping to a path status in the target's completion path, or an agent that quickly sets the listener to inaccessible or withdraws the namespace when a member is lost.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work. Without it the multi-active front end is less available than today's single primary: any CN-to-CN link fault shows up as host I/O errors on the paths through that CN.

**Evidence.**

- `lib/bdev/bdev.c` lines 8354-8357

  ~~~
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 95-100

  ~~~
  spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc);
  ~~~

- `module/bdev/raid/raid0.c` lines 49-50

  ~~~
  raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~


### X-volatile-state. Extra. Does any target-side fence or configuration survive an SPDK restart?

**Answer.** No, except reservations with a PTPL file. Allow lists, namespace visibility, ANA states, controller-ID ranges and listeners exist only in process memory; the only file the library writes is the reservation JSON. After a restart nothing is exported until the agent rebuilds it. For a DN this means the fence against an old slice owner must be stored by dnv's control plane and re-applied before the listener is added again (hosts first, listener last); otherwise the old owner can reconnect to a freshly started DN and write. Three useful settings are startup-only RPCs (`nvmf_set_config`, `nvmf_set_crdt`, `nvmf_set_max_subsystems`), so the agent must start SPDK with `--wait-for-rpc`.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds agent work that the kernel target also needed in a similar form: an ordered rebuild after every data-plane restart, with fence state as part of dnv's durable state.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 3288-3304

  ~~~
  rc = fwrite(data, 1, size, fd);
  ~~~

- `module/event/subsystems/nvmf/nvmf_rpc.c` lines 180, 208

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_crdt", rpc_nvmf_set_crdt, SPDK_RPC_STARTUP)
  ~~~

- `lib/nvmf/nvmf.c` lines 905-906

  ~~~
  spdk_nvmf_tgt_write_config_json(struct spdk_json_write_ctx *w, struct spdk_nvmf_tgt *tgt)
  ~~~


### X-multiproc-untested. Extra. Is 'several independent targets, one subsystem NQN, Linux multipath' exercised by SPDK's own tests?

**Answer.** I did not find such a test. The multipath tests and the multipath how-to use one target process with two listeners. `min_cntlid` and `max_cntlid` appear under test/ only for argument validation and in one discovery test. Searched: grep for min-cntlid, min_cntlid and '-i N -I N' under test/ and scripts/. The parameters exist (added in v21.07 'to limit the controller ID range'), but the combination the plan relies on (independent processes, same NQN, all optimized, round robin from a Linux host) has to be proven by dnv's own tests on the kernels it supports.

**Basis:** `not_found`. **Confidence:** medium.

**What it means for the plan.** Adds test work and some risk: the front-end layout is supported by parameters, not by upstream test coverage.

**Evidence.**

- `doc/nvmf_multipath_howto.md` lines 55

  ~~~
  Add two listeners, each with a different `IP:port` pair:
  ~~~

- `CHANGELOG.md` lines 2422

  ~~~
  Added `min_cntlid` and `max_cntlid` to `nvmf_create_subsystem` to limit the controller ID range.
  ~~~


## Work the plan needs (reader's list)

- Control plane for identity: assign and persist a disjoint controller-ID range per CN; pass explicit nsid, uuid, nguid, serial_number, model_number, max_namespaces and anagrpid on every CN; keep namespace sizes equal across CNs during a resize.
- Start-up handling in the agent: start SPDK with --wait-for-rpc and apply the startup-only settings (dup_host_policy, CRDT, max subsystems, poll-group mask); after every SPDK restart rebuild all target state in a safe order, fence state first and listeners last.
- A DN fence procedure built on target primitives: namespace masking (no_auto_visible plus nvmf_ns_remove_host), or nvmf_subsystem_remove_host with handling of the timeout case (poll nvmf_subsystem_get_controllers), or reservations with preempt-and-abort; add dup_host_policy=restrict_per_listener; give every CN a fixed NQN and Host ID. Fault-injection tests for the chosen one.
- Resolve the exclusive-claim conflict for a slice lvol on its owner CN: loopback attach, or a new pass-through bdev that presents one base bdev twice, or shared claims in raid and the target.
- Rework the ticket design for this topology (large; touches lib/nvmf, the bdev I/O options, raid0 and bdev_nvme): slot tables, reused-command-ID detection and completion hooks in lib/nvmf on every CN; tickets carried through raid0 and bdev_nvme and decoded on the export target; admission at the slice bdev so local and relayed writes meet; one ticket per slice owner per slot; counters returned through completions; sync admin command; refusal status with CRD override; zero-copy kept off.
- Error mapping on the front end: return a path-related status, or have the agent set ANA inaccessible or withdraw the namespace quickly, when a CN cannot reach a slice owner.
- Flush path: add flush to lvol/blobstore, report the write cache truthfully through raid and lvol, enable bdev_nvme enable_flush; or require drives without volatile cache and write that into dnv's scope.
- Hide host reservations on the front end (transport option masked_oncs reservs) or make them cluster-wide; each CN keeps its own reservation state.
- Timeout tuning: transport kas and min_kato, initiator keep-alive, ack_timeout, and I/O timeouts in every bdev below a target, so that queue drains and subsystem pauses always end.
- Standby cntlr front end: decide what bdev backs a namespace on a standby (the target needs a bdev for every namespace) or add the namespace only at promotion.
- Authentication between nodes: DH-HMAC-CHAP keys for CN-DN, CN-CN and optionally hosts, with key distribution by the control plane.
- Sizing and layout: about 0.9 MiB of mostly hugepage memory per TCP connection at defaults; busy-polling cores on every CN; choose max_namespaces and max_subsystems up front; decide how many volumes share one subsystem (one pause queue); use one ANA group for all namespaces when a subsystem has many.
- dnv's own multipath test: independent targets with one NQN, all optimized, Linux round robin, on every supported kernel.

## Risks (reader's list)

- The fence primitives are young code (preempt-and-abort v26.01; waiting remove_host and dup_host_policy v26.05). Their guarantees here come from reading the code, not from tests under faults.
- Nothing in the target cancels I/O stuck below it. One stuck bdev I/O blocks controller teardown, makes remove_host time out, hangs a namespace pause (and with it every later change to that subsystem, including its deletion), and blocks a reconnect under dup_host_policy.
- A subsystem pause queues Keep Alive commands; a pause longer than the keep-alive timeout can get healthy hosts dropped (inference from the code).
- No flush reaches DN disks through lvol and raid. With volatile-cache drives, acknowledged writes can be lost on power failure, which weakens the claim of durability comparable to Ceph or OpenEBS.
- Hosts get generic errors, not path errors, when a CN loses a slice owner: I/O errors instead of failover.
- A host-initiated controller reset or shutdown that does not drain within 10 s triggers bdev resets on all namespaces of the subsystem; through raid0 these reach shared bdev_nvme connections to other CNs.
- Consistency across CNs is entirely dnv's job. A wrong UUID, NSID or size, or overlapping controller IDs, makes Linux reject a path or, worse, join different data under one device.
- The ticket spec cannot be applied as written. Stale-write protection for multiple active cntlrs is a large development item, not a configuration step, and the plan depends on it.
- Without DH-HMAC-CHAP every fence keys on unauthenticated host NQN and Host ID strings.
- Fence state is lost when SPDK restarts; if the agent adds a listener before re-applying it, an old owner can write.
- CNs must busy-poll (CPU cost), and memory per connection grows with hosts x CPUs x CNs.
- The reservation persistence file is not crash-safe as shipped (plain rewrite, no fsync).

## Questions the reader could not settle

- Linux host behaviour could not be checked in this tree: the exact rules for accepting a second path, which statuses trigger failover, what happens when all paths are inaccessible, and ANA log size limits with many namespaces. It needs checking against the kernels dnv supports.
- How bdev_nvme on a fenced CN reacts to silently dropped commands on a disconnecting queue, to Invalid Namespace with do-not-retry, and to Reservation Conflict (belongs to the bdev_nvme area).
- Whether every bdev below a DN target completes an I/O only when it can no longer be applied (after aborts, resets and timeouts). The 'drained' guarantee of all three fences depends on it.
- What a standby CN exports before promotion, and whether hosts are already connected to it.
- Subsystem layout: one subsystem per pool with many namespaces (a pause touches all its hosts) or one per volume (more connections and memory).
- The I/O-queue CONNECT race during remove_host: my reading is that it ends in an RPC timeout, never in a false success. This should be tested.
- Whether hosts see identical Identify data from all CNs at all times: the write-cache bit depends on attach order, the firmware revision differs during a rolling upgrade, sizes differ during a resize.
- The cost of frequent pauses and of building the ANA log with many namespaces and hosts was not measured.
