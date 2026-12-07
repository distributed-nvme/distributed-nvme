export const meta = {
  name: 'spdk-investigation-briefs',
  description: 'Write one corrected brief per topic of the SPDK investigation record, from the evidence files only',
  phases: [{ title: 'Write', detail: 'eight writers, one brief each, from the evidence files' }],
}

const FOLDER = '/home/yupeng/tasks/distributed-nvme/move_to_spdk_investigation'
const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'
const DNV = '/home/yupeng/tasks/distributed-nvme'

const COMMON = `
You are writing one brief of a permanent investigation record. The record lives in the folder ${FOLDER}.

WHAT THE RECORD IS
dnv (distributed-nvme) is a distributed NVMe-oF block storage system whose data plane is built from Linux kernel pieces today (md RAID1, dm-thin, dm-striped, dm-clone, nvmet). It is not released and has no users. Its author plans to rebuild the data plane on SPDK. On 2026-12-03 and 2026-12-04 a reviewer ran three rounds of investigation with many independent readers (AI agents) who read the SPDK 26.09.0 source, the Linux kernel source, dnv's own docs and web sources. Nothing was built or run. The author has now asked that everything found be kept in this folder, "so that in the future we can make decisions on top of what you have investigated and don't need to investigate them again".

The folder already holds:
- evidence/  : every reader's full report, one file each, every finding with source file, line numbers and a short quote. Four sub-folders: round1_spdk_source (8 reports), round1_context (6 reports), round2_verification (11 re-check and attack reports), round3_custom_modules (4 fact reports, 3 attack reports, and the draft that was attacked).
- context/author_messages.md : the author's three messages, word for word. context/ticket-admission-spec.md : the stale-write design the author referred to.
- opinions/ : the two opinions the reviewer gave the author, word for word.
- raw/ : the structured results as JSON, the readers' own working notes, two small models, and the scripts with the questions that were asked.
Your brief goes into topics/. It is the layer a future reader will read first for your topic: the corrected, final facts, in plain words, each with a pointer into evidence/.

WHO READS THE BRIEF
The project's author, and future AI sessions that know nothing of this investigation. They will make design decisions from your brief. They must be able to trust each sentence and to find its proof. They should not need to read the evidence files unless they want the code quotes.

THE AUTHOR'S DECISIONS OF 2026-12-04 (context/author_messages.md, message 2)
1. Serving one volume from several controller nodes at once ("multi-active") is set aside: "Forget the multi-active for now, we will evaluate it later." The ticket spec is parked with it. One cntlr (the primary) serves a pool; standbys take over on failure.
2. "We assume the DN drives have no cache at all": a completed write is durable; no flush path is planned.
3. "We hope to use more than one slice per volume in the CSI."
4. SPDK's built-in raid1 will not be used. A custom mirror bdev will be written as an out-of-tree module, learning from the Linux kernel's raid1 ("maybe use the new lockless way"), and it should give "the features a clone requires".
5. A second custom module: a pass-through with device-mapper style suspend and resume, which releases its base bdev while suspended.
6. A custom SPDK branch is acceptable where core code must change.
7. The kernel data plane need not be kept: "we can discard all we did current".
Still open: where thin provisioning lives (an lvol store on the controller node above the mirror, or thin lvols on the disk nodes under the mirror), and more; see the opinions.

dnv words to use: cntlr, primary, standby, CN (controller node), DN (disk node), pool, slice, leg (one copy of a slice's data), side (the part of a leg on one disk node), volume, host. Say "lvol store" for SPDK's lvstore.

RULES
1. Fidelity. Write only what the evidence files establish. Add no fact from your own memory. If two evidence files contradict each other and you must settle it, you may read the SPDK tree at ${SPDK} or dnv's docs under ${DNV}/doc; then say in the brief "checked while writing this brief" and give file and line.
2. Later rounds win. Round 2 re-checked round 1 claims and corrected some. Round 3 corrected more, and its attack reports corrected the reviewer's draft "R". Always state the corrected fact. List every correction in the brief's "Corrections" section: what was first said, what is true, where the correction is.
3. Say how each fact is known. End every fact with one tag:
   [checked]  read in source code and confirmed by a second, independent reader's re-check;
   [read]     read in source code or docs by one reader (or by several who agree, without a formal re-check);
   [inferred] reasoning from code that was read; not run;
   [estimate] a computed number, not measured; give the assumption;
   [web]      from a web source read during the investigation;
   [memory]   a reader's own knowledge, not checked.
   Nothing was built or run. Never write as if something was tested.
4. Pointers. After the tag give a short pointer to the evidence: a short file name and the item id, for example "(raid1-io Q2-order; re-check R1.2)". The last section of the brief maps the short names to file paths. A reader must be able to find the quote in under a minute.
5. Decisions. Say which facts matter under the author's decisions above and which matter only for options that are set aside. Do not drop the set-aside facts: label them.
6. Plain English. Short sentences. One idea per sentence. Simple, common words. Active voice. Define an SPDK or kernel term the first time you use it. No idioms, no arrows, no dashes used as punctuation, no labels of your own invention. Give numbers with their units. Do not use the readers' internal item numbers as if the reader knew them; a pointer in brackets is fine.
7. Structure of the brief, in this order:
   # <title>
   A table: what the brief covers; what it rests on (SPDK 26.09.0, Linux versions, dates); "nothing was built or run".
   ## In short            (5 to 12 bullets: what a decision-maker must know)
   ## Facts               (grouped under sub-headings; bullets; each with tag and pointer)
   ## What this means for the design   (requirements and consequences, under the author's decisions)
   ## Corrections         (first said, corrected to, where)
   ## Not checked, estimated, or to be measured
   ## Open questions for the author
   ## Where the evidence is   (short name = path, one per line)
8. Completeness over brevity, but no repetition. Every finding in your primary evidence files that bears on a design decision must be reflected. Length guide: 1,800 to 3,500 words unless your task says otherwise.
9. Write exactly one file, at the path given below, with the Write tool. Do not create, change or delete any other file. Do not build or run SPDK. Do not change git state. Never touch virtual machines or libvirt.
`

const SCHEMA = {
  type: 'object',
  properties: {
    path: { type: 'string' },
    words: { type: 'number' },
    in_short: { type: 'array', items: { type: 'string' } },
    corrections: {
      type: 'array',
      items: {
        type: 'object',
        properties: { first_said: { type: 'string' }, corrected_to: { type: 'string' }, where: { type: 'string' } },
        required: ['first_said', 'corrected_to', 'where'],
      },
    },
    contradictions_unresolved: { type: 'array', items: { type: 'string' } },
    notes_for_the_editor: { type: 'array', items: { type: 'string' } },
  },
  required: ['path', 'words', 'in_short', 'corrections', 'contradictions_unresolved', 'notes_for_the_editor'],
}

const E1 = 'evidence/round1_spdk_source/'
const E1C = 'evidence/round1_context/'
const E2 = 'evidence/round2_verification/'
const E3 = 'evidence/round3_custom_modules/'

const BRIEFS = [
  {
    key: '01_spdk_raid',
    title: 'SPDK\'s stock raid modules (raid1, raid0, concat): what they do, and why dnv will not use raid1',
    primary: [E1 + 'raid1-io.md', E1 + 'raid-assembly-rebuild.md', E1 + 'raid0-shared.md', E2 + 'spdk_raid1-durability.md', E2 + 'spdk_raid-assembly.md'],
    secondary: [E3 + 'facts_mirror-needs.md', E3 + 'facts_module-api-and-suspend.md', E3 + 'attack_spdk-integration-skeptic.md'],
    task: `Cover: how raid1 writes and when it acknowledges; when a failed member is recorded relative to the acknowledgement; the absence of bitmap, resync and scrub and what follows after an unclean stop; reads and read-error repair; timeouts; rebuild (scope, progress, throttle, errors); the superblock and assembly rules, including what happens when a member is missing (with the re-check's correction about workarounds); member management (slots, add, remove, replace, spare); resize; ownership and auto-examine; the defects the readers read in the error paths; maturity and what upstream tests do not cover. Then raid0 and concat: the mapping, the LBA 0 superblock probe on tenant data, error flattening, what happens when a member bdev disappears, growth, threads, identity of the exported namespace. From raid0-shared.md leave the ticket plumbing (per-IO side data, passthrough) to brief 07, with one line that points there. In "What this means for the design": the author decided to write a custom mirror; say what in stock raid is still useful as a model (for example how it quiesces, drops a member's channels and opens another base) and whether stock raid0 or concat can serve as the stripe or as a linear map under an lvol store, with the caveats.`,
  },
  {
    key: '02_spdk_lvol_blobstore',
    title: 'SPDK lvol and blobstore: thin provisioning, snapshots, recovery, growth, and the patches needed',
    primary: [E1 + 'lvol-core.md', E1 + 'lvol-features.md', E2 + 'spdk_lvol-write-path.md', E2 + 'spdk_lvol-load-growth-snapshot.md', E3 + 'facts_blobstore-patches.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_layering-and-shape-skeptic.md', E3 + 'facts_mirror-needs.md'],
    task: `Cover: the thin allocation path and what is durable before a write is acknowledged, including the window for a second write into a new cluster and the error paths; zeroing of new clusters and the tenant promise; flush (and the author's no-cache assumption); unmap; the unclean load: what is scanned, read counts for 1 TiB at 1 MiB and 4 MiB clusters and ratios 100 and 10, where it runs, and the correction that the scans of many stores add up on the one app thread; when a store is clean or unclean on disk; metadata sizing; the growth limit with its formula and examples; no owner record, auto-examine, loading only through examine and its limits; the metadata thread; what the store does on base errors, on a metadata write error, and at teardown with a dirty blob; a full store; snapshots and clones, the snapshot race and when a drain avoids it; external snapshot clones, inflate, shallow copy, set-parent; thick lvols; memory and limits. Give the patch list in its final, corrected form (unavoidable, advised, optional, not needed), with the upstream review numbers and the caveat that their state was read on the web. List the tests upstream does not have. This brief is the reference for anyone who puts an lvol store on a custom mirror, or thin lvols on disk nodes.`,
  },
  {
    key: '03_spdk_nvmf_target_and_bdev_nvme',
    title: 'SPDK NVMe-oF target and bdev_nvme initiator: identity, fencing, errors, timeouts, connections',
    primary: [E1 + 'nvmf-target.md', E1 + 'bdev-nvme.md', E2 + 'spdk_nvmf-fence-and-errors.md', E2 + 'spdk_bdev-nvme.md', E3 + 'facts_mirror-needs.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_mirror-protocol-breaker.md', E1 + 'ticket-map.md'],
    task: `Target side: what must match for several targets to serve one subsystem and how it is set; ANA states and what a state change does and does not do; the fence primitives (removing a host, hiding a namespace from a host, the duplicate-host policy, reservations): exactly what each guarantees, its conditions, its timeout behaviour, and that state is lost at restart; teardown and keep-alive; what status a host sees for each kind of failure and what a bdev module can and cannot choose; subsystem pause; live namespace changes and resize; security; limits and memory; threads; interrupt mode. Initiator side: what detects a silent target with defaults and with settings, including the correction about the synchronous read that can stall a thread; retry and resend; reconnect settings; adding a path at run time; host NQN and Host ID; queues, connections and their counts; what abort and reset really do; which status a mirror sees for each kind of leg failure and what it can and cannot tell apart; how a mirror learns a leg is back; unmap and write zeroes on the wire and what a read returns afterwards; IO size limits. In "What this means for the design": the fence procedure for a takeover, the settings to use for legs, one controller per pair of controller node and disk node against one per leg, and the host-kernel caveat about queueing when every path is inaccessible.`,
  },
  {
    key: '04_spdk_modules_quiesce_and_operations',
    title: 'Building dnv\'s own SPDK modules and application: the module API, quiesce, and operations',
    primary: [E3 + 'facts_module-api-and-suspend.md', E1C + 'ops-engineering.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E2 + 'prior-art-recheck.md', E2 + 'spdk_nvmf-fence-and-errors.md'],
    task: `Part one, the module API: how an out-of-tree bdev module with its own RPC methods is built and linked; which facilities are public and exported (list them with function names); what no module can do; what SPDK promises between releases and how the module-facing API has changed. Part two, quiesce and suspend: exactly what spdk_bdev_quiesce holds and lets pass, how the drain works, that it has no timeout and no cancel, the two defects read in the code, what reset, abort and unregister do meanwhile, where the queued IO structures come from; swapping a base under a registered bdev and what must be checked; what the layers around a hold do (an lvol store above, the NVMe-oF target above, a Linux host); an error mode; SPDK's own pause calls as an alternative. Part three, operations: what a node needs (hugepages, cores, polling), interrupt mode, how a disk node reaches its disk (userspace NVMe driver against aio and io_uring bdevs) and which IO types each supports, the process model and what stops at a restart, start-up order and startup-only options, auto-examine, releases and long-term-support versions (with the re-check's correction about 2025 and the current LTS), the Go RPC client, build and packaging, test and fault-injection tools, observability, licences, and how much of dnv is tied to the kernel data plane. Say plainly which SPDK release the facts were read on and which release the readers advise to pin.`,
  },
  {
    key: '05_linux_host_and_kernel_raid_designs',
    title: 'Linux as the host, and Linux md and dm as design sources for the custom mirror',
    primary: [E2 + 'linux-host-mechanics.md', E2 + 'linux-host-multipath.md', E3 + 'facts_kernel-raid-designs.md'],
    secondary: [E1C + 'ticket-liveness.md', E2 + 'prior-art-recheck.md', E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_mirror-protocol-breaker.md'],
    task: `Two parts. Part A, the Linux NVMe host (read at v7.0, cross-checked at 7.0.14 and 7.4-rc5): the default multipath policy and what each policy does on NVMe/TCP; what happens on a path error, on another retryable error, on a status with the do-not-retry bit, on a timeout; retry counts and delays; what the application finally sees; tags and command identifiers; the default IO scheduler rule; keep-alive, reconnect delay, controller loss and IO timeouts with their default values; what happens when no path is usable, and the difference between 7.0 and 7.4-rc5; how a second path is accepted or refused; ANA handling; the write-cache flag and when a Flush is sent; sizes that must match across paths. Where ticket-liveness.md (round 1, partly from memory) differs from the re-checks, the re-checks win; list those corrections. Part B, the kernel as design material: what "the new lockless way" is; the lockless bitmap's states, on-disk rule, fast path, cleaning, behaviour while degraded and after an unclean stop, its maturity and the fixes after v7.0; the classic bitmap and how md decides between catch-up and full recovery; md raid1's write path and what it does when a member fails, with and without failfast; reads during resync; resync and recovery; superblock fields and assembly; the device-mapper mirror target; dm-clone and the discard hazard; device-mapper suspend and resume; what maps to SPDK and what does not; which assembly rules are unsafe with remote legs; the licence facts. Mark clearly that the author set multi-active aside, so the ticket-age findings matter only if it is taken up again.`,
  },
  {
    key: '06_dnv_today_and_prior_art',
    title: 'dnv today (what the kernel data plane gives and costs), and how comparable systems are built',
    primary: [E1C + 'dnv-scope.md', E1C + 'dnv-arch.md', E1C + 'prior-art.md', E2 + 'prior-art-recheck.md'],
    secondary: [E3 + 'attack_layering-and-shape-skeptic.md'],
    task: `Part A, dnv today: how many of dnv's recorded limits the kernel data plane causes (the reader's counts and that they are one reader's classification); the named kernel-caused limits and data-loss cases, each in one or two sentences with its section in dnv's scope page; the kernel changes dnv waits for or works around; the limits that would stay with any data plane; then the checklist of mechanisms that dnv builds from kernel pieces today and that an SPDK design must provide again (device stacks, failover and fence order, leg consistency after a crash, leg repair, the periodic check, thin pools and growth, snapshots across slices, discard and flush, zeroing and the tenant promise, leg migration, clone and transfer, ending a host's connection, restart behaviour, sizes), each with what SPDK has or lacks as the reader stated it; the things the first plan did not mention; the size of the code tied to the kernel data plane. Part B, prior art: Mayastor, Longhorn v2, the Ceph NVMe-oF gateway, simplyblock and others as found; the ghost-write problem and the state of the NVMe and Linux work on it, with dates; what gives Ceph and Mayastor their durability; public reports on SPDK raid1 and lvol; all with the re-check's verdicts and corrections, and with [web] tags and the date the web was read. Add what the layering skeptic found on the web about how Mayastor and Longhorn handle snapshots when a replica is rebuilt.`,
  },
  {
    key: '07_multi_active_and_ticket_spec',
    title: 'Set aside: several active cntlrs for one volume, and the ticket spec against stale writes',
    primary: [E1 + 'ticket-map.md', E1 + 'raid0-shared.md', E1C + 'ticket-safety.md', E1C + 'ticket-liveness.md', E2 + 'spdk_ticket-plumbing.md', E2 + 'ticket-design-breaker.md'],
    secondary: [E2 + 'linux-host-mechanics.md', E2 + 'linux-host-multipath.md', E1C + 'prior-art.md', 'context/ticket-admission-spec.md'],
    task: `Start with a clear notice: the author set this aside on 2026-12-04; this brief keeps what was found so that it need not be found again when the option is taken up. Cover: the layout as the plan drew it and why it does not configure in stock SPDK (claims, error flattening, member removal, the LBA 0 probe); what it would buy and cost (availability, throughput, the extra hop with the reader's cost model marked as an estimate, host settings, the CSI one-slice point); the stale-write problem and that it is real; the ticket spec: that its argument holds in its own four-node model, the defects found inside that model, and where it does not fit the plan (one admission node against one per slice, the passthrough relay, admission below the stripe, the storage below being an lvol store on a mirror, the drop-all-hosts rule, the epoch); the code map: which functions and options the spec names exist in 26.09 and what is missing; the plumbing a ticket would need through the bdev stack, file by file, with the size estimate; the cost in refusals and retries, with the Linux facts as re-checked (tag reuse distance, retry rules, scheduler rule, the three path policies) and the corrections to the first analysis; the amended rules that were proposed and the schedules that still broke them; what the breaker could not break. End "What this means for the design" with two lists: what would have to be decided and built to revive multi-active, and which lessons apply to a single active cntlr as well (fencing of every earlier owner, reads, making legs equal, takeover order). Length up to 4,000 words.`,
  },
  {
    key: '08_custom_mirror_gate_and_layering',
    title: 'The custom mirror, the suspend (gate) module, clone, and where thin provisioning lives: design conclusions',
    primary: [E3 + 'facts_module-api-and-suspend.md', E3 + 'facts_mirror-needs.md', E3 + 'facts_kernel-raid-designs.md', E3 + 'facts_blobstore-patches.md', E3 + 'attack_mirror-protocol-breaker.md', E3 + 'attack_layering-and-shape-skeptic.md', E3 + 'attack_spdk-integration-skeptic.md', E3 + 'draft_recommendation_R_as_attacked.md', 'opinions/opinion_2_custom_modules.md'],
    secondary: [E2 + 'ticket-design-breaker.md', 'raw/mirror_label_model/results.txt', 'raw/mirror_label_model/model.py'],
    task: `This is the design brief for the path the author chose. The reviewer wrote a draft recommendation "R" (in draft_recommendation_R_as_attacked.md), three skeptics attacked it, and the reviewer then gave opinion 2. Your brief records the design as corrected by the attacks. It must be complete enough that someone can start a design document from it. Cover, in this order:
(1) What the brief builds on: the author's decisions.
(2) The custom mirror. That it can live out of tree and what that costs. The design sources and what to take from each. The data-path rules: write to all in-sync legs and wait for all; the dirty mark before data; what happens when a leg fails; reads; why early acknowledgement is impossible; how a stuck leg IO is ended and what that costs; which statuses the mirror sees. The label and start rules in their corrected form: every rule the protocol breaker asked for (which labels count, never fewer than two in-sync legs in a label, the grant for one leg as an etcd record, the count of fenced legs needed for n legs and minimum m, unique label keys, record then acknowledge for shrinking and growing, re-use of a leg only after its old connection is gone, the region map per leg or no clearing while a leg is out, the order in the lock-free path, sync before serve after an unclean stop, the lease as one verdict for the primary, a failed held write, the disk node storing the admitted term). Give each of the twelve breaking schedules in two or three sentences with the rule that closes it. Say exactly what the small model covers and does not cover, and where it is. Unmap and write zeroes. Leg header and alignment. Threads and controllers. Membership change as one in-process operation.
(3) The suspend (gate) module. What SPDK already provides, the limits of quiesce, and the corrected design: on top of a volume a queue owned by the module, with a deadline and an action for every hold, a rule for failures from below, a state with no base, an error mode and what statuses reach a host; under an lvol store no hold RPC but one in-process swap with checks and rollback; the option of a gate on the disk node in front of each side against the target's own host list and namespace masking. What a module cannot do.
(4) Clone and migration: why clone features stay out of the mirror, the separate clone module and its two fixes, its costs, leg migration as a rebuild, the hold that must also drain the clone's copier.
(5) Where thin provisioning lives: the two shapes, compared point by point with the skeptic's numbers marked as estimates, the conditions under which each is the better choice, the reviewer's lean, pools shared by many volumes as a mode, and what several slices buy and cost.
(6) The SPDK patch list in its final corrected form, per shape.
(7) Procedures: bring-up of a slice on a new primary, takeover order, teardown of a deposed primary against a planned handover, growth, and the host-kernel caveat about ANA.
(8) Sizing: objects, channels, connections, memory and the bdev IO pool for the example node, as estimates.
(9) What the drives must do beyond having no cache.
(10) Order of work and the first tests.
Then the standard sections. In "Corrections" list every point where the draft R was wrong and what replaced it. Length 4,000 to 6,000 words.`,
  },
]

function prompt(b) {
  return `${COMMON}
YOUR BRIEF
Title: ${b.title}
Write it to: ${FOLDER}/topics/${b.key}.md

Primary evidence files (read each in full; paths are relative to ${FOLDER}):
${b.primary.map(p => '- ' + p).join('\n')}
Secondary evidence files (read the parts that bear on your topic):
${b.secondary.map(p => '- ' + p).join('\n')}
You may read any other file in the folder if you need it.

WHAT TO COVER
${b.task}

When the file is written, return: its path, its word count, your "In short" bullets, the corrections you listed, any contradiction between evidence files that you could not settle, and notes for the editor (anything you were unsure how to state).`
}

phase('Write')
const results = await parallel(BRIEFS.map(b => () =>
  agent(prompt(b), { label: 'brief:' + b.key, phase: 'Write', schema: SCHEMA })))

const out = {}
BRIEFS.forEach((b, i) => { out[b.key] = results[i] })
const missing = BRIEFS.filter((b, i) => !results[i]).map(b => b.key)
if (missing.length) log('No brief from: ' + missing.join(', '))
return out
