# Moving dnv's data plane to SPDK: the investigation record

> **Carried record** (2026-12-06): the whole investigation record (once the folder
> `move_to_spdk_investigation/`), moved into `docs/investigation/`. It kept its layout: references
> inside it (`topics/`, `evidence/`, `raw/`, `context/`, `opinions/`) stay relative to this folder;
> only references that left it were rewritten, mechanically, to paths inside `spdk_prototype/` or to
> labels (`spdk-26.09/` upstream SPDK v26.09, the clone the bootstrap makes; `main:` a file on branch
> main; `linux-7.3:` Linux v7.3 source, not in the repo; `<scratch>` a session folder, not kept;
> `<project-root>` and `<main-checkout>` two checkouts of this repository on the original desktop;
> `<home>` its home folder; `<test-vm>` a test VM; "(local only, not in the repo)" marks what stayed
> on that desktop). Nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> `spdk-dnv` was the patched SPDK clone of the blobstore prototype and `blobstore-prototype/` its
> working folder (its documents are now in `blobstore/docs/`, its kept results in
> `docs/evidence/blobstore/`). Outdated, left as written: the statements below that the folder is
> not committed and self-contained and that nothing was built or started; the prototypes in
> `blobstore/` and `mirror/` were built and tested later.

Made on 2026-12-04 at the request of dnv's author: "put all you found in that folder. In the
future we can make decisions on top of what you have investigated and don't need to
investigate them again."

This folder holds everything that was found on 2026-12-03 and 2026-12-04 about rebuilding
dnv's data plane on SPDK: what SPDK 26.09 does and does not do, what the Linux host does, what
dnv relies on today, how comparable systems are built, and the design conclusions for the path
the author chose (one active cntlr per pool, a custom mirror, a suspend module).

**Before you investigate anything about this move, look here first.** Most questions about
SPDK's raid, lvol store, NVMe-oF target and bdev_nvme, and about the Linux NVMe host, are
already answered with file and line.

## Read in this order

1. `SUMMARY.md`: the findings in two pages, each with a pointer.
2. `DECISIONS.md`: what the author decided, what is still open, and the reviewer's advice.
3. The brief for your topic under `topics/`: the corrected facts in plain words. Each fact
   says how it is known and where its proof is.
4. `CORRECTIONS.md`: before you rely on an older statement.
5. `evidence/`: only when you want the code quotes.

## What is where

| Path | What it holds |
|---|---|
| `SUMMARY.md` | The findings, short |
| `DECISIONS.md` | Settled and open decisions; the reviewer's advice |
| `CORRECTIONS.md` | Every statement that a later check changed, the points where readers disagree, the details the re-checks added to confirmed claims, and the premises in the author's messages that do not hold as stated |
| `TO_MEASURE.md` | What must be measured or tested; nothing was run |
| `METHOD.md` | How the investigation was done, its limits, sources and versions, how to add to this record |
| `topics/01_spdk_raid.md` | SPDK's stock raid1, raid0 and concat |
| `topics/02_spdk_lvol_blobstore.md` | Thin provisioning, snapshots, recovery, growth, and the SPDK patches needed |
| `topics/03_spdk_nvmf_target_and_bdev_nvme.md` | Identity, fencing, errors, timeouts, connections |
| `topics/04_spdk_modules_quiesce_and_operations.md` | Out-of-tree modules, quiesce, the process model, releases |
| `topics/05_linux_host_and_kernel_raid_designs.md` | The Linux NVMe host; md, the lockless bitmap, dm mirror and dm-clone as design sources |
| `topics/06_dnv_today_and_prior_art.md` | What dnv's kernel data plane gives and costs; Mayastor, Longhorn, the Ceph gateway |
| `topics/07_multi_active_and_ticket_spec.md` | Set aside by the author: several active cntlrs and the ticket spec |
| `topics/08_custom_mirror_gate_and_layering.md` | The design conclusions for the chosen path |
| `opinions/` | The two opinions the reviewer gave, word for word |
| `context/author_messages.md` | The author's plan, follow-up and request, word for word |
| `context/ticket-admission-spec.md` | A copy of the stale-write design, as it was when analysed |
| `evidence/round1_spdk_source/` | 8 reports from reading SPDK 26.09.0 |
| `evidence/round1_context/` | 6 reports: dnv's limits and mechanisms, the ticket design, operations, prior art |
| `evidence/round2_verification/` | 11 reports: re-checks of earlier claims against the code and the web, and an attack on the ticket design |
| `evidence/round3_custom_modules/` | 4 fact reports and 3 attack reports on the custom mirror and suspend module, and the draft that was attacked |
| `evidence/round4_closing_checks/` | 1 report: three spot checks by the reviewer (S1 to S3) that settled loose ends found while the briefs were written |
| `evidence/round5_blobstore_prototype/` | Round 5, 2026-12-05, for the blobstore prototype: 4 reports (the allocation path; teardown, the snapshot race and loading; six upstream reviews; build and test tooling), the 35 questions put to the author with the author's answers word for word, and a README with the checks the main session made and the findings that correct nothing |
| `raw/` | The structured results as JSON, the readers' working notes, three small models, the scripts with the exact questions, and the scripts and results of writing and checking the briefs |

One module has several names in this folder. The suspend module, the gate, the switch, the
pass-through and `dnv_switch` are the same thing: the author's second custom module.

## How far to trust it

- **Nothing was built or run.** Readers read source code and documents. A statement that a
  code path hangs, crashes or corrupts means a reader traced it, not that anyone saw it.
  Every time, rate and size is computed. The only programs that were run are three small
  models, all kept under `raw/`. The lab numbers quoted from dnv's own documents were measured by dnv
  earlier, not by this investigation.
- **Much of it was checked twice.** A second set of readers took 69 claims that matter most
  and tried to refute them by reading the code, the ticket spec and the web again. None was
  refuted; 19 were corrected in part. `METHOD.md` has the counts.
- **The facts are for SPDK 26.09.0 and Linux 7.0**, with noted comparisons to other versions.
  Web facts carry the date they were read.
- Each fact in a brief ends with a tag: `[checked]` read in source and confirmed by a second,
  independent reader; `[read]` read in source or documents by one reader; `[inferred]`
  reasoning from code that was read; `[estimate]` a computed number, with its assumption;
  `[web]` a web source; `[memory]` a reader's own knowledge, not checked.
- **Later rounds win.** Before you rely on a sentence in an evidence file or in one of the two
  opinions, look for its subject in `CORRECTIONS.md`.

## How the briefs were checked

The eight briefs under `topics/` were written from the evidence files on 2026-12-04 and
checked the same day.

- One checker for each brief and one for the six top-level files compared every statement
  with the evidence: the pointer, the meaning, the tag, and wording that a later round had
  superseded. They fixed what was wrong and added findings that were missing, 531 changes in
  all. Each checker judged its file fit to rely on, within the limits the file states. (A
  first run of this check was stopped at 22:04 so that the model could be changed; it was
  then run again in full.)
- Then one agent reconciled `CORRECTIONS.md` with the 84 corrections that the brief checkers
  had found: 30 were already there, 3 were rejected with reasons, the rest were added or
  merged. Another agent fixed the points where briefs disagreed with each other. (A crash
  stopped this step once, a minute after it started, before it had changed anything; it was
  run again in full.)
- The check ran nothing, read no web source again, and changed nothing under `evidence/`.
  Where a brief and an evidence file differ, the evidence file is right.
- The briefs are long, about 10,000 to 20,000 words each. Each starts with "In short".
- Every step's instructions and returned results, including what each checker changed and
  what it found and left alone, are in `raw/record_making/`.

## The state on 2026-12-04, in five lines

- Decided: one active cntlr per pool; DN drives have no write cache; several slices per
  volume under CSI; a custom out-of-tree mirror in place of SPDK's raid1; a custom suspend
  module; an SPDK branch where core code must change; the kernel data plane need not be kept.
- Set aside: several active cntlrs for one volume, and the ticket spec with it.
- Open, to settle first: whether thin provisioning sits above the mirror on the controller
  node or under it on the disk nodes.
- Advised next step: write the mirror's rules as a state machine and check them with a model
  before any code.
- Not started: any build, any measurement, any code.

## Where this folder sits

It was created in the root of the kernel-data-plane repository
(`<main-checkout>`). It is not committed. The SPDK 26.09.0 tree, the
author's Linux 7.3 tree and the ticket spec that the evidence quotes are in the other
repository, `<project-root>`. The Linux v7.0 and 7.4-rc5 files that
the readers fetched from the web were not kept. The folder is self-contained and can be moved
there as a whole.
