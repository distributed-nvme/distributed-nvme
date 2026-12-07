export const meta = {
  name: 'spdk-plan-context',
  description: 'Context for the SPDK-dataplane plan review: what dnv relies on today, how the ticket spec fits the plan topology, operations, and prior art',
  phases: [{ title: 'Analyze', detail: 'six independent analysts: dnv scope, dnv architecture, ticket safety, ticket liveness, operations, prior art' }],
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
dnv is a distributed NVMe-oF block storage system written in Go, with a data plane built from stock Linux kernel pieces. Hosts talk NVMe/TCP to controller nodes (CN); controller nodes talk NVMe/TCP to disk nodes (DN), where all data lives. A storage pool (sp) has "cntlrs" on CNs: today exactly one is the primary (ANA optimized, serves IO) and the others are standbys (ANA inaccessible). On the primary, each "slice" of the pool is one dm thin-pool whose metadata device and data device are "groups"; a group is one "leg" or an md RAID1 array over legs; a leg is stored as a "side" on one DN (extents of the DN's raw disk, exported by the kernel NVMe target to each cntlr). A volume ("thin device") is one dm-thin volume in every slice, joined by one dm-striped device and exported with the kernel NVMe target. Leg migration between DNs, and cross-pool clone/transfer, use dm-clone. On failover the old primary is demoted and fenced at the DNs, and the new primary assembles the md arrays and thin pools. A Go control plane (gateway, worker, discovery service, per-node agents, etcd) converges the devices. The repository is at ${DNV}; its docs are under ${DNV}/doc (human/introduction.md, human/scope.md, human/core_glossary.md, llm/architecture.md, llm/cnagent.md, llm/dnagent.md and others).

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
1. Ground your statements in what you actually read: the dnv docs and code under ${DNV}, the spec at ${SPEC}, the SPDK tree at ${SPDK} (version 26.09.0). Cite file paths with line numbers or headings and short verbatim quotes (at most 3 lines). Mark each statement's basis honestly: verified_in_source (you read the text or code that decides it), inferred_from_source (it follows from what you read, with a reasoning step), from_memory_unverified (your own knowledge, not checked here), not_found.
2. If something contradicts what you expected, or contradicts the plan or the reviewer's reading, say so plainly. Do not soften. Do not flatter the plan and do not attack it for sport: the reviewer needs what is true.
3. Read-only work. Do not modify, create or delete any file, with one exception: you may write your full working notes to ${NOTES}/<your-area-key>.md (create the directory if needed). Do not build or run anything from the trees. Do not run git commands that change state. Never start, stop or touch virtual machines or libvirt.
4. Output discipline: your structured result is read by a reviewer who will write an opinion on the plan. Keep each item's text under about 140 words and the summary under about 250 words. Put longer material in your notes file. Plain, direct English.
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

const LIMITS_SCHEMA = {
  type: 'object',
  properties: {
    area: { type: 'string' },
    summary: { type: 'string' },
    limits: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          ref: { type: 'string', description: 'section or heading in the dnv docs' },
          limit: { type: 'string', description: 'what the limit or accepted loss is, in one or two sentences' },
          cause_component: { type: 'string', description: 'for example md raid1, dm-thin, dm-clone, nvmet, nvme host driver, udev, kernel version, dnv control plane, hosts, design' },
          kernel_caused: { type: 'string', enum: ['yes', 'partly', 'no'] },
          severity: { type: 'string', enum: ['data_loss', 'availability', 'operational', 'security', 'performance', 'other'] },
          property_a_replacement_needs: { type: 'string' },
          evidence: EVIDENCE,
        },
        required: ['ref', 'limit', 'cause_component', 'kernel_caused', 'severity', 'property_a_replacement_needs', 'evidence'],
      },
    },
    kernel_changes_dnv_waits_for: { type: 'array', items: { type: 'string' } },
    limits_that_would_stay: { type: 'array', items: { type: 'string' } },
    open_questions: { type: 'array', items: { type: 'string' } },
    notes_file: { type: 'string' },
  },
  required: ['area', 'summary', 'limits', 'kernel_changes_dnv_waits_for', 'limits_that_would_stay', 'open_questions'],
}

const MECH_SCHEMA = {
  type: 'object',
  properties: {
    area: { type: 'string' },
    summary: { type: 'string' },
    mechanisms: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          name: { type: 'string' },
          what_it_does: { type: 'string' },
          kernel_piece_and_property_relied_on: { type: 'string' },
          mentioned_in_plan: { type: 'string', enum: ['yes', 'partly', 'no'] },
          what_an_spdk_design_must_provide: { type: 'string' },
          evidence: EVIDENCE,
        },
        required: ['name', 'what_it_does', 'kernel_piece_and_property_relied_on', 'mentioned_in_plan', 'what_an_spdk_design_must_provide', 'evidence'],
      },
    },
    things_the_plan_does_not_mention: { type: 'array', items: { type: 'string' } },
    rewrite_scope: { type: 'string', description: 'how much of dnv is tied to the kernel data plane: code size by package, test suites, docs' },
    open_questions: { type: 'array', items: { type: 'string' } },
    notes_file: { type: 'string' },
  },
  required: ['area', 'summary', 'mechanisms', 'things_the_plan_does_not_mention', 'rewrite_scope', 'open_questions'],
}

const ISSUES_SCHEMA = {
  type: 'object',
  properties: {
    area: { type: 'string' },
    summary: { type: 'string' },
    issues: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          id: { type: 'string' },
          title: { type: 'string' },
          analysis: { type: 'string' },
          severity: { type: 'string', enum: ['critical', 'major', 'moderate', 'minor'] },
          kind: { type: 'string', enum: ['safety', 'availability', 'performance', 'effort', 'spec_gap', 'operations'] },
          fix_or_rule_to_add: { type: 'string' },
          basis: BASIS,
          evidence: EVIDENCE,
        },
        required: ['id', 'title', 'analysis', 'severity', 'kind', 'fix_or_rule_to_add', 'basis', 'evidence'],
      },
    },
    claim_checks: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          claim: { type: 'string' },
          verdict: { type: 'string', enum: ['holds', 'refuted', 'partly', 'uncertain'] },
          reasoning: { type: 'string' },
        },
        required: ['claim', 'verdict', 'reasoning'],
      },
    },
    recommendations: { type: 'array', items: { type: 'string' } },
    open_questions: { type: 'array', items: { type: 'string' } },
    notes_file: { type: 'string' },
  },
  required: ['area', 'summary', 'issues', 'claim_checks', 'recommendations', 'open_questions'],
}

const AGENTS = [
  {
    key: 'dnv-scope',
    schema: LIMITS_SCHEMA,
    task: `
YOUR AREA: what dnv loses or cannot do today, and how much of that is caused by the Linux kernel data plane.
Read ${DNV}/doc/human/scope.md in full (about 3,000 lines; read it in parts, do not skim), and the sections "Requirements" and "Status and limits" of ${DNV}/doc/human/introduction.md.
The plan's stated main benefit is: "we can modify the spdk source code easily and deliver the dataplane app as a part of our project. We don't need to rely on linux kernel, which we can't control its source code." Your job is to test that claim against dnv's own record of limits.

Produce:
1. A list of the known limits, accepted data-loss cases and operational constraints. Cover every data-loss case in scope.md's sections 4 and 5 and the other important limits (group near-duplicates; aim for 25 to 45 entries). For each: where it is (section or heading), what it is, which component causes it, whether the kernel data plane causes it (yes, partly, no), its kind, and the property a replacement data plane would need to have so that the limit goes away. Do not speculate about SPDK internals: state the needed property only.
2. The kernel changes or kernel features dnv is waiting for or would have to patch (for example an option of dm-thin that holds a write back until the commit; md RAID1 behaviour when a member is lost; the kernel option needed to end a host's connection). Quote the doc.
3. The limits that would stay with any data plane, because they come from dnv's design, the control plane, the hosts or the network.
In the summary, give your honest judgement: how much of dnv's known pain is kernel-caused, and is "we cannot change the kernel" a real, documented problem for this project?`,
  },
  {
    key: 'dnv-arch',
    schema: MECH_SCHEMA,
    task: `
YOUR AREA: the mechanisms and guarantees that dnv's current design builds from kernel pieces, as a checklist of what an SPDK-based design must provide again.
Read ${DNV}/doc/llm/README.md first (it maps the design docs), then ${DNV}/doc/llm/architecture.md (about 11,000 lines), ${DNV}/doc/llm/cnagent.md, ${DNV}/doc/llm/dnagent.md and ${DNV}/doc/llm/glossary.md. They are long: use grep to find the parts on each topic below and read those parts fully. You may also read Go code under ${DNV}/agent, ${DNV}/worker, ${DNV}/common, ${DNV}/model to settle a point.

For each mechanism below, say what it does, which kernel piece provides it and which exact property of that piece dnv relies on, whether the plan mentions it (yes, partly, no), and what an SPDK-based design must provide to keep the behaviour. Cite the doc (file, heading or line, short quote).
- The device stack on a controller node and on a disk node (every layer, in order).
- Failover: demotion, the fence at the disk nodes, the order of fences, md assembly on the new primary (which leg md copies from, what decides it), thin-pool activation and checks, the ANA moves.
- How consistency of RAID1 legs is kept after a primary dies with writes in flight (md's write-intent bitmap, resync) and after a leg was unreachable for a while (what is recopied, how much).
- Leg repair: spare legs, replacing a failed leg, retired legs.
- The periodic consistency check of arrays (md's check) that dnv runs.
- Thin provisioning: one thin pool per slice; meta group and data groups; auto-grow by adding groups (how the thin pool's data device grows); pool full behaviour.
- Snapshots: how a snapshot of a volume that is striped over several slices is taken consistently (what is suspended, in what order).
- Discards and flushes: how each travels through the stack.
- Zeroing and the promise that a tenant never reads another pool's old bytes.
- Leg migration with dm-clone on the disk node, the bitmap of written blocks handed to the new side, the cutover through ANA.
- Clone and transfer between pools with dm-clone on the controller node; the metadata area.
- Removing a host: ending its connection.
- Agent restart: the kernel keeps serving IO while the agent is down or upgraded; what the agent reads back at start. Contrast: with one SPDK process per node as the data plane, what stops when that process restarts.
- The sizes involved: slices per pool, cntlrs per pool, memory per cntlr, connection counts.
Then list the things the plan does not mention at all but the current design depends on. Finally measure the rewrite scope: count lines of Go by top-level package (use wc on *.go, excluding generated pb code if you can tell), the sizes of the integration suites under ${DNV}/integtest, and the docs, and say which parts are tied to dm, md, nvmet, nvme-cli, mdadm or udev and which are data-plane neutral (etcd model, gateway, discovery service, CSI).`,
  },
  {
    key: 'ticket-safety',
    schema: ISSUES_SCHEMA,
    task: `
YOUR AREA: the safety of the ticket design when it is used in the plan's topology. Read the whole spec at ${SPEC} first. Check any SPDK behaviour you rely on in the source tree and cite it.

Part 1. Within the spec's own four-node model (A host, B admission node, C relay, D disk node): re-derive the correctness argument yourself and then try hard to break it: look for a schedule in which a write X is applied to the disk after a write Y that supersedes it. Consider at least: the edge cases of the command-identifier rule (the Abort command, connection teardown, a reconnect that creates new queues, a completion that the target sent but the host never received); the order of "sample, then send" for slot updates; the relay's last_seen value; a relay that crashes or restarts; index eviction and the floor; a restart of B and the epoch; the in-flight order rule and "unknown" results; Write Zeroes and deallocate; rebuilding the 64-bit counter from 32 bits. Say for each whether it is safe and why.

Part 2. The plan's topology differs from the spec's model. For each difference below, work out the consequences and say what rule or mechanism must be added:
(a) Every controller node is the owner (B) of its own slice and a relay (C) for the others, so there are several owners. A host queue's slot can no longer hold one ticket: it needs one ticket per owner, and "current value" on a node is a vector (its own counter plus the last value seen from each other owner). Does the validity argument hold per component? When one owner changes its epoch (a standby is promoted), which host associations must be dropped and on which nodes?
(b) The host-facing device is a raid0, so one host write can be split into child writes for different owners. One child may be accepted and another refused. Does safety still hold per block? What should the host be told? What does NVMe promise about the content of the range after a failed write?
(c) On the owning node, a host write that arrives directly goes target -> raid0 -> slice lvol and never passes a per-slice NVMe-oF namespace, so admission must sit at the slice device below raid0, and tickets must travel inside bdev IO requests. Consequences for the spec's implementation map (section 13) and for the "one atomic step per namespace" rule when SPDK runs one thread per core.
(d) Below the admission point there is no single association to one disk (the spec's D). There is a thin lvol (whose first writes also write allocation metadata) on a raid1 over three NVMe-oF legs. Revisit rule 10.3 (unknown results, d_gen, reset of the association to D), rule 10.5 (single writer: D must not accept a new association from B while an older one exists), and rule 10.6 (restart of B). What is the equivalent of "the result is known" when a raid1 member fails or times out and is dropped from the array while its write may still be applied later on that disk node? What must be true before that member may rejoin? What must a newly promoted owner do, on every leg, before it serves the slice, so that no write of the old owner can still land, and so that the three legs agree for blocks that had writes in flight when the old owner died? What if one disk node cannot be reached at that moment?
(e) Flush: it must reach every owner. Reads: can a read through a relay return data older than a write that was already acknowledged through another path?
(f) Standby promotion: the counter and the index are in memory only. The new owner starts with a new epoch. Work out what every other node and every host must do, whether there is a moment when all of a host's paths are down at once, and what a Linux host does then.
(g) Snapshots of a volume striped over several owners: what ordering is needed against writes in flight on relays.
For each issue give the severity (critical means silent data corruption is possible if it is not handled), its kind, and a concrete fix or rule.

Part 3. Claim checks. Give a verdict with reasoning on each:
1. "The spec's correctness argument (section 5.1) is sound in the four-node model, given its assumptions."
2. "With several owners, per-owner tickets kept as a vector in each slot keep the safety property."
3. "A relay may safely retry a refused write itself with a fresher ticket that it learned from the refusal." (Think about whether that value provably predates the moment the host sent the write.)
4. "The spec's section 13 implementation route for the relay (the subsystem passthrough option) can be used unchanged in the plan." (Check lib/nvmf/subsystem.c near "Only bdev_nvme namespaces can be added to a passthrough subsystem".)
5. "A stale write is only possible because several controller nodes are active for the same volume; with one active controller node and a fence at failover, the design would not need tickets."`,
  },
  {
    key: 'ticket-liveness',
    schema: ISSUES_SCHEMA,
    task: `
YOUR AREA: what the ticket design and the multi-active layout cost in refusals, retries, latency and throughput, and how a Linux host behaves, in the plan's topology (three controller nodes, all ANA optimized, round robin). Read the whole spec at ${SPEC} first. Check any SPDK behaviour you rely on in the source tree and cite it. Check whether a Linux kernel source tree is on this machine (look under /usr/src and under /home/yupeng/tasks) before you describe kernel behaviour; if there is none, describe it from your own knowledge and mark it from_memory_unverified.

1. Ticket freshness. For a write that arrives at a relay on (queue q, slot k), the ticket is the relay's last_seen value sampled when the previous completion was sent on that same slot of that same queue. Work through these workloads with explicit timelines and estimate how often a good write is refused, under the "standard" and the "linux" slot profiles, without and with the optional sources of section 6.3:
   (i) one thread that rewrites the same block again and again, each write waiting for the previous one (the tail block of a database log, a file system journal or superblock), round robin over 3 paths;
   (ii) random writes at queue depth 32 that do not overlap;
   (iii) a sequential overwrite stream;
   (iv) several threads whose writes sometimes overlap.
   Check this specific claim and try to refute it: "With round robin over two or more paths, a loop that rewrites the same block at queue depth 1 has every write refused once, because the ticket in the slot was sampled before the previous write, which went through another path, was accepted; only the retry, which finds the ticket refreshed by the refusal, is accepted." Consider how Linux picks block-layer tags (does it reuse the tag it just freed), how the round-robin and queue-depth IO policies choose a path, and whether the retry lands on the same queue and slot.
2. What the host does on a refusal, for each status in the spec's section 11 (Command Interrupted with ACRE; Internal Path Error): which path and slot the retry uses, the retry limit, and the worst cases (an IO error to the application; a busy loop) with three paths.
3. Do the optional R2T source or the TCP ACK source help workload (i) on a relay? Note that on a relay the "current value" is last_seen, which is itself old unless the relay has heard from the owner recently. Which fresher proofs are actually valid? (A value the relay learns after the command arrived does not predate the host's send.)
4. Cost on the owning node: every write does an interval-map lookup and insert under one lock per namespace, shared by all SPDK threads, although SPDK is built as one thread per core without locks. Estimate the contention and the memory for "a few million entries". Suggest better structures (for example one owning thread per slice with message passing).
5. The extra hop. With S slices on S nodes and round robin, (S-1)/S of the IOs go host -> relay -> owner -> disk nodes. Estimate the added latency and CPU against two simpler layouts: (A) one primary per pool, as dnv does today; (B) one primary per volume, with volumes spread over controller nodes and ANA optimized only on the volume's primary. Say what multi-active really buys: for throughput, and for availability when an owner dies (IOs for its slice stall on every path until a standby takes over; with striping, nearly every IO stream touches every slice within a few strips).
6. Failure behaviour seen by the host: an owner that is slow or dead; what a relay should return; what a Linux host does when every path returns a path error for the same IO (is there a retry limit; can it spin); whether the relay should hold IOs, or the nodes should change the ANA state, and for how long.
7. A measurement plan (the spec has a count_only mode) and the design changes you recommend.

Claim checks to give a verdict on:
1. The claim quoted in point 1.
2. "Multi-active with a relay hop gives more throughput for one volume than a single active controller node with the same total hardware."
3. "Multi-active removes the failover pause when a controller node dies."
4. "The optional ticket sources of section 6.3 remove most refusals on relays."`,
  },
  {
    key: 'ops-engineering',
    schema: ISSUES_SCHEMA,
    task: `
YOUR AREA: what it means in engineering and operations to ship an SPDK application as dnv's data plane and to carry changes to SPDK's source. Use the SPDK tree (docs under doc/, the build files, MAINTAINERS, CHANGELOG.md, deprecation.md, the Go RPC client under go/rpc, test/). Cite files.

Report as issues (each with severity and kind; use "operations" or "effort" where they fit), covering:
1. What a node needs: hugepages and memory (doc/memory.md, doc/system_configuration.md), cores and busy polling, privileges, kernel modules (vfio-pci, uio), running in VMs and containers, running without hugepages. What is the smallest practical footprint (cores, memory) of an NVMe-oF target with raid and lvol? dnv's test lab is ten small VMs (2 to 8 vCPUs, 3 to 7 GiB of memory each) on one desktop.
2. Interrupt mode instead of polling: which of the modules the plan needs support it (NVMe-oF TCP target, bdev_nvme over TCP, raid, lvol, aio/uring bdevs), and whether the docs call it experimental (doc/interrupt_mode.md, doc/nvmf_interrupt_mode.md, doc/nvme_interrupt_mode.md, doc/scheduler.md).
3. How a disk node reaches its disk: the userspace NVMe driver (whole device, taken away from the kernel) against an aio or io_uring bdev on a kernel block device, partition or file. dnv today accepts a whole disk or a partition, and loop files in its tutorials. Which bdev types support unmap, write zeroes and flush.
4. The process model: one application per node holds every pool. What stops when it crashes or is restarted for an upgrade; what is rebuilt automatically at start (lvstore examine, raid with superblock) and what must be replayed over JSON-RPC (NVMe-oF subsystems, listeners, bdev_nvme attachments); what drives restart time. Contrast with today: the kernel keeps serving IO while dnv's agent restarts or is upgraded.
5. The control interface: JSON-RPC, the Go client in go/rpc (what it covers, how complete it is), spdk_tgt against a custom application; how out-of-tree bdev modules and applications are built (doc/pkgconfig.md, test/external_code); which of the plan's changes can live in separate modules and which need patches to SPDK's own libraries (lib/nvmf, module/bdev/raid, lib/blob), which makes a fork.
6. Releases and stability: release cadence and LTS (doc/releases.md if present, README, CHANGELOG), what API and ABI stability SPDK promises, how internal headers change, the deprecation policy; what it costs to carry patches across releases. Look at how much the raid, nvmf and blob code changed across the releases recorded in CHANGELOG.md.
7. Testing: unit tests, functional tests for raid, lvol and nvmf, and fault-injection tools (the error bdev, the delay bdev, others) that could run the spec's test plan (delays, drops, stalls).
8. Observability and debugging tools.
9. Licences of SPDK and its bundled parts against dnv's MIT licence.
10. Maturity signals for the raid1 and lvol code: maintainers, the release in which raid1, the raid superblock and rebuild appeared, wording such as "experimental", open TODOs.
Also give claim checks with verdicts on:
1. "Changing SPDK source and shipping it with dnv is easier than depending on kernel features dnv cannot change."
2. "An SPDK data plane keeps today's property that IO continues while dnv's own programs restart."
3. "The plan's changes can be made without forking SPDK."`,
  },
  {
    key: 'prior-art',
    schema: ISSUES_SCHEMA,
    task: `
YOUR AREA: how comparable systems solved the same design points, so the reviewer can judge the plan against practice. First call ToolSearch to look for a web search or web fetch tool (try the queries "WebSearch", "web search", "fetch"). If you get one, use it and cite URLs in the evidence "file" field. If none is available, answer from your own knowledge and mark every such item from_memory_unverified. Never present memory as checked fact.

Cover, as issues (use the "analysis" field for what the other system does and "fix_or_rule_to_add" for the lesson for this plan):
a. OpenEBS Mayastor (SPDK based): replicas as lvols on per-disk pools, the nexus (its own code rather than SPDK raid1: why), how the nexus is made highly available (ANA, switch-over, fencing with NVMe reservations), full rebuild and partial (log-based) rebuild, which replica is trusted after a nexus crash, where thin provisioning and snapshots live, and whether more than one nexus is ever active for a volume.
b. Longhorn v2 data engine (SPDK raid1 plus lvol plus NVMe-oF): how it uses SPDK raid1, its known limits, its fast or delta rebuild work and whether that is upstream in SPDK (the tree under review, 26.09, has no bitmap code in module/bdev/raid), and whether Longhorn carries an SPDK fork.
c. The Ceph NVMe-oF gateway (SPDK based): ANA groups with one active gateway per group, why a namespace is not active on several gateways at once, how a failed gateway is fenced.
d. NVMe-oF storage with active/active access to one namespace through several controllers, and the stale or delayed write problem after a path change: is it a known, discussed problem (the NVMe 2.1 work on keep-alive and command quiesce time, TP4129; Linux patches for a delayed failover); does the Linux host retry at once on another path today.
e. What gives Ceph's three-replica pools and Mayastor's three-replica volumes their durability and consistency (Ceph: peering, the PG log, min_size, scrub, checksums; Mayastor: the control plane's replica state, rebuild), so the reviewer can say what "similar reliability and durability as ceph and openebs 3 replica" would demand from a design based on SPDK raid1.
f. Any public experience reports on SPDK raid1 or lvol in production (data loss bugs, rebuild behaviour, blobstore recovery time).
Claim checks to give a verdict on:
1. "Comparable SPDK-based systems expose one active controller per volume and use ANA plus fencing rather than active/active."
2. "SPDK raid1 as shipped gives durability similar to Ceph or Mayastor three-replica without added mechanisms."
3. "The stale write hazard on NVMe-oF path failover is a known problem that hosts do not yet solve."`,
  },
]

function buildPrompt(a) {
  return `You are one of six independent analysts helping a reviewer form an opinion on an architecture plan. Your area key is "${a.key}".
${PLAN}
${BACKGROUND}
${RULES}
${a.task}
Set "area" to "${a.key}" and "notes_file" to the path of your notes file if you wrote one.`
}

phase('Analyze')
const results = await parallel(AGENTS.map(a => () =>
  agent(buildPrompt(a), { label: a.key, phase: 'Analyze', schema: a.schema })))

const out = {}
AGENTS.forEach((a, i) => { out[a.key] = results[i] })
const missing = AGENTS.filter((a, i) => !results[i]).map(a => a.key)
if (missing.length) log('No result from: ' + missing.join(', '))
return out
