export const meta = {
  name: 'spdk-plan-verify-2',
  description: 'Second verification: Linux host behaviour the ticket-cost analysis rests on, an attempt to break the amended ticket design, and a re-check of the prior-art claims',
  phases: [{ title: 'Verify', detail: 'four skeptics: two on Linux host source, one design breaker, one on prior art' }],
}

const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'
const SPEC = '/home/yupeng/tasks/dnv/distributed-nvme/ticket-admission-spec.md'
const NOTES = '/tmp/claude-1000/s/625228619672/scratchpad/review'

const COMMON = `You are a skeptical verifier. A reviewer is preparing an opinion on an architecture plan for a distributed NVMe-oF block storage system (dnv). The plan: rebuild the data plane on SPDK; let several controller nodes (CN) be active for one volume at once, all reporting ANA optimized, with Linux hosts doing round robin over them; each CN exports the same raid0 over "slice" devices; each slice (a thin lvol store on a 3-member raid1 over disk nodes) is owned by exactly one CN, and the other CNs relay IO for that slice to its owner over NVMe/TCP. A design document, the "ticket spec" at ${SPEC}, is meant to stop stale writes (a delayed write that lands after newer data) in this multi-path setup: every write carries a ticket, which is a counter value of the slice's owner that provably predates the moment the host sent the write; the ticket comes from a per-queue slot table indexed by the command identifier (CID), where each slot holds the owner's counter value sampled when the previous completion was sent on that slot; the owner refuses a write if a newer overlapping write was accepted after the ticket value.

Earlier analysts made the claims below. The opinion will rest on them. Try to REFUTE each one.

Rules:
- Verdicts: "confirmed" (established as worded), "partly_correct" (say exactly what is wrong or missing), "refuted" (say what is true instead), "cannot_tell" (say why). If you are unsure, do not confirm.
- For every verdict give your evidence: source file and function, or URL, with a short quote (at most 3 lines). Say for each item whether you READ the source just now or rely on memory; memory alone is not enough for "confirmed".
- For every verdict that is not "confirmed", write the corrected statement.
- Read-only: do not create, modify or delete files except optional notes under ${NOTES}/; do not build or run anything from the trees; do not touch git state, virtual machines or libvirt.
- Plain, direct English. Keep each correction under about 130 words.
`

const WEB = `
How to read Linux kernel source: there is no kernel source tree on this machine (only headers under /usr/src). First call ToolSearch to load a web fetch tool and a web search tool (try the queries "WebFetch" and "WebSearch"). Then read the files from the mainline tree, for example https://raw.githubusercontent.com/torvalds/linux/v7.0/<path> (use the v7.0 tag because the lab hosts run a 7.0 kernel; if that tag cannot be fetched use master and say so). Useful files: drivers/nvme/host/core.c, nvme.h, multipath.c, tcp.c, fabrics.c, fabrics.h; block/blk-mq.c, blk-mq-tag.c, blk-mq.h, elevator.c; lib/sbitmap.c; include/linux/sbitmap.h. The fetch tool may summarise long files: ask it for the exact text of the named functions and quote them. If no web tool is available, say so and answer "cannot_tell" for what you cannot read.
`

const SCHEMA = {
  type: 'object',
  properties: {
    group: { type: 'string' },
    source_read: { type: 'string', description: 'which tree, tag or URLs you actually read' },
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
              properties: { where: { type: 'string' }, quote: { type: 'string' }, read_or_memory: { type: 'string', enum: ['read', 'memory'] } },
              required: ['where', 'quote', 'read_or_memory'],
            },
          },
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
        },
        required: ['id', 'verdict', 'correction', 'evidence', 'confidence'],
      },
    },
    other_findings: { type: 'array', items: { type: 'string' } },
  },
  required: ['group', 'source_read', 'verdicts', 'other_findings'],
}

const BREAK_SCHEMA = {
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
          reasoning: { type: 'string' },
        },
        required: ['id', 'verdict', 'correction', 'reasoning'],
      },
    },
    breaking_schedules: {
      type: 'array',
      description: 'Each is a concrete step-by-step schedule that ends in wrong data, a lost acknowledged write, or mirrors that differ, under the amended rules',
      items: {
        type: 'object',
        properties: {
          title: { type: 'string' },
          steps: { type: 'string' },
          outcome: { type: 'string' },
          which_rule_is_missing: { type: 'string' },
          confidence: { type: 'string', enum: ['high', 'medium', 'low'] },
        },
        required: ['title', 'steps', 'outcome', 'which_rule_is_missing', 'confidence'],
      },
    },
    rules_judged_sufficient_or_not: { type: 'string' },
    other_findings: { type: 'array', items: { type: 'string' } },
  },
  required: ['group', 'verdicts', 'breaking_schedules', 'rules_judged_sufficient_or_not', 'other_findings'],
}

const TASKS = [
  {
    key: 'linux-host-mechanics',
    schema: SCHEMA,
    prompt: `${COMMON}${WEB}
YOUR GROUP: "linux-host-mechanics". Claims about the Linux NVMe host driver and block layer:

H1. The command identifier Linux puts in an NVMe command is a 4-bit generation counter in the upper bits plus the 12-bit block-layer tag, and the generation counter changes for every submission of a request. So when one request is retried it keeps its tag (if it keeps its tag at all, see H3) but gets a different 16-bit CID.
H2. The block layer's tag allocator (sbitmap) does not hand back a tag that was just freed: freed bits are recorded in a separate "cleared" mask and only folded back when the word looks full, so at queue depth 1 successive requests on one hardware queue walk through the tags of one sbitmap word and a given tag comes round again only after that many requests. Work out how many tags one word holds for an NVMe/TCP controller at the default queue size, and say what the per-CPU allocation hint does on free. Consequence claimed: even on a single path, at queue depth 1, the slot (queue, tag) that a write uses was last completed many writes ago, not by the previous write.
H3. For a command that completes with a retryable status that is not path-related and has no Do Not Retry bit (for example Command Interrupted, generic 21h), Linux retries the same request up to nvme_core.max_retries times (default 5); the retry is a requeue of the same request on the same path; with the "none" I/O scheduler the request keeps its driver tag across the requeue, so the retry uses the same hardware queue and the same tag; the delay before the retry comes from the CRD field of the completion and the controller's CRDT values (zero delay when CRD is 0); Linux enables Advanced Command Retry only when the controller reports a non-zero CRDT1.
H4. For a completion with a path-related status (status code type 3h), on a multipath namespace, Linux does not retry the request on the same path: it moves the bios back to the multipath head's requeue list, completes the request, and resubmits the bios at once through the path selector, which creates a new request with a new tag on whatever path is chosen. This is not counted against max_retries and has no delay, so an error that every path keeps returning makes the IO loop without limit.
H5. When a command times out on NVMe/TCP, Linux does not send an NVMe Abort; it starts error recovery, tears the controller's queues down, and the outstanding requests are failed over to another path and resubmitted at once. Mainline has no wait for the old path to quiesce (no Command Quiesce Time or similar hold from NVMe TP4129 / TP8028).
H6. Which I/O scheduler an NVMe path device gets by default: "none" when the device has more than one hardware queue, and mq-deadline when it has exactly one. (Relevance: with a scheduler a requeued request gives its driver tag back, so the retry of H3 would land on another tag.)
H7. For a retryable non-path error on a multipath namespace, is the retry of H3 really on the same path, or can the multipath code send it elsewhere? Read nvme_decide_disposition(), nvme_retry_req(), nvme_failover_req() and nvme_complete_rq() and state the exact rules, including what a status with the DNR bit does, what "Command Interrupted" maps to, and what error the application finally sees after the retries are used up.
Set "group" to "linux-host-mechanics".`,
  },
  {
    key: 'linux-host-multipath',
    schema: SCHEMA,
    prompt: `${COMMON}${WEB}
YOUR GROUP: "linux-host-multipath". Claims about Linux native NVMe multipath and connection handling:

M1. The default multipath I/O policy is "numa", not round robin; round-robin and queue-depth policies exist and must be chosen by the administrator (module parameter nvme_core.iopolicy or the subsystem's sysfs attribute). With all paths ANA optimized, the numa policy sends the IO of one NUMA node down one path.
M2. Round robin picks the next usable optimized path for each bio, so a single thread that issues one write at a time alternates over the paths.
M3. When no path is usable for a bio: if some controller of the subsystem may still come back (for example it is reconnecting), the bio is queued and waits; otherwise it fails. State the exact condition (nvme_available_path or its current form), and the default values and meaning of ctrl_loss_tmo, reconnect_delay and fast_io_fail_tmo for NVMe/TCP.
M4. Linux accepts a new controller as another path to an existing namespace when: the subsystem NQN matches an existing subsystem, the controller ID is not already used in that subsystem (a duplicate cntlid is rejected), the namespace ID matches and the namespace identifiers (NGUID, EUI64, UUID) are equal, and the multi-controller capability and shared-namespace bits are set. State what happens when identifiers differ.
M5. ANA handling: an IO that completes with an ANA status (inaccessible, persistent loss, transition) is failed over to another path and the ANA log is read again; a namespace whose ANA state is "change" is not used until the state settles or the ANA transition time passes. Linux uses only optimized paths while one exists, and non-optimized otherwise.
M6. The host learns whether a namespace has a volatile write cache from Identify Controller (VWC bit) when it connects or rescans, and sets the block queue's write-cache flag from it; when the flag says there is no write cache, a flush request (for example from fsync) is completed by the block layer without sending an NVMe Flush command to that path.
M7. The host's default keep-alive timeout for NVMe-oF is 5 seconds (NVME_DEFAULT_KATO), and a keep-alive that is not answered in time starts error recovery on that controller.
M8. When the target drops an established association (closes the TCP connection) and the host reconnects, the host creates new queues; commands that were outstanding on the old queues are completed with a host-side path error and failed over or retried; the host does not learn whether the target executed them.
Set "group" to "linux-host-multipath".`,
  },
  {
    key: 'ticket-design-breaker',
    schema: BREAK_SCHEMA,
    prompt: `${COMMON}
YOUR GROUP: "ticket-design-breaker". This is a reasoning task, not a web task. Read the whole ticket spec at ${SPEC} first (560 lines). You may read SPDK source under ${SPDK} to settle a point (version 26.09.0), and cite it.

Facts already established from the SPDK source (take them as given): SPDK raid1 completes a write as success when at least one member took it and keeps running on one member; it records a failed member in the surviving members' superblocks only after the write was acknowledged; it has no resync, bitmap or dirty flag, and reads go to the least-loaded member; a returning member gets a full rebuild; a raid1 does not start when a member its superblock expects is missing. The NVMe-oF target lets IO of a disconnected queue finish (it does not cancel it); nvmf_subsystem_remove_host disconnects a host and replies only when its controllers are gone (or on a timeout); dup_host_policy=restrict_per_listener refuses a second controller with the same host ID on a listener while the first still exists. A thin lvol writes allocation metadata before it submits the data write. raid0 splits a host write at strip boundaries into child writes for different members, fails the parent if any child fails, and passes neither per-IO options down nor the child's status up without new code.

An earlier analyst concluded that the spec's idea survives in the plan's topology if these amended rules are added:
 A1. Tickets are per owner: each slot of a host queue holds one ticket component for each slice owner; a node's "current value" is a vector (its own counter for the slice it owns, and the last value it received from each other owner).
 A2. The epoch of a slice's admission state is that slice's ownership term, issued by the control plane (etcd) at each change of owner or restart of the owner's process, unique across nodes and time; the epoch is carried with every ticket component and every completion.
 A3. Whenever a slice's admission state is created (takeover or restart), its floor is set above every counter value handed out before (floor = ++counter), and the index starts empty; a ticket below the floor is refused.
 A4. Before a new owner serves a slice it cuts the old owner off at the disk node of every leg it will use and waits for each disk node to confirm that the old owner's IO has drained (remove-host with drain); a leg that does not confirm stays out of the array; a quorum of confirmed legs is required.
 A5. The in-sync leg set of every slice is recorded in the control plane and changed only by a compare-and-swap that names the ownership term; a write is acknowledged only when every leg in the recorded in-sync set took it, or after the set was durably shrunk.
 A6. After an unclean owner change the legs are made equal (dirty-region log or full resync from one chosen leg) before the lvol store is loaded, and reads come from that one leg until then.
 A7. A dropped leg rejoins only through a new association that the disk node admitted after the old association's IO finished, and only by rebuild.
 A8. On an owner change the relays do NOT drop host associations (the spec's rule 10.2 would make every other controller node drop every host at once); they mark that owner's component in every slot as invalid, so the first command on each slot is refused once, and the refusal's completion stores a fresh, valid component.
 A9. A relay never retries a refused write with a fresher ticket of its own; it may only return the refusal to the host. The counter is carried in full (64 bits plus epoch) in wire completions only; locally generated completions never update the last-seen value.
 A10. A host write that raid0 splits over several owners is not atomic: if any child is refused or fails, the host gets a retryable refusal status; safety is argued per block.
 A11. Snapshots of a volume use a three-step barrier across owners: every owner stops admitting writes for the volume and waits for its in-flight set to empty; all snapshot; all release.

Your tasks:
(1) Give a verdict on each of these claims:
 D1. "With the spec as written (epoch chosen per process start; a new index starts with floor 0), a change of a slice's owner to a process that was already running, or a slice returning to a node that owned it before without a restart, lets a write whose ticket predates the takeover be accepted over newer data. Rules A2 and A3 close this."
 D2. "Tickets alone do not stop a deposed owner that is still running from admitting writes and acknowledging them from a leg that has not been cut; this needs A4 and A5."
 D3. "Rule A8 (invalidate per slot, do not drop host associations) is safe: a refusal completion is a completion, so the value stored in the slot when the refusal is sent is a valid ticket for the next command in that slot. It needs the slot key to make the host's retry land on the same slot, which on Linux means the 12-bit tag key and no I/O scheduler."
 D4. "The spec's 32-bit counter rebuild (section 9) together with the pseudo-code of 10.2, which applies max() to every completion, can make a relay store a counter value the owner has not reached, when a locally generated completion carries DW0 = 0 and the low 32 bits of last_seen are above 2^31."
 D5. "Per-owner ticket components keep the spec's safety argument per block, because each block has exactly one owner at a time."
(2) Then try hard to break the amended design A1 to A11: look for a concrete schedule that still ends in a superseded write landing after its superseder, an acknowledged write lost, or legs that differ without detection. Consider at least: a relay process that restarts (its slot tables and last-seen vector are lost) while owners stay; an owner process that restarts and keeps its slices (its counter and index are lost); two owner changes in a row; a host that is connected to a standby before it is promoted; a volume resize or a change in the number of slices (the block-to-owner mapping changes); deallocate and write zeroes that span owners; a write parked behind an in-flight write when the owner is deposed; a late write on a dropped leg that lands after the rebuild passed that block; the window between A4's cut on one leg and on the next; reads (they carry no ticket); thin-provisioning metadata writes of the lvol store made by a deposed owner; the control plane itself being slow or partitioned (who holds the term, is there a lease).
For each breaking schedule give exact steps, the outcome and the missing rule. If you find none after a real attempt, say so and say what you tried.
Set "group" to "ticket-design-breaker".`,
  },
  {
    key: 'prior-art-recheck',
    schema: SCHEMA,
    prompt: `${COMMON}
YOUR GROUP: "prior-art-recheck". An earlier analyst reported the facts below about other storage systems and about the NVMe standard work, from the web. Check each one independently. First call ToolSearch to load a web search tool and a web fetch tool (try the queries "WebSearch" and "WebFetch"). Use primary sources (project documentation, source repositories, mailing-list archives, standards pages) and put the URL in "where". If no web tool is available, answer "cannot_tell". The SPDK tree at ${SPDK} is available for the items that concern SPDK itself.

P1. OpenEBS Mayastor serves a volume through exactly one "nexus" at a time; the nexus is Mayastor's own mirroring code, not SPDK's bdev_raid raid1 module; replicas are SPDK lvols on per-disk pools (lvol stores); thin provisioning and snapshots are done on the replicas.
P2. Mayastor's high availability replaces a failed nexus by a new one with the same NQN, and fences the old nexus with NVMe reservations on the replicas.
P3. Mayastor records a replica's (child's) fault in its persistent store (etcd) before the IO that found the fault is acknowledged to the client; and after an unclean shutdown of the nexus the control plane uses only one healthy replica and rebuilds the others.
P4. Mayastor has a full rebuild and a partial rebuild driven by a log of segments written while a replica was away; that log is kept in the nexus's memory.
P5. Longhorn's v2 data engine builds a volume as an SPDK raid1 bdev over replica lvols reached over NVMe-oF; Longhorn maintains its own fork of SPDK (longhorn/spdk) with raid changes such as a delta bitmap for faster rebuild; that bitmap code is not in upstream SPDK 26.09 (check the local tree: module/bdev/raid has no bitmap code).
P6. The Ceph NVMe-oF gateway (an SPDK NVMe-oF target over RBD) uses an active/standby model per namespace through ANA groups: one gateway serves a namespace at a time; when a gateway fails it is blocklisted before another gateway takes over its ANA group.
P7. The delayed or "ghost" write after an NVMe-oF path failover is a known problem: it is addressed in the NVMe 2.1 base specification work (TP4129, keep-alive timeout corrections and a command quiesce time) and has been discussed on the linux-nvme mailing list; mainline Linux's nvme_failover_req() still requeues IO to another path immediately, and a patch series that adds a hold or a cross-controller reset (TP8028) has been posted but, as far as can be found, is not merged. Give the state as of today with dates.
P8. Mayastor's documentation advises larger blobstore cluster sizes for large pools because pool import time grows with the number of clusters, with an example of minutes for a pool of tens of TiB.
P9. SPDK publishes three releases a year (January, May, September) and only the January release is a long-term-support release (check doc/ in the local tree and the project's site).
P10. No widely known open-source SPDK-based block storage system lets several controller or target nodes serve the same namespace actively at once with all paths optimized; try to find a counter-example (for example simplyblock, Lightbits, or others) and report what you find.
Set "group" to "prior-art-recheck".`,
  },
]

phase('Verify')
const results = await parallel(TASKS.map(t => () =>
  agent(t.prompt, { label: 'verify:' + t.key, phase: 'Verify', schema: t.schema })))

const out = {}
TASKS.forEach((t, i) => { out[t.key] = results[i] })
const missing = TASKS.filter((t, i) => !results[i]).map(t => t.key)
if (missing.length) log('No result from: ' + missing.join(', '))
return out
