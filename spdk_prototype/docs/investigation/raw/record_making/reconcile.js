export const meta = {
  name: 'spdk-investigation-reconcile',
  description: 'Reconcile CORRECTIONS.md with the brief checkers\' lists, and fix the cross-brief issues the checkers found in briefs 01, 03, 05 and 08',
  phases: [{ title: 'Reconcile', detail: 'one agent on CORRECTIONS.md, one on four briefs' }],
}

const FOLDER = '/home/yupeng/tasks/distributed-nvme/move_to_spdk_investigation'
const SPDK = '/home/yupeng/tasks/dnv/distributed-nvme/spdk-26.09'

const COMMON = `
You work on a permanent investigation record in ${FOLDER}. It holds everything found on 2026-12-03 and 2026-12-04 about rebuilding the data plane of dnv (a distributed NVMe-oF storage system) on SPDK. Read ${FOLDER}/README.md and ${FOLDER}/METHOD.md first: they explain the layers (evidence/ is the ground truth and is never edited; topics/ holds eight briefs; CORRECTIONS.md lists every statement that a later check changed) and the tags ([checked], [read], [inferred], [estimate], [web], [memory]).

A checking round has just finished. One checker per brief and one for the top-level files ran at the same time, so the brief checkers compared against older versions of CORRECTIONS.md and of each other's briefs. Their full results are in ${FOLDER}/raw/record_making/check_briefs_result.json: for each brief, "changes_made", "found_not_changed" and "corrections_missing_from_top_level_file". The reviewer has since fixed CORRECTIONS.md rows A6 and A10 and the L1.4 line of part F, and added part G.

Rules:
- Every fact you add or change must be supported by the evidence files under evidence/. Check it there before you write it. You may read the SPDK tree at ${SPDK} to settle a point; then say "checked in the SPDK tree" with file and line.
- Plain English: short sentences, common words, one idea per sentence. Keep the style of the file you edit.
- Nothing was built or run. Never write as if something was tested or measured.
- Edit only the files named in your task, with the Edit tool. Do not touch evidence/, raw/, opinions/ or context/. Do not build or run anything. Do not change git state. Never touch virtual machines or libvirt.
`

const SCHEMA = {
  type: 'object',
  properties: {
    target: { type: 'string' },
    items_considered: { type: 'number' },
    already_covered: { type: 'number' },
    added_or_changed: {
      type: 'array',
      items: {
        type: 'object',
        properties: { where: { type: 'string' }, what: { type: 'string' }, source: { type: 'string' } },
        required: ['where', 'what', 'source'],
      },
    },
    rejected: {
      type: 'array',
      items: {
        type: 'object',
        properties: { item: { type: 'string' }, why: { type: 'string' } },
        required: ['item', 'why'],
      },
    },
    remaining_problems: { type: 'array', items: { type: 'string' } },
  },
  required: ['target', 'items_considered', 'already_covered', 'added_or_changed', 'rejected', 'remaining_problems'],
}

const CORR_TASK = `${COMMON}
YOUR TASK: make ${FOLDER}/CORRECTIONS.md complete. Edit only that file.

1. Read CORRECTIONS.md in full as it is now.
2. Take every item in "corrections_missing_from_top_level_file" of the eight brief checkers in raw/record_making/check_briefs_result.json (keys 01_spdk_raid to 08_custom_mirror_gate_and_layering; there are about 84 items). Skip the key "top-level": its list is what that checker already added.
3. For each item decide one of:
   - already covered: a row of parts A to D or G, an item of part E, or a line of part F already says it, with the right first statement and the right correction. Small differences of wording do not matter.
   - covered in part: the row exists but leaves out a source, a condition or a detail that the item gives. Extend that row (add the missing first-said place to its "first said" cell, or the missing condition to its "corrected to" cell). Do not renumber rows.
   - missing: add it. A statement that was wrong or incomplete goes into part A (corrected by round 2), part B (by round 3 or round 4) or part C (the reviewer's draft R), as a new row numbered after the last row of that part. A condition or detail that a re-check added to a claim it confirmed goes into part F as one line, under the file it comes from. A point where readers disagree and nothing settles it goes into part E. A premise of the author's own messages goes into part G (the reviewer wrote part G; check its pointers but keep its content).
   - wrong: the item itself is not supported by the evidence, or it is a design judgement rather than a correction. Do not add it; say why in "rejected".
4. Check each row you add or extend against the evidence files it names. The "first said" place must really say the first statement; the correction must really say what you write.
5. Points the reviewer asks you to make sure of (they come from the checkers' lists):
   - A22: add from the breaker's verdicts D2 that the term must change in etcd before the cut, so that the old owner's shrink of the in-sync set fails; and from D3 the two conditions for safety (a relay replaces its last-seen value on a term change instead of taking the larger one; start tickets are invalidated too).
   - A11: name the round 1 statements that rest on the old rule (ticket-safety all-paths-drop; ticket-liveness TL-07), and add Linux 7.3 from spot check S3 if it is not there.
   - The raid0 strip-crossing IO: raid0-shared's risk list says it is undefined behaviour in a release build; Q3a of the same report and raid0.c lines 95-99 show it is failed with an error.
   - B4: add raid1-io Q4 and its work list as a second first-said place.
   - The ticket spec's own statements that a check changed: section 17 "set enable_flush on B, C and D" (no flush passes an lvol, so the setting changes nothing in the plan's stack); section 3 "bdev_nvme resends failed IO after reconnect by default" (only under conditions, see re-check B1.2).
   - A Host ID needs no SPDK patch (re-check B1.5): name ticket-map A-n and ticket-safety leg-single-writer as first-said places too.
   - No bdev_nvme patch is needed under decision 1 (round 1 bdev-nvme X1-global-options and work list said one was).
   - The facts readers' "stopping host IO at the top idles every layer below" (module-api advice and Q5-lvstore): corrected by the integration attack (snapshot-vs-clone-writer, demotion-still-writes).
6. Keep the file's guide paragraph at the top true: it names parts A to G and what each holds.
Return: how many items you considered, how many were already covered, every row you added or extended (part, id, what, source), every item you rejected with the reason, and any problem you saw but could not fix.`

const BRIEF_TASK = `${COMMON}
YOUR TASK: fix the cross-brief problems that the checkers found in four briefs. Edit only ${FOLDER}/topics/01_spdk_raid.md, topics/03_spdk_nvmf_target_and_bdev_nvme.md, topics/05_linux_host_and_kernel_raid_designs.md and topics/08_custom_mirror_gate_and_layering.md.
Some of these may already have been fixed by the brief's own checker, which ran at the same time. For each point, first read the brief as it is now; fix only what is still wrong.

Brief 01:
- A sentence tagged [checked] with the pointer "(raid0-shared Q5c to Q8; plumbing-recheck T1.1 to T1.3)" also carries the admission module sketch, which comes from raid0-shared Q8 (basis inferred_from_source, confidence medium, never re-checked). Split it so that the Q8 part carries [inferred] with its own pointer. Look for any other sentence where a [checked] tag covers a part that no re-check confirmed.

Brief 03:
- Its "Not checked" section must not still say that nobody read whether a Connect refused by the duplicate-host policy carries the do-not-retry bit. Spot check S2 (evidence/round4_closing_checks/reviewer_spot_checks.md) settled it: over NVMe/TCP the refusal carries Internal Device Error with the bit clear, so a Linux host keeps trying.
- Memory per NVMe/TCP connection must read the same everywhere in the brief: an estimate of 0.65 to 0.9 MiB per queue pair; the 1.5 MiB in the ops report counts two queue pairs (raw/reader_notes/round1/ops-engineering.md section 1; nvmf-target Q11-limits-memory).

Brief 05:
- Its "Not checked" section must not still say that nobody read whether the duplicate-host refusal carries the do-not-retry bit (spot check S2 settled it).
- Where it says how many round 3 readers used the author's Linux 7.3 tree, the number is three: facts_mirror-needs (block/fops.c, dm-raid1.c, md-llbitmap.c), facts_module-api-and-suspend (dm.c) and attack_layering-and-shape-skeptic (device-mapper documentation). Check each in its evidence file before you write it.

Brief 08:
- If the brief says that some points are marked as "readers differ" in its open questions, the marks must be there. Each point where two evidence files disagree and nothing settles it must be stated as a choice, in the open questions or in the "Not checked" section.
- "A gate on the DN fences each CN" must not be listed as corrected (by module-limits) in one place and treated as an open disagreement in another. The evidence: facts_mirror-needs advises the gate; attack_spdk-integration-skeptic module-limits says a bdev module cannot see the sending host, so the per-CN fence must be the target's host list or namespace masking unless each CN gets its own gate bdev; facts_module-api-and-suspend notes that one gate bdev per CN is possible with a keyed shared claim that no in-tree module uses. CORRECTIONS.md part E treats it as open. Make the brief say the same.
- In section 6 (the patch list), a note "(metadata pages for 100 clusters, fixed at creation)" is garbled. Rewrite it from facts_blobstore-patches C8-growth and re-check L2.2.
- A sentence like "Growth by eight otherwise makes the scan eight times longer" is tagged [checked] with re-check L2.2, which does not say it. Its sources are facts_blobstore-patches C8-growth, attack_layering-and-shape-skeptic L10 and attack_spdk-integration-skeptic scan-sum-on-app-thread: re-tag and re-point it.
- "The reviews were open on 2026-12-02" must say that the state of the upstream reviews was read on the web on 2026-12-04 (their last update was between 2026-11-17 and 2026-12-02).
- A sentence like "Two skeptics ask for one controller for each pair of CN and DN" overstates: attack_spdk-integration-skeptic asks for it; attack_layering-and-shape-skeptic L5 does not choose (it offers one controller per DN with a per-side fence, or one per leg); facts_mirror-needs also advises one per DN. Make it exact.

For all four briefs: after your fixes, every pointer you touch must name an evidence file listed in the brief's "Where the evidence is" section, and every tag must follow the brief's own rule stated in its header.
Return every change (brief, what it said, what it says now, source), every point that was already fixed, and any problem left.`

phase('Reconcile')
const results = await parallel([
  () => agent(CORR_TASK, { label: 'reconcile:CORRECTIONS', phase: 'Reconcile', schema: SCHEMA }),
  () => agent(BRIEF_TASK, { label: 'fix:briefs-01-03-05-08', phase: 'Reconcile', schema: SCHEMA }),
])
return { corrections: results[0], briefs: results[1] }
