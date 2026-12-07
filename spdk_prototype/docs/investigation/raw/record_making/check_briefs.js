export const meta = {
  name: 'spdk-investigation-check',
  description: 'Resumed check: each brief of the SPDK investigation record against its evidence files, fix clear errors, and the top-level files',
  phases: [{ title: 'Check', detail: 'eight brief checkers and one checker for the top-level files' }],
}

const FOLDER = '/home/yupeng/tasks/distributed-nvme/move_to_spdk_investigation'
const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'

const COMMON = `
You are an independent checker for a permanent investigation record in the folder ${FOLDER}.

WHAT THE RECORD IS
dnv (distributed-nvme) is a distributed NVMe-oF block storage system. Its author plans to rebuild its data plane on SPDK. On 2026-12-03 and 2026-12-04 a reviewer ran an investigation with many independent readers (AI agents) who read SPDK 26.09.0, the Linux kernel, dnv's docs and web sources. Nothing was built or run. The author asked that everything found be kept in this folder so that future decisions can rest on it without investigating again.
Layers of the folder: evidence/ (every reader's full report, generated from the raw results, never edited: the ground truth of what was found); topics/ (eight briefs written yesterday by writers from the evidence files: the corrected facts in plain words, each with a tag and a pointer); top-level files (README.md, SUMMARY.md, DECISIONS.md, CORRECTIONS.md, TO_MEASURE.md, METHOD.md) written by the reviewer; opinions/ and context/ (word-for-word copies); raw/.
People will make design decisions from the briefs without reading the evidence. A wrong sentence in a brief is therefore worse than a missing one, and a missing design-relevant fact is worse than a long brief.

THE FOLDER'S RULES FOR A BRIEF
- Every fact ends with one tag and a pointer into evidence/.
  [checked]  read in source code and confirmed by a second, independent reader: a round 2 re-check verdict that confirms it (also a "partly correct" verdict whose correction text states the fact as the brief states it), or a second reader who read the same code and agrees. A brief may apply a stricter rule and say so in its header; never raise a tag above what the evidence supports.
  [read]     read in source code or docs by one reader.
  [inferred] reasoning from code that was read; not run.
  [estimate] a computed number, not measured, with its assumption.
  [web]      from a web source read during the investigation.
  [memory]   a reader's own knowledge, not checked.
- Later rounds win: round 2 corrected round 1; round 3 corrected more; the round 3 attack reports corrected the reviewer's draft "R"; round 4 (evidence/round4_closing_checks/reviewer_spot_checks.md) settled three loose ends. A brief must state the corrected fact and list the correction.
- Nothing was built or run. No sentence may read as if something was tested. The only things that were run are two small models under raw/.
- Plain English: short sentences, common words, terms defined at first use, no labels the reader cannot know.
- The author's decisions of 2026-12-04 are numbered 1 to 7 in ${FOLDER}/DECISIONS.md. Use that numbering.

SHARED FACTS THAT MUST READ THE SAME IN EVERY BRIEF THAT STATES THEM
(a) The author's second custom module has several names in the evidence: suspend module, gate, switch, pass-through, dnv_switch. A brief may use one name, but its header table must say once that these names mean the same module.
(b) The time of an unclean lvol store load was never measured. Three assumptions exist: 0.2 to 0.3 ms per read (round 1), 100 microseconds per read (round 3), and 2 to 5 microseconds of app-thread work per page, summed over all stores of the process because every store loads on the one app thread (round 3 attacks). The reads of different stores overlap; it is the per-page thread work that adds up. No single time may stand as a fact.
(c) Linux when every path is ANA-blocked and the controllers are live: 7.0 queues IO without limit [checked]; 7.3 has the same rule (spot check S3, read by the reviewer in the author's 7.3 tree); mainline at 7.4-rc5, read on 2026-12-04, fails the IO at once. Which release first carries the new rule is not known.
(d) A Connect that SPDK's duplicate-host policy refuses carries status Internal Device Error with the do-not-retry bit clear over NVMe/TCP, so a Linux host keeps trying after each reconnect delay (spot check S2). Not run against a real host.
(e) Creating a stock raid reads block 0 of every new member for a raid superblock whatever the superblock option says; a valid superblock of another raid makes the create fail (round 1 reader plus spot check S1, so two readers; the tenant case was not run).
(f) One page of the blobstore's used-cluster bitmap covers 32,728 clusters, not 32,768.
(g) The ops report's sentence "bdev_nvme does not reconnect by default" is wrong: with defaults a failed controller is retried again and again without back-off (round 1 bdev-nvme Q2; re-check B1.2).
(h) Memory per NVMe/TCP connection on a target is an estimate of 0.65 to 0.9 MiB per queue pair; the figure 1.5 MiB in the ops report counts two queue pairs.

A FIRST CHECKING ROUND WAS STOPPED
This check ran once before, on 2026-12-04 from 20:20 to 22:04, and the author stopped it before any checker finished. Those checkers had already edited briefs 01 and 03 to 08 and the top-level files README.md, SUMMARY.md, DECISIONS.md and METHOD.md. Brief 02, CORRECTIONS.md and TO_MEASURE.md were not changed. Nobody reviewed those edits, and some may be half done: a section rewritten in part, a pointer without its item, a list cut off, a sentence left between two versions. Treat every sentence as unchecked, whoever wrote it, and finish the job.
README.md has a section "Unfinished: the checking of the briefs" that the reviewer wrote after the stop. Leave that section exactly as it is. The reviewer will update it when this check is done.

WHAT TO DO
1. Read the brief in full. Read its primary evidence files in full, the secondary ones where the brief points into them, ${FOLDER}/CORRECTIONS.md, and ${FOLDER}/evidence/round4_closing_checks/reviewer_spot_checks.md.
2. Check every fact in the brief:
   - Pointer: the file and the item id exist, and that item really is the source.
   - Meaning: the brief says no more and no less than the evidence. Watch for dropped conditions, for "always" and "never" that the evidence does not carry, for numbers without their assumption, and for a reader's inference stated as read.
   - Tag: right under the rules above.
   - Corrections: nothing that a later round changed is stated in its old form.
   - Not run: no sentence implies a test or a measurement.
3. Check completeness: go through each primary evidence file item by item and ask whether a design-relevant finding is missing from the brief. Add what is missing, with tag and pointer, in the fitting section.
4. Check the brief against itself (contradictions) and against the shared facts (a) to (h).
5. Fix what is clear, directly in the brief, with the Edit tool: a wrong or missing pointer, a wrong tag, a sentence that says more or less than the evidence, a superseded statement, a missing finding, a sentence that is hard to understand. Keep the brief's structure and its plain style. Do not delete true content and do not shorten for length. If two evidence files contradict each other and it matters, you may read the SPDK tree at ${SPDK} to settle it; say so in the brief with file and line.
6. Do not change design judgements or the author's decisions. Report them.
7. Edit only the file or files named in your task. Do not touch evidence/, raw/, opinions/ or context/. Do not build or run SPDK. Do not change git state. Never touch virtual machines or libvirt.
Return a careful account: every change you made (what it said, what it says now, why, with the evidence item), what you found but did not change, your counts, and your verdict on whether a decision-maker can rely on the brief now.
`

const SCHEMA = {
  type: 'object',
  properties: {
    target: { type: 'string' },
    facts_checked: { type: 'number' },
    changes_made: {
      type: 'array',
      items: {
        type: 'object',
        properties: {
          kind: { type: 'string', enum: ['pointer', 'tag', 'misstatement', 'superseded', 'missing_finding', 'not_run_wording', 'clarity', 'consistency', 'other'] },
          was: { type: 'string' },
          now: { type: 'string' },
          why: { type: 'string' },
        },
        required: ['kind', 'was', 'now', 'why'],
      },
    },
    found_not_changed: { type: 'array', items: { type: 'string' } },
    corrections_missing_from_top_level_file: { type: 'array', items: { type: 'string' } },
    verdict: { type: 'string' },
    words_after: { type: 'number' },
  },
  required: ['target', 'facts_checked', 'changes_made', 'found_not_changed', 'corrections_missing_from_top_level_file', 'verdict', 'words_after'],
}

const E1 = 'evidence/round1_spdk_source/'
const E1C = 'evidence/round1_context/'
const E2 = 'evidence/round2_verification/'
const E3 = 'evidence/round3_custom_modules/'

const BRIEFS = [
  {
    key: '01_spdk_raid',
    primary: [E1 + 'raid1-io.md', E1 + 'raid-assembly-rebuild.md', E1 + 'raid0-shared.md', E2 + 'spdk_raid1-durability.md', E2 + 'spdk_raid-assembly.md'],
    secondary: [E3 + 'facts_mirror-needs.md', E3 + 'facts_module-api-and-suspend.md', E3 + 'attack_spdk-integration-skeptic.md'],
    extra: `Apply shared fact (e): the superblock probe is now read by two readers; point to the spot check S1 beside the round 1 item. The writer left out some findings as low value (for example: any bdev added to a configuring superblock array counts as in sync; the null-bdev placeholder for a spare slot; guards that are only asserts). Add those that a designer of a custom mirror or a user of stock raid0 or concat could trip over, one line each.`,
  },
  {
    key: '02_spdk_lvol_blobstore',
    primary: [E1 + 'lvol-core.md', E1 + 'lvol-features.md', E2 + 'spdk_lvol-write-path.md', E2 + 'spdk_lvol-load-growth-snapshot.md', E3 + 'facts_blobstore-patches.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_layering-and-shape-skeptic.md', E3 + 'facts_mirror-needs.md'],
    extra: `Apply shared facts (b) and (f). Check the patch list line by line against facts_blobstore-patches.md (items C1 to C9, UPSTREAM-open-changes, FORK-boundary, LIST) and against the corrected list at the end of attack_spdk-integration-skeptic.md ("Corrected list of unavoidable SPDK patches"). Check the growth formula and its worked examples against re-check L2.2. Check every read count against C2-read-counts. The writer left out upstream issues 3710 and 3940 (an lvol store on stock raid1 hangs) and the Mayastor import-time figure; add them where they bear on putting an lvol store on a mirror, tagged [web].`,
  },
  {
    key: '03_spdk_nvmf_target_and_bdev_nvme',
    primary: [E1 + 'nvmf-target.md', E1 + 'bdev-nvme.md', E2 + 'spdk_nvmf-fence-and-errors.md', E2 + 'spdk_bdev-nvme.md', E3 + 'facts_mirror-needs.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_mirror-protocol-breaker.md', E1 + 'ticket-map.md'],
    extra: `Apply shared facts (c), (d), (g) and (h). The brief lists "whether the refused Connect carries the do-not-retry bit" as not checked: replace that with the result of spot check S2. State clearly the two shapes that the evidence does not reconcile: one controller per leg with one listener per leg (protocol attack O2) against one controller per pair of controller node and disk node with a per-side fence by namespace masking (integration attack); keep it as an open question and point to DECISIONS.md O4. The brief says a conditional patch to the target may be needed for ANA "change"; make sure it says for which hosts.`,
  },
  {
    key: '04_spdk_modules_quiesce_and_operations',
    primary: [E3 + 'facts_module-api-and-suspend.md', E1C + 'ops-engineering.md'],
    secondary: [E3 + 'attack_spdk-integration-skeptic.md', E2 + 'prior-art-recheck.md', E2 + 'spdk_nvmf-fence-and-errors.md'],
    extra: `Apply shared facts (a), (b), (g) and (h). Check the release and long-term-support statements against re-check P9 and against the integration attack's item lts-pin (the fence calls arrived in 26.05; the LTS on 2026-12-04 was 26.01; 26.09 is not an LTS). Check every function name in the list of public facilities against facts_module-api-and-suspend.md.`,
  },
  {
    key: '05_linux_host_and_kernel_raid_designs',
    primary: [E2 + 'linux-host-mechanics.md', E2 + 'linux-host-multipath.md', E3 + 'facts_kernel-raid-designs.md'],
    secondary: [E1C + 'ticket-liveness.md', E2 + 'prior-art-recheck.md', E3 + 'attack_spdk-integration-skeptic.md', E3 + 'attack_mirror-protocol-breaker.md'],
    extra: `Apply shared facts (c) and (d): add the 7.3 result of spot check S3 to the no-usable-path fact, and the host side of spot check S2 (Linux stops reconnecting only when a Connect fails with the do-not-retry bit, or for key errors, or when the reconnect count is used up; linux-7.3 fabrics.c 590 to 602). The writer says tag use differs from sibling briefs: make the tags follow the folder rule above and say in the header which rule is applied. Check each state and event of the lockless bitmap, and each fix after v7.0, against facts_kernel-raid-designs.md.`,
  },
  {
    key: '06_dnv_today_and_prior_art',
    primary: [E1C + 'dnv-scope.md', E1C + 'dnv-arch.md', E1C + 'prior-art.md', E2 + 'prior-art-recheck.md'],
    secondary: [E3 + 'attack_layering-and-shape-skeptic.md'],
    extra: `Check every count the writer derived (limit groups, mechanisms mentioned, code sizes) by counting in the evidence files. Check every prior-art statement against the re-check verdicts P1 to P10 and their corrections. Keep [web] tags and the dates the web was read. dnv's own lab numbers are dnv's measurements, taken from its docs; make sure the brief says so and does not present them as measured by this investigation.`,
  },
  {
    key: '07_multi_active_and_ticket_spec',
    primary: [E1 + 'ticket-map.md', E1 + 'raid0-shared.md', E1C + 'ticket-safety.md', E1C + 'ticket-liveness.md', E2 + 'spdk_ticket-plumbing.md', E2 + 'ticket-design-breaker.md'],
    secondary: [E2 + 'linux-host-mechanics.md', E2 + 'linux-host-multipath.md', E1C + 'prior-art.md', 'context/ticket-admission-spec.md'],
    extra: `The writer was held to 4,000 words and cut design-relevant findings to fit. The cap is lifted: completeness comes first for this record, because the option is set aside and nobody should have to find these things again. Restore, each with tag and pointer: the reset fan-out through raid0; the latency and CPU cost model with its assumptions; the cost of the admission index and lock, and the better structures proposed; the optional ticket sources and why they do not help on a relay; the figures for several writers on one block; the relay that cannot hold IO with the retry count at 0 and the owner-loss rule that was proposed; the paths that go round the hooks (abort, fused commands, zero copy, transport-made completions); slot-table memory; the "64 bits plus epoch" gap in a completion; the past ceph-nvmeof exception; the error an application finally sees (EREMOTEIO); the difference between kernels when no path is usable (shared fact c). List the design attack's amended rules A1 to A11 in short, then each of its nine breaking schedules in two or three sentences with its missing rule, then the ten rules (a) to (j) it asked for. Brief 01 says this brief holds, in full, the admission module sketch, the single identity exported by several nodes, and the move of a slice by a second bdev_nvme path: give each a short paragraph. Apply shared facts (c), (d), (e). Keep the notice at the top that the author set this aside on 2026-12-04.`,
  },
  {
    key: '08_custom_mirror_gate_and_layering',
    primary: [E3 + 'facts_module-api-and-suspend.md', E3 + 'facts_mirror-needs.md', E3 + 'facts_kernel-raid-designs.md', E3 + 'facts_blobstore-patches.md', E3 + 'attack_mirror-protocol-breaker.md', E3 + 'attack_layering-and-shape-skeptic.md', E3 + 'attack_spdk-integration-skeptic.md', E3 + 'draft_recommendation_R_as_attacked.md', 'opinions/opinion_2_custom_modules.md'],
    secondary: [E2 + 'ticket-design-breaker.md', 'raw/mirror_label_model/results.txt', 'raw/mirror_label_model/model.py'],
    extra: `This is the brief that design work will start from. Check with the greatest care: (1) each of the twelve breaking schedules and its closing rule against attack_mirror-protocol-breaker.md, and the four schedules of each other attack report; (2) every rule in the mirror section against the breaker's objections O1 to O9 and its "recommended changes" list, so that no rule is missing or softened; (3) the statement of what the small model covers, against results.txt and the header of model.py; (4) the patch list against facts_blobstore-patches.md (LIST) and the integration attack's corrected list, per shape; (5) the comparison of the two shapes and the reviewer's lean against opinion 2 and the layering attack, with every number marked as an estimate; (6) the corrections table against CORRECTIONS.md part C, row by row. Apply shared facts (a), (b), (c), (d). Where the brief leaves detail to briefs 02, 03, 04 or 05 (bdev_nvme settings, the small optional lvol patches, the configuration-only settings, the NOMEM hand-back as a hold mechanism), add a cross-reference by file name. The writer lists ten contradictions between evidence files that nothing settles: make sure each stands in the brief's open questions or its "not checked" section, worded so that a designer sees the choice.`,
  },
]

function briefPrompt(b) {
  return `${COMMON}
YOUR TASK
Check and fix this one brief: ${FOLDER}/topics/${b.key}.md
Primary evidence files (paths relative to ${FOLDER}; read each in full):
${b.primary.map(p => '- ' + p).join('\n')}
Secondary evidence files:
${b.secondary.map(p => '- ' + p).join('\n')}
Special points for this brief:
${b.extra}
In "corrections_missing_from_top_level_file" list every correction that this brief records, or that you found, and that ${FOLDER}/CORRECTIONS.md does not have; one sentence each: what was first said and where, what is true, where the correction is. Set "target" to "topics/${b.key}.md".`
}

const TOP_PROMPT = `${COMMON}
YOUR TASK
Check and fix the six top-level files, which the reviewer wrote: ${FOLDER}/README.md, SUMMARY.md, DECISIONS.md, CORRECTIONS.md, TO_MEASURE.md and METHOD.md. You may edit only these six.
Start with CORRECTIONS.md and TO_MEASURE.md, which the stopped round did not reach. Then check the other four again, including what the stopped checker changed in them. In README.md leave the section "Unfinished: the checking of the briefs" untouched.
1. Every factual statement in them must be supported by an evidence file, or by a brief that points to one. Check each. Where a top-level file says a brief holds something ("topics/02"), open the brief and make sure it does.
2. METHOD.md gives counts (readers per round, claims tested, verdicts, objections, schedules). Recount them from ${FOLDER}/raw/results_json/*.json and from the evidence files, and fix any that are wrong.
3. DECISIONS.md part 1 quotes the author. Compare each quote with ${FOLDER}/context/author_messages.md, letter for letter. Check that each "what follows" is supported. Check that every open item of part 2 is really open in the evidence, and that the options are stated fairly.
4. CORRECTIONS.md: for each row, open the place where the statement was first made and the place of the correction, and check both. Then go through every evidence file under evidence/round2_verification/ and evidence/round3_custom_modules/ and through evidence/round4_closing_checks/reviewer_spot_checks.md, and through the "Corrections" section of each brief under topics/, and add what CORRECTIONS.md lacks: a correction of a fact goes into the fitting part as a new row; a refinement that a re-check added to a confirmed claim goes into a new part F ("Refinements that the re-checks added to confirmed claims"), one line each with its place; a point where readers disagree and nothing settles it goes into part E. Add the three spot checks S1 to S3 where they change or settle something. Add the shared facts (f), (g) and (h) if they are missing.
5. TO_MEASURE.md: each item must come from the evidence. Go through the "Questions the reader could not settle" and the test advice of every evidence file and add tests or measurements that are missing. Do not invent any.
6. SUMMARY.md and README.md: check each line against the briefs and the evidence. They must stay short.
7. Apply the shared facts (a) to (h) wherever these files touch them.
Keep the plain style. In "corrections_missing_from_top_level_file" list what you added to CORRECTIONS.md. Set "target" to "top-level files".`

phase('Check')
const thunks = BRIEFS.map(b => () => agent(briefPrompt(b), { label: 'check:' + b.key, phase: 'Check', schema: SCHEMA }))
thunks.push(() => agent(TOP_PROMPT, { label: 'check:top-level', phase: 'Check', schema: SCHEMA }))
const results = await parallel(thunks)

const out = {}
BRIEFS.forEach((b, i) => { out[b.key] = results[i] })
out['top-level'] = results[BRIEFS.length]
const missing = Object.keys(out).filter(k => !out[k])
if (missing.length) log('No result from: ' + missing.join(', '))
return out
