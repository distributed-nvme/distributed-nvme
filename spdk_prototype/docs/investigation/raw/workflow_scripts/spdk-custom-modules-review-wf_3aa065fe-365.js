export const meta = {
  name: 'spdk-custom-modules-review',
  description: 'Check the facts behind the custom mirror and suspend-module proposal, then have skeptics attack a draft recommended architecture',
  phases: [
    { title: 'Facts', detail: 'four readers: module API and suspend, mirror needs, kernel raid designs, blobstore patches' },
    { title: 'Attack', detail: 'three skeptics attack the draft recommendation with the facts in hand' },
  ],
}

const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'
const DNV = '/home/yupeng/tasks/distributed-nvme'
const DIGEST = '/tmp/claude-1000/s/625228619672/scratchpad/digest'
const NOTES = '/tmp/claude-1000/s/625228619672/scratchpad/review2'

const SITUATION = `
SITUATION
dnv (distributed-nvme) is a distributed NVMe-oF block storage system: hosts talk NVMe/TCP to controller nodes (CN), CNs talk NVMe/TCP to disk nodes (DN), a Go control plane with etcd drives per-node agents. Its data plane today is Linux kernel pieces (md RAID1 with a write-intent bitmap, dm-thin, dm-striped, dm-clone, nvmet). It is not released and has no users. Its author plans to rebuild the data plane on SPDK (tree at ${SPDK}, version 26.09.0). A first review of that plan found, among other things, that SPDK's stock raid1 is not safe enough, and advised against serving one volume from several CNs at once.

THE AUTHOR'S NEW MESSAGE (verbatim):
"Forget the multi-active for now, we will evaluate it later. We assume the DN drives have no cache at all. We hope to use mroe than one slice per volume in the CSI. About raid1, how about this: do not use the spdk buildin raid1, create a custom mirror bdev, so we maintian an out of tree bdev module, we could avoid maintaining a custom spdk branch. In our custom mirror bdev, we can refer the implement of the linux kernel dm raid1, maybe use the new lockless way. And we could implement the features a clone requires. We may implement another custom bdev module, which works like a paththru, and we can implement the linux kernel dm suspend/resume logic, when we suspend it, it could relese the undelring bdev then we can perform some offline action on it. Such a module might be useful, e.g. our mirror don't need an online replacement, we can put our custom passthru on top if it, suspend the custom passthru, then perform the mirror replacement offline. For other things, if we have to modify the core spdk, we could maintain a custom branch, it is acceptable. The migration effort from the currnet kernel dataplane to the spdk is not a problem, it is not release yet, no user. Now we need choose the most reasonable way to implement it, we can discard all we did current. Let me know your opinion."

dnv words: a storage pool has cntlrs on CNs (one primary serves IO, standbys take over on failure); a pool is split into slices; each slice is a thin pool whose space is on DNs; a group with redundancy is a mirror over legs; a leg is stored as a side on one DN; a volume is striped over all slices of its pool; under CSI every Kubernetes volume is a pool of its own.

FACTS ALREADY ESTABLISHED by reading SPDK 26.09 and Linux 7.0 source (each was re-checked by a second reader; details with file and line are in ${DIGEST}/*.txt, which you may read):
1. Stock raid1 acknowledges a write when at least one member took it; records a failed member in its superblock only after the acknowledgement; has no bitmap, resync or scrub; rebuilds only whole members with progress in memory; has fixed member slots, no replace, no forced start; assembles by itself through bdev auto-examine.
2. bdev layer: a bdev takes one exclusive write claim. spdk_bdev_quiesce() is a public module API: new IO to the bdev (reads and flushes too) is queued in the bdev layer and the callback fires when in-flight IO has drained; it has no timeout. spdk_bdev_set_timeout() and spdk_bdev_abort() are public; bdev_nvme supports the ABORT IO type. In-tree raid and passthru modules use only public headers; test/external_code has an out-of-tree passthru example.
3. lvol and blobstore: a first write to a thin cluster persists the allocation metadata before the data write is submitted; a newly allocated cluster is not zeroed (the design relies on clusters having been cleared earlier, by unmap by default); the blobstore never flushes and the lvol bdev has no FLUSH; after an unclean stop the load reads the metadata region one page per read, serially (pages = clusters x ratio / 100, default ratio 100, default cluster 4 MiB); an lvstore grows only into mask space reserved at creation; one base device, no separate metadata device; a full lvstore fails writes with a generic error; all lvstores of a process use the app thread as metadata thread; snapshot creation does not drain in-flight allocations (a race read in the code that can damage the store); a metadata write error leaves memory inconsistent and there is no fail-stop; no on-disk owner record; an lvstore is loaded only through examine (auto-examine must be off, then the bdev_examine RPC); unloading an lvstore writes its masks and a clean flag.
4. NVMe-oF target: nvmf_subsystem_remove_host disconnects a host and replies when its controllers are gone (15 s default timeout, error on timeout; needs allow_any_host off); the target never cancels IO already in the bdev layer; dup_host_policy=restrict_per_listener (startup option) refuses a second controller with the same Host ID while the first exists; a plain bdev failure reaches the host as Internal Device Error, but a bdev module can complete IO with any NVMe status; a subsystem pause queues admin commands including Keep Alive; when a host resets its controller and IO has not drained after 10 s the target sends a bdev reset to every namespace bdev.
5. bdev_nvme: with defaults nothing detects a silent target (transport_ack_timeout or timeout_us must be set; those options are process-wide and frozen after the first attach); bdev_retry_count defaults to 3 and re-sends after reconnect, 0 means each IO goes on the wire at most once; a second path can be added at run time; the Host ID is random per process and settable only through the C API; unmap and write zeroes pass to an SPDK target that exports an lvol; the NVMe/TCP initiator has no interrupt mode.
6. Stock raid0 without superblock is a pure mapping, but bdev_raid_create reads LBA 0 of each member looking for a raid superblock (tenant data sits there), flattens a member's NVMe status to plain failure, and is removed when a member bdev disappears; concat cannot grow online.
7. Linux host (7.0): the host sends no Flush when the controller reports no volatile write cache; a non-path error without DNR is retried on the same path up to 5 times; a path error fails over at once; with every path ANA inaccessible and controllers live, IO waits without limit; IO timeout 30 s; keep-alive 5 s; reconnect delay 10 s.
8. dnv today: 2-leg md RAID1 groups with internal write-intent bitmap, failfast, a periodic md check and an operator's forced start; dm-thin per slice with metadata and data groups concatenated and auto-grow by adding groups; device-mapper table reloads are its switch points (fence through dm-error on the DN, park, read-only, snapshot under suspend of the stripe, migration cutover, clone switch); dm-clone for leg migration and cross-pool clone with a skip map of unwritten blocks; the tenant promise (a volume never shows another pool's old bytes) rests on dm-thin zeroing a block around a partial first write; agents never talk to etcd, the worker does.
`

const RULES = `
RULES
- Ground statements in what you read now: SPDK source at ${SPDK}, dnv docs and code at ${DNV}, the digests, or web sources. Cite file (relative to its root) and lines, or URL, with a short verbatim quote (at most 3 lines). Mark the basis honestly: verified_in_source, inferred_from_source, from_memory_unverified, not_found.
- Say plainly when something contradicts the author's idea or the reviewer's draft. Do not flatter and do not attack for sport.
- Read-only: do not create, modify or delete files, except notes under ${NOTES}/ (create it if needed; put downloaded files in a new empty sub-folder there and only read them). Do not build or run SPDK or anything from the trees. Do not change git state. Never touch virtual machines or libvirt.
- Output discipline: each answer or objection under about 130 words, summary under about 220 words, at most about 20 items. Plain, direct English.
`

const EVIDENCE = {
  type: 'array',
  items: {
    type: 'object',
    properties: { file: { type: 'string' }, lines: { type: 'string' }, quote: { type: 'string' } },
    required: ['file', 'lines', 'quote'],
  },
}
const BASIS = { type: 'string', enum: ['verified_in_source', 'inferred_from_source', 'from_memory_unverified', 'not_found'] }

const FACTS_SCHEMA = {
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
          basis: BASIS,
          evidence: EVIDENCE,
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
          meaning_for_the_design: { type: 'string' },
        },
        required: ['id', 'question', 'answer', 'basis', 'evidence', 'confidence', 'meaning_for_the_design'],
      },
    },
    advice: { type: 'array', items: { type: 'string' } },
    risks: { type: 'array', items: { type: 'string' } },
    open_questions: { type: 'array', items: { type: 'string' } },
  },
  required: ['area', 'summary', 'findings', 'advice', 'risks', 'open_questions'],
}

const ATTACK_SCHEMA = {
  type: 'object',
  properties: {
    area: { type: 'string' },
    overall_verdict: { type: 'string' },
    objections: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          id: { type: 'string' },
          target: { type: 'string', description: 'which item of the draft, for example R4 write rule' },
          objection: { type: 'string' },
          severity: { type: 'string', enum: ['critical', 'major', 'moderate', 'minor'] },
          basis: BASIS,
          evidence: EVIDENCE,
          proposed_change: { type: 'string' },
        },
        required: ['id', 'target', 'objection', 'severity', 'basis', 'evidence', 'proposed_change'],
      },
    },
    breaking_schedules: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          title: { type: 'string' },
          steps: { type: 'string' },
          outcome: { type: 'string' },
          missing_rule: { type: 'string' },
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
        },
        required: ['title', 'steps', 'outcome', 'missing_rule', 'confidence'],
      },
    },
    what_holds: { type: 'array', items: { type: 'string' } },
    recommended_changes: { type: 'array', items: { type: 'string' } },
    open_questions: { type: 'array', items: { type: 'string' } },
  },
  required: ['area', 'overall_verdict', 'objections', 'breaking_schedules', 'what_holds', 'recommended_changes', 'open_questions'],
}

const FACT_TASKS = [
  {
    key: 'module-api-and-suspend',
    task: `
YOUR AREA: can the author's two custom modules live out of the SPDK tree, and can the suspend/resume pass-through be built the way they describe? Read lib/bdev/bdev.c, include/spdk/bdev.h, include/spdk/bdev_module.h, lib/bdev/spdk_bdev.map, lib/bdev/part.c, module/bdev/passthru, module/bdev/raid (as a user of these APIs), test/external_code, doc/pkgconfig.md, doc/bdev_module.md, CHANGELOG.md, and lib/nvmf where the target submits IO.

Questions:
Q1. Out of tree: how is a bdev module with its own JSON-RPC methods built outside the tree and linked into an application (test/external_code, pkg-config, whole-archive linking, shared against static)? Do the in-tree raid and passthru modules need anything from spdk_internal headers that an outside module could not get? What does SPDK promise about bdev_module.h between releases, and how often did the module-facing API change in the releases recorded in CHANGELOG.md (give examples)?
Q2. For each facility below say whether it is in a public header and exported, with the function name: claims and their types (including shared claims); opening a base by name, alias or UUID; base bdev events (remove, resize); per-thread channels and spdk_for_each_channel; the IO-wait queue for ENOMEM; ext IO options, memory domains and metadata/DIF pass-through duties of a virtual bdev; reading the NVMe status of a failed base IO; completing an IO with a chosen NVMe status or with the base IO's status; quiesce of the whole bdev and of an LBA range; changing the block count of a registered bdev; per-descriptor IO timeout; abort; creating the module's own SPDK thread and pollers; config dump hooks. Name anything a mirror would need that is internal only.
Q3. spdk_bdev_quiesce() on a module's own bdev, exactly: which IO types are queued and which pass (code); where queued IO waits; how the drain is detected and how often it is polled; what happens when IO below never completes; behaviour of reset, abort and unregister while quiesced; whether unquiesce may come from another thread; nested or repeated quiesce; the cost on the hot path when nothing is quiesced; where the queued bdev_io structures come from and what the NVMe-oF target does when that pool runs out.
Q4. Swapping the base while quiesced: is there anything in the bdev layer against a registered virtual bdev closing its base descriptor (releasing the claim) and later opening another base? What must be handled: releasing base channels on every thread, a different size on resume (how a block count change reaches the NVMe-oF target and an lvstore on top), block size and metadata format staying equal, IO types supported (does the bdev layer cache what a bdev supports at registration?), optimal IO boundary and maximum sizes changing. Name precedents in the tree (lvol external-snapshot hot plug, bdev_nvme path add and remove, raid member removal under quiesce).
Q5. What do the layers around the switch do while it holds IO for N seconds: an lvstore whose base is held (any timeout in the blobstore?); the NVMe-oF target above a held namespace bdev (keep-alive handling, any timer on stuck IO, the 10 s reset path); what a Linux host sees (use the established facts).
Q6. An error mode: can a virtual bdev complete queued and new IO with a path-related NVMe status, and does the target pass status type, status code and the DNR bit unchanged to the host?
Q7. Compare with what SPDK already has for pausing IO above a bdev: spdk_nvmf_subsystem_pause and namespace pause (no RPC; what else is queued), and any JSON-RPC that quiesces a bdev. Is a custom module the better tool, and how small can it be if it leans on spdk_bdev_quiesce()?`,
  },
  {
    key: 'mirror-needs',
    task: `
YOUR AREA: what a custom mirror bdev must cope with when it sits between a blobstore (lvstore) above and bdev_nvme legs below. Read lib/blob (blobstore.c, request.c), module/blob/bdev/blob_bdev.c, module/bdev/lvol/vbdev_lvol.c, lib/bdev/bdev.c, module/bdev/nvme/bdev_nvme.c, lib/nvme (nvme_ctrlr_cmd.c, nvme_tcp.c, nvme_qpair.c), lib/nvmf (ctrlr_bdev.c, ctrlr.c) for the disk-node side, and module/bdev/aio.

Questions:
Q1. What the blobstore asks of its base bdev: IO types used (read, write, unmap, write zeroes, copy, flush); how metadata pages are written (is each 4 KiB page one write command; can a virtual bdev below ever split it); largest and smallest IO; block size rules (512-byte blocks under 4 KiB metadata pages); what it does on a base error, on ENOMEM, on base removal and on base resize; whether it needs unmap or write zeroes support from the base.
Q2. Bounding a leg's IO time from the mirror: semantics and granularity of spdk_bdev_set_timeout() (what the callback gets, how often it is checked); what spdk_bdev_abort() does for a write in flight to a remote SPDK target over NVMe/TCP whose namespace is an lvol (is the original IO guaranteed to complete, and when); what spdk_bdev_reset() on a bdev_nvme leg does to every other namespace on that controller; which bdev_nvme settings (timeout_us, action_on_timeout, transport_ack_timeout, bdev_retry_count, reconnect and fast-fail timeouts) give the mirror a guaranteed completion of every leg IO within a deadline, given that those options are process-wide.
Q3. What the mirror can learn from a failed leg IO: the bdev status and NVMe status it sees for a lost connection, for a target-reported media error, for a namespace that was hidden or a host that was removed at the disk node (the fence), for IO submitted while the controller is reconnecting, and with bdev_retry_count 0. Can it tell 'unreachable' from 'fenced' from 'media error'?
Q4. How the mirror learns that a leg is reachable again: does the leg bdev stay registered through an outage (with which settings), is there any event, or must the mirror probe with IO?
Q5. Unmap and write zeroes from the mirror to a disk node whose side is a thick lvol: what goes on the wire, what the disk node's lvol and blobstore do with each on a thick lvol, what reaches the disk (userspace NVMe driver; aio bdev), and what a read returns afterwards in each case. Limits per command. Estimate the cost of zeroing one 1 MiB cluster on three legs and of zeroing a whole 1 TiB leg.
Q6. Threads: on which SPDK threads does the blobstore submit base IO (data IO from NVMe-oF poll-group threads, metadata IO from the metadata thread)? What does that mean for a mirror's per-thread channels, for the number of NVMe/TCP connections per leg controller, and for a background copy thread?
Q7. Sizes over the wire: the largest IO between two SPDK nodes over NVMe/TCP with defaults and how larger IO is split; what limits resync or rebuild throughput.
Q8. Read after a partial failure: when a write fails on one leg and succeeds on the others, can that leg still be read by the blobstore through stock code paths before the mirror stops using it (so the mirror must stop reads to a failing leg itself)?
Q9. Anything else in these layers that a mirror author must know (for example how the bdev layer splits IO at a virtual bdev's optimal IO boundary, write unit size, the per-IO driver context size, memory domains).`,
  },
  {
    key: 'kernel-raid-designs',
    task: `
YOUR AREA: the Linux kernel designs the author wants to learn from, as design material for a from-scratch SPDK module. The author wrote "refer the implement of the linux kernel dm raid1, maybe use the new lockless way". Work out what that most likely means and describe the mechanisms.

How to read kernel source: there is no kernel tree on this machine. Call ToolSearch for web tools (queries "WebFetch", "WebSearch"). Earlier readers found that downloading raw files with curl works where the fetch tool summarises: https://raw.githubusercontent.com/torvalds/linux/v7.0/<path> (tag v7.0, the lab's kernel series; if it answers 429 use the kernel.googlesource.com mirror, which serves base64 with ?format=TEXT). Save files in a new empty folder ${NOTES}/linux-md-v7.0/ and read them there; never execute anything from it. Files of interest: drivers/md/raid1.c, raid1.h, raid1-10.c, md.c, md.h, md-bitmap.c, md-bitmap.h, md-llbitmap.c, dm-raid1.c, dm-log.c, dm-region-hash.c, dm-clone-target.c, dm-clone-metadata.c, dm-kcopyd.c; Documentation/admin-guide/md.rst and Documentation/admin-guide/device-mapper/dm-clone.rst, dm-raid.rst. If a file does not exist at that tag, say so.

Questions:
Q1. What is "the new lockless way"? Check whether drivers/md/md-llbitmap.c exists at v7.0, when it was merged, and what it is. Also describe raid1's barrier buckets. Say which the author most likely means, and whether "dm raid1" more likely means the device-mapper mirror target (dm-raid1.c) or md raid1 used through dm-raid.
Q2. md-llbitmap design: the state of a bit (list the states and the events that move between them), the on-disk format and where it is stored, what must be durable before a write is issued, the lock-free fast path and what it relies on, how and when dirty bits return to clean, what happens to bits while the array is degraded, how an unclean stop is handled at the next start, the 'unwritten' state and lazy initial sync, discard handling.
Q3. The classic md bitmap in comparison (bits plus in-memory counters, events and events_cleared, how md decides whether a returning member can be caught up from the bitmap or needs a full recovery).
Q4. md raid1 mechanisms: the write path and when a write is completed; what happens when one member's write fails (md_error, the superblock update, whether the write's completion waits for that update, the last-working-device rule, failfast); read balancing and the rule for reads during a resync; the read-error fix procedure and how it is serialised against writes; resync and recovery (source choice, use of the bitmap, checkpointing); the barrier that keeps resync and normal IO apart; the superblock fields used at assembly (events, device roles, recovery offset) and how an array that was not stopped cleanly is treated; bad block lists.
Q5. dm-raid1 (the device-mapper mirror): region states, the dirty log (core and disk), recovery by kcopyd, how failures are handled, and why LVM moved to dm-raid; what is worth taking from it.
Q6. dm-clone: the hydration bitmap and its metadata commit rule, how reads and writes to regions not yet hydrated are served, the background hydration, discard handling, and the exact reason for the hazard dnv documents ("a host's discard during a clone's copy can undo a later write").
Q7. Which of these mechanisms lean on kernel facilities (spinlocks, per-CPU references, workqueues, bio splitting, RCU) and what the SPDK counterpart is in a one-thread-per-core, message-passing runtime. Which ideas map well and which do not.
Q8. Licence: quote the SPDX lines of these kernel files. State the plain facts relevant to an MIT-licensed project that wants to learn from them (ideas against code); do not give legal advice.
Q9. In md's design the members' superblocks decide membership at assembly. dnv's legs are remote, a different node may assemble after a failover, and a deposed node may still be running. Say which parts of md's assembly logic are safe to imitate in that setting and which are not.`,
  },
  {
    key: 'blobstore-patches',
    task: `
YOUR AREA: which changes to SPDK's own blobstore and lvol code the design cannot avoid, and how large each is. The author wants to keep custom logic in out-of-tree modules and accepts a small fork only where core code must change. Read lib/blob/blobstore.c, blobstore.h, request.c, zeroes.c, module/blob/bdev/blob_bdev.c, lib/lvol/lvol.c, module/bdev/lvol/vbdev_lvol.c and vbdev_lvol_rpc.c, include/spdk/blob.h, include/spdk/lvol.h, doc/blob.md, and the blobstore unit tests under test/unit/lib/blob.

For each candidate say: is it needed, can it be done without touching SPDK (by configuration, by a module below or above, or by the agent), and if a patch is needed where it goes, roughly how many lines, what could go wrong, and whether upstream would plausibly take it.
C1. Zero on allocate: zero a newly allocated cluster of a thin blob before its mapping is used (skip when the write covers the whole cluster). Trace bs_allocate_and_copy_cluster and its completions; say how the snapshot and clone paths (copy on write), external-snapshot clones and unmap interact; what it costs per first write. Alternative without a patch: a base device whose unmap or write zeroes always leaves zeros, with the blobstore's clear methods; show exactly which paths release clusters without clearing them and whether that alternative is complete.
C2. Recovery time: after an unclean stop the metadata region is read one page per IO. Could the scan read large runs (for example 1 MiB) instead? How contained is that change? What else could shorten an unclean load (smaller metadata ratio, larger clusters, and their limits)? Give read counts for a 1 TiB store at 1 MiB and 4 MiB clusters at ratios 100 and 10.
C3. Fail-stop after a metadata write error: where would a 'failed' state be set and checked; what the lvol bdevs should then return.
C4. A full lvstore: where ENOSPC is produced and flattened; what it takes to return a distinct NVMe status, or to queue the IO until space is added; how free space is polled today.
C5. The snapshot race (an allocation's metadata insert arriving after the snapshot swapped the maps): if the caller always holds and drains all IO on that lvol before bdev_lvol_snapshot (a quiesced pass-through above the lvol), is the race gone? Consider allocations triggered by other paths (for example a clone's copy on write, inflate, resize).
C6. Loading and thread placement: an lvstore is loaded only through examine and its metadata thread is the thread that loaded it. What would an RPC that loads an lvstore from a named bdev on a chosen SPDK thread take? Is spdk_lvs_load_ext() usable from outside vbdev_lvol?
C7. Unloading without writing: when a controller node is deposed it must drop a loaded lvstore without writing to the legs. What does the unload write; what happens if the base below fails every write at that moment (is the error tolerated, is memory freed, is the bdev released)?
C8. Growth: the reserve that caps growth, and what a patch to lift it would mean. How does the lvstore react when its base bdev grows under it?
C9. Anything else in blobstore or lvol that a production design on top of a custom mirror would have to patch.
End with one list: patches that are unavoidable, patches that are optional, and things that need no patch.`,
  },
]

const DRAFT = `
THE REVIEWER'S DRAFT RECOMMENDATION "R" (attack it; it is not yet given to the author)

Accepted from the author: one active cntlr (the primary) per pool, multi-active out of scope. Drives on disk nodes have no volatile write cache, so a completed write is durable. Under CSI a volume is striped over several slices. Custom out-of-tree bdev modules are preferred; a small SPDK fork is acceptable where core code must change. Nothing of the kernel data plane has to be kept.

R1 Process model. One data-plane program per node: dnv's own application linking a pinned SPDK LTS release plus dnv's modules, started with --wait-for-rpc and bdev auto-examine off. The Go agent is a separate process driving it over JSON-RPC. Nothing assembles by itself: every object is created by an RPC that carries its full configuration; objects are immutable; a change is made by holding IO above, destroying the object and creating its successor (the device-mapper way: suspend, load a new table, resume).

R2 Layering, kept from dnv: thin provisioning above the mirror.
  Disk node: disk bdev -> one lvstore with large clusters (the size of a dnv extent) -> one thick lvol per side -> NVMe-oF namespace.
  Controller node, primary only: bdev_nvme legs -> dnv_mirror (one per slice, three legs) -> dnv_switch -> lvstore (one thin lvol per volume) -> dnv_stripe (one per volume, over that volume's lvols in all slices) -> dnv_switch -> NVMe-oF namespace. Standbys hold no mirror and no lvstore.

R3 dnv_switch, the author's suspend/resume pass-through. One base bdev. States: active; held (new IO queued, in-flight IO drained, then the base descriptor and its claim released); error (IO completed at once with a configured NVMe status). RPCs: hold, attach another base, resume, set error. Built on spdk_bdev_quiesce() of its own bdev. Holds are short, well under the host's 30 s IO timeout; for long work the namespace goes ANA inaccessible so that the host queues. Uses: on top of each volume (snapshot barrier across slices, park, read-only, demotion: error mode first and teardown after, so a deposed primary never writes while it dismantles its stack); between a slice's lvstore and its mirror (swap in a re-created mirror or a larger device without unloading the lvstore).

R4 dnv_mirror. Immutable configuration at creation: the legs, each with a role (in-sync, rebuilding, absent), the owner's term and the expected label generation. No superblock-driven assembly.
  Label: a reserved area at the head of every leg holding array id, leg id, term, generation, the in-sync set, a clean-stop flag and the region bitmap (one state byte per region: unwritten, clean, dirty, needs-sync). Labels are ordered by (term, generation).
  Write: (1) if the region is not dirty, make the dirty state durable on every in-sync leg first; (2) send the write to every in-sync leg and to a rebuilding leg; (3) acknowledge when every in-sync leg succeeded. If an in-sync leg fails or exceeds its deadline: stop using it for reads and writes at once, write the label with generation+1 and the reduced in-sync set to every remaining in-sync leg, and only then acknowledge. The in-sync set never falls below two of three: if it would, the write is not acknowledged, IO is held, the state is reported, and after a bound IO fails. Going down to one leg needs an explicit grant from the control plane.
  Dirty bits are cleared lazily when a region has had no write for a while, and never while any configured leg is out or rebuilding, so the bitmap is the delta for a returning leg.
  Read: from any in-sync leg, except that after an unclean start reads of needs-sync regions go only to the resync source. A read error is repaired from another leg under a range lock; one media error does not eject the leg.
  Start, always by RPC and after fencing: from the set R of legs whose disk nodes confirmed the fence, at least two. The in-sync-labelled leg with the highest (term, generation) in R is the source. Argument: every in-sync set ever recorded has at least two of the three legs, so R intersects the latest set, so that leg holds every acknowledged write. Other legs of R with the same label join as in-sync once their dirty regions are resynced from the source; legs with older labels are rebuilt from the bitmap when it still covers their absence, otherwise in full. After an unclean stop every dirty region becomes needs-sync.
  Background work: resync, rebuild (the bitmap is the progress and survives restart), scrub; throttled; serialised with host IO per region.
  Fast path without locks: region state read with one atomic load, in-flight counts kept per SPDK thread; state changes go through one mirror thread that batches bitmap writes.
  Membership changes (drop, add or replace a leg; grow) are done by re-creating the mirror under a hold of the dnv_switch above it.
  Design source: the ideas of Linux md raid1 and its bitmaps, including the lockless bitmap, written from scratch and not ported, because that code is GPL-2.0 and dnv is MIT.

R5 Fencing and authority. etcd holds for each slice the owner, a term that grows at every change of owner and at every restart of the owner's data-plane program, and the legs. A disk node admits exactly one term per side: the host NQN a controller node presents contains the term, the side's export allows exactly that NQN, and switching removes the old NQN with drain and waits for the confirmation. The label on the legs, not etcd, is the truth about which legs are in sync, so a leg failure does not wait for etcd; the agent reports label state and the worker schedules repairs. Takeover: new term in etcd; fence on each disk node; the new primary starts each mirror from two or three confirmed legs; resync runs in the background; lvstores are loaded; stripes, switches and namespaces are built; ANA goes optimized. If some leg could not be fenced because its disk node is unreachable, the new primary waits a read-lease time before its first acknowledgement, and a primary that has had no contact with two of its three legs for that time stops serving reads.

R6 Zeros for the tenant promise: patch the blobstore to zero a newly allocated cluster (skipped when the first write covers the whole cluster), which is what dm-thin does for dnv today; no reliance on what a drive returns after unmap. The mirror passes write zeroes natively to the legs.

R7 Core patches in a small fork: blobstore zero-on-allocate; an unclean load that reads the metadata region in large reads (failover time); a fail-stop state after a metadata write error; a distinct status when the lvstore is full so the switch can hold IO while the slice grows. No patch to the NVMe-oF target. The blobstore's snapshot race is avoided by holding and draining the volume at its top switch before any snapshot, which a consistent snapshot across slices needs anyway.

R8 Growth. A slice grows by enlarging its three legs on their disk nodes and re-creating the mirror at the larger size under a hold (new regions start unwritten), then bdev_lvol_grow_lvstore; the lvstore's metadata reserve is chosen at creation for the largest planned size.

R9 Clone and migration. Moving a leg to another disk node is a mirror re-creation with the new leg as a rebuilding member, then a second re-creation without the old leg: copy first, switch after. Clone and transfer between pools use a separate dnv_clone module (one-way fill from a read-only source into a thin lvol, its region map kept in a small lvol of the same lvstore), sharing the region and copy code with the mirror.

R10 Order of work: dnv_switch and dnv_stripe first; then the mirror, specified as a state machine and checked with a model or simulator before coding, with unit tests that inject a fault at every step; then the takeover procedure; clone last.
`

function compact(r) {
  if (!r) return 'NO RESULT FROM THIS READER'
  const f = (r.findings || []).map(x => '- [' + x.id + '] (' + x.basis + ', ' + x.confidence + ') ' + x.question + '\n  ' + x.answer + '\n  Meaning: ' + x.meaning_for_the_design).join('\n')
  return 'SUMMARY: ' + r.summary + '\n' + f + '\nADVICE: ' + (r.advice || []).join(' | ') + '\nRISKS: ' + (r.risks || []).join(' | ')
}

phase('Facts')
const facts = await parallel(FACT_TASKS.map(t => () =>
  agent(`You are one of four independent readers. A reviewer will use your findings to answer the author's new message. Your area key is "${t.key}".
${SITUATION}
${RULES}
${t.task}
Set "area" to "${t.key}". Use "meaning_for_the_design" to say what each finding means for the author's two modules or for the choice of what to fork.`,
    { label: t.key, phase: 'Facts', schema: FACTS_SCHEMA })))

const F = {}
FACT_TASKS.forEach((t, i) => { F[t.key] = facts[i] })
const missingFacts = FACT_TASKS.filter((t, i) => !facts[i]).map(t => t.key)
if (missingFacts.length) log('No result from fact readers: ' + missingFacts.join(', '))

const FACTS_TEXT = FACT_TASKS.map(t => '=== NEW FACTS: ' + t.key + ' ===\n' + compact(F[t.key])).join('\n\n')

const ATTACK_TASKS = [
  {
    key: 'mirror-protocol-breaker',
    task: `
YOUR JOB: break the mirror and takeover protocol of R4 and R5. Look for a concrete schedule that ends in (a) an acknowledged write lost, (b) legs that differ without the design noticing, (c) a read that returns data older than an acknowledged write, or (d) a state from which the slice cannot come back without an operator although two legs are intact. Disk nodes have no write cache: a completed write is durable; a write in flight when a node dies may or may not have been applied; a multi-block write can be torn by a power cut.
Consider at least: a crash of the primary at every step of the write rule (after the dirty state is durable on some legs only; after some legs took the data; while the reduced label is being written to some legs only); a leg that fails, returns and fails again; two legs failing close together; a disk node that restarts; a partition that leaves the old primary with one leg, with two legs, or with all legs but without etcd; two takeovers in a row with different reachable leg sets; a takeover that itself crashes halfway; the rebuild of a returning leg interleaved with host writes, with a crash and with a second takeover; lazy clearing of dirty bits racing with a write and with a crash; the label and the bitmap being one multi-block area (torn updates); re-creation of the mirror under a hold (what if the hold is released against the wrong instance, or the agent crashes between destroy and create); growth; the 'unwritten' region state together with unmap; the read rule after an unclean start; the read-lease rule; the grant to run on one leg and the way back from it; clocks; the agent or the worker being slow, since agents never talk to etcd.
Check the intersection argument of R4 in detail, including legs labelled 'rebuilding', and a label written under an older term surfacing later.
For each break give exact steps, the outcome and the missing rule. Then say which rules of R4 and R5 you could not break, and list the rules you would add or change. You may read the SPDK source to check what a stock layer would do in a schedule.`,
  },
  {
    key: 'layering-and-shape-skeptic',
    task: `
YOUR JOB: attack R2 (thin provisioning above the mirror, one mirror per slice, a volume striped over several slices, several slices per volume under CSI where every volume is its own pool) and R8 and R9, and argue the best alternative shapes as hard as you honestly can. Then give your verdict.
Alternatives to weigh: (A) thin under the mirror, as OpenEBS Mayastor and Longhorn v2 do: per disk one lvstore on the disk node, thin replica lvols there, a mirror per volume (or per volume and slice) on the controller node, snapshots taken on every replica; (B) R2 as drafted; (C) R2 but with pools shared by many CSI volumes instead of one pool per volume; (D) anything better you can think of under the author's constraints.
For each, work through: what a failover of the primary costs (what must be loaded or scanned, in what order, with numbers where the facts allow); what a short outage of one disk node costs; how snapshots, clones and cross-pool transfers work and what a rebuild of a leg has to reproduce; how space grows and what happens when space runs out; object counts and memory on a controller node for 256 volumes of 100 GiB with 4 slices each (mirrors, lvstores, legs, NVMe-oF namespaces and connections), using what the facts say about per-object costs; how much custom code each needs; which SPDK code paths each leans on that are thinly tested upstream. You may use web sources for how Mayastor and Longhorn rebuild replicas that carry snapshots (call ToolSearch for web tools; cite URLs), and the earlier prior-art notes in ${DIGEST}/prior-art.txt.
Also judge: is "several slices per volume" worth it when one node serves the whole volume, and what does it buy in SPDK specifically (allocation concurrency per lvstore, recovery scan run in parallel, spreading over disk nodes) against what it costs?
End with a clear ranking and the conditions under which you would choose differently.`,
  },
  {
    key: 'spdk-integration-skeptic',
    task: `
YOUR JOB: find what in R1, R3, R6, R7, R8 and R9 will not work in SPDK 26.09 as described, or costs more than the draft admits. Check your objections in the SPDK source at ${SPDK}.
Work through at least:
- The bring-up of a slice on a new primary with auto-examine off: attach legs, create the mirror, create the switch, load the lvstore from the switch bdev (how exactly: bdev_examine on which bdev; what else examines it), open lvols, create the stripe, the top switch, the namespace. Name every step where stock code does something the draft does not expect.
- The teardown on a deposed primary: the draft says the switch goes to error mode first so that nothing is written. Follow what the lvstore unload, lvol bdev unregistration, and the stripe do when the base fails every IO; say whether anything can hang, leak, or still write.
- The switch between an lvstore and its mirror: blobstore metadata IO held for seconds; the base released and another attached; size change; what the blobstore caches about its base device at load (block count, block size, IO types, zero behaviour) that a swap could invalidate.
- The switch on top of a volume: queued IO while held; the NVMe-oF target's behaviour; resize of the namespace; error mode statuses and what a Linux host does with them; whether ANA inaccessible plus a hold interact badly.
- Zero-on-allocate and write zeroes through the mirror to the legs: whether the patch is as contained as the draft assumes; the cost per first write at 1 MiB clusters.
- IO path length: count the bdev_io allocations and layers per host IO in R2 and say what that costs in memory and latency compared with stock nvmf -> lvol -> raid1 -> bdev_nvme; whether the bdev_io pool and iobuf pools need resizing.
- Per-thread channels: every layer has a channel per SPDK thread; the legs are bdev_nvme controllers with one TCP connection per thread; give the connection and memory count for a CN with 8 reactors, 256 volumes of 4 slices and 3 legs each, when all sides on one disk node share one controller.
- What an out-of-tree module cannot do that R assumes it can.
- The metadata thread: all lvstores on the app thread next to RPC handling; the draft's many small lvstores.
- Anything in R that would force a patch to SPDK's NVMe-oF target, bdev layer or bdev_nvme after all.
End with: the corrected list of unavoidable SPDK patches, and the three integration risks you would test first.`,
  },
]

phase('Attack')
const attacks = await parallel(ATTACK_TASKS.map(t => () =>
  agent(`You are a skeptical reviewer. A reviewer has drafted a recommendation for the author of a storage system and wants it attacked before it is sent. Your area key is "${t.key}".
${SITUATION}
${DRAFT}
${FACTS_TEXT}
${RULES}
${t.task}
Set "area" to "${t.key}". Use "breaking_schedules" only for step-by-step failure schedules (leave it empty if your job has none). In "what_holds" list the parts of R you tried to break and could not.`,
    { label: 'attack:' + t.key, phase: 'Attack', schema: ATTACK_SCHEMA })))

const A = {}
ATTACK_TASKS.forEach((t, i) => { A[t.key] = attacks[i] })
const missingAttacks = ATTACK_TASKS.filter((t, i) => !attacks[i]).map(t => t.key)
if (missingAttacks.length) log('No result from skeptics: ' + missingAttacks.join(', '))

return { facts: F, attacks: A }
