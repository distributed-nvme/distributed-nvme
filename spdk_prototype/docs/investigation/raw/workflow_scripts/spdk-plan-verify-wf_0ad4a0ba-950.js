export const meta = {
  name: 'spdk-plan-verify',
  description: 'Adversarial re-check of the SPDK 26.09 source claims the plan opinion will rest on (raid1, lvol, nvmf, bdev_nvme, ticket plumbing)',
  phases: [{ title: 'Verify', detail: 'seven skeptics, one per group of claims, each trying to refute from the code' }],
}

const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'

const HEADER = `You are a skeptical verifier. A reviewer is preparing an opinion on a plan to rebuild a distributed NVMe-oF storage system's data plane on SPDK. Earlier investigators read the SPDK source and made the claims listed below. The opinion will rest on them, and a wrong claim would mislead a large engineering decision. Your job is to try to REFUTE each claim by reading the code yourself.

The SPDK tree is at ${SPDK} (version 26.09.0). File paths below are relative to that root. The line numbers the investigators cited are given as starting points only: read the surrounding code and the full call chains yourself, look for other code paths, options, callers or later checks that would make the claim false or incomplete, and check the tests and docs where they bear on it.

Rules:
- Decide from code you actually read. Quote it (file, lines, at most 3 lines per quote).
- Verdicts: "confirmed" (the code establishes the claim as worded), "partly_correct" (true in part; say exactly what is wrong or missing), "refuted" (the code shows otherwise; say what is true instead), "cannot_tell" (you could not establish it either way; say why). If you are unsure, do not confirm.
- For every verdict that is not "confirmed", write the corrected statement in "correction". For "confirmed", "correction" may add an important qualification or be empty.
- Read-only: do not create, modify or delete files, do not build or run SPDK, do not touch git state, virtual machines or libvirt.
- Also report, under other_findings, anything you come across that materially changes the picture for these claims (at most 6 items, short).
- Plain, direct English. Keep each correction under about 120 words.

Context you may need: in the plan, a controller node builds a 3-member raid1 over remote NVMe-oF namespaces (bdev_nvme), loads a thin-provisioned lvstore on it, exports thin lvols; a raid0 over lvols and remote namespaces is exported to hosts by several controller nodes at once; disk nodes export thick lvols. A separate design (the "ticket spec") wants each write to carry a small ticket in the NVMe command (CDW2, CDW3, CDW14) from a relaying node to the owning node, and a counter back in the completion.
`

const SCHEMA = {
  type: 'object',
  properties: {
    group: { type: 'string' },
    verdicts: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          id: { type: 'string' },
          verdict: { type: 'string', enum: ['confirmed', 'partly_correct', 'refuted', 'cannot_tell'] },
          correction: { type: 'string' },
          evidence: {
            type: 'array',
            items: {
              type: 'object',
              properties: { file: { type: 'string' }, lines: { type: 'string' }, quote: { type: 'string' } },
              required: ['file', 'lines', 'quote'],
            },
          },
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
        },
        required: ['id', 'verdict', 'correction', 'evidence', 'confidence'],
      },
    },
    other_findings: { type: 'array', items: { type: 'string' } },
  },
  required: ['group', 'verdicts', 'other_findings'],
}

const GROUPS = [
  {
    key: 'raid1-durability',
    claims: `
R1.1 A raid1 write is completed to the caller with SUCCESS if at least one member write succeeded (FAILED only if every member failed or is missing), and raid1 keeps running and accepting writes with a single remaining member. Pointers: module/bdev/raid/raid1.c:278-312, 52-69; module/bdev/raid/bdev_raid.c:696-718; raid1.c:615-625.
R1.2 When a member's write fails, the record of that failure in the surviving members' superblocks is written only AFTER the triggering write (and every other in-flight write) has been completed to its caller. Reason given: the failure is posted to the app thread, the removal begins with spdk_bdev_quiesce() on the whole raid bdev, quiesce waits for outstanding IO, and the superblock is changed only in the quiesce callback. Consequence claimed: if the process crashes between the acknowledgement and the superblock write, all superblocks are equal and still list the stale member as CONFIGURED, so the next assembly takes it as in sync. Pointers: raid1.c:52-69; bdev_raid.c:2400-2422, 2155-2200; lib/bdev/bdev.c around 10780-10900 (quiesce / lba range lock).
R1.3 The raid module has no mechanism that makes raid1 members consistent again after an unclean stop: no dirty flag, write-intent bitmap, journal or resync; assembly from superblocks compares no data; and raid1 picks the member for each read by load, so a block whose write was in flight at the crash can read differently from one read to the next. Pointers: module/bdev/raid/bdev_raid_sb.c:83; module/bdev/raid/bdev_raid.h:16-20; raid1.c:215-240; bdev_raid.c:3700-3715. Search the raid module yourself.
R1.4 If the superblock write fails while a member is being removed from an online array, the raid bdev is left quiesced: that error path never calls spdk_bdev_unquiesce(), so all IO stays parked until the application restarts. Pointers: bdev_raid.c:2040-2200 (raid_bdev_remove_base_bdev_write_sb_cb, raid_bdev_remove_base_bdev_done and what it calls).
R1.5 During a rebuild, IO in the already-rebuilt range uses a "processed" raid channel that is a plain calloc'ed struct rather than an io_channel context; raid1's write-error path passes that pointer to raid_bdev_channel_get_base_info(), which converts it back to an spdk_io_channel by pointer arithmetic and dereferences it, so a member write error in that situation reads invalid memory (likely a crash). Pointers: bdev_raid.c:140-290 and 870-885; raid1.c:52-69; lib/thread/thread.c around 2570-2590 (spdk_io_channel_from_ctx).
R1.6 The examine path that re-adds a returning member to an online array has no guard against a rebuild already running on another member: there is only a TODO comment and asserts, and release builds compile asserts out (-DNDEBUG). The RPC path does refuse. Pointers: bdev_raid.c:3335-3350, 3920-3935, 3620-3632; mk/spdk.common.mk around 305-312.
`,
  },
  {
    key: 'raid-assembly',
    claims: `
R2.1 A raid1 with a superblock goes online only when the number of discovered members equals the number of members the newest superblock marks CONFIGURED. If one such member never appears, the array stays in "configuring" with no timeout, and stock SPDK offers no way to start it degraded: there is no force-start RPC, and bdev_raid_create over members that carry a superblock is refused. Try hard to find a stock way around it (for example bdev_raid_remove_base_bdev on an array that is still configuring, bdev_raid_delete with or without clear_sb followed by a create, bdev_raid_add_base_bdev, examine options). Pointers: module/bdev/raid/bdev_raid.c:3355-3372, 3700-3715, 3595-3605, 3400-3410, 3850-3860; module/bdev/raid/bdev_raid_rpc.c; test/bdev/bdev_raid.sh:500-620.
R2.2 A raid1 rebuild always copies the whole array from block 0 to the end; it has no awareness of unallocated regions; its progress is kept in memory only; after a restart of the process the rebuild target is not a member, nothing resumes by itself, and a new add starts from zero. Pointers: bdev_raid.c:3040-3070, 2715-2730, 1055-1070; test/bdev/bdev_raid.sh:740-760.
R2.3 The number of member slots of a raid bdev is fixed at creation; raid1 needs at least two members at creation; bdev_raid_add_base_bdev only fills an empty slot; there is no replace operation and no hot spare (the SPARE state is defined but unused); only one rebuild can run per array. Pointers: module/bdev/raid/raid1.c:615-625; bdev_raid.c:1550-1560, 3650-3660; module/bdev/raid/bdev_raid.h:445-456.
R2.4 Nothing in the raid superblock records an owner. With bdev auto-examine on (the default), any SPDK process that sees all the members assembles the array without being asked and rewrites the superblock with seq_number+1; two processes doing so are not detected. Pointers: bdev_raid.c:3855-3880, 1990-2000; lib/bdev/bdev.c:40-50 and 720-730; module/bdev/raid/bdev_raid_sb.c:425-435.
R2.5 A raid0 does not tolerate the removal of a member bdev: when a member bdev is unregistered (hot-remove), the raid0 is deconfigured and its bdev unregistered, an NVMe-oF namespace on top of it is removed, and the raid0 does not come back by itself when the member reappears (without a superblock, examine only completes arrays in "configuring"). raid0 does not drop a member on IO errors alone. Pointers: bdev_raid.c:2020-2035, 2325-2340, 3725-3735; module/bdev/raid/raid0.c:430-440; lib/nvmf/subsystem.c:2370-2380.
`,
  },
  {
    key: 'lvol-write-path',
    claims: `
L1.1 For a write to an unallocated cluster of a thin-provisioned blob/lvol, the user's data write is submitted to the device only after the allocation metadata (the extent page, and where needed the blob's metadata pages) has been written; there is no timer-driven or batched commit of allocations. So the write that triggers an allocation is never acknowledged before its mapping is on the device. Pointers: lib/blob/blobstore.c:2890-3000 (bs_allocate_and_copy_cluster and its completions), 2680-2760 (blob_insert_cluster_cpl and what runs the queued user op), 9080-9180 (blob_insert_cluster_msg and friends).
L1.2 There is a small window: the metadata thread sets the in-memory cluster mapping before the extent page write completes, and the IO path decides "allocated or not" from that in-memory mapping, so a second write to the same new cluster that arrives in that window is sent straight to the device and can complete before the mapping is persisted. Pointers: lib/blob/blobstore.c:9100-9115, 150-180, 3560-3585; lib/blob/blobstore.h:585-610.
L1.3 A thin blob/lvol with no snapshot parent neither zeroes nor copies anything when it allocates a cluster: blocks of the new cluster that the write does not cover keep whatever bytes the base device holds there. Reading zeros from never-written blocks of an allocated cluster therefore depends on the cluster having been cleared earlier (clear_method unmap or write_zeroes at lvstore creation and when clusters are released) and, for unmap, on the base device returning zeros after unmap. Creating a thick lvol clears nothing. Pointers: lib/blob/blobstore.c:2960-2995, 5780-5810, 1800-1825, 2770-2785, 2350-2370; lib/blob/zeroes.c; module/blob/bdev/blob_bdev.c:250-265; doc/blob.md around 465-480.
L1.4 The blobstore never issues a flush to its base device; the lvol bdev does not support the FLUSH IO type; and the NVMe-oF target completes a host Flush command with success when the namespace bdev does not support flush. Pointers: include/spdk/blob.h:220-230 (search all of lib/ and module/ for users of the flush callback); module/bdev/lvol/vbdev_lvol.c:840-862; lib/nvmf/ctrlr_bdev.c:700-715.
L1.5 When a metadata write fails in the allocation path, the in-memory state is not rolled back fully (the in-memory mapping stays while the cluster bit is released), an error from writing a new extent page is ignored by the next step, and there is no fail-stop or read-only mode for the blobstore after metadata write errors. Pointers: lib/blob/blobstore.c:2740-2760, 8980-9000, 9020-9032.
`,
  },
  {
    key: 'lvol-load-growth-snapshot',
    claims: `
L2.1 When an lvstore's super block is not marked clean at load, recovery reads the metadata region page by page: one metadata-page-sized read per IO, serially, for every page index up to md_len that was not already consumed as part of a blob's page chain. For an lvstore the metadata region is sized at creation as (number of clusters x num_md_pages_per_cluster_ratio / 100) pages with the ratio defaulting to 100, i.e. one 4 KiB page per cluster; so a 1 TiB lvstore has about 262,144 pages at 4 MiB clusters and about 1,048,576 at 1 MiB clusters. Also check: is the super block of a store that is in use normally in the "not clean" state on disk (when is clean=0 written, when clean=1), so that every takeover of a crashed owner's store is an unclean load? Pointers: lib/blob/blobstore.c:5060-5082, 4800-4835, 4950-4975, 2690-2705; lib/lvol/lvol.c:600-680; include/spdk_internal/lvolstore.h.
L2.2 An lvstore can grow online (bdev_lvol_grow_lvstore) only up to a limit fixed at creation by the space reserved for the used-cluster mask (reported as max_growable_size); with the default metadata ratio that headroom is small (a 1 TiB store at 4 MiB clusters can reach about 1.125 TiB); the metadata region itself never grows; a resize event from the base bdev is not acted on automatically. Work out the real headroom formula from the code and give two worked examples. Pointers: lib/blob/blobstore.c:10060-10090, 6180-6210, 9840-9855, 5900-5945 (init: mask sizing); module/bdev/lvol/vbdev_lvol_rpc.c:980-1017; module/bdev/lvol/vbdev_lvol.c:140-170.
L2.3 Snapshot creation freezes new IO on the blob but does not wait for cluster allocations already in flight; an allocation whose metadata insert reaches the metadata thread after the snapshot swapped the cluster/extent maps can hit assert(ctx->extent_page != 0) in a debug build, or in a release build write an extent page to metadata page 0 (the super blob's page), damaging the lvstore. This is a severe claim made from code reading only: trace blob_insert_cluster_msg, the extent-table handling and the snapshot's swap of clusters very carefully and say whether the bad interleaving is really reachable (which threads, which order), or whether something prevents it. Pointers: lib/blob/blobstore.c:480-550, 6640-6660, 6830-6960, 9080-9180, 3190-3200.
L2.4 For an external-snapshot (esnap) clone, bdev_lvol_inflate and bdev_lvol_decouple_parent both copy every cluster from the external bdev, including clusters that are holes or zeros in the source, so the lvol ends fully allocated; the copy runs one cluster at a time, the RPC replies only at the end, and there is no throttle, cancel or progress report; after a restart a new call skips clusters that are already allocated. Pointers: lib/blob/blobstore.c:7130-7185, 7260-7285; module/bdev/lvol/vbdev_lvol_rpc.c:505-605.
L2.5 The blobstore super block holds no owner, lease or generation that would stop a second SPDK process on another machine from loading the same lvstore; with bdev auto-examine on (the default) the lvol module loads any lvstore it finds on a newly registered bdev, and an unclean super block triggers recovery writes. Pointers: lib/blob/blobstore.h:405-445; module/blob/bdev/blob_bdev.c:330-360; module/bdev/lvol/vbdev_lvol.c:1680-1700, 1740-1800; lib/bdev/bdev.c:40-50.
`,
  },
  {
    key: 'nvmf-fence-and-errors',
    claims: `
N1.1 The nvmf_subsystem_remove_host RPC removes the host NQN from the allow list (new connects refused), starts disconnecting that host's existing queue pairs, and replies only when no controller of that host NQN remains in the subsystem or a timeout passes. A queue pair is destroyed only after its outstanding requests have completed (the target does not cancel IO already given to the bdev layer). So a successful reply means no write of that host is in flight on that subsystem and none can arrive later. Check the RPC handler, what it waits for, the default timeout, what the reply is on timeout, and whether IO already in the bdev layer can still complete after a success reply. Pointers: lib/nvmf/nvmf_rpc.c:1640-1715; lib/nvmf/subsystem.c:1380-1460; lib/nvmf/nvmf.c:1540-1570, 1690-1745; lib/nvmf/ctrlr.c:5355-5370.
N1.2 The target option dup_host_policy = restrict_per_listener makes the target refuse a new controller whose Host ID equals that of a controller that still exists in the same subsystem on the same listener; it is set through the startup-only RPC nvmf_set_config. Pointers: lib/nvmf/subsystem.c:2995-3040; module/event/subsystems/nvmf/nvmf_rpc.c:100-210; lib/nvmf/nvmf.c:515-570.
N1.3 nvmf_ns_remove_host, for a namespace added with no_auto_visible, pauses the subsystem for that namespace ID, waits until IO outstanding on that namespace has drained, then hides the namespace from that host's controllers, so that after the RPC returns no IO of that host is in flight on that namespace and later commands fail. Pointers: lib/nvmf/nvmf_rpc.c:1445-1580; lib/nvmf/subsystem.c:1100-1140, 2355-2365; lib/nvmf/nvmf.c:2080-2110.
N1.4 When a bdev IO under a namespace fails with the plain bdev status FAILED, the host receives NVMe generic status Internal Device Error without the Do Not Retry bit (not a path-related status); and raid0 completes a parent IO with plain FAILED whenever a member IO fails, discarding the member's NVMe status. Pointers: lib/bdev/bdev.c:8300-8360; lib/nvmf/ctrlr_bdev.c:70-105; module/bdev/raid/raid0.c:25-55.
N1.5 Both the NVMe-oF target (for a namespace's bdev) and the raid module (for each member bdev) open the bdev for write and take an exclusive write claim, and a second write open or claim of a claimed bdev fails; so within one SPDK process one bdev cannot be at once a raid member and an NVMe-oF namespace, nor a namespace in two subsystems. Check exactly which claim type each takes and whether any shared-claim option exists for either. Pointers: lib/nvmf/subsystem.c:2580-2632; module/bdev/raid/bdev_raid.c:3465-3500; lib/bdev/bdev.c:8940-8955, 9480-9515.
N1.6 The NVMe/TCP initiator has no interrupt-mode support, and bdev_nvme refuses to attach such a controller when the application runs in interrupt mode; so a node that needs bdev_nvme over TCP (every controller node in the plan) cannot run its reactors in interrupt mode and must busy-poll. The NVMe-oF TCP target itself supports interrupt mode. Pointers: lib/nvme/nvme_transport.c:165-190; lib/nvme/nvme_tcp.c (search for interrupt, get_fd); module/bdev/nvme/bdev_nvme.c:6070-6090; doc/nvme_interrupt_mode.md; doc/nvmf_interrupt_mode.md; doc/interrupt_mode.md.
`,
  },
  {
    key: 'bdev-nvme',
    claims: `
B1.1 With bdev_nvme's default options (timeout_us 0, action_on_timeout none, transport_ack_timeout 0, ctrlr_loss_timeout_sec 0, reconnect_delay_sec 0, fast_io_fail_timeout_sec 0) nothing in SPDK detects a target that goes silent: an IO timeout callback is registered only when timeout_us > 0, and an unanswered Keep Alive by itself triggers no action on the initiator side unless timeouts are enabled. Only the operating system's TCP stack eventually ends the connection. Pointers: module/bdev/nvme/bdev_nvme.c:265-300, 6140-6160; lib/nvme/nvme_ctrlr.c:5020-5040; lib/nvme/nvme.c:400-440; lib/nvme/nvme_tcp.c:2560-2580; doc/nvme_multipath.md:40-60.
B1.2 With the default bdev_retry_count (3), IO that failed with a path-type error (including the local ABORTED_SQ_DELETION produced when a connection is cut) is re-queued and re-sent without counting against the retry limit while a path may come back; so a write can be sent a second time after a reconnect while the first copy may still be executing at the target. With bdev_retry_count = 0 every failed IO is completed upward at once and each bdev IO goes on the wire at most once. Pointers: module/bdev/nvme/bdev_nvme.c:1650-1770, 1380-1395, 2480-2490.
B1.3 A second path to the same subsystem (another network address, same subsystem NQN, same namespace identity, a controller ID not used by another path) can be attached at run time under the same controller name in multipath mode; the existing bdev object is kept and gets an additional IO path, so a consumer such as a raid bdev is not disturbed; the old path can then be detached by address. Pointers: module/bdev/nvme/bdev_nvme.c:5160-5270, 5925-5945, 4915-4925; module/bdev/nvme/bdev_nvme_rpc.c:300-420; doc/nvme_multipath.md.
B1.4 The options keep_alive_timeout_ms, transport_ack_timeout, timeout_us, action_on_timeout, bdev_retry_count and enable_flush are process-wide (set by bdev_nvme_set_options) and cannot be changed while any NVMe controller is attached; only ctrlr_loss_timeout_sec, reconnect_delay_sec, fast_io_fail_timeout_sec, hostnqn and the multipath settings are per controller. Pointers: module/bdev/nvme/bdev_nvme.c:6440-6480, 7000-7015; module/bdev/nvme/bdev_nvme_rpc.c:60-110, 300-420.
B1.5 The NVMe-oF Host ID that the SPDK initiator presents is a UUID generated once per process start, and the bdev_nvme_attach_controller RPC has a parameter for the host NQN but none for the Host ID. Pointers: lib/nvme/nvme.c:565-580; lib/nvme/nvme_ctrlr.c:180-190; lib/nvme/nvme_fabric.c:550-560; module/bdev/nvme/bdev_nvme_rpc.c:300-420; schema/schema.yaml (bdev_nvme_attach_controller).
B1.6 When a write times out (timeout_us with action reset or abort) and is completed locally, the target may still execute it later: the initiator cannot cancel a write that was already sent to an SPDK target whose namespace bdev is an lvol (the lvol bdev does not support ABORT), and bdev_nvme does not wait for the old association to end at the target before it reports the failure or reconnects. Pointers: module/bdev/nvme/bdev_nvme.c:4940-5020; lib/nvmf/ctrlr.c:4060-4175; lib/bdev/bdev.c:7820-7840; module/bdev/lvol/vbdev_lvol.c:840-862.
`,
  },
  {
    key: 'ticket-plumbing',
    claims: `
T1.1 An NVMe-oF subsystem created with the "passthrough" option accepts only namespace bdevs that report an NVMe namespace ID, which only bdev_nvme bdevs do; a raid bdev supports neither NVMe IO passthrough nor NVMe admin passthrough IO types. So a node whose host-facing namespace is a raid0 bdev cannot forward raw NVMe commands with the passthrough subsystem option. Pointers: lib/nvmf/subsystem.c:2630-2640; module/bdev/nvme/bdev_nvme.c:4730-4740; module/bdev/raid/bdev_raid.c:1050-1072; lib/nvmf/ctrlr.c:5275-5285.
T1.2 There is no existing carrier for per-write side data from the NVMe-oF target to the NVMe command sent by bdev_nvme through a raid0: (a) struct spdk_bdev_ext_io_opts has only memory domain, metadata, accel sequence, a DIF mask and nvme_cdw12/nvme_cdw13; (b) the target fills cdw12/cdw13 from the host command but not CDW2/CDW3/CDW14; (c) raid0 builds the child IO's options from the memory domain, its context and metadata only, so even cdw12/cdw13 are dropped there; (d) the NVMe driver's normal write path never sets CDW2 or CDW3 and sets CDW14 only for protection information. Pointers: include/spdk/bdev.h:280-312; lib/nvmf/ctrlr_bdev.c:480-525; module/bdev/raid/raid0.c:70-130; lib/bdev/bdev.c:3265-3290; lib/nvme/nvme_ns_cmd.c:200-245; include/spdk/nvme.h:685-715; module/bdev/nvme/bdev_nvme.c:8600-8635.
T1.3 In the completion direction, spdk_bdev_io_get_nvme_status() exposes only cdw0, the status code type and the status code (no cdw1); raid0 keeps only success or failure of member IOs and does not pass a member's cdw0 or NVMe status to the parent. Pointers: lib/bdev/bdev.c:8320-8362; include/spdk/bdev_module.h:1050-1062; module/bdev/raid/raid0.c:25-55; module/bdev/nvme/bdev_nvme.c:1070-1085.
T1.4 A reset submitted to an lvol bdev does not reach the bdevs below it: the lvol module's reset handler just completes the request as failed, and the bdev layer may complete a reset without calling the module when outstanding IO drains in time. So "reset the association to the storage below" cannot be done by spdk_bdev_reset() on a slice lvol. Pointers: module/bdev/lvol/vbdev_lvol.c:950-970 and the submit_request switch near 1000-1100; lib/bdev/bdev.c:7100-7145.
T1.5 When a host's queue pair disconnects, the target does not cancel requests already submitted to the bdev layer; it waits for them, and they are applied. The target has no check for a command identifier that is still outstanding on a queue being used again. Pointers: lib/nvmf/nvmf.c:1690-1745; lib/nvmf/ctrlr.c:5355-5370, 5749-5781, 4075-4090; search lib/nvmf for COMMAND_ID_CONFLICT.
T1.6 The functions and options the ticket spec names for its implementation exist in this tree with the described roles: spdk_nvmf_request_exec() (request joins qpair->outstanding), _nvmf_request_complete() (sets rsp->cid before the transport sends; sets CRD=1 for errors without DNR when ACRE is enabled), nvmf_ctrlr_process_io_cmd() (ANA check, then reservation check, then dispatch), spdk_nvmf_set_custom_admin_cmd_hdlr(), the nvmf_set_crdt RPC (startup-only), the transport option disable_command_passthru, and bdev_nvme's bdev_retry_count (default 3) and enable_flush (default false). Pointers: lib/nvmf/ctrlr.c:5195-5300, 5449-5550, 5749-5790; module/event/subsystems/nvmf/nvmf_rpc.c:180-210; lib/nvmf/transport.c:850-865; module/bdev/nvme/bdev_nvme.c:280-300.
`,
  },
]

phase('Verify')
const results = await parallel(GROUPS.map(g => () =>
  agent(`${HEADER}
YOUR GROUP: "${g.key}". Claims to test:
${g.claims}
Return one verdict per claim id. Set "group" to "${g.key}".`, { label: 'verify:' + g.key, phase: 'Verify', schema: SCHEMA })))

const out = {}
GROUPS.forEach((g, i) => { out[g.key] = results[i] })
const missing = GROUPS.filter((g, i) => !results[i]).map(g => g.key)
if (missing.length) log('No result from: ' + missing.join(', '))
return out
