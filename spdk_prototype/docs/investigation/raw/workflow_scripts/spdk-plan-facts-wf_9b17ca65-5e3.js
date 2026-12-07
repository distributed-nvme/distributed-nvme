export const meta = {
  name: 'spdk-plan-facts',
  description: 'Check in SPDK 26.09 source the facts the SPDK-dataplane plan rests on (raid1, raid0, lvol, nvmf, bdev_nvme, ticket-spec code map)',
  phases: [{ title: 'Investigate', detail: 'eight independent source readers, one per area' }],
}

const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'
const SPEC = '/home/yupeng/tasks/dnv/distributed-nvme/ticket-admission-spec.md'
const DNV = '/home/yupeng/tasks/distributed-nvme'
const NOTES = '/tmp/claude-1000/s/625228619672/scratchpad/review'

const PLAN = `
THE PLAN UNDER REVIEW (the author's words, verbatim):
"Use spdk to replace the linux kernel as the dataplane.
Refer this spdk code: ${SPDK} .
To use multiple active cntlrs, all active cntlrs report optimized path to a host, so a host could send IOs in round-robin to different CNs. On each cntlr, we create the same raid0 device and export to the same host. E.g. we have cntlr0, cntlr1, cntlr2 on CN0, CN1, CN2. the sp has 3 slices, slice0 on CN0, slice1 on CN1, slice2 on CN2. CN0 exports slice0 to CN1 and CN2, CN1 exports slice1 to CN0 and CN2, CN2 exports slice2 to CN0 and CN1. So the cntlr0, cntlr1, cntlr2 could build the same raid0 device.
Use this plan to fix the stale write issue in the multiple active cntlrs: ${SPEC} .
We could provide 1 or more standby cntlrs, if any active cntlrs fails, promote a standby cntlr to active.
Use spdk logical volume store and the thin provisoned lvol to replace dm-thinpool.
Use spdk logical volume store and the thick provisioned lvol to implement the side on DN.
Use spdk raid1 to replace dm-clone. We may modify the raid1 source code to do that.
Use the spdk raid1 for the redundancy plan, don't consider the spdk raid5f for keeping it simple. Focus on the 3 devices raid1, the purpose is to provide similar reliability and durability as ceph and openebs 3 replica.
The major benefit is that we can modify the spdk source code easily and deliever the dataplane app as a part of our project. We don't need to rely on linux kernel, which we can't contorl its source code."
`

const BACKGROUND = `
BACKGROUND: dnv (distributed-nvme) today.
dnv is a distributed NVMe-oF block storage system written in Go, with a data plane built from stock Linux kernel pieces. Hosts talk NVMe/TCP to controller nodes (CN); controller nodes talk NVMe/TCP to disk nodes (DN), where all data lives. A storage pool (sp) has "cntlrs" on CNs: today exactly one is the primary (ANA optimized, serves IO) and the others are standbys (ANA inaccessible). On the primary, each "slice" of the pool is one dm thin-pool whose metadata device and data device are "groups"; a group is one "leg" or an md RAID1 array over legs; a leg is stored as a "side" on one DN (extents of the DN's raw disk, exported by the kernel NVMe target to each cntlr). A volume ("thin device") is one dm-thin volume in every slice, joined by one dm-striped device and exported with the kernel NVMe target. Leg migration between DNs, and cross-pool clone/transfer, use dm-clone. On failover the old primary is demoted and fenced at the DNs, and the new primary assembles the md arrays and thin pools. A Go control plane (gateway, worker, discovery service, per-node agents, etcd) converges the devices. dnv's docs are under ${DNV}/doc (human/introduction.md, human/scope.md, llm/architecture.md, llm/cnagent.md, llm/dnagent.md).

THE REVIEWER'S READING OF THE PLAN (an interpretation; the author did not spell all of it out):
- Every node runs one SPDK application (the data plane), driven over JSON-RPC by dnv's Go agent.
- DN: one lvstore on the raw disk; each side is a thick-provisioned lvol exported over NVMe/TCP to the pool's CNs.
- The CN that owns a slice attaches the slice's legs with bdev_nvme, builds a 3-member raid1 over them, loads an lvstore on that raid1, and keeps one thin lvol per volume in it (a "slice lvol"). It exports each slice lvol over NVMe/TCP to the other active CNs.
- Every active CN builds, per volume, a raid0 over the volume's slice lvols (its own local lvol plus the other CNs' exported lvols attached with bdev_nvme), and exports that raid0 to hosts as one namespace, with the same subsystem NQN and namespace identity on every CN, ANA optimized everywhere. Hosts use Linux native NVMe multipath with round robin.
- So a host write reaches a slice's owner either directly or relayed through another CN. This is the two-path chain the ticket spec addresses (A = host, C = relaying CN, B = owning CN, D = the storage below B).
- Standby cntlrs take over the slice(s) and the front-end role of a failed active CN.
`

const RULES = `
RULES FOR YOUR WORK
1. Ground everything in source you actually read in the SPDK tree at ${SPDK} (version 26.09.0). Do not answer from memory when the code can answer. For each finding cite the file path relative to the SPDK root, the line numbers as they are in this tree, and a short verbatim quote (at most 3 lines). Use grep -n and the Read tool; large files (blobstore.c, bdev_raid.c, ctrlr.c, bdev_nvme.c) must be read in targeted parts.
2. Mark each finding's basis honestly: verified_in_source (you read the code that decides it), inferred_from_source (follows from code you read, with a reasoning step), from_memory_unverified (you could not check it here), not_found (you searched and it is not in the tree; say what you searched for).
3. If the code contradicts what you expected, or contradicts the plan or the reviewer's reading, say so plainly. Do not soften.
4. Read-only work. Do not modify, create or delete any file, with one exception: you may write your full working notes to ${NOTES}/<your-area-key>.md (create the directory if needed). Do not build or run SPDK. Do not run git commands that change state. Never start, stop or touch virtual machines or libvirt.
5. Output discipline: your structured result is read by a reviewer who will write an opinion on the plan. Keep each answer under about 130 words, the summary under about 220 words, and give at most about 24 findings. Put longer material in your notes file. Plain, direct English.
6. For each finding say what it means for the plan (impact_on_plan): does it support the plan, block it, or add work, and how much.
`

const SCHEMA = {
  type: 'object',
  properties: {
    area: { type: 'string' },
    summary: { type: 'string' },
    findings: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          id: { type: 'string' },
          question: { type: 'string' },
          answer: { type: 'string' },
          basis: { type: 'string', enum: ['verified_in_source', 'inferred_from_source', 'from_memory_unverified', 'not_found'] },
          evidence: {
            type: 'array',
            items: {
              type: 'object',
              properties: { file: { type: 'string' }, lines: { type: 'string' }, quote: { type: 'string' } },
              required: ['file', 'lines', 'quote'],
            },
          },
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
          impact_on_plan: { type: 'string' },
        },
        required: ['id', 'question', 'answer', 'basis', 'evidence', 'confidence', 'impact_on_plan'],
      },
    },
    work_the_plan_needs: { type: 'array', items: { type: 'string' } },
    risks: { type: 'array', items: { type: 'string' } },
    open_questions: { type: 'array', items: { type: 'string' } },
    notes_file: { type: 'string' },
  },
  required: ['area', 'summary', 'findings', 'work_the_plan_needs', 'risks', 'open_questions'],
}

const AREAS = [
  {
    key: 'raid1-io',
    task: `
YOUR AREA: the raid1 IO path and failure handling (module/bdev/raid/raid1.c, bdev_raid.c, bdev_raid.h, bdev_raid_sb.c; also doc/bdev.md raid section, test/unit/lib/bdev/raid/raid1.c, test/bdev/ raid tests, CHANGELOG.md).
The plan puts a thin lvstore on a 3-member raid1 whose members are remote NVMe-oF namespaces (bdev_nvme), and wants "similar reliability and durability as ceph and openebs 3 replica".

Answer these questions:
Q1. Write path: how is a write sent to the members, when does it complete to the caller, and with what status when some members fail but not all, and when all fail?
Q2. When a member's write fails: is that member failed and removed from the array? Trace the code from the failed completion to the removal (quiesce, channel update, superblock write). The key point: is the user's write acknowledged as success BEFORE or AFTER the superblock on the surviving members durably records that the member is failed? If the application crashes between the acknowledgement and that superblock update, would the stale member look in sync at the next assembly? Quote the code that decides the order.
Q3. Read path: how is the member chosen? What happens on a read error (retry on another member, rewrite of the bad block)? Is there any checksum, verify, scrub or "check" facility that compares members?
Q4. If a member's IO never completes (a hung disk node), does the raid module have any timeout of its own, or does it wait for the base bdev to fail the IO?
Q5. Flush, unmap and write zeroes on raid1: how each is handled; does raid1 report unmap support, and under what condition?
Q6. Minimum members: min_base_bdevs_operational for raid1; what happens with 3 members after losing 1, then 2, then all; when does the raid bdev go offline or get unregistered, and what do bdevs stacked on top see?
Q7. Is there any policy option such as a minimum number of in-sync members for writes (like Ceph min_size), write-mostly, or preferred read member?
Q8. Overlapping concurrent writes: two overlapping writes submitted at the same time could reach members in different orders and leave the members different. Does raid1 serialize or lock ranges for normal writes, or leave this to upper layers?
Q9. Any handling of in-flight writes at the moment a member is removed (are they tracked, so that a later resync could cover them)?
Q10. Maturity signals: any "experimental" wording in docs, TODO/FIXME/XXX comments in the raid sources, history of raid1 features in CHANGELOG.md (which release added raid1, superblock, rebuild), and what the functional tests cover.
`,
  },
  {
    key: 'raid-assembly-rebuild',
    task: `
YOUR AREA: raid superblock, assembly, crash behaviour, rebuild and member management (module/bdev/raid/bdev_raid.c, bdev_raid_sb.c, bdev_raid.h, bdev_raid_rpc.c, raid1.c; doc/bdev.md; doc/jsonrpc.md.jinja2 or python/spdk/rpc for the RPC parameters; tests under test/bdev and test/unit/lib/bdev/raid).

Answer these questions:
Q1. Superblock: where it is stored, what it records per member (states), what seq_number means, exactly when it is rewritten, and how data_offset is set.
Q2. Assembly at examine time: the exact conditions under which a raid bdev goes online. What happens when members carry different seq_numbers (a stale member)? What if only some members appear: is there a degraded start, automatic or by RPC? What happens to a member that reappears later with an older superblock: re-added automatically, rebuilt?
Q3. Without a superblock (superblock=false): what is persisted, how are members identified, and what is lost.
Q4. Unclean shutdown: is there ANY mechanism (dirty flag, write-intent bitmap, journal, resync) that makes raid1 members consistent again after a crash with writes in flight? Search the raid module for bitmap, resync, dirty, journal, intent. Say plainly what happens at the next assembly and what a reader could then see (can two reads of the same block return different data?).
Q5. Rebuild (the "process" code): what triggers it; the algorithm (window size, how the window is protected from concurrent host IO, which members receive host writes below and above the rebuild offset); is it always a copy of the whole device; does it skip unallocated regions (seek data/hole, unmap awareness); is progress persisted so a restart resumes rather than starts over; what throttling exists (bdev_raid_set_options); what happens on a source read error or a target write error during the rebuild.
Q6. Partial or delta rebuild after a short loss of a member (only the regions written meanwhile): does anything like this exist in this tree? Search for delta, bitmap, faulty.
Q7. Member management: semantics of bdev_raid_add_base_bdev and bdev_raid_remove_base_bdev. Can a raid1 be created with one member and later grown to two or three? Can a full 3-member raid1 get a 4th member so that a member is replaced before the old one is removed? Is there a replace operation or hot spare support?
Q8. Resize: what happens when the base bdevs grow; can raid1 grow online.
Q9. The plan says: "Use spdk raid1 to replace dm-clone. We may modify the raid1 source code to do that." dm-clone semantics are: a destination device is filled ("hydrated") from a read-only source while it serves IO; reads of regions not yet copied are served from the source; writes go only to the destination (after the region is copied or fully overwritten) and the source is never written; a persistent bitmap of hydrated regions survives restarts; discards, or a bitmap handed in from outside, let it skip regions. dnv uses it (a) on a disk node to move a leg to a new disk node while the leg is in use, and (b) on a controller node to copy a volume of another pool (a read-only origin) into a new thin volume. Compare this with raid1 plus rebuild as implemented here, and list precisely what would have to be changed or added in the raid module for case (a) and for case (b). Say which of the two fits raid1's model and which does not.
Q10. Identity: what ties members to an array (uuid in the superblock), how the raid bdev's own UUID and name are set, and whether two SPDK processes on different machines could assemble the same array at the same time from the same remote members (is there any ownership or lock record?).
`,
  },
  {
    key: 'raid0-shared',
    task: `
YOUR AREA: raid0 as the shared front device on several controller nodes, and how per-IO side data travels through the bdev stack (module/bdev/raid/raid0.c, concat.c, bdev_raid.c; lib/bdev/bdev.c for IO splitting and ext IO options; include/spdk/bdev.h, include/spdk/bdev_module.h; lib/nvmf/ctrlr_bdev.c for how the target submits IO and reports namespace identity; module/bdev/nvme/bdev_nvme.c for how ext options reach the NVMe command; module/bdev/passthru as a model of a filter vbdev).
In the plan, three controller nodes each build "the same raid0" over the same three slice devices (one local lvol plus two remote namespaces attached with bdev_nvme on each node) and each exports it to hosts as the same namespace.

Answer these questions:
Q1. raid0 state: with superblock=false, is the mapping purely a function of the ordered member list and the strip size? Is anything written to the members? With superblock=true, what would happen if three SPDK processes each assembled the same raid0 from the same members (superblock writes, seq_number updates, data_offset)? Which setting fits the plan?
Q2. Member constraints: block size, sizes (how the raid0 size is computed), metadata/DIF settings.
Q3. IO mapping: how a request is mapped to members. Are requests that cross a strip boundary split by the bdev layer (optimal_io_boundary with split_on_optimal_io_boundary) so that each child IO goes to exactly one member, or does raid0 itself split? Show the code. What limits the IO size.
Q4. Flush, unmap, write zeroes on raid0: fan-out and completion rule; what happens when one member fails the request.
Q5. Failure handling: what raid0 does when a member returns IO errors (a remote node is down); what happens when a member bdev is hot-removed (bdev_nvme deletes its bdev after controller loss): does the raid0 go offline, is the raid0 bdev unregistered so that the NVMe-oF namespace on top disappears? What brings it back (automatic when the member reappears, or delete and recreate)? This matters when a slice moves to a standby node.
Q6. Namespace identity when a raid bdev is exported by the NVMe-oF target: where NGUID, EUI64 and UUID come from (the bdev's UUID, or explicit parameters of nvmf_subsystem_add_ns), and whether three independent targets can export the identical identity.
Q7. Per-IO side data. The ticket design needs every write to carry a small ticket (a 32-bit epoch and a 64-bit counter; with several slice owners, one such ticket per owner) from the NVMe-oF target request, through the raid0 bdev, into the child IO, and into the NVMe write command that bdev_nvme sends to the owning node (the spec suggests CDW2, CDW3 and CDW14). What exists today: the fields of struct spdk_bdev_ext_io_opts; how the NVMe-oF target fills them; whether raid0 forwards ext options to child IOs and which fields; whether bdev-layer splitting keeps them; how bdev_nvme turns them into NVMe command fields. List what must be added, file by file, to carry a ticket end to end. In the other direction: how could a completion carry a 64-bit counter back from bdev_nvme through raid0 (which merges child completions) to the NVMe-oF target (what does spdk_bdev_io_get_nvme_status return, what does raid keep from child completions)?
Q8. A filter vbdev: could the per-slice admission logic of the ticket design be a separate vbdev module placed on top of each slice lvol, used both by the local raid0 and by the NVMe-oF export to the other nodes? What does module/bdev/passthru show about the shape and cost of such a module (channels, claims, IO forwarding, extra bdev_io per request)?
Q9. Growth: do raid0 or concat support adding members online? Could concat be used to grow a slice by appending raid1 groups?
Q10. Threading: on which threads child IOs run; any cross-thread hops; how raid0 scales with cores.
`,
  },
  {
    key: 'lvol-core',
    task: `
YOUR AREA: blobstore and lvol thin provisioning as a replacement for dm-thin (lib/blob/blobstore.c, blobstore.h, request.c, zeroes.c, blob_bs_dev.c; module/blob/bdev; lib/lvol/lvol.c; module/bdev/lvol/vbdev_lvol.c; doc/blob.md, doc/lvol.md).
Background for Q1: dnv's documented weakness with dm-thin is that a write to a block the volume never wrote before is recorded in the thin pool's metadata only at the pool's next commit (a flush, or about once a second), so a host's acknowledged write or fsync can be lost when the primary dies before the commit.

Answer these questions:
Q1. Thin allocation path for a write to an unallocated cluster: trace it in the code. Which thread allocates? Which metadata is written (extent pages, blob metadata pages, masks)? Is the user's write completed ONLY AFTER the allocation metadata is written to the device, or is there any deferred/batched commit window? Does the blobstore ever send a flush to the base device, or rely on write completion alone? What does a FLUSH on an lvol bdev do (is the IO type supported, is it a no-op)? State what this means if the base device has a volatile write cache.
Q2. Zeroing and isolation: when a thin lvol allocates a new cluster and the write covers only part of it, what do the other blocks of that cluster read as afterwards? Does the blobstore zero the cluster at allocation, rely on the cluster having been cleared earlier (clear_method at lvstore creation and at lvol deletion: unmap, write_zeroes, none; what are the defaults), or copy from a zeroes backing device? What if the base bdev's unmap does not guarantee zeros (for example a raid1 over remote NVMe-oF namespaces backed by thick lvols on other nodes)? dnv promises that a tenant never reads another pool's old bytes, so be precise.
Q3. Unmap on a thin lvol: granularity (whole clusters only?), whether clusters go back to the lvstore, whether metadata is persisted before completion, what partial ranges read as afterwards, whether the unmap is passed down to the base bdev.
Q4. Crash consistency: the recovery procedure when the lvstore was not shut down cleanly (what is scanned, what the cost depends on); whether a torn metadata page write is detected (crc); the ordering between extent page and blob metadata updates; whether a crash can lose an allocation whose write was acknowledged.
Q5. Metadata sizing and limits: how the metadata region is sized at creation (num_md_pages, num_md_pages_per_cluster_ratio), the default and minimum cluster size for an lvstore, limits on clusters and blobs, RAM per open blob, maximum lvstore size.
Q6. Growth: bdev_lvol_grow_lvstore and the spdk_bs_grow functions: preconditions, online or offline, and whether the metadata region or the used-cluster mask reserved at creation limits how far an lvstore can grow.
Q7. Single writer: is there any on-disk lock, lease or owner record that stops two SPDK processes on two machines from loading the same lvstore at the same time? What does the load do when the super block is not marked clean? What follows for fencing.
Q8. Threading and performance: the metadata thread; which operations hop to it; on which thread steady-state reads and writes to allocated clusters run and whether they take locks; the cost of a first write (serialization, extra device IOs); use_extent_table.
Q9. Base device trouble: what happens to an lvstore and its lvols when the base bdev fails IOs, or is hot-removed; what happens when a metadata write fails.
Q10. Layout: is there an option for a separate metadata device (dm-thin has one; dnv places thin-pool metadata on a "meta group" and data on "data groups" and grows a slice by adding data groups)? What is the SPDK equivalent of adding a data group?
`,
  },
  {
    key: 'lvol-features',
    task: `
YOUR AREA: lvol features that must replace dnv's use of dm-thin snapshots and dm-clone, and thick lvols as disk-node "sides" (lib/lvol/lvol.c; module/bdev/lvol/vbdev_lvol.c, vbdev_lvol_rpc.c; lib/blob/blobstore.c for snapshot, clone, inflate, external snapshot (esnap), shallow copy, set_parent; doc/lvol.md, doc/blob.md; tests under test/lvol).

Answer these questions:
Q1. Snapshots and clones: semantics; the cost of taking a snapshot (how long IO on the lvol is frozen, what metadata work is done); how reads and writes behave on a long chain (does a read walk the chain); deleting a snapshot that has clones; limits.
Q2. Is snapshot creation atomic with respect to in-flight IO on that lvol (IO freeze)? The plan stripes one volume over N lvstores on N different nodes: confirm there is no cross-lvstore atomic snapshot, and say what the control plane would have to do to get a consistent snapshot of the striped volume.
Q3. External snapshots (esnap clones, bdev_lvol_clone_bdev): semantics; requirements on the external bdev (read-only? identified by UUID or name? size constraints); what happens when the external bdev is missing at load time and when it appears later; the read path for unallocated clusters; the write path (copy on write from the external bdev); what is persisted.
Q4. bdev_lvol_inflate and bdev_lvol_decouple_parent: what each does for snapshot-backed clones and for esnap clones; whether IO is allowed during the operation; whether it can be resumed after a restart (are already allocated clusters skipped); whether it can be cancelled or throttled; whether it copies clusters that are holes in the parent.
Q5. Shallow copy (bdev_lvol_start_shallow_copy, bdev_lvol_check_shallow_copy): what it does and its constraints.
Q6. bdev_lvol_set_parent and bdev_lvol_set_parent_bdev: semantics.
Q7. Could "esnap clone plus inflate" replace dm-clone? dm-clone: a destination is hydrated from a read-only source while serving IO; reads of regions not yet copied come from the source; writes go to the destination only; a persistent bitmap survives restarts; discards or a handed-in bitmap skip regions; background copy can be throttled. Compare precisely and list the gaps.
Q8. Thick lvols as disk-node sides: the cost of creating a large thick lvol (cluster allocation plus clear_method; defaults at lvstore and lvol level); whether clusters are contiguous and whether it matters; online grow and shrink; delete cost; practical limits on the number of lvols per lvstore (load time, memory); names, UUIDs and aliases; the read-only flag.
Q9. Space: how free space and per-lvol allocated clusters are reported; whether there is any event when an lvstore runs low (dnv has an auto-grow reaction); what a write gets when the lvstore is full, and what NVMe status a host would then see through the NVMe-oF target.
Q10. Allocation map: is there an API or RPC that returns which clusters of an lvol are allocated, or seek data/hole support in the lvol bdev, so that a rebuild or migration can skip unwritten regions?
Q11. Nesting: an lvstore on top of a raid1 bdev, and an lvstore whose members are NVMe-oF namespaces that are themselves lvols on another node: any restrictions (examine, claims, block sizes, unmap or write zeroes support needed from the base)?
Q12. Maturity: what the tests cover; known limitations stated in the docs; TODO/FIXME comments in the lvol and blobstore code.
`,
  },
  {
    key: 'nvmf-target',
    task: `
YOUR AREA: the NVMe-oF target as host front end and as the fence point (lib/nvmf/ctrlr.c, subsystem.c, nvmf.c, nvmf_rpc.c, ctrlr_bdev.c, tcp.c, transport.c, auth.c, nvmf_internal.h; include/spdk/nvmf.h; doc/nvmf.md, doc/nvmf_multipath_howto.md, doc/nvmf_interrupt_mode.md; doc/jsonrpc.md.jinja2 or python/spdk for RPC parameters).

Answer these questions:
Q1. One subsystem served by several independent SPDK processes on different nodes: what must match for a Linux host to treat them as paths of one multipath device (subsystem NQN, serial, namespace ID, NGUID/EUI64/UUID), how each is set by RPC, how controller ID ranges are kept apart (min_cntlid, max_cntlid), and what ana_reporting does.
Q2. ANA: the states supported; setting state per listener and per ANA group (nvmf_subsystem_listener_set_ana_state); anagrpid per namespace; how hosts are notified of changes; whether the "change" (transition) state is supported; anything against all targets reporting optimized.
Q3. Access control as a fence: nvmf_subsystem_add_host, nvmf_subsystem_remove_host, nvmf_subsystem_allow_any_host, nvmf_ns_add_host, nvmf_ns_remove_host. When a host is removed from a subsystem, are its existing controllers and connections disconnected at once? Trace the code. Is IO from that host that is already in flight cancelled, or allowed to finish against the bdev? What exactly is guaranteed when the RPC returns: can a write from the removed host still reach the bdev after that? The plan needs this on disk nodes to fence the old owner of a slice; today dnv needs a kernel debugfs feature for a weaker version of it.
Q4. Teardown: on a TCP disconnect or a keep-alive timeout, what happens to requests already submitted to the bdev layer (waited for, aborted?), and when is the controller freed? How long until the association of a dead peer is cleaned up (keep-alive timeout handling)?
Q5. Reservations: are persistent reservations supported; is the state per process; the PTPL file; could reservations (for example preempt and abort by a new owner) serve as a fence on disk-node exports; what "preempt and abort" does to IO in flight.
Q6. Security: DH-HMAC-CHAP in-band authentication and TLS/PSK for TCP: present, experimental or not, how configured. dnv has neither today.
Q7. Discovery: nothing in the target should prevent dnv from keeping its own discovery service; confirm, and describe the target's own discovery subsystem and referrals briefly.
Q8. Live namespace operations: does adding or removing a namespace pause the subsystem; how a size change of the bdev reaches hosts; the options of nvmf_subsystem_add_ns (no_auto_visible, ptpl_file, anagrpid, nguid, eui64, uuid).
Q9. Hook points for a modified target: where a request enters (spdk_nvmf_request_exec), the per-queue outstanding list, where a completion is produced (_nvmf_request_complete), the IO command dispatch (nvmf_ctrlr_process_io_cmd), the zero-copy path, the Abort command; whether the target detects a command ID that is still outstanding being used again.
Q10. Flush and write cache: what the target reports to hosts (volatile write cache), and how a host FLUSH is handled for bdevs that do or do not support flush.
Q11. Scale and threading: limits on subsystems, namespaces, controllers and queues; the poll-group threading model; what drives memory use; the status of interrupt mode for the TCP target (doc/nvmf_interrupt_mode.md).
`,
  },
  {
    key: 'ticket-map',
    task: `
YOUR AREA: check the ticket spec's SPDK code map against this tree, and map the code points the plan's topology really needs. First read the whole spec at ${SPEC} (560 lines). Its sections 13 and 18 name SPDK functions and behaviours "verified at SPDK commit 5e718ba (v27.01-pre)". The tree here is 26.09.0, which is older, so every item must be re-checked here.

Part A. For each item below say whether it exists in this tree with the stated behaviour, with file and line:
a. spdk_nvmf_request_exec() in lib/nvmf/ctrlr.c, and where a request joins qpair->outstanding.
b. _nvmf_request_complete(): sets rsp->cid, runs on the queue's thread before the transport sends; and where CRD is set when ACRE is on ("SPDK sets CRD = 1 on every error without DNR").
c. nvmf_ctrlr_process_io_cmd(): the order of the ANA check, the reservation check and the opcode switch.
d. The write handlers in lib/nvmf/ctrlr_bdev.c (write, write zeroes, dsm).
e. nvmf_bdev_ctrlr_complete_cmd(), and what spdk_bdev_io_get_nvme_status() returns (cdw0 only?).
f. The subsystem option "passthrough", nvmf_bdev_ctrlr_nvme_passthru_io(), spdk_bdev_nvme_iov_passthru_md(); whether passthrough splits large IO; and the restriction on what bdevs a passthrough subsystem accepts (look near "Only bdev_nvme namespaces can be added to a passthrough subsystem" in lib/nvmf/subsystem.c). In the plan the relaying node exports a raid0 bdev, not a bdev_nvme bdev: say plainly whether the spec's passthrough route can be used there.
g. spdk_nvmf_set_custom_admin_cmd_hdlr(), and the bdev admin passthrough API an initiator-side module would use to send a private admin command.
h. spdk_bdev_reset() on an NVMe bdev: what bdev_nvme does (disconnect and reconnect, failover).
i. nvmf_tcp_send_r2t_pdu() in lib/nvmf/tcp.c.
j. bdev_nvme options: bdev_retry_count (default, and the claim "path errors and local aborts are resent without counting while a path may come back; with the count at 0 nothing is resent"), timeout_us, action_on_timeout.
k. The zcopy transport option and how the zero-copy write path bypasses the normal write handler.
l. The nvmf_set_crdt RPC.
m. dup_host_policy = restrict_per_listener: the exact rule in lib/nvmf/subsystem.c (what identifies the host, when a second controller is refused, when the first counts as gone). Is it enough for the spec's rule 10.5 ("D MUST NOT accept a new association from B while an older association from B still exists")?
n. The initiator's host ID: random at process start? Can bdev_nvme_attach_controller set a host NQN and a host ID?
o. The TCP in-capsule data size default.
p. Whether the target checks for a command ID that is still outstanding being used again.
q. "The target waits for outstanding I/O when a queue disconnects; it does not cancel it. A controller is freed after its last queue."
r. bdev_nvme enable_flush: default and meaning.
s. The transport option disable_command_passthru.

Part B. The plan's relay hop is not a raw passthrough. On every controller node the host-facing namespace is a raid0 bdev whose members are a local thin lvol (the node's own slice) and bdev_nvme bdevs (the other nodes' slices). On the owning node a relayed write arrives at an NVMe-oF namespace backed by the slice lvol, but a host write that arrives directly goes NVMe-oF target -> raid0 bdev -> slice lvol without passing a per-slice NVMe-oF namespace. So the admission check cannot sit only in nvmf_ctrlr_process_io_cmd(); it has to sit at the slice device, below raid0. Identify the code points for: (1) attaching the ticket taken from the host queue's slot to the bdev IO in the target; (2) carrying it through raid0 into the child IO; (3) placing it into the outgoing NVMe write command in bdev_nvme and the NVMe driver (how are write commands built: spdk_nvme_ns_cmd_writev_ext, struct spdk_nvme_ns_cmd_ext_io_opts; are CDW2, CDW3, CDW14 reachable); (4) reading it in the owning node's target and handing it to an admission layer above the slice lvol; (5) returning the owner's counter in the completion (cdw0, cdw1) through bdev_io completion, through raid0, to the target on the relaying node. Then list the SPDK source files that would have to be modified for the ticket design in the plan's topology, and for each say whether it is a public API (include/spdk) or an internal file. Give a rough size estimate of the patch set and say what that means for carrying a fork across SPDK releases.
`,
  },
  {
    key: 'bdev-nvme',
    task: `
YOUR AREA: the bdev_nvme initiator, which in the plan carries (a) the legs from each controller node to the disk nodes, under raid1, and (b) the slice exports between controller nodes, under raid0 (module/bdev/nvme/bdev_nvme.c, bdev_nvme_rpc.c; include/spdk/module/bdev/nvme.h; lib/nvme/nvme_ctrlr.c, nvme_qpair.c, nvme_tcp.c, nvme_transport.c; doc/nvme_multipath.md, doc/bdev.md).

Answer these questions:
Q1. How fast is a silent or dead target noticed? Keep-alive (keep_alive_timeout_ms), transport_ack_timeout, timeout_us with action_on_timeout (none, reset, abort): defaults, which fires first in practice over TCP, and what status the IOs in flight then complete with.
Q2. Reconnect: the meaning and defaults of ctrlr_loss_timeout_sec, reconnect_delay_sec and fast_io_fail_timeout_sec. While reconnecting, are new IOs queued or failed? After the controller loss timeout, is the bdev unregistered (a hot-remove event to raid)? What happens with the defaults at the first disconnect?
Q3. Retry: bdev_retry_count default and which errors are retried. Can a write be sent again after a reconnect while the first copy may still be executing on the target? What changes with bdev_retry_count = 0?
Q4. Multipath inside bdev_nvme: adding alternate paths for the same subsystem (failover and multipath modes, active_passive and active_active); whether the initiator honours ANA states; how a path switch happens and whether IO is retried on another path at once. When a slice moves to a standby controller node, the other nodes must reach the same slice at a new address: can a new path be added at run time so that the bdev stays in place (and the raid0 above it is not disturbed)?
Q5. Host identity: which host NQN and host ID the initiator presents; whether they can be set per attach; whether the default host ID is random per process.
Q6. Queues and threads: one IO queue pair per controller per SPDK thread? Give the connection count for a node with T threads and L attached controllers.
Q7. Flush: enable_flush is off by default; what exactly happens to a flush then, and what it means for durability when the remote side has a volatile write cache; how the write cache attribute of the remote namespace is reported upward.
Q8. Unmap and write zeroes toward an SPDK target that exports an lvol: are they supported end to end, and what the bdev reports.
Q9. Timeouts with abort or reset: can a write that timed out and was aborted locally still execute at the target later?
Q10. Error mapping: what status raid1 and raid0 see for path errors and for errors reported by the target; whether bdev_nvme tells them apart.
Q11. Put it together: with defaults, how long does a write to a 3-member raid1 stall when one disk node goes silent, and which settings bound that time? For comparison, dnv measured 9 to 10 seconds with the kernel stack.
`,
  },
]

function buildPrompt(a) {
  return `You are one of eight independent investigators. Each reads a different part of the SPDK source tree to check the facts that an architecture plan rests on. A reviewer will combine your results into an opinion on the plan. Your area key is "${a.key}".
${PLAN}
${BACKGROUND}
${RULES}
${a.task}
Finish by listing: the work the plan needs in your area (things to build or modify), the risks, and the questions you could not settle. Set "area" to "${a.key}" and "notes_file" to the path of your notes file if you wrote one.`
}

phase('Investigate')
const results = await parallel(AREAS.map(a => () =>
  agent(buildPrompt(a), { label: a.key, phase: 'Investigate', schema: SCHEMA })))

const out = {}
AREAS.forEach((a, i) => { out[a.key] = results[i] })
const missing = AREAS.filter((a, i) => !results[i]).map(a => a.key)
if (missing.length) log('No result from: ' + missing.join(', '))
return out
