# nvmf-target: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: the SPDK NVMe-oF target as host front end and as the fence point.
Tree: spdk-26.09 (VERSION 26.09.0). All paths below are relative to it.
Read-only work. Nothing was built or run. Linux-host behaviour is not in this tree; where I state it, it is from memory and marked so.

Files read: lib/nvmf/{nvmf_internal.h, ctrlr.c, subsystem.c, nvmf.c, nvmf_rpc.c, ctrlr_bdev.c, tcp.c, transport.c,
ctrlr_discovery.c, auth.c (head), stubs.c}, include/spdk/{nvmf.h, nvmf_transport.h, nvmf_cmd.h} (parts),
schema/schema.yaml (nvmf RPCs), module/event/subsystems/nvmf/{nvmf_tgt.c, nvmf_rpc.c} (parts),
doc/{nvmf.md, nvmf_multipath_howto.md, nvmf_interrupt_mode.md, interrupt_mode.md, nvme_interrupt_mode.md, nvmf_tgt_pg.md},
CHANGELOG.md (v26.09, v26.05), and small cross-checks in lib/bdev/bdev.c, module/bdev/raid/{bdev_raid.c, raid0.c},
module/bdev/lvol/vbdev_lvol.c, module/bdev/nvme/bdev_nvme.c, lib/sock/sock.c.

The RPC parameter source of truth in this tree is schema/schema.yaml (decoders are generated from it; doc/jsonrpc.md.jinja2 is a template).

--------------------------------------------------------------------------------------------------
## Q1. One subsystem served by several independent SPDK processes

Nothing is shared or checked between target processes. Each process reports what it was told by RPC.

What the target reports (and where it comes from):
- Subsystem NQN: `nvmf_create_subsystem nqn`; Identify Controller SUBNQN (ctrlr.c:3439).
- Serial / model: `serial_number`, `model_number`; defaults are 20 x '0' and "SPDK bdev Controller"
  (subsystem.c:290-297, 31); copied to Identify Controller (ctrlr.c:3461-3462).
- CMIC: `cdata->cmic.mports = 1; cdata->cmic.mctrs = 1;` always for NVM subsystems (ctrlr.c:3466-3467);
  `cmic.anars = 1` only with ana_reporting (3501).
- NMIC shared: `nsdata->nmic.shrns = 1;` always (ctrlr_bdev.c:217).
- NSID: `nvmf_subsystem_add_ns namespace.nsid`; when 0/absent SPDK takes the first free slot (subsystem.c:2528-2543).
  So dnv must always pass the nsid, or two CNs can number the same volume differently.
- UUID / NGUID / EUI64: from add_ns `uuid`, `nguid`, `eui64`. Defaults: uuid = the bdev's UUID (2644-2646),
  nguid = the same 16 bytes of the bdev UUID (2649-2652), eui64 = none. The NS ID descriptor list carries the
  non-zero ones of EUI64, NGUID, UUID (ctrlr.c:3871-3874). A raid0 created separately on each CN has its own bdev UUID
  unless the raid is created with a fixed UUID, so dnv must pass the same uuid and nguid explicitly on every CN.
- Size and block size come from the bdev (ctrlr_bdev.c:131-141). They must be the same on every CN, also during a resize.
- NN / MNAN / ANAGRPMAX / NANAGRPID all equal `max_namespaces` (ctrlr.c:3437, 3486, 3513-3514): keep it equal on all CNs.
- Firmware revision is the SPDK version string (ctrlr.c:3422): differs between CNs during a rolling upgrade.

Controller IDs:
- `min_cntlid` / `max_cntlid` on `nvmf_create_subsystem` (schema.yaml:3680-3685). Valid 1..0xFFEF (nvmf_internal.h:27-29).
- Can only be set while the subsystem is INACTIVE: `if (subsystem->state != SPDK_NVMF_SUBSYSTEM_INACTIVE) { return -EAGAIN;`
  (subsystem.c:2948-2950). The RPC sets it before start (nvmf_rpc.c:374). No RPC changes it later.
- Allocation: round robin inside the range, skipping IDs in use (subsystem.c:2969-2996). Only dynamic controllers:
  "This NVMf target only supports dynamic mode" (ctrlr.c:1065-1069).
- SPDK does not know about other processes: disjoint ranges per CN are dnv's job (allocate, persist, never reuse while
  the old CN may still be seen by a host).

ana_reporting (creation-time option, schema.yaml:3677-3679; subsystem.c:299, 439):
- ctrlr.c:613-615 ANA change notice AEN enabled by default for the controller.
- ctrlr.c:916-930 I/O queue CONNECT must arrive on the same listener as the admin queue.
- ctrlr.c:2564-2566 without it every namespace is reported optimized.
- ctrlr.c:3075, 3197 ANA log page offered.
- ctrlr.c:3288-3297 Identify Namespace carries ANAGRPID; NUSE = 0 when inaccessible.
- ctrlr.c:3499-3515 CMIC.ANARS, OAES ANA change, ANATT = 10, ANACAP (optimized, non-optimized, inaccessible,
  "ANAGRPID does not change"), ANAGRPMAX, NANAGRPID.
- subsystem.c:4568-4571 set_ana_state fails without it.

Linux side (from memory, not verifiable here): paths are grouped by subsystem NQN; a second controller is accepted only
if CMIC multi-controller is set and its CNTLID is unique in the subsystem; a namespace joins an existing head when the
NSID matches and UUID/NGUID/EUI64 are equal and the namespace is shared; serial/model are taken from the first
controller and not compared.

In-tree test coverage: I found no functional test with two target processes serving one NQN. Search:
`grep -rn "min-cntlid\|min_cntlid\|-i [0-9]* -I [0-9]*" test/ scripts/` gives only argument validation
(test/nvmf/target/invalid.sh:99) and test/nvmf/host/discovery_remove_ifc.sh:49. The multipath tests
(test/nvmf/target/multipath.sh:62-65) and doc/nvmf_multipath_howto.md use one target with two listeners.

--------------------------------------------------------------------------------------------------
## Q2. ANA

- States accepted by the API: optimized, non_optimized, inaccessible. Everything else: ENOTSUP.
  subsystem.c:4574-4583: "ANA Change state is not used, ANA Persistent Loss state is not supported yet."
  Schema enum nvme_ana_state has only the three (schema.yaml:81-88).
- Kept per listener, per ANA group: `listener->ana_state[anagrpid - 1]` (subsystem.c:4610-4615). anagrpid 0 = all groups.
  RPC `nvmf_subsystem_listener_set_ana_state {nqn, listen_address, ana_state, anagrpid?}` (schema.yaml:3764-3791).
  `nvmf_subsystem_add_listener` also takes an initial `ana_state` (3735-3738); default optimized (subsystem.c:1772).
- anagrpid per namespace: add_ns `anagrpid`, default = nsid (subsystem.c:2555-2557), must be <= max_namespaces.
  `nvmf_subsystem_set_ns_ana_group` can change it later although the controller advertises that it does not change
  (ctrlr.c:3511-3512). Avoid changing it on attached namespaces.
- Notification: `nvmf_ctrlr_async_event_ana_change_notice` to every controller whose admin queue came in through that
  listener (subsystem.c:4541-4548). Queued if no AER is outstanding (ctrlr.c:4718-4721). Masked until the host reads the
  ANA log (2735-2737). I/O to a group that is not optimized/non-optimized is completed with SCT=Path and the ANA status
  (ctrlr.c:5241-5249, 4220-4233).
- ANA log: change count is not implemented ("TODO: Support Change Count", ctrlr.c:2680). Building the log is O(n^2) in
  namespaces when every namespace has its own group (2712-2714). With one group for all namespaces it is cheap.
- Nothing prevents every target from reporting optimized: it is the default, and no process knows about the others.
- IMPORTANT: `nvmf_subsystem_listener_set_ana_state` pauses the subsystem with nsid 0 (nvmf_rpc.c:1136-1138), which
  quiesces admin commands only. I/O already in flight keeps running against the bdev; only later commands get the
  path error. ANA is traffic steering, not a fence.
- All-paths-inaccessible behaviour of the Linux host (I/O held, not failed, while a controller is alive) is from memory.

--------------------------------------------------------------------------------------------------
## Q3. Access control as a fence

### 3.1 nvmf_subsystem_remove_host (schema.yaml:3876-3895: nqn, host, tgt_name, timeout_ms)

Trace (nvmf_rpc.c:1662-1714):
1. `spdk_nvmf_subsystem_remove_host()` (subsystem.c:1306-1337): under `subsystem->mutex` unlink the host from the allow
   list, send a discovery log change notice, drop the transport PSK. From here a CONNECT with that host NQN fails:
   `nvmf_qpair_access_allowed()` -> `SPDK_NVMF_FABRIC_SC_INVALID_HOST` (ctrlr.c:956-979, 1162-1166). The check is done for
   admin and I/O queue CONNECTs.
   If the host is not in the list (or the subsystem uses allow_any_host and the host was never added) this returns
   -ENOENT and the RPC answers "Internal error" WITHOUT disconnecting anything (nvmf_rpc.c:1695-1701).
2. `spdk_nvmf_subsystem_disconnect_host()` (subsystem.c:1525-1552): `spdk_for_each_channel` over all poll groups; on each,
   every qpair whose controller belongs to this subsystem and has this host NQN gets `spdk_nvmf_qpair_disconnect()`
   (1478-1507).
3. When the walk is done a poller is started on the subsystem thread, period 5 ms (1410, 1458-1475). It completes with 0
   when `nvmf_subsystem_has_ctrlr()` is false (no controller with that host NQN left in `subsystem->ctrlrs`), or with
   -ETIMEDOUT after `timeout_ms` (default NVMF_CTRLR_RESET_SHN_TIMEOUT_IN_MS = 15000 ms; 1546, nvmf_internal.h:54-55).
   RPC result: true, or error "Timeout reached during host removal" (nvmf_rpc.c:1644-1659).
   CHANGELOG.md:360-366 (v26.05) states the same: the callback is invoked "only after all disconnect operations have
   completed or the provided timeout has been exceeded".

What `spdk_nvmf_qpair_disconnect()` does (nvmf.c:1690-1745):
- state -> DEACTIVATING on the qpair's own poll group thread.
- "Check for outstanding I/O": if `qpair->outstanding` is not empty, set `state_cb = _nvmf_qpair_destroy`, drop zero-copy
  requests that are still waiting for data and free AERs, then return. Nothing else is aborted. No timer.
- When the last outstanding request completes, `nvmf_qpair_request_cleanup()` (ctrlr.c:5357-5367) runs
  `_nvmf_qpair_destroy()` (nvmf.c:1637-1679): free requests queued for a paused subsystem, remove from poll group,
  `nvmf_transport_qpair_fini()` (TCP closes the socket here, tcp.c:3479-3495, 623-671).
- Then `_nvmf_ctrlr_free_from_qpair()` clears the qid bit; when no bit is left the controller is destructed
  (nvmf.c:1553-1570) and removed from `subsystem->ctrlrs` (ctrlr.c:782-788, subsystem.c:3039-3056).

New commands on a DEACTIVATING qpair:
- generic layer: `nvmf_check_qpair_active()` completes them with Command Sequence Error, they never reach the bdev
  (ctrlr.c:5677-5746, "Received command 0x%x on qid %u in state %d").
- TCP: `nvmf_tcp_req_process()` moves any request of an inactive qpair straight to COMPLETED (tcp.c:3049-3055); no
  response is sent.
- A request parked for bdev memory (`nvmf_bdev_ctrl_queue_io`) is already on `outstanding`; it may still be submitted
  to the bdev after DEACTIVATING, but the qpair cannot be destroyed before it completes.

Guarantee when the RPC returns true:
- no controller of that host NQN exists in the subsystem; so every one of its qpairs was destroyed; so every request
  that had been handed to the bdev layer had completed; no new command was executed after DEACTIVATING; no new CONNECT
  is accepted. A write from the removed host cannot reach the bdev after that.
When it returns the timeout error:
- the host is already off the allow list and its qpairs are DEACTIVATING, but writes already submitted may still be
  running in the bdev layer. The RPC cannot be repeated to wait again (step 1 now fails with -ENOENT). Poll
  `nvmf_subsystem_get_controllers` (it pauses admin processing briefly) or give a long `timeout_ms`.

Races I checked (reasoning, not a test):
- admin CONNECT in flight: access check and `nvmf_qpair_set_ctrlr()` happen in one call on the poll group thread
  (ctrlr.c:1162, 1073, 738), so the for_each walk either sees the qpair with its controller or the CONNECT fails.
  The controller is added to the subsystem list by a message that was queued before the walk finished.
- I/O queue CONNECT in flight: `qpair->ctrlr` is set later on other threads (ctrlr.c:951, 806, 324). The walk can miss
  such a qpair. Then either the admin qpair is already inactive and the CONNECT is refused (842-855), or the qpair
  attaches and keeps the controller alive; the RPC then times out with an error (no false success) and the
  controller dies at keep-alive expiry (no Keep Alive can arrive without an admin queue; ctrlr.c:4499 is the only
  refresh point).

Identity: the match is on the host NQN string from CONNECT. Without DH-HMAC-CHAP this is a claim, not proof.
An I/O queue CONNECT is matched to the controller by CNTLID only; the host NQN in that CONNECT must merely be allowed,
it is not compared with the controller's (ctrlr.c:895-905).

### 3.2 nvmf_subsystem_allow_any_host
Only flips the flag and sends a discovery notice (subsystem.c:1554-1569). Nobody is disconnected.
A fence needs allow_any_host=false and explicit hosts.

### 3.3 nvmf_ns_add_host / nvmf_ns_remove_host (namespace masking)
- Only for namespaces added with `no_auto_visible=true`: `ns->always_visible = !opts.no_auto_visible;`
  (subsystem.c:2571) and `if (ns->always_visible) { /* No individual host control */ return -EPERM; }` (1133-1136).
  The schema text says the opposite ("must have been added with no_auto_visible = false", schema.yaml:3974-3975,
  4000-4001); the in-tree test uses `--no-auto-visible` (test/nvmf/target/ns_masking.sh:80-93). The code wins.
- The RPC pauses the subsystem for that NSID (nvmf_rpc.c:1573-1574). Per poll group the namespace goes PAUSING, new I/O
  to it is queued, and the pause completes only when `io_outstanding` of that namespace is 0 and no admin command is
  running (nvmf.c:2079-2160; ctrlr.c:5571-5590, 5665-5671). That is I/O of ALL hosts on that namespace.
- Then visibility is cleared for future controllers (host list) and for existing controllers of that host NQN, with an
  AEN (subsystem.c:1138-1158).
- On resume queued requests are executed again; for the removed host `nvmf_ctrlr_get_ns()` returns NULL and the
  command fails with Invalid Namespace or Format, DNR (ctrlr.c:5232-5239; nvmf_internal.h:626-633).
- Result when the RPC returns: nothing of that host is in flight on that namespace and nothing more is admitted.
  The connection stays up, other namespaces are untouched.
- No timeout: if an I/O never completes in the bdev layer the RPC never returns (fail closed) and every later
  pause-based RPC on that subsystem queues behind it (subsystem.c:994-998).

### 3.4 dup_host_policy
- Target option, values allow | restrict_per_listener (include/spdk/nvmf.h:70-79). Set with the startup-only RPC
  `nvmf_set_config` (module/event/subsystems/nvmf/nvmf_rpc.c:155, 180) -> needs `--wait-for-rpc` + `framework_start_init`
  (test/nvmf/target/dup_host_policy.sh:28-31).
- Enforced in `nvmf_subsystem_add_ctrlr()` (subsystem.c:3002-3019): a new controller on a listener is refused (-EEXIST)
  while another controller with the same Host ID exists on that listener. "Initiators will be able to create a new
  controller once the existing one with this hostid disconnects or times out."
- CHANGELOG.md:401-402: "Restricting duplicate hostids is a basic IO fencing mechanism that ensures any previous
  controller has disconnected at the target side before it can connect again."
- Because a controller only goes away after its queues drained, this gives "no second association of the same host
  while writes of the old one are still in the bdev layer" = rule 10.5 of the ticket spec. Key is the Host ID (UUID
  from CONNECT data, ctrlr.c:658), so each CN needs a fixed unique Host ID; and "per listener" means one listener
  per path.

### 3.5 What survives a restart
None of this is persistent. Allow lists, namespace visibility, ANA states and reservations (without PTPL) live in
process memory. After a DN restart the agent must re-apply the fence state before it adds the listener.

--------------------------------------------------------------------------------------------------
## Q4. Teardown

- TCP error or close: `nvmf_tcp_sock_process()` < 0 -> `nvmf_tcp_qpair_disconnect()` -> `spdk_nvmf_qpair_disconnect()`
  (tcp.c:3352-3364, 1144-1159). Only that connection. Other connections of the controller stay until they fail too or
  the keep-alive expires.
- Requests already in the bdev layer: waited for. Not aborted. No timeout on the wait (nvmf.c:1732-1740).
  Exceptions: zero-copy requests in the data phase are released without commit (ctrlr.c:4058-4076), AERs are freed.
- Controller freed after its last qpair (nvmf.c:1553-1570).
- Keep-alive (ctrlr.c:154-211, 601-610, 2238-2279):
  - only the Keep Alive command refreshes the timer (4499); I/O traffic does not.
  - KATO from CONNECT: 0 -> keep-alive off; <= min_kato -> min_kato; else rounded up to kas*100 ms.
    Defaults: `NVMF_DEFAULT_KAS 100` (= 10 s granularity), `NVMF_DEFAULT_MIN_KATO 10000` ms (nvmf_internal.h:32-34;
    transport.c:860-861). Both are `nvmf_create_transport` options (`kas`, `min_kato`; schema.yaml:3624-3629).
  - the poller period is KATO itself, and it fires when now > last + KATO. So a dead peer is found between 1x and 2x
    KATO after its last Keep Alive: 10..20 s with defaults (a Linux host asking for 5 s gets 10 s).
  - on expiry: CSTS.CFS, then disconnect of all qpairs of the controller on all poll groups (171-188), then the
    normal wait for outstanding I/O.
- TCP level: `ack_timeout` transport option -> TCP_USER_TIMEOUT on the listen socket (tcp.c:1034, lib/sock/sock.c:472-478);
  default 0 = off. After the target itself sent a C2H termination request it waits 30 s for the host to close
  (tcp.c:1827-1850; include/spdk_internal/nvme_tcp.h:27).
- Host-initiated reset (CC.EN 1->0) or shutdown: I/O queues are disconnected; if they have not drained after
  NVMF_CC_RESET_SHN_TIMEOUT_IN_MS = 10 s the target calls `spdk_bdev_reset()` on EVERY namespace bdev of the subsystem
  (ctrlr.c:1361-1414, 1276-1306). A raid bdev forwards a reset to every member (module/bdev/raid/bdev_raid.c:799), and a
  bdev_nvme reset is a controller reconnect. So one slow volume plus one host reset can bounce shared CN-CN and CN-DN
  connections. After CC.EN=0 the association is kept `association_timeout` (default 120 s, transport.c:20, 857).
- While a qpair is DEACTIVATING its socket stays open until the drain is over; commands sent meanwhile are dropped
  without a response. The peer notices by its own timeouts.

--------------------------------------------------------------------------------------------------
## Q5. Reservations

- Implemented: Register, Acquire (acquire, preempt, preempt-and-abort), Release, Report (ctrlr.c:5320-5328;
  subsystem.c:3659-4179). 16 registrants per namespace (include/spdk/nvmf.h:1684). Can be hidden with the transport option
  `masked_oncs: reservs` (schema.yaml:3630-3634; ctrlr.c:5324-5326), per transport, so for all subsystems of the process.
- State: `struct spdk_nvmf_ns` on the subsystem thread (registrants, holder, rtype, crkey; nvmf_internal.h:244-262) plus a
  copy per poll group that is checked on every I/O (173-196; ctrlr.c:4975-5054). Keyed by Host ID, not NQN.
  Per process: two targets serving the same namespace do not share it.
- No reservation held (`rtype == 0`) means everybody may write (ctrlr.c:4986-4989). Registration alone fences nobody.
- PTPL: add_ns `ptpl_file`; a JSON file per namespace, written with `fopen(file, "w")`, `fwrite`, `fclose`
  (subsystem.c:3288-3304), synchronously on the subsystem thread, no fsync, no rename: not crash safe. A damaged file
  makes add_ns fail (2733-2738, 3161-3165). Pluggable through `spdk_nvmf_set_custom_ns_reservation_ops()` (4506-4510).
  PTPL is switched on by the host in Register (CPTPL), not by RPC (3692-3706).
- Preempt-and-abort (added in v26.01, CHANGELOG.md:552; nvmf_internal.h:222-234). Note the age of the fence
  primitives: preempt-and-abort v26.01, waiting remove_host and dup_host_policy v26.05 (CHANGELOG.md:360-366, 392-402),
  per-subsystem VWC v26.09. All are less than a year old in this tree.
  1. the registrant list is changed on the subsystem thread (subsystem.c:3883-3950), the preempted Host IDs are saved
     (3988-3999);
  2. every poll group gets the new state and marks every outstanding request of preempted hosts on that NSID
     (`reservation_waiting`, counter `io_waiting`) (2087-2158, 2183-2200);
  3. the Acquire command is held; every 100 us the poll groups are asked whether `io_waiting` is 0 (4189-4229,
     4296-4313); the counter is decremented in `_nvmf_request_complete()` (ctrlr.c:5502-5520);
  4. after at most NS_RESERVATION_IO_WAIT_TIMEOUT_S = 10 s the marks are cleared and the Acquire completes with
     Command Interrupted (4231-4267, 4336-4338). The preemption stays in effect.
  Nothing is aborted. A successful completion means: preempted hosts are unregistered everywhere and their I/O that
  was outstanding on that namespace has finished.
- As a DN fence: workable if the new owner registers and takes a reservation type that excludes non-registrants
  (e.g. write exclusive - registrants only), with preempt-and-abort against the old owner's key. Costs: reservation
  commands must be sent through the CN's SPDK initiator (no reservation API in the bdev layer; raw commands via the
  `bdev_nvme_send_cmd` RPC, schema.yaml:5259-5276, or custom code), each CN needs a stable Host ID, PTPL as shipped is
  not crash safe, reads are still allowed with write-exclusive types.
- Front end: host reservations would be kept separately by each CN. Hide them (masked_oncs) unless made cluster-wide.

--------------------------------------------------------------------------------------------------
## Q6. Security

- DH-HMAC-CHAP: target and SPDK initiator (doc/nvmf.md:364-421). Not marked experimental. Built only when OpenSSL has
  EVP_MAC (lib/nvmf/Makefile:17; stubs.c:11-48). Config: `nvmf_subsystem_add_host host dhchap_key [dhchap_ctrlr_key]`,
  `nvmf_subsystem_set_keys` (re-key without dropping connections), allowed digests/groups in `nvmf_set_config`
  (startup). Keys are keyring names (`keyring_file_add_key`). Authentication is required when the host entry has a key
  (subsystem.c:1611-1623; ctrlr.c:253-263).
- TLS 1.3 / PSK for TCP: "This feature is considered experimental." (doc/nvmf.md:295-297). Listener `secure_channel`
  (uses the ssl sock implementation, tcp.c:1034-1050), host `psk`. Not with allow_any_host (nvmf_rpc.c:830-834).
  In-band authentication over a TLS listener "isn't supported currently" (doc/nvmf.md:418-421).
- Without either, host NQN and Host ID are unauthenticated strings.

--------------------------------------------------------------------------------------------------
## Q7. Discovery

- The app creates one discovery subsystem per target: NQN nqn.2014-08.org.nvmexpress.discovery, type "current
  discovery", allow_any_host (module/event/subsystems/nvmf/nvmf_tgt.c:340-357).
- Log page (ctrlr_discovery.c:130-281): for each active local subsystem that allows the asking host NQN, one entry per
  listener that passes `discovery_filters` (transport/address/svcid); plus referrals. Generation counter and AEN to
  persistent discovery controllers (23-41).
- Referrals: `nvmf_discovery_add_referral {address, secure_channel, subnqn}` / remove / get (schema.yaml:4033-4077).
- mDNS pull registration is optional (avahi build).
- It still accepts connections on any listener of the target even if that listener was not added to the discovery
  subsystem: "This behavior is deprecated" (subsystem.c:1974-1981).
- Nothing makes a host use it. dnv's own discovery service stays an independent endpoint.

--------------------------------------------------------------------------------------------------
## Q8. Live namespace operations

- Pause is the general mechanism. These RPCs pause and resume the subsystem: add_ns, remove_ns, set_ns_ana_group,
  ns_add_host, ns_remove_host (with the NSID), add_listener, remove_listener, listener_set_ana_state, get_controllers,
  get_qpairs, get_listeners (with nsid 0) (nvmf_rpc.c:1296, 1437, 1365, 1505, 1573, 842, 899, 1136, 2447, 2548).
- During a pause: all admin and fabrics commands of the subsystem are queued, CONNECT included
  (ctrlr.c:5627-5633, 1135-1153); I/O is queued and drained only for the NSID named (5665-5669; nvmf.c:2079-2103); I/O to
  other namespaces continues.
- No timeout; state changes are serialized per subsystem (subsystem.c:983-1003). A namespace whose I/O is stuck blocks
  all later changes of that subsystem, including its deletion.
- Keep Alive is an admin command, so it is queued too, while the keep-alive poller keeps running: a pause longer than
  KATO gets hosts disconnected (my inference from ctrlr.c:5627-5633 and 154-192).
- Resize: bdev resize event -> pause with nsid 0 ("Namespaces can only be resized bigger, so there is no need to
  quiesce I/O", subsystem.c:2348-2361) -> changed-namespace list -> on resume each poll group sees the new block count
  and the controllers get a namespace-attribute AEN (nvmf.c:1856-1865, 1888-1907). A shrink would not be quiesced.
- Bdev removal: the namespace is removed automatically (pause for that NSID, remove, resume; subsystem.c:2306-2335).
  It is not re-added when the bdev comes back.
- add_ns options (schema.yaml:387-413): nsid, bdev_name, nguid (16 bytes hex), eui64 (8 bytes hex), uuid, ptpl_file,
  anagrpid, no_auto_visible. (hide_metadata was removed from the RPC in 26.09.)
- A namespace opens the bdev for write and takes an exclusive claim (subsystem.c:2591, 2628). See next section.

### 8.1 Exclusive claims (matters for the slice owner)
- nvmf namespace: `spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module)` (subsystem.c:2628).
- raid base bdev: `spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if)` (module/bdev/raid/bdev_raid.c:3494).
- `spdk_bdev_module_claim_bdev()` fails with -EPERM when the bdev is already claimed and sets
  SPDK_BDEV_CLAIM_EXCL_WRITE (lib/bdev/bdev.c:9495-9514).
- So a slice lvol cannot be both a member of the local per-volume raid0 and a namespace exported to the other CNs.
  Same for any second namespace on the same bdev.
- Ways out: loopback (the owner attaches its own export with bdev_nvme), or a new small vbdev that shows one base bdev
  as two bdevs, or change raid and nvmf to shared claims. If admission (ticket check) is put in such a vbdev it
  covers the local and the exported path at one point.

--------------------------------------------------------------------------------------------------
## Q9. Hook points

All names used by the ticket spec (written against v27.01-pre) exist in 26.09:

| Need | Where in 26.09 |
|---|---|
| request entry | `spdk_nvmf_request_exec()` ctrlr.c:5748-5781; pause check 5756, qpair state check 5759, `TAILQ_INSERT_TAIL(&qpair->outstanding, req, link)` 5768, dispatch 5770-5776 |
| outstanding list | `TAILQ_HEAD(, spdk_nvmf_request) outstanding;` include/spdk/nvmf_transport.h:165 |
| I/O dispatch | `nvmf_ctrlr_process_io_cmd()` ctrlr.c:5204-5355: visibility 5232, ANA 5241-5249, reservation 5253-5258, passthrough subsystem 5280-5284, opcode switch 5298-5336, vendor passthru 5338-5345 |
| completion | `_nvmf_request_complete()` ctrlr.c:5448-5595: `rsp->cid` 5463, CRD=1 for non-DNR error with ACRE 5490-5492, unlink 5526-5547, `nvmf_transport_req_complete(req)` 5549. `spdk_nvmf_request_complete()` 5597-5605 hops to the qpair thread |
| write handlers | ctrlr_bdev.c: write 481-533, write zeroes 646-696, dsm 883-897 (unmap 785-881), flush 698-726 |
| completion from next hop | `nvmf_bdev_ctrlr_complete_cmd()` ctrlr_bdev.c:70-104: only cdw0, sct, sc are taken from the bdev I/O |
| raw forward | subsystem option `passthrough` -> `nvmf_bdev_ctrlr_nvme_passthru_io()` ctrlr_bdev.c:964-985 |
| custom admin opcode | `spdk_nvmf_set_custom_admin_cmd_hdlr()` ctrlr.c:5783-5787; called at 4586-4593 |
| R2T | `nvmf_tcp_send_r2t_pdu()` tcp.c:2094 |
| zero copy | `nvmf_ctrlr_use_zcopy()` ctrlr.c:5147-5182 (needs transport `zcopy`, default off, and a bdev with ZCOPY); start goes through exec (5184-5193); the commit `spdk_nvmf_request_zcopy_end()` 5195-5202 calls the bdev directly |
| Abort | `nvmf_ctrlr_abort()` ctrlr.c:4164-4181 -> `nvmf_qpair_abort_request()` 4103-4125 -> TCP tcp.c:3637-3675 -> `spdk_bdev_abort()` ctrlr_bdev.c:1049-1067. Reservation commands cannot be aborted. ACL = 3 |
| CRDT | `nvmf_set_crdt` startup RPC (module/event/subsystems/nvmf/nvmf_rpc.c:208); reported in Identify (ctrlr.c:3520-3522) |

Not there:
- No check for a command ID that is still outstanding. I searched ctrlr.c, tcp.c, transport.c, nvmf.c for "duplicate"
  and for every use of `.cid`/`->cid`: only duplicate QID handling (ctrlr.c:299-318) and CID equality for H2C data
  (tcp.c:1994) and Abort lookup (3652-3660). TCP finds requests by transfer tag, not CID (1975-1983).
- Completions made by the TCP transport itself never pass `_nvmf_request_complete()` nor `spdk_nvmf_request_exec()`:
  data digest error, invalid transfer direction, broken fused pair, abort before execution
  (`nvmf_tcp_req_set_cpl()` tcp.c:2230-2235, used at 2253, 3082, 3198, 3579). For the slot proof this is harmless
  (the slot keeps an older value) but "every completion" is not what the hook sees.
- A TCP command exists as a request (state NEW ...) before it reaches `spdk_nvmf_request_exec()`; for writes exec runs
  after all data arrived (tcp.c:3189-3232). A CID-reuse check at exec time still catches the second command.

Fit of the ticket spec to the plan (my reasoning from the code):
1. The spec relays C->B with the `passthrough` subsystem option. In 26.09: "Only bdev_nvme namespaces can be added to a
   passthrough subsystem." (subsystem.c:2635-2639; `passthru_nsid = spdk_bdev_get_nvme_nsid()`; only bdev_nvme sets the
   nsid, module/bdev/nvme/bdev_nvme.c:4736). The plan's front-end namespace is a raid0 bdev -> no passthrough.
2. Normal writes carry only cdw12/cdw13 into the bdev layer (`.size = SPDK_SIZEOF(&opts, nvme_cdw13)`, ctrlr_bdev.c:485-490).
   The raid bdev supports only READ, WRITE, FLUSH, RESET, UNMAP (bdev_raid.c:1054-1071), completes a failed member I/O as
   plain FAILED (raid0.c:49-50) and gives nothing of the member's completion to the parent. So a ticket cannot go
   down and B's counter cannot come back up through raid0 without changes in the bdev ext options, raid0 and bdev_nvme
   (encode into CDW2/3/14 on the wire; decode on B's target).
3. The spec has one admission node B. In the plan each CN is B for its slice and C for the other slices, and raid0
   splits a host write on strip boundaries (raid0.c:391-392), so one host command can go to several owners. The slot of
   a host queue then needs one ticket per owner, `last_seen` per owner, and partial acceptance must be handled.
4. On B the direct path (front-end namespace -> raid0 -> slice lvol) and the relayed path (export namespace -> slice
   lvol) are different namespaces in different subsystems; "per namespace index in lib/nvmf" does not cover both.
   The common point is the slice bdev. Together with the claim problem (8.1) this points to an admission vbdev.

--------------------------------------------------------------------------------------------------
## Q10. Flush and write cache

- VWC is per subsystem (new in 26.09, CHANGELOG.md:167-168): `subsystem->vwc_present = !any_ns || present;` where
  present = some namespace bdev has `spdk_bdev_has_write_cache()` (subsystem.c:2216-2237). An empty subsystem reports
  true (450-454). Refreshed only while no controller is attached (2286-2288, 2769-2771, 3051-3053). Adding a cached
  namespace to a subsystem that advertises no cache is refused while controllers are attached (2709-2715).
- Identify Controller VWC.present and feature WCE follow it (ctrlr.c:3487-3488, 616). WCE cannot be cleared: Feature
  Not Changeable (1963-1970).
- FLUSH (ctrlr_bdev.c:698-726): if the bdev does not support FLUSH -> success, nothing done; else
  `spdk_bdev_flush_blocks()` over the whole bdev.
- Cross-check of the bdevs the plan uses:
  - raid: `raid_bdev_gen->write_cache = 0;` (module/bdev/raid/bdev_raid.c:1634); FLUSH supported only if every member
    supports it (1021-1036, 1061-1064).
  - lvol: no write_cache set; FLUSH not in the supported list (module/bdev/lvol/vbdev_lvol.c:842-860, 978-1009).
    `grep -n -i flush` over vbdev_lvol.c, lib/lvol/lvol.c, lib/blob/blobstore.c, lib/blob/blob_bs_dev.c,
    module/blob/bdev/blob_bdev.c returns nothing: blobstore never flushes its device, also not for its metadata.
  - bdev_nvme: write_cache mirrors the remote VWC (module/bdev/nvme/bdev_nvme.c:4726-4730); FLUSH is completed locally
    unless `enable_flush` (default false, 299, 3440-3445).
- Consequence for the plan: front end (raid0) reports no volatile cache -> Linux sends no FLUSH; DN export (lvol)
  reports none -> the CN initiator never flushes; a FLUSH that does arrive is answered with success. No flush reaches
  a DN disk. Safe only with drives that have no volatile cache (power-loss protection).

--------------------------------------------------------------------------------------------------
## Q11. Scale, threading, memory, interrupt mode

Limits:
- subsystems per target: `SPDK_NVMF_DEFAULT_MAX_SUBSYSTEMS 1024` (nvmf.c:24); `nvmf_set_max_subsystems` is startup-only.
- namespaces per subsystem: `NVMF_SUBSYSTEM_DEFAULT_NAMESPACES 32` (subsystem.c:32); `max_namespaces` at creation.
- listeners per subsystem: `NVMF_MAX_LISTENERS_PER_SUBSYSTEM 16` (nvmf_internal.h:362).
- controller IDs: 1..0xFFEF.
- TCP defaults (tcp.c:36-49, 3869-3882): max_queue_depth 128 (2..65535), max_qpairs_per_ctrlr 128 (127 I/O + admin),
  max_aq_depth 128 (2..4096), in_capsule_data_size 4096, max_io_size 131072, abort_timeout_sec 1.
- registrants: 16 per namespace.
- Linux limit on ANA log size vs MDTS when max_namespaces is in the thousands: from memory, not checked.

Threading:
- one SPDK thread + poll group per core in `poll_groups_mask` (module/event/subsystems/nvmf/nvmf_tgt.c:209-231).
- a new connection gets a poll group from the transport (TCP: socket placement hint, else round robin; tcp.c:1718-1753)
  or round robin (nvmf.c:1458-1470) and stays there.
- per poll group: one bdev I/O channel per namespace (nvmf.c:1835-1843). I/O path has no locks.
- per subsystem: a home thread = the thread that created it (subsystem.c:413), in practice the app/RPC thread. Controller
  creation and every I/O queue CONNECT are routed through it (ctrlr.c:739, 1082), also all pauses and reservation
  changes.
- startup-only RPCs: nvmf_set_config, nvmf_set_crdt, nvmf_set_max_subsystems -> the agent must start SPDK with
  --wait-for-rpc.

Memory drivers:
- per TCP connection, allocated when it joins a poll group (tcp.c:1351-1431, 3397): `max_queue_depth` requests,
  `max_queue_depth * in_capsule_data_size` DMA bytes, `2 * max_queue_depth + 1` PDUs (DMA). With defaults roughly
  0.9 MiB per connection (my estimate from the struct definitions), most of it hugepage memory. A Linux host opens up
  to one I/O queue per CPU per path.
- per poll group: `max_subsystems` sgroup entries (nvmf.c:431-432); per subsystem `max_namespaces` ns_info entries of
  about 350 bytes (16 registrant UUIDs each; nvmf_internal.h:173-196).
- data buffers: shared iobuf pools with a per poll group cache (transport.c:625-672).
- per listener `max_namespaces` ANA states, per controller a visibility bitmap.

Interrupt mode:
- target: "The NVMe-oF target supports interrupt mode for the vfio-user, TCP, and RDMA transports."
  (doc/nvmf_interrupt_mode.md:3). TCP needs the POSIX sock implementation, not uring (84-85). Code: tcp.c:1700-1709, 847-876.
- initiator: "For the initiator side, PCIe and RDMA support interrupt mode." (doc/nvme_interrupt_mode.md:29-30);
  doc/interrupt_mode.md:467 lists "NVMe bdev (fabrics) | No". bdev_nvme refuses a controller in interrupt mode when
  interrupts cannot be enabled (module/bdev/nvme/bdev_nvme.c:6079-6081).
- So a DN (target + lvol + local disk) may run in interrupt mode if its disk bdev supports it; a CN needs bdev_nvme over
  TCP and therefore must poll: every reactor core at 100 %, also in lab VMs.

--------------------------------------------------------------------------------------------------
## Extra observations

- Error mapping. A failed bdev I/O reaches the host as Generic / Internal Device Error, no DNR
  (lib/bdev/bdev.c:8354-8357; ctrlr_bdev.c:95-100); with ACRE the target adds CRD=1. raid0 turns any member failure into
  that (raid0.c:49-50). Linux fails over only on path-related status (from memory). A CN that lost one slice owner
  would give hosts retries and then I/O errors instead of a failover. Needs a status mapping in the target or a
  fast ANA / namespace change by the agent.
- The target has no persistent configuration. The agent must rebuild everything after a restart, fence state first,
  listener last.
- An in-tree Go JSON-RPC client exists (go/rpc).
- Subsystem default `allow_any_host` is false in the RPC (schema.yaml:3674-3676: "default: enforce allowed host NQN list").
- DSM deallocate: only the first range is processed when dmrsl is set, and a range longer than `dmrsl` (default
  2097152 blocks) is cut short without error (ctrlr_bdev.c:793-794, 833-848). Write Zeroes with DEAC is rejected
  (676-681).

--------------------------------------------------------------------------------------------------
## Addenda (checked after the first draft)

- Interrupt mode, initiator side, in code: `nvme_transport_ctrlr_enable_interrupts()` returns -ENOTSUP unless the
  transport implements `ctrlr_enable_interrupts` (lib/nvme/nvme_transport.c:173-184). Only PCIe
  (lib/nvme/nvme_pcie.c:1129) and RDMA (lib/nvme/nvme_rdma.c:4242) implement it; `grep -n enable_interrupts
  lib/nvme/nvme_tcp.c` returns nothing. bdev_nvme then fails the attach: "Failed to enable interrupts on the
  controller", rc = -ENOTSUP (module/bdev/nvme/bdev_nvme.c:6079-6084).
- The only file I/O in lib/nvmf (outside vfio_user.c) is the PTPL JSON (`grep -n "fopen\|fwrite\|open(" lib/nvmf/*.c`:
  subsystem.c:3155, 3295, 3300). Hence "target configuration is volatile".
- nvmf sets no bdev I/O timeout and uses `spdk_bdev_abort` only for the host's Abort command, `spdk_bdev_reset` only for
  the CC timeout and NSSR (`grep -rn "spdk_bdev_set_timeout\|spdk_bdev_abort\|spdk_bdev_reset" lib/nvmf/*.c`:
  ctrlr_bdev.c:1058, ctrlr.c:1302, 1513).
- lvol reset is not forwarded: `lvol_reset()` completes the reset as FAILED (module/bdev/lvol/vbdev_lvol.c:958-964).
- All evidence quotes used in the structured result were re-checked with `grep -n -F` against the tree.
- Ticket-spec facts about lib/nvmf that I re-checked in 26.09 and found true: spdk_nvmf_request_exec /
  _nvmf_request_complete / nvmf_ctrlr_process_io_cmd as described; CRD=1 on non-DNR errors with ACRE; no reused-CID
  check; only cdw0/sct/sc come back from the bdev layer; in-capsule default 4096; zcopy option exists and defaults to
  off; `passthrough` subsystem option, `disable_command_passthru`, `spdk_nvmf_set_custom_admin_cmd_hdlr`,
  `dup_host_policy`, `nvmf_set_crdt` exist. What does not carry over is the topology (see Q9, "Fit of the ticket spec").
