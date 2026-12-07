# ticket-map: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: check the ticket spec's SPDK code map against SPDK 26.09.0, and map the code
points the plan's topology really needs.

- SPDK tree: `spdk-26.09` (VERSION = 26.09.0).
  All paths below are relative to it. Line numbers are from this tree.
- Spec: `docs/investigation/context/ticket-admission-spec.md` (560 lines,
  "Design only. Nothing here has been built or tested.", code map written against
  commit 5e718ba, v27.01-pre).
- Method: read-only (grep + targeted reads). Nothing was built or run.
- The tree has no upstream git history (one "Initial commit" in the parent repo), so
  upstream churn could not be measured. Patch sizes below are my estimates.

Legend: [V] = read the deciding code. [I] = inferred from code I read. [NF] = searched,
not found.

---------------------------------------------------------------------------------------

## Part A. The spec's code map, item by item

Result in one line: every function and option the spec names exists in 26.09 with the
behaviour the spec states. I found no contradiction in the 19 items. I found six
additions the spec does not mention (marked "ADD").

### a. spdk_nvmf_request_exec() and qpair->outstanding  [V]

- `lib/nvmf/ctrlr.c:5749` `spdk_nvmf_request_exec(struct spdk_nvmf_request *req)`.
- Normal join: `5767-5768`
  `/* Place the request on the outstanding list so we can keep track of it */`
  `TAILQ_INSERT_TAIL(&qpair->outstanding, req, link);`
- It comes after `nvmf_check_subsystem_active()` (5756) and `nvmf_check_qpair_active()` (5759).
- ADD 1: three early-error paths insert into `outstanding` themselves and complete at
  once, never reaching 5768: `5644`, `5659` (bad nsid / no channel), `5742` (queue not
  enabled). The completion hook then runs for a request that never ran the command hook.
- ADD 2: when a subsystem or namespace is paused the request is parked
  (`5631`, `5667`: `TAILQ_INSERT_TAIL(&sgroup->queued, req, link);`) and
  `spdk_nvmf_request_exec()` is called again on resume (`lib/nvmf/nvmf.c:2200`). A hook
  placed before the two checks would run twice and see its own open slot. A hook at
  5768 runs once.
- On TCP the call comes only after all write data has arrived:
  `lib/nvmf/tcp.c:3216-3232` (state READY_TO_EXECUTE -> `spdk_nvmf_request_exec(&tcp_req->req);`).
  A duplicate-CID check placed here therefore fires late (after R2T and data).
- Zero-copy path enters through `spdk_nvmf_request_zcopy_start()` -> `spdk_nvmf_request_exec(req)`
  (`ctrlr.c:5184-5193`).
- Transport independent: callers in `tcp.c:3232`, `rdma.c:2169`, `fc.c:1404`,
  `vfio_user.c:2917/4533/4934`.

### b. _nvmf_request_complete()  [V]

- `lib/nvmf/ctrlr.c:5449`.
- `5463` `rsp->cid = req->cmd->nvme_cmd.cid;`
- CRD: `5484-5492`
  `if (rsp->status.dnr == 0 && qpair->ctrlr->acre_enabled) {`
  `	rsp->status.crd = 1;`
- Hand-over to the transport: `5549` `nvmf_transport_req_complete(req);` (after cid and CRD).
- Thread: `spdk_nvmf_request_complete()` at `5597-5605` does
  `spdk_thread_exec_msg(qpair->group->thread, _nvmf_request_complete, req);`
- Connect completions also pass here (`5496`: `nvmf_request_is_fabric_connect(req)`), so
  "start ticket at Connect" can be set here.
- ADD 3: the function is also called for the zero-copy start phase, when nothing is sent
  to the host (`5526-5547`, phase INIT -> EXECUTE). A slot update must skip that.
- ADD 4: the TCP transport makes some completions itself and never calls this function:
  `nvmf_tcp_req_set_cpl()` (`lib/nvmf/tcp.c:2229-2235`, sets `nvme_cpl.cid` itself), used
  e.g. at `3082-3084` (bidirectional xfer), `3198-3199` (failed fused), data digest error
  (`2253`), abort of a request still in the transport (`3580`). For these the slot is not
  refreshed. That is safe (an older ticket is still a valid ticket) but the spec does not
  say it.
- The response is zeroed per request (`tcp.c:459` `memset(&tcp_req->rsp, 0, sizeof(tcp_req->rsp));`),
  so DNR is 0 unless a handler sets it.

### c. nvmf_ctrlr_process_io_cmd() order  [V]

`lib/nvmf/ctrlr.c:5205`:

| Step | Lines |
|---|---|
| CC.EN check | 5225-5230 |
| namespace lookup | 5232-5239 |
| ANA check | 5241-5249 |
| reservation check | 5254-5258 |
| fused commands | 5264-5278 |
| passthrough subsystem: forward everything raw | 5280-5284 |
| KV namespace -> passthru | 5290-5292 |
| zero-copy start | 5294-5296 |
| opcode switch | 5298-5337 |
| unknown opcode -> passthru unless `disable_command_passthru` | 5338-5345 |

- "After the ANA and reservation checks, before the opcode switch" is right. For a
  passthrough subsystem the hook must be before 5280; to see fused commands, before 5264.
- ADD 5 (pitfall): on -ENOMEM from the bdev layer the request is queued and the WHOLE
  function runs again: `lib/nvmf/ctrlr_bdev.c:371-388`
  `nvmf_ctrlr_process_io_cmd_resubmit()` -> `rc = nvmf_ctrlr_process_io_cmd(req);`.
  An admission hook here must be idempotent (remember "already admitted" on the request);
  otherwise the second run finds the write's own seq in the index and refuses it.

### d. Write handlers  [V]

- `nvmf_bdev_ctrlr_write_cmd()` `lib/nvmf/ctrlr_bdev.c:481-533`. Builds
  `struct spdk_bdev_ext_io_opts opts` (485-490) and calls
  `spdk_bdev_writev_blocks_ext(desc, ch, req->iov, req->iovcnt, start_lba, num_blocks, nvmf_bdev_ctrlr_complete_cmd, req, &opts);` (520-521).
  This is the only write-type handler that has an options struct.
- `nvmf_bdev_ctrlr_write_zeroes_cmd()` `646-696` ->
  `spdk_bdev_write_zeroes_blocks(desc, ch, start_lba, num_blocks, nvmf_bdev_ctrlr_complete_cmd, req);` (683-684). No options.
- `nvmf_bdev_ctrlr_dsm_cmd()` `883-897` -> `nvmf_bdev_ctrlr_unmap()` `785-881`: one
  `spdk_bdev_unmap_blocks(desc, ch, lba, lba_count, nvmf_bdev_ctrlr_unmap_cpl, unmap_ctx);`
  per DSM range (852-853). No options. Each range is its own bdev IO, so the spec's
  "check all ranges, accept with one seq, or refuse as a whole" cannot be done below the
  target.
- Also present and write-type: `nvmf_bdev_ctrlr_copy_cmd()` (899-962) and fused
  compare-and-write (`nvmf_bdev_ctrlr_compare_and_write_cmd`, 581).
- ADD 6 (useful): this tree can switch features off per transport by configuration:
  `nvmf_create_transport` `masked_oncs` ("all, nvmcmps, nvmdsmsv, nvmwzsv, reservs, nvmcpys")
  and `masked_fuses` ("all, fcws") - `schema/schema.yaml:3630-3639`,
  `lib/nvmf/nvmf_rpc.c:2070-2096`. Enforced in the opcode switch (`ctrlr.c:5310-5332`, `5065`).
  So Copy and fused need no code, and DSM / Write Zeroes can be hidden from hosts too.

### e. nvmf_bdev_ctrlr_complete_cmd() and spdk_bdev_io_get_nvme_status()  [V]

- `lib/nvmf/ctrlr_bdev.c:70-104`: `spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc);` (95),
  then `response->cdw0 = cdw0; response->status.sc = sc; response->status.sct = sct;` (98-100).
  DNR and CRD are not copied.
- `lib/bdev/bdev.c:8324-8360`: returns cdw0, sct, sc. `*cdw0 = bdev_io->internal.error.nvme.cdw0;`
  is unconditional (8359), so cdw0 is returned on success as well.
- The bdev IO stores only `cdw0`, `sct`, `sc` (`include/spdk/bdev_module.h:1055-1061`). No cdw1.
- bdev_nvme fills it from the wire for every completion that has a CQE:
  `module/bdev/nvme/bdev_nvme.c:1080`
  `spdk_bdev_io_complete_nvme_status(bdev_io, cpl->cdw0, cpl->status.sct, cpl->status.sc);`
- Consequence 1: a target that sits directly on a bdev_nvme bdev copies the next hop's
  cdw0 into the host's completion (ctrlr_bdev.c:98). The relay must clear it.
- Consequence 2: in the plan a raid0 bdev sits between target and bdev_nvme and drops
  both cdw0 and the NVMe status (see B5).

### f. Subsystem option "passthrough"  [V]

- Option: `include/spdk/nvmf.h:228-229`
  `/* Use NVMe passthrough for I/O commands and namespace-directed admin commands. */ bool passthrough;`
  RPC: `nvmf_create_subsystem` param `passthrough` (`schema/schema.yaml:3692-3694`).
- I/O: `lib/nvmf/ctrlr.c:5280-5284`
  `if (ctrlr->subsys->opts.passthrough) { nvmf_request_set_passthru_nsid(req, ns->passthru_nsid); return nvmf_bdev_ctrlr_nvme_passthru_io(bdev, desc, ch, req); }`
- `nvmf_bdev_ctrlr_nvme_passthru_io()` `lib/nvmf/ctrlr_bdev.c:964-985` ->
  `spdk_bdev_nvme_iov_passthru_md(desc, ch, &req->cmd->nvme_cmd, req->iov, req->iovcnt, req->length, NULL, 0, ...)` (970).
  `spdk_bdev_nvme_iov_passthru_md()` `lib/bdev/bdev.c:7550-7596` (io type `SPDK_BDEV_IO_TYPE_NVME_IOV_MD`).
- Admin: namespace-directed admin commands are passed through too (`ctrlr.c:4598-4600`).
- No split: `module/bdev/nvme/bdev_nvme.c:8996-8999`
  `if (nbytes > max_xfer_size) { ... "nbytes is greater than MDTS" ...; return -EINVAL; }`.
  The bdev layer splits only READ/WRITE/UNMAP/WRITE_ZEROES/COPY (`bdev.c:3192-3208`).
- Restriction: `lib/nvmf/subsystem.c:2635-2639`
  `ns->passthru_nsid = spdk_bdev_get_nvme_nsid(ns->bdev);`
  `if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {`
  `	SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");`
  `spdk_bdev_get_nvme_nsid()` returns `bdev->nsid` (`bdev.c:5517-5521`); the only writer of
  that field is bdev_nvme (`bdev_nvme.c:4736` `disk->nsid = spdk_nvme_ns_get_id(ns);`).
  The raid module never sets it (grep: no "nsid" in module/bdev/raid/bdev_raid.c, raid0.c).
- raid bdevs support READ, WRITE and, if all members do, FLUSH/RESET/UNMAP. Everything
  else is "false" (`module/bdev/raid/bdev_raid.c:1053-1071`): no NVME_IO, no NVME_ADMIN.
- PLAINLY: the spec's passthrough route cannot be used on the plan's relaying node. Its
  host-facing namespace is a raid0 bdev: nsid 0 -> the subsystem refuses it; and even if
  it did not, raid0 cannot take a raw NVMe command.
- Side note (not verified beyond the nsid check): a home-made bdev module could set
  `bdev->nsid` itself and implement the NVME_IO / NVME_ADMIN io types; a passthrough
  subsystem would then accept it and hand it raw commands (including cdw2/3/14 and whole
  DSM commands). It would have to answer the namespace-directed admin commands itself.

### g. Custom admin handler and admin passthrough  [V]

- `spdk_nvmf_set_custom_admin_cmd_hdlr()` `lib/nvmf/ctrlr.c:5783-5787`; declared in
  `include/spdk/nvmf_cmd.h:162`. Dispatch: `ctrlr.c:4586-4593`.
- The table is one global array for the process: `ctrlr.c:47`
  `static struct spdk_nvmf_custom_admin_cmd g_nvmf_custom_admin_cmd_hdlrs[SPDK_NVME_MAX_OPC + 1];`
  So the handler serves every subsystem of the node, host-facing ones included. It must
  check the host NQN itself.
- Initiator: `spdk_bdev_nvme_admin_passthru()` `lib/bdev/bdev.c:7429-7464` ->
  `bdev_nvme_admin_passthru()` `module/bdev/nvme/bdev_nvme.c:8887-8924` ->
  `spdk_nvme_ctrlr_cmd_admin_raw()`. Needs a write descriptor: `bdev.c:7438-7440`
  `if (!desc->write) { return -EBADF; }` and the NVME_ADMIN io type.
- In the plan: the bdev_nvme bdev of a remote slice is a raid0 member. raid opens it for
  write and claims it (`bdev_raid.c:3475`, `3494`); a second write open fails
  (`bdev.c:8949-8953` `if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) ... return -EPERM;`);
  raid0 itself does not pass admin commands. So the public bdev admin API is not usable
  from a separate module. Other routes [I]: inside bdev_nvme; through the NVMe driver
  handle (`include/spdk/module/bdev/nvme.h:258` `spdk_bdev_nvme_ctrlr_first_ctrlr`);
  or the `bdev_nvme_send_cmd` RPC (`schema/schema.yaml:5259`) from the Go agent.

### h. spdk_bdev_reset() on an NVMe bdev  [V]

- `spdk_bdev_reset()` `lib/bdev/bdev.c:7279-7300` (no write-descriptor check).
- bdev_nvme: `bdev_nvme_reset_io()` `module/bdev/nvme/bdev_nvme.c:3225-3233` freezes all
  channels, then resets each controller of the bdev in turn on the app thread
  (`3139-3182`). Per controller: `_bdev_nvme_reset_ctrlr()` `2673-2686` -> destroy I/O
  queues (`2647-2656`) -> `nvme_ctrlr_disconnect(nvme_ctrlr, bdev_nvme_reconnect_ctrlr);`
  (2643) -> `spdk_nvme_ctrlr_reconnect_async()` + poll (`2582-2630`) -> recreate queues ->
  `bdev_nvme_reset_ctrlr_complete()` `2376-2461`.
- A reset arriving while one runs is queued: `3158`
  `TAILQ_INSERT_TAIL(&nvme_ctrlr->pending_resets, bio, retry_link);` and completed with
  the result: `2414` `bdev_nvme_complete_pending_resets(nvme_ctrlr, success);`
- Failover: on a failed reconnect the next alternate transport ID is tried
  (`2389-2398` "Try the next alternate trid now."). For the spec this means: B must have
  exactly ONE path to D. A reset that "succeeds" on another listener of D bypasses the
  per-listener duplicate-host rule (item m).
- PLAN MISMATCH: in the plan the device below the admission point is a thin lvol.
  `module/bdev/lvol/vbdev_lvol.c:958-964`:
  `lvol_reset(struct spdk_bdev_io *bdev_io) { spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED); ...`
  and lvol sets `bdev->reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE;`
  (1211; value 5 s, `include/spdk/bdev_module.h:37`). The bdev layer then waits up to 5 s
  and, if I/O drained, reports success without touching the device
  (`lib/bdev/bdev.c:7132-7137` "Skipping reset for underlying device ... no outstanding I/O").
  Either way a reset on the slice lvol never reaches raid1 or the NVMe controllers.
  The spec's "any failure = result unknown -> reset the association to D -> then resolve"
  (spec 10.3, 13) has no direct equivalent.
- What raid1 does instead [V]: a write is successful if at least one leg succeeded
  (default status FAILED at `module/bdev/raid/raid1.c:288`, any other status wins in
  `bdev_raid.c:708-710`), and a failed leg is failed out of the array
  (`raid1.c:56-62` `raid_bdev_fail_base_bdev(base_info);`). So "unknown result" on one leg
  becomes "leg removed, rebuild later"; the late copy on that disk node is harmless only
  if the disk node enforces rule 10.5 for that controller node before the leg is
  re-added. This needs a written design; it is outside my area (raid1).

### i. nvmf_tcp_send_r2t_pdu()  [V]

`lib/nvmf/tcp.c:2093-2123`. Called from the state machine at `3136` and `3172`.

### j. bdev_nvme options  [V]

- Defaults `module/bdev/nvme/bdev_nvme.c:271-303`: `.bdev_retry_count = 3` (285),
  `.timeout_us = 0` (274), `.action_on_timeout = SPDK_BDEV_NVME_TIMEOUT_ACTION_NONE` (272),
  `.transport_retry_count = 4` (276), `.enable_flush = false` (299).
- Retry decision `1696-1737`:
  `if (cpl->status.dnr != 0 || spdk_nvme_cpl_is_aborted_by_request(cpl) ||`
  `    (g_opts.bdev_retry_count != -1 && bio->retry_count >= g_opts.bdev_retry_count)) { goto complete; }`
  (1716-1719). With count 0 this is always true -> nothing is resent.
- "Without counting": `bdev_nvme_check_retry_io()` `1656-1694`. For a path error, an
  abort by SQ deletion, an unavailable path or controller, the IO is requeued with delay 0
  when `any_io_path_may_become_available()` (1676-1680); `bio->retry_count++` is only in
  the other branch (1682). So with the default 3 these are resent without limit.
- Submit-time failure (no path): `1755-1766`
  `if (g_opts.bdev_retry_count == -1 || bio->retry_count < g_opts.bdev_retry_count)` -> requeue after 1 s;
  with count 0 it falls through to FAILED.
- The NVMe driver's own retry (`transport_retry_count`) is PCIe only:
  `lib/nvme/nvme_pcie_common.c:729-730`. Not used by the TCP transport.
- Timeout: registered when `timeout_us > 0` (`6152-6157`); `timeout_cb()` `4966-5022`;
  `case SPDK_BDEV_NVME_TIMEOUT_ACTION_RESET: bdev_nvme_reset_ctrlr_async(nvme_ctrlr);` (5014-5015).
- Side effect in the plan: with count 0, a lost link completes the child IO with a plain
  failure; raid0 turns it into a failed parent; the target answers Internal Device Error,
  which is not a path error (see B5).

### k. zcopy  [V]

- Option `include/spdk/nvmf.h:131-132` (`/* Use zero-copy operations if the underlying bdev supports them */ bool zcopy;`),
  `lib/nvmf/transport.c:154`, RPC field list `lib/nvmf/nvmf_rpc.c:1950`.
- Use: `nvmf_ctrlr_use_zcopy()` `lib/nvmf/ctrlr.c:5147-5182` needs `transport->opts.zcopy` (5155)
  and `ns->zcopy` (5176; set at `subsystem.c:2642` from the bdev's ZCOPY io type).
- Path: buffers come from `spdk_nvmf_request_zcopy_start()` (`tcp.c:3126` -> `ctrlr.c:5192`
  -> `ctrlr.c:5294-5296` `return nvmf_bdev_ctrlr_zcopy_start(bdev, desc, ch, req);`), i.e.
  before the data arrives; the write is committed by `spdk_nvmf_request_zcopy_end(&tcp_req->req, true);`
  (`tcp.c:3246` -> `ctrlr_bdev.c:1179`), which never passes the opcode switch or
  `nvmf_bdev_ctrlr_write_cmd()`. Confirmed.
- In the plan it cannot trigger: ZCOPY is implemented only by malloc, passthru, delay and
  part (`grep SPDK_BDEV_IO_TYPE_ZCOPY`), not by raid or lvol.

### l. nvmf_set_crdt  [V]

`module/event/subsystems/nvmf/nvmf_rpc.c:182-208`; `SPDK_RPC_REGISTER("nvmf_set_crdt", rpc_nvmf_set_crdt, SPDK_RPC_STARTUP)`.
Target-wide. Startup-only: must be sent before framework init (`--wait-for-rpc`) or come
from the JSON config. Values go to Identify Controller (`lib/nvmf/ctrlr.c:3520-3522`).

### m. dup_host_policy = restrict_per_listener  [V]

- Enum and intent `include/spdk/nvmf.h:66-79`:
  "Only a single controller per subsystem listener can have the same hostid."
- Rule `lib/nvmf/subsystem.c:2998-3037`, in `nvmf_subsystem_add_ctrlr()`, only for a new
  dynamic controller in an NVMe subsystem:
  `if (tmp_ctrlr->listener == ctrlr->listener &&`
  `    spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) { ... return -EEXIST; }` (3012-3016).
  Identity = 16-byte host ID (`ctrlr.c:658`), scope = same subsystem + same listener.
  Host NQN is not compared.
- What the refused side sees: Connect fails with generic Internal Device Error
  (`lib/nvmf/ctrlr.c:460-466`).
- When the first counts as gone: when it leaves `subsystem->ctrlrs`
  (`nvmf_subsystem_remove_ctrlr()`, `subsystem.c:3039-3056`, called from
  `nvmf_ctrlr_destruct()` `ctrlr.c:782-788`), which is triggered only when the last queue
  bit is cleared (`lib/nvmf/nvmf.c:1560-1567`), and a queue is destroyed only after its
  outstanding list is empty (item q). Check and removal both run on the subsystem thread.
- Setting: target-wide; `nvmf_set_config` (`module/event/subsystems/nvmf/nvmf_rpc.c:155`, `180`: STARTUP)
  or `nvmf_create_target` (`lib/nvmf/nvmf_rpc.c:1832`). Added in v26.05 (`CHANGELOG.md:392-402`).
- Enough for spec rule 10.5? Yes, under conditions [I]:
  1. B presents one fixed host ID across reconnects and restarts (today random, item n).
  2. B reaches D through exactly one listener and has no alternate transport ID.
  3. The policy is target-wide: it also binds every other host of that process.
- NOT covered: a change of owner (standby promoted). The new owner has another host ID,
  so this rule does not hold it back while the old owner's writes are still in flight.
- Second primitive for that case [V]: RPC `nvmf_subsystem_remove_host`
  (`lib/nvmf/nvmf_rpc.c:1661-1714`) removes the host from the allow list, disconnects its
  queues, and answers `true` only when no controller of that host NQN remains
  (`lib/nvmf/subsystem.c:1437-1455`), else "Timeout reached during host removal"
  (`nvmf_rpc.c:1648-1651`). By item q, "no controller remains" implies its I/O drained.

### n. Initiator host ID  [V]

- Random at start: `lib/nvme/nvme.c:575` `spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);`
- Default controller options copy it (`lib/nvme/nvme_ctrlr.c:186-188`); Connect sends it
  (`lib/nvme/nvme_fabric.c:556`). The default host NQN is derived from the same UUID
  (`lib/nvme/nvme.c:1689-1690`), so it changes per process start too.
- `bdev_nvme_attach_controller` parameters (`schema/schema.yaml:2005-2110`): name, trtype,
  traddr, adrfam, trsvcid, priority, subnqn, hostnqn, hostaddr, hostsvcid, prchk_*, hdgst,
  ddgst, fabrics_connect_timeout_us, multipath, num_io_queues, ctrlr_loss_timeout_sec,
  reconnect_delay_sec, fast_io_fail_timeout_sec, psk, max_bdevs, dhchap_*,
  allow_unrecognized_csi, multipath_opts, disable_sq_flow_control. Host NQN: yes
  (`module/bdev/nvme/bdev_nvme_rpc.c:330-338`). Host ID: no. `extended_host_id` does not
  appear anywhere in module/bdev/nvme.
- The driver field exists (`include/spdk/nvme.h:204` `uint8_t extended_host_id[16];`), so the
  patch is one RPC parameter (about 30 lines plus schema).

### o. TCP in-capsule data size  [V]

`lib/nvmf/tcp.c:44` `#define SPDK_NVMF_TCP_DEFAULT_IN_CAPSULE_DATA_SIZE 4096`; used at `3874`.

### p. Reuse of an outstanding command ID  [NF]

Searched lib/nvmf for `COMMAND_ID_CONFLICT`, "duplicate", "cid ... in use / already /
outstanding", and all comparisons on `cid`. `SPDK_NVME_SC_COMMAND_ID_CONFLICT`
(`include/spdk/nvme_spec.h:1612`) is used only in `lib/bdev/scsi_nvme.c:90` and
`lib/nvme/nvme_qpair.c:326,590`. The target scans `qpair->outstanding` by CID only for
abort and reservation (`lib/nvmf/ctrlr.c:4084-4087`). No check exists.

### q. Outstanding I/O at disconnect; controller lifetime  [V]

- `spdk_nvmf_qpair_disconnect()` `lib/nvmf/nvmf.c:1690-1745`: sets DEACTIVATING; then
  `/* Check for outstanding I/O */ if (!TAILQ_EMPTY(&qpair->outstanding)) { ... qpair->state_cb = _nvmf_qpair_destroy; ...; return 0; }` (1732-1740).
  Only pending zero-copy requests and AERs are released. No bdev I/O is cancelled.
- Destroy continues when the list is empty: `lib/nvmf/ctrlr.c:5357-5367`.
- Controller: `_nvmf_ctrlr_free_from_qpair()` `nvmf.c:1553-1570`:
  `if (count == 0) { ... ctrlr->in_destruct = true; spdk_thread_send_msg(ctrlr->subsys->thread, _nvmf_ctrlr_destruct, ctrlr); }`
- Requests still in the transport are dropped without execution (`lib/nvmf/tcp.c:3049-3055`);
  requests parked on a paused subsystem are freed without execution (`nvmf.c:1624-1635`).
- Nuance: a request waiting for a bdev_io after -ENOMEM is still submitted to the bdev
  after the host has gone (`ctrlr_bdev.c:384`; `nvmf_ctrlr_process_io_cmd()` does not look
  at the queue state). It is in `outstanding`, so the queue still waits for it.

### r. enable_flush  [V]

- Default false (`module/bdev/nvme/bdev_nvme.c:299`). Meaning (`3440-3448`):
  `if (!bdev->write_cache || !g_opts.enable_flush) { bdev_nvme_io_complete(nbdev_io, 0); return; }`
  i.e. Flush is completed locally with success unless the option is on AND the remote
  namespace reports a write cache. Added in v25.09 (`CHANGELOG.md:609-612`).
- In the plan a host Flush stops even earlier [V]: lvol has no FLUSH io type
  (`module/bdev/lvol/vbdev_lvol.c:843-860`); raid supports FLUSH only if every member does
  (`module/bdev/raid/bdev_raid.c:1021-1038`); the target answers success for a bdev without
  FLUSH (`lib/nvmf/ctrlr_bdev.c:705-713`). Host Flush is a no-op on every controller node.

### s. disable_command_passthru  [V]

`include/spdk/nvmf.h:106`; default false (`lib/nvmf/transport.c:859`); enforced at
`lib/nvmf/ctrlr.c:5338-5341` (`goto invalid_opcode`); RPC field `lib/nvmf/nvmf_rpc.c:1954`.

### Other spec statements checked

- "SPDK's sock layer has no API for TCP_INFO / bytes_acked": [NF] no `TCP_INFO`, `tcpi_`,
  `bytes_acked` in lib, module, include.
- `struct spdk_spinlock` (`include/spdk/thread.h:1044`), RB tree macros
  (`include/spdk/tree.h:319,452`), `spdk_nvmf_qpair_disconnect()` (`include/spdk/nvmf.h:589`) exist.
- Status codes exist: `SPDK_NVME_SC_COMMAND_INTERRUPTED = 0x21`, `SPDK_NVME_SCT_PATH = 0x3`,
  `SPDK_NVME_SC_INTERNAL_PATH_ERROR = 0x00`, `SPDK_NVME_SCT_VENDOR_SPECIFIC = 0x7`
  (`include/spdk/nvme_spec.h:1600-1748`).
- The SPDK initiator does not enable ACRE on the next hop (it sets only `lbafee`,
  `lib/nvme/nvme_ctrlr.c:1071-1093`), so CRD does not matter between our own nodes.
- "Every completion B -> C carries the counter": for reads the TCP target normally sends
  no completion entry (C2H success flag), but only when `tcp_req->rsp.cdw0 == 0 && tcp_req->rsp.cdw1 == 0`
  (`lib/nvmf/tcp.c:2926-2928`). Stamping a counter turns that optimisation off for relay hosts.

---------------------------------------------------------------------------------------

## Part B. Code points for the plan's topology

Topology on every controller node: host-facing namespace = raid0 bdev; members = local
thin lvol (own slice) + bdev_nvme bdevs (other nodes' slices).

### B0. Three structural facts first

1. A direct host write never passes a per-slice namespace. Chain [V]:
   `nvmf_bdev_ctrlr_write_cmd()` -> `spdk_bdev_writev_blocks_ext(ns desc = raid0)` ->
   bdev layer split at the strip boundary -> `raid_bdev_submit_request()` ->
   `raid0_submit_rw_request()` -> `raid_bdev_writev_blocks_ext()` ->
   `spdk_bdev_writev_blocks_ext(base_info->desc, ...)` (`module/bdev/raid/bdev_raid.h:412-413`).
   So admission cannot sit only in `nvmf_ctrlr_process_io_cmd()`. Confirmed.

2. NEW BLOCKER: one bdev cannot be both a raid0 member and an NVMe-oF namespace.
   - raid: `spdk_bdev_open_ext(base_info->name, true, ...)` (`bdev_raid.c:3475`) and
     `rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);` (3494).
   - target: `spdk_bdev_open_ext_v2(bdev_name, true, nvmf_ns_event, ns, &open_opts, &ns->desc);`
     (`lib/nvmf/subsystem.c:2591`) and `spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);` (2628).
   - Second claim: `lib/bdev/bdev.c:9500-9503` `if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) { ... return -EPERM; }`.
     Second write open: `bdev.c:8949-8953`, also -EPERM.
   The reviewer's reading has each slice lvol used twice on its owner (raid0 member and
   export to the other nodes). Stock SPDK refuses that. Ways out: (a) the new admission
   module registers two bdevs over one lvol (precedent: `lib/bdev/part.c:646-666`, base
   claimed once, several bdevs registered); (b) the owner reaches its own slice through
   its own export (TCP loopback) - then every write passes the per-slice namespace and the
   spec's B-side hooks apply as written, at the cost of a loopback hop for local I/O;
   (c) patch raid and the target to use shared claims.

3. The spec has ONE admission node. The plan has one per slice (B7).

### B1. Attach the ticket in the target  [V]

| What | Where |
|---|---|
| capture from the slot | `spdk_nvmf_request_exec()` `lib/nvmf/ctrlr.c:5768` |
| keep it on the request | `struct spdk_nvmf_request` `include/spdk/nvmf_transport.h:80-128`; size assert at 132-134 |
| slot table per queue | `struct spdk_nvmf_qpair` `include/spdk/nvmf_transport.h:149` |
| hand to the bdev layer | `nvmf_bdev_ctrlr_write_cmd()` opts at `lib/nvmf/ctrlr_bdev.c:485-490`, call at 520 |
| options struct | `struct spdk_bdev_ext_io_opts` `include/spdk/bdev.h:284-311`, packed, `SPDK_STATIC_ASSERT(... == 52 ...)` at 312 |
| into the bdev IO | `spdk_bdev_writev_blocks_ext()` `lib/bdev/bdev.c:6385-6440` -> `bdev_writev_blocks_with_md()` `6276-6334` (sets `bdev_io->u.bdev.nvme_cdw12/13` at 6328-6329) |
| bdev IO fields | `struct spdk_bdev_io_block_params` `include/spdk/bdev_module.h:858-931` |

`nvme_cdw12` / `nvme_cdw13` already travel exactly this way and are the model. There is no
field for a ticket. Write Zeroes and unmap have no options parameter at all
(`ctrlr_bdev.c:683`, `852`; `bdev.c:6885`, `7005`).

Write Zeroes on a raid0 namespace is emulated: raid has no WRITE_ZEROES type, so
`spdk_bdev_write_zeroes_blocks()` falls to `bdev_write_zero_buffer()` (`bdev.c:6929-6937`,
`10125-10156`), which issues plain writes with no options, and reports only
success/failure (10165).

### B2. Through raid0 into the child IO  [V]

- The bdev layer splits first: raid0 sets `optimal_io_boundary = strip_size` and
  `split_on_optimal_io_boundary = true` (`module/bdev/raid/raid0.c:390-392`).
  `bdev_io_split_submit()` `lib/bdev/bdev.c:3244-3314`: WRITE children get the parent's
  `nvme_cdw12.raw` / `nvme_cdw13.raw` (3283-3284); UNMAP and WRITE_ZEROES children use the
  public option-less calls (3289-3299).
- `raid_bdev_submit_request()` `module/bdev/raid/bdev_raid.c:966-1001` ->
  `raid_bdev_io_init()` `927-953` copies offset, length, iovs, md, memory domain. No NVMe fields.
- `raid0_submit_rw_request()` `module/bdev/raid/raid0.c:75-162`:
  `struct spdk_bdev_ext_io_opts io_opts = {};` (78) and only
  `io_opts.size`, `.memory_domain`, `.memory_domain_ctx`, `.metadata` are set (121-124).
  So stock raid0 already drops cdw12/cdw13. Member choice: `pd_idx = start_strip % raid_bdev->num_base_bdevs;` (103).
- Unmap / flush: `raid0_submit_null_payload_request()` `295-360` ->
  `raid_bdev_unmap_blocks()` / `raid_bdev_flush_blocks()` (`bdev_raid.h:419-438`), no options.
- To carry a ticket: field in `struct raid_bdev_io` (`bdev_raid.h:94-131`), fill it in
  `raid_bdev_io_init()`, copy it into `io_opts` in raid0.c, extend `bdev_io_split_submit()`.
  Because the children go to different owners, raid0 must pick the ticket of member
  `pd_idx` (B7).

### B3. Into the NVMe command  [V]

- `_bdev_nvme_submit_request()` WRITE case `module/bdev/nvme/bdev_nvme.c:3384-3397`
  (passes `bdev_io->u.bdev.nvme_cdw12`, `nvme_cdw13`).
- `bdev_nvme_writev()` `8602-8633`: fills `bio->ext_opts` and calls
  `spdk_nvme_ns_cmd_write_iov(ns, qpair, lba, lba_count, bdev_nvme_writev_done, bio, iov, iovcnt, &bio->ext_opts);` (8626).
  Note: bdev_nvme uses `spdk_nvme_ns_cmd_write_iov()`, not `spdk_nvme_ns_cmd_writev_ext()`.
  Both exist (`lib/nvme/nvme_ns_cmd.c:1516`, `1527`) and end in `_nvme_ns_cmd_rw()`.
- `struct spdk_nvme_ns_cmd_ext_io_opts` `include/spdk/nvme.h:688-712`: size, memory_domain,
  memory_domain_ctx, io_flags, metadata, apptag_mask, apptag, cdw13, accel_sequence.
  `SPDK_STATIC_ASSERT(sizeof(...) == 56, ...)` at 713. No cdw2 / cdw3 / cdw14.
- Command builder `_nvme_ns_cmd_setup_request()` `lib/nvme/nvme_ns_cmd.c:206-240`: sets opc,
  nsid, cdw10/11 (LBA), cdw12, cdw13, cdw15, and
  `cmd->cdw14 = (uint32_t)lba;` only for PI type 1/2 (222-229). cdw2 and cdw3 are never
  written (the request is cleared at allocation).
- ANSWER: CDW2, CDW3, CDW14 are NOT reachable on the normal write path without patching
  `include/spdk/nvme.h` and `lib/nvme/nvme_ns_cmd.c`. The options pointer is kept on the
  request (`req->payload.opts = opts;` 1213/1221) and inherited by split children
  (`child->payload.opts = parent->payload.opts;` 128), so the builder can read new fields
  from it without changing the five split helpers' signatures.
- They ARE reachable on the raw path: `spdk_nvme_ctrlr_cmd_iov_raw_with_md()`
  `lib/nvme/nvme_ctrlr_cmd.c:86-123` does `memcpy(&req->cmd, cmd, sizeof(req->cmd));` (120);
  bdev-level entry `spdk_bdev_nvme_iov_passthru_md()` -> `bdev_nvme_iov_passthru_md()`
  (`bdev_nvme.c:8980-9015`). No MDTS split there (8996-8999).
- Write Zeroes and DSM builders take no options: `spdk_nvme_ns_cmd_write_zeroes()`
  `nvme_ns_cmd.c:1536-1560`, `spdk_nvme_ns_cmd_dataset_management()` `1625-1657`;
  bdev_nvme callers `bdev_nvme.c:8757-8818`.
- The driver may split one bdev write into several NVMe writes (MDTS, SGL limits:
  `_nvme_ns_cmd_rw()` `748-804`); all children would carry the same ticket. Fine for safety.

### B4. Owner side: read the ticket, hand it to an admission layer above the slice lvol

- Read [V]: `req->cmd->nvme_cmd.cdw2 / cdw3 / cdw14` (`include/spdk/nvme_spec.h:1477-1478, 1514`)
  and the host NQN `ctrlr->hostnqn` (`lib/nvmf/ctrlr.c:659`) are at hand in
  `nvmf_ctrlr_process_io_cmd()`. The write handler does not look at those words today.
- Hand-off [I]: same options field as B1, down to a new bdev module on top of the slice
  lvol. That module owns index, floor, in-flight set, epoch and counter, and serves both
  entries: the raid0 member (direct host writes) and the exported namespace (relayed
  writes). See B0.2 for why it needs two bdevs or a loopback.
- It should not advertise a split boundary, so that it sees whole commands; the lvol
  below splits on cluster boundaries by itself
  (`module/bdev/lvol/vbdev_lvol.c:1196-1197`).
- lvol offers WRITE, UNMAP, WRITE_ZEROES, RESET, READ, SEEK (`vbdev_lvol.c:843-860`) and
  reports only success / failed / nomem (`862-875`).
- An out-of-tree bdev module is a supported pattern (`test/external_code/passthru`).

### B5. Return path: owner's counter and refusal status back to the relaying target

Owner -> wire [V]:
- A bdev module can finish an IO with any NVMe status and a 32-bit cdw0:
  `spdk_bdev_io_complete_nvme_status()` `include/spdk/bdev_module.h:1407`, `lib/bdev/bdev.c:8316-8322`.
- The target copies cdw0, sct, sc (`lib/nvmf/ctrlr_bdev.c:95-100`). cdw1: the target can
  write `rsp->cdw1` itself before `nvmf_transport_req_complete(req)` (`ctrlr.c:5549`); the
  counter is process-wide, so stamping cdw0/cdw1 there for relay hosts needs no bdev change.
- TCP carries the whole 16-byte entry: `lib/nvmf/tcp.c:2044` `capsule_resp->rccqe = tcp_req->req.rsp->nvme_cpl;`
  and the initiator keeps it: `lib/nvme/nvme_tcp.c:1794` `tcp_req->rsp = capsule_resp->rccqe;`

Relay [V]:
- bdev_nvme sees the full completion: `bdev_nvme_writev_done(void *ref, const struct spdk_nvme_cpl *cpl)`
  `module/bdev/nvme/bdev_nvme.c:8176-8189`, but passes up only cdw0/sct/sc (1080).
- raid0 drops everything: `module/bdev/raid/raid0.c:27-54`
  `raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_SUCCESS);` / `... SPDK_BDEV_IO_STATUS_FAILED);`
  and `raid_bdev_io_complete()` ends in `spdk_bdev_io_complete(bdev_io, status);`
  (`bdev_raid.c:680`). A helper that would keep the child's status exists but raid does
  not use it: `spdk_bdev_io_set_base_io_status()` `lib/bdev/bdev.c:8415-8444` (users:
  passthru, part, delay, crypto).
- So with stock raid0 the target answers `SPDK_NVME_SCT_GENERIC` /
  `SPDK_NVME_SC_INTERNAL_DEVICE_ERROR` (`bdev.c:8354-8356`), DNR 0, for a refusal AND for a
  lost link alike. Neither is a path-related status.
- bdev-layer split parent: `bdev_io_split_done()` `lib/bdev/bdev.c:3606-3621` copies the
  child's status and error on failure only; cdw0 of successful children is lost.
- NVMe driver split parent: `nvme_cb_complete_child()` `lib/nvme/nvme_internal.h:1851-1867`
  copies a child's completion only on error; the parent status was zeroed (1882). A
  successfully completed split write reports cdw0 = 0, cdw1 = 0.
- Completions made locally by the NVMe driver also have cdw0 = 0, cdw1 = 0:
  `lib/nvme/nvme_qpair.c:632-636` (`memset(&cpl, 0, sizeof(cpl));` then status),
  `lib/nvme/nvme_tcp.c:1271-1277` (abort of outstanding requests at disconnect).
  PITFALL for the spec's "rebuild the 64-bit counter from DW0" formula
  (`full = last_seen + (int32)(dw0 - (u32)last_seen)`, spec section 9): a 0 in DW0 from a
  split parent or a local completion is not a counter value. Once (u32)last_seen is above
  0x80000000 (about 2 billion writes on the owner, hours at high load) the formula turns
  that 0 into a value ABOVE last_seen, i.e. a counter the owner has not reached. A ticket
  made from it is not a valid proof; when the owner's counter later passes it, a stale
  write can be accepted. So: carry all 64 bits (cdw0 + cdw1, max-merge, where 0 is
  harmless), or apply the 32-bit formula only to completions known to come from the wire
  and never to split parents.

Cheapest correct design [I]:
- Update the per-owner `last_seen` inside bdev_nvme (it knows the controller = the owner
  and has the full completion). No bdev or raid change for the counter. It runs before the
  completion travels up the same call chain, so the target's completion hook already sees it.
- Patch raid0 to forward the child's NVMe status (about 10 lines with the existing helper);
  the bdev split parent already keeps a failed child's status.
- Map in `nvmf_bdev_ctrlr_complete_cmd()`: TICKET_REJECTED -> HOST_REJECT; link loss ->
  path-related status; clear cdw0 toward the host.

### B6. Files to modify, and patch size

Route 1: generic plumbing through stock raid0 and bdev_nvme.

| File | Public API? | Change |
|---|---|---|
| `include/spdk/nvmf_transport.h` | public (transport API) | ticket on `spdk_nvmf_request`; slot table pointer on `spdk_nvmf_qpair`; size assert |
| `lib/nvmf/ctrlr.c` | internal | command hook, completion hook, start ticket at Connect, duplicate-CID drop, CRD override, counter stamp, idempotence flag |
| `lib/nvmf/ctrlr_bdev.c` | internal | pass ticket in write (/write zeroes/unmap); read cdw2/3/14 from relay hosts; status mapping; clear cdw0 |
| `lib/nvmf/nvmf.c`, `nvmf_internal.h`, `subsystem.c`, `nvmf_rpc.c`, `module/event/subsystems/nvmf/*`, `schema/schema.yaml` | internal | slot table life cycle, host profile, relay host list, modes, statistics, RPCs |
| `lib/nvmf/tcp.c` | internal | only for the optional R2T source |
| `include/spdk/bdev.h` | public | ticket in `spdk_bdev_ext_io_opts` (assert 52); option-carrying unmap / write zeroes if wanted |
| `include/spdk/bdev_module.h` | public (module API) | ticket in `spdk_bdev_io_block_params` |
| `lib/bdev/bdev.c` (+ `spdk_bdev.map`) | internal | plumb in write, split children, write-zero emulation, unmap |
| `module/bdev/raid/bdev_raid.h`, `bdev_raid.c`, `raid0.c` | internal | carry and select ticket; forward child NVMe status |
| `module/bdev/nvme/bdev_nvme.c` | internal | ticket into the command; last_seen from completions; sync after reconnect |
| `module/bdev/nvme/bdev_nvme_rpc.c`, `schema/schema.yaml` | internal | host ID parameter |
| `include/spdk/nvme.h` | public | cdw2/3/14 in `spdk_nvme_ns_cmd_ext_io_opts` (assert 56) |
| `lib/nvme/nvme_ns_cmd.c`, `nvme_internal.h` | internal | set the words; split parent's cdw0/cdw1 |
| new | - | admission bdev module (index, floor, in-flight ordering, hold timer, modes, statistics, two faces), sync handler, RPCs, unit and fault tests |

My estimate (not measured): 1,300 to 2,100 changed lines in about 18 existing files, 4 of
them public headers, plus 2,000 to 3,000 lines of new module code, plus tests of similar
size. For scale: raid0.c is 449 lines, ctrlr.c 5,937, bdev.c 11,631, bdev_nvme.c 9,702.
Write-only forward path (no Write Zeroes, no DSM): about 12 files, 150 to 250 lines.

Route 2: do the relay hop in an own striping module instead of stock raid0. It keeps the
member descriptors, picks the ticket, and sends raw Write commands with
`spdk_bdev_nvme_iov_passthru_md()` (public; whole command copied, `nvme_ctrlr_cmd.c:120`;
completion gives cdw0/sct/sc through `spdk_bdev_io_get_nvme_status()`). Then lib/nvme,
the raid module and bdev_nvme's write path stay untouched; changes remain in lib/nvmf
(about 600 to 900 lines), the host ID parameter, and the ticket hand-off from target to
module (ext opts in bdev.h/bdev.c, about 100 lines). Cost: about 1,000 to 1,500 lines of
own striping code that must also do what the raid framework does today (member removal,
resize, unmap), and it must split to the remote MDTS itself.

Fork cost, with evidence from this tree:
- Release every four months (`CHANGELOG.md` headings: v25.05, v25.09, v26.01, v26.05, v26.09).
- v26.09 alone changed things in the patched area: "`SPDK_NVMF_MAX_SGL_ENTRIES` is no longer
  hardcoded ... at the cost of a larger `struct spdk_nvmf_request`" (131-134); "Removed
  `spdk_nvmf_request_get_dif_ctx()` and the deprecated DIF fields and structures in
  `nvmf_transport.h`" (151-152); "Added NVMe Key Value namespace support through NVMe
  passthru" (165; this is the new branch at `ctrlr.c:5286-5292`, inside the function the
  spec hooks); bdev_nvme multipath API removed (20-26).
- The three structs to extend are guarded by size asserts that upstream also edits
  (`bdev.h:312`, `nvme.h:713`, `nvmf_transport.h:132-134`); a fourth
  (`spdk_nvmf_transport_opts`, assert at `nvmf_rpc.c:1959`) joins if transport options are added.
- Library ABI majors are high (nvmf 24, bdev 20, nvme 19: `lib/*/Makefile` SO_VER), i.e.
  incompatible changes are routine.
- Good sign: every function the spec names (written against 27.01-pre) exists in 26.09
  under the same name.
- Net: expect a real rebase with conflicts at every release for Route 1; less for Route 2
  and for code kept in own modules.

### B7. One admission node in the spec, several in the plan  [I]

- Spec: "B owns a counter" (line 76), C keeps one `last_seen` (8.2), "The counter is
  B-wide ... a slot holds a single ticket" (line 154).
- Plan: each slice has its own owner; each controller node is B for its slice and C for
  the others. One host command can touch several owners: raid0 maps each strip to
  `pd_idx = start_strip % num_base_bdevs` (`raid0.c:103`) and the bdev layer cuts a host
  write at strip boundaries (`raid0.c:390-392`).
- Needed extensions:
  1. A slot holds one ticket per owner. Memory per host I/O queue in the `standard`
     profile: 65,536 slots x 12 bytes x owners (3 owners: about 2.4 MB per queue;
     `linux` profile: 4,096 slots, about 150 KB).
  2. `last_seen`, epoch, sync command and "first sync before serving hosts" per owner.
  3. The component that picks the ticket must know the member (raid0, or the own module).
  4. One host write can be accepted by one owner and refused by another: partial write,
     host gets an error and retries. Allowed by NVMe on error, but new behaviour.
  5. A relay's view of an owner it rarely talks to is old -> more refusals -> periodic
     sync becomes mandatory, not optional.
  6. Change of owner (standby promoted) = new epoch for that slice on every relay. The
     spec's reaction to an epoch change is "drop all associations with A; clear all slot
     tables" (10.2). With per-owner tickets a softer rule is possible (old-epoch entries
     fail closed and are refreshed by the refused command's completion); either way it is
     new design. The epoch must be unique across all owners a slice ever had, so it has
     to come from the control plane, not from "start time of the B process".
  7. Counter scope: per controller-node process (spec) makes the vector as long as the
     number of peer nodes over all pools; per pool keeps it at the pool's owner count.

---------------------------------------------------------------------------------------

## Things I could not settle

- Upstream churn per file (no git history here).
- Thin lvol / blobstore: when exactly a write is reported complete relative to cluster
  allocation metadata. Matters for "known result". Not read here.
- What "result unknown" means under raid1 + lvstore and whether any failed lvol write
  should simply end ownership of the slice (fail closed).
- RDMA transport: not read (the spec mentions TCP and RDMA).
- Whether the fake-namespace trick in item f has further side effects.
- Linux host behaviour claims in spec section 18 (kernel source is not in this tree).
