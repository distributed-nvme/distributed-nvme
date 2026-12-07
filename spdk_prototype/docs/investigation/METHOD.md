# How this investigation was done, and how far to trust it

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](README.md).

## What was done

A reviewer (an AI session working for dnv's author) ran three rounds on 2026-12-03 and
2026-12-04, and made three closing spot checks (round 4) on 2026-12-04. In each of the three
rounds, independent readers (AI agents with no shared context) were given written questions.
Each reader read source code or documents and returned findings with the file, the line
numbers and a short quote. The exact questions are in `raw/workflow_scripts/`.

| Round | When | Readers | What they did | Files |
|---|---|---|---|---|
| 1, SPDK source | 2026-12-03 | 8 | Read SPDK 26.09.0: raid1, raid assembly and rebuild, raid0, blobstore and lvol, lvol features, the NVMe-oF target, the ticket spec's code map, bdev_nvme | `evidence/round1_spdk_source/` |
| 1, context | 2026-12-03 | 6 | Read dnv's own docs for its limits and mechanisms; analysed the ticket spec for safety and for cost; read SPDK's docs for operations; searched the web for prior art | `evidence/round1_context/` |
| 2, re-check of SPDK claims | 2026-12-04 | 7 | Took 39 claims from round 1 and tried to refute each by reading the code again | `evidence/round2_verification/spdk_*.md` |
| 2, second re-check | 2026-12-04 | 4 | Read the Linux host driver for 15 claims; tried to break the amended ticket design; re-checked 10 prior-art facts on the web | `evidence/round2_verification/` (the other four files) |
| 3, facts | 2026-12-04 | 4 | For the author's follow-up: the module API and quiesce, what a mirror needs, the kernel's md and dm designs, the blobstore patches | `evidence/round3_custom_modules/facts_*.md` |
| 3, attack | 2026-12-04 | 3 | Attacked the reviewer's draft design before it was sent | `evidence/round3_custom_modules/attack_*.md` |
| 4, closing checks | 2026-12-04 | the reviewer | Read a few lines of SPDK 26.09.0 and of the author's Linux 7.3 tree to settle three loose ends that the writers of the briefs had pointed out (S1, S2, S3) | `evidence/round4_closing_checks/reviewer_spot_checks.md` |

That is 14 readers in round 1, 11 in round 2 and 7 in round 3: 32 reports, each in its own
file. `evidence/round3_custom_modules/` holds an eighth file, the reviewer's draft that the
three attackers were given.

The reviewer also read key code paths directly (the raid1 write and eviction path, the
assembly condition, the blobstore allocation path and the recovery scan) and wrote the two
opinions in `opinions/`.

The briefs under `topics/` were written from the evidence files by separate writers (AI
agents) on 2026-12-04. The six top-level files were written by the reviewer. Then one checker
for each brief and one for the top-level files compared every statement with the evidence,
fixed what was wrong and added what was missing; the top-level checker also recounted the
numbers below from `raw/results_json/` and completed `CORRECTIONS.md` (parts A to F) and
`TO_MEASURE.md`. Last, one agent reconciled `CORRECTIONS.md` with the corrections that the
brief checkers had found, and another fixed the points where the briefs disagreed with each
other. The reviewer added part G of `CORRECTIONS.md`. Every step's instructions and returned
results are in `raw/record_making/`; `README.md` says what the check covered.

## The results of the re-checks

- SPDK claims (round 2): 39 tested. 33 confirmed, 6 confirmed in part with a correction, none
  refuted.
- Linux host claims: 15 tested. 7 confirmed, 8 confirmed in part with a correction.
- Prior-art facts: 10 tested. 9 confirmed, 1 confirmed in part.
- Claims about the ticket design as a round 1 reader amended it: 5 tested. 1 confirmed, 4
  confirmed in part. The same reader found 9 schedules that break the amended design.
- In all, round 2 tested 69 claims: 50 confirmed, 19 confirmed in part, none refuted. Many
  "confirmed" verdicts still add a condition or a detail. Those are listed in
  `CORRECTIONS.md`, part F.
- The reviewer's draft design of round 3: three skeptics raised 44 objections and 20 breaking
  schedules. The mirror-protocol breaker raised 9 objections and 12 schedules, the layering
  skeptic 16 and 4, the SPDK-integration skeptic 19 and 4. The corrected design is in
  `topics/08_custom_mirror_gate_and_layering.md`.
- Round 4: the three spot checks confirmed one round 1 finding that only one reader had made
  (S1), settled one point that no reader had read (S2), and showed that Linux 7.3 still has
  the 7.0 rule for IO when no path is usable (S3).

Round 1 also holds 15 "claim checks", in four of the six context reports. They test claims
of the plan and of the ticket spec, not findings of a reader: 4 held, 6 held in part, 5 were
refuted (for example "SPDK raid1 as shipped gives durability similar to Ceph or Mayastor",
and "the plan's changes can be made without forking SPDK").

All counts in this section were recounted from `raw/results_json/` on 2026-12-04.

Every correction is listed in `CORRECTIONS.md`.

## How to read the confidence words

Readers marked the basis of each finding:

- `verified_in_source`: the reader read the code or text that decides the point.
- `inferred_from_source`: it follows from what was read, with a reasoning step.
- `from_memory_unverified`: the reader's own knowledge, not checked.
- `not_found`: searched for and not found; the finding says what was searched.

Re-check verdicts: `confirmed`, `partly_correct` (the correction says what is wrong or
missing), `refuted`, `cannot_tell`.

No verdict in the record is `refuted` or `cannot_tell`.

The briefs under `topics/` end each fact with a shorter tag and a pointer into `evidence/`:

- `[checked]`: read in source code and confirmed by a second, independent reader. That is a
  round 2 verdict that confirms the fact (or a "partly correct" verdict whose correction
  states the fact as the brief states it), or a second reader who read the same code and
  agrees. Some briefs apply a stricter rule and say so in their header.
- `[read]`: read in source code or documents by one reader.
- `[inferred]`: reasoning from code that was read; not run.
- `[estimate]`: a computed number, not measured, with its assumption.
- `[web]`: from a web source read during the investigation.
- `[memory]`: a reader's own knowledge, not checked.

Later rounds win. Round 2 corrected round 1, round 3 corrected more, the three attack reports
of round 3 corrected the reviewer's draft, and round 4 settled three loose ends.

## The limits of this investigation

1. **Nothing was built or run.** No SPDK build, no test, no lab VM. The only programs that
   were run are three small models, all kept under `raw/`: the mirror label model, the Linux
   tag allocator model, and the ticket-rules model. Every time, rate, memory size and
   connection count is computed from code and stated assumptions. `TO_MEASURE.md` lists what
   must be measured. One example: the time of an unclean lvol store load was never measured,
   and the record holds three different assumptions for it (`CORRECTIONS.md` B1 and D1).
   Numbers that come from dnv's own documents (the failover pause of about 2 s at one slice,
   the lost fsync in 14 of 17 lab runs) were measured by dnv earlier. They are quoted, and
   this investigation did not measure them again.
2. **Defects were read, not reproduced.** Where a file says a code path "hangs", "crashes" or
   "can corrupt", a reader traced the code. No one ran it.
3. **One SPDK version.** All SPDK facts are for 26.09.0. That release is not a
   long-term-support release. Facts must be re-checked on the release that is pinned.
4. **Web facts have a date.** The state of upstream reviews, kernel patch series and other
   projects was read on 2026-12-03 and 2026-12-04, partly through a tool that summarises
   pages. They can have changed.
5. **The Linux facts are mainline.** Readers read v7.0, compared it with stable 7.0.14 and
   with master (7.4-rc5 on that day). The Ubuntu kernel of the machine the readers worked on
   (7.0.0-44, built on stable 7.0.14; dnv's lab hosts run the same 7.0 series) carries extra
   patches that could not be read; one reader checked three functions by disassembly. The
   author's Linux 7.3 tree was used only for a few files in round 3 and for spot checks S2
   and S3. Which kernel release first carries the 7.4-rc5 rule for IO when no path is usable
   is not known.
6. **The models are small.** The mirror label model covers the label and in-sync-set rules
   only: one block, perfect fencing, no bitmap, no timing. The tag allocator model is a model
   of one kernel function. Neither is a test of any code.
7. **Readers are AI agents.** They can be wrong in the same confident tone as when they are
   right. That is why round 2 exists. A finding that only one reader made, and that no
   re-check covered, deserves a second look before a large decision rests on it.

## Sources and versions

| Source | Version, and where it was read |
|---|---|
| SPDK | 26.09.0, the tree at `spdk-26.09` (unpacked from `v26.09.tar.gz`; its submodule folders such as `dpdk/` are empty, so it cannot be built as it is) |
| dnv | The kernel-data-plane repository at `<main-checkout>`, branch `main` at commit `cd4e841`; mainly `doc/human/scope.md`, `doc/llm/architecture.md`, `doc/human/introduction.md`, `doc/llm/cnagent.md`, `doc/llm/csi.md`, `doc/human/operations.md` and `doc/llm/dnagent.md`. One reader also counted the lines of dnv's Go code, tests and suites |
| The ticket spec | `docs/investigation/context/ticket-admission-spec.md`, as of 2026-12-02; a byte-for-byte copy is in `context/` |
| Linux kernel | Mainline v7.0 (host driver, block layer, md, dm), stable 7.0.14 and master at 7.4-rc5 for comparison, fetched from the web on 2026-12-04. The prior-art readers read master on 2026-12-03 and 2026-12-04 (7.4-rc5). The reader who attacked the ticket design read a few host functions at v6.12 and on master. Three round 3 readers (what a mirror needs, the module API, the layering skeptic) used a few files of the author's local tree `linux-7.3` (its Makefile says 7.3.0), and so did spot checks S2 and S3 |
| mdadm | The `main` branch of md-raid-utilities/mdadm, read on the web (not the lab's mdadm 4.5 build) |
| Other projects | OpenEBS Mayastor (develop branches), Longhorn (master, and its SPDK fork), Ceph and ceph-nvmeof, simplyblock: docs and source read on the web. URLs are in the evidence lines |
| NVMe | nvmexpress.org pages for the 2.1 and 2.3 base specifications and the ratified technical proposals. Base specification 2.4 (ratified 2026-07-31) was not read |
| SPDK upstream reviews | Gerrit changes 29524, 29525, 29555 and 29556: state read on the web on 2026-12-04, through a tool that summarises pages. All four were open (not merged) then |

Downloaded third-party sources (kernel files, mdadm, Mayastor, commit patches) were not copied
into this folder. The evidence lines name the file, the version and the lines.

## What is in `raw/`

- `results_json/`: the readers' structured results, exactly as returned. The reports of rounds
  1 to 3 under `evidence/` are generated from them by `raw/gen_evidence.py` without changing a
  word; the draft R is taken from the round 3 workflow script. The round 4 file was written by
  the reviewer.
- `reader_notes/`: the readers' own working notes, where they wrote any. They are longer and
  less tidy than the reports, and hold more quotes.
- `mirror_label_model/`: `model.py` and `results.txt`, the small state model that the protocol
  breaker of round 3 wrote for the mirror's label rules. Each line of `results.txt` is one
  rule variant with the number of states explored and of violations found.
- `linux_tag_allocator_model/`: `sbsim.py`, a model of the Linux tag allocator that one
  re-checker wrote from the v7.0 code.
- `ticket_rules_model/`: `sim.py` and four small scripts (`more.py`, `age.py`, `sched.py`,
  `bg.py`), the discrete-event model of the ticket rules in the multi-active layout that the
  round 1 ticket-liveness reader wrote. Its Linux part was written partly from memory; the
  round 2 re-checks corrected some of those details (`CORRECTIONS.md` A14). Its parameters
  and results are in `reader_notes/round1/ticket-liveness.md`, section 2. The paths at the
  top of that note point to the scratchpad of the day; the copies are here.
- `workflow_scripts/`: the scripts of the five investigation runs. They hold the exact
  questions and claims given to the readers.
- `record_making/`: the scripts that had the briefs written (`write_briefs.js`) and checked
  (`check_briefs.js`); the second holds the list of facts that must read the same in every
  brief. Next to them are the writers' and checkers' returned results
  (`write_briefs_result.json`, `check_briefs_result.json`): every change each checker made,
  what it found and left alone, and the contradictions between evidence files that the
  writers could not settle.

A few facts in the briefs point into `reader_notes/` instead of `evidence/`. Those notes are
a reader's own working notes: they were not part of the structured reports and no second
reader checked them. Treat such a fact as `[read]` at most.

## How to add to this record

- Put new reports under `evidence/` in a new sub-folder for the new round. Do not edit old
  evidence files: they are a record of what a reader said on a day.
- When a new finding changes an old one, add a line to `CORRECTIONS.md` and fix the brief
  under `topics/`.
- When the author decides something, update `DECISIONS.md`.
- When something in `TO_MEASURE.md` has been measured, write the result there with the date
  and the setup, and fix the estimates in the briefs.
