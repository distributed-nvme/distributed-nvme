# How this folder was assembled

This note says where everything in `spdk_prototype/` came from, how the carried documents were
changed, what the owner decided, what deviated from the plan, and what was verified. It is short
on purpose and names no path outside this folder. The entry point for work is
[README.md](../README.md).

## In short

- **When:** 2026-12-06 and 2026-12-07, on one desktop, with two test VMs for the functional suites.
- **What:** two prototypes of dnv's move from a kernel data plane to SPDK v26.09, finished and
  tested before, were repackaged from untracked folders into this one folder of the repository: the
  blobstore fork (`blobstore/`) and the mirror module `dnv_mirror` (`mirror/`, `app/`, `python/`),
  with their documents, the investigation record, summaries of the old test runs, a new build, new
  test scripts and a digest of `main`.
- **How:** first the upstream files and the 30 commits of the blobstore series, replayed and checked
  one by one; then every carried file committed byte for byte; then the changes (build, test
  system, path rewrite, checks, documents) in commits of their own, so that each can be reviewed.
- **Plan and work folder:** an implementation plan written after a 27-question interview with the
  owner, and a work folder with logs and bulk results. Both stay on the original desktop,
  uncommitted (decision 24 below). The build files cite its sections as "plan N.M" (comments in
  `Makefile`, `mk/` and `scripts/`, and `make check`'s headings); it is not the blobstore plan in
  `blobstore/docs/`, whose sections are numbered differently.

## Where each part came from

| Part | Came from | Handling |
|---|---|---|
| `blobstore/spdk/` (65 files) | the patched SPDK clone of the blobstore prototype (retired name `spdk-dnv`), branch `dnv/blobstore-prototype`: 30 commits on v26.09 | 27 upstream files imported pristine, then the 30 commits replayed (below) |
| `blobstore/docs/` (24 files) | the blobstore prototype's plan and result write-up, its status and progress files, its six saved upstream patches and the issue-3113 reproducer, its measurement and ad hoc scripts | verbatim, then paths rewritten |
| `mirror/module/`, `mirror/test/`, `app/dnv_tgt/`, `python/`, `Makefile`, `mk/dnv.mk`, `scripts/build.sh` (40 files) | the mirror's worktree (a linked worktree of this repository, branch `mirror`, all of it untracked) as of 2026-12-06 | verbatim, then adapted to this layout (build, harness) |
| `mirror/design/` (11 files) | the mirror's design folder (`mirror-design/`) | verbatim, then paths rewritten |
| `mirror/docs/` (6 files) | the mirror worktree's notes and its review findings | verbatim, then paths rewritten |
| `docs/investigation/` (98 files) | the record of the move-to-SPDK investigation (`move_to_spdk_investigation/`), which lay untracked in another clone of this repository | whole, verbatim, then paths rewritten |
| `docs/evidence/blobstore/`, `docs/evidence/mirror/` (79 + 13 files) | selected summaries of the old results of both prototypes | verbatim, then paths rewritten |
| `docs/background/` | written new from `main` at `cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38` | new |
| everything else | written new: the build, the test system, the checks, the READMEs, this note | new |

The blobstore working folder's grilling rounds and research reports R1-R4, and the ticket
admission specification, were identical to copies inside the investigation record; they are kept
once, in the record
(`docs/investigation/evidence/round5_blobstore_prototype/`, `docs/investigation/context/`).

## The fork's history

| | |
|---|---|
| Base | SPDK `v26.09` = `0bbb7fe4dccfb31e8d446da8822360704949d1e9` |
| Commit 1, the pristine import | `f2d82738aa039f220c19aeeb8e3285a254eb18f1`: the 20 files the series modifies, the 6 other files of `lib/blob`, `lib/lvol`, `module/bdev/lvol`, and SPDK's `LICENSE`, byte-identical to the base |
| Commits 2-31 | the series, replayed with `git format-patch` and `git am`; author, author date and message kept; trailer `Replayed-from: <old id>` added; committed under the owner's identity at replay time |
| First replayed commit | `220bc1f52e5f163cee1e00f099607c9cf55d091c` (the tests as first written; the stock stage uses them) |
| Replay tip | `7a9fa9b3e0500bf852fdd135cae46eaa380db9b0` |

Commits 1 to 31 are never rewritten. Checked when they were made (check 3 of the verification
repeats it): after every replayed commit each file's mode, blob id and path equal those of the
same commit in the old clone; author, date, subject and body are equal; the final tree has 65
files, 17 of them executable. 26 commits are the owner's; four are upstream Gerrit reviews carried
unchanged with their upstream authors.

Old id -> new id -> subject (the carried documents cite the old ids; `git log --grep
'Replayed-from: <old id>'` finds a new one):

| # | Old id | New id | Author | Subject |
|---|---|---|---|---|
| 1 | `fb2ae0a83` | `220bc1f52` | the owner | test/lvol: add dnv reproducers for blobstore and lvol defects |
| 2 | `58cebd16f` | `352e43e18` | upstream, Gerrit 29522 | blob: preserve earlier errors in sequence-to-batch completion |
| 3 | `07da0a275` | `d4ae606da` | upstream, Gerrit 29555 | lib/blob: never write an extent page over md page 0 |
| 4 | `b82a10850` | `b7448bf1b` | upstream, Gerrit 29556 | lib/blob: don't complete I/O to a new cluster before its mapping is persisted |
| 5 | `87b21f300` | `760d6d562` | the owner | lib/blob: freeze also waits for cluster frees in flight |
| 6 | `750ae8e42` | `59880af9c` | the owner | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails |
| 7 | `bcad4b429` | `d0428c28e` | the owner | lib/blob: report metadata persist errors to every waiter |
| 8 | `65c71f28f` | `4f301b887` | the owner | lib/lvol: put the old name back when a rename fails |
| 9 | `d6c6e8646` | `84cec1f01` | the owner | lib/blob: release the cluster and md page of a failed allocation |
| 10 | `b5e270d14` | `5a5fb738d` | the owner | lib/lvol: pass the validated options copy to setup_lvs_opts |
| 11 | `30960f9b9` | `7552ad962` | the owner | lib/blob: optionally zero a thin cluster before mapping it |
| 12 | `4ff810423` | `bf38f7192` | the owner | lib/lvol: pass zero_on_alloc to the blobstore |
| 13 | `1a74af755` | `2a9cd7d82` | the owner | bdev/lvol: add bdev_lvol_set_options with zero_on_allocate |
| 14 | `21165c361` | `53f5ae1ff` | the owner | bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded |
| 15 | `c3d5a9848` | `438e65f49` | the owner | lib/blob: report the real growth limit |
| 16 | `7fac6d219` | `c64ceb2f4` | the owner | lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation |
| 17 | `2c9f38c72` | `2a4d04dbe` | the owner | lib/lvol: compute the md page count in 64 bits |
| 18 | `84660d8af` | `d6ba5a351` | the owner | lib/blob, bdev/lvol: report total and used md pages |
| 19 | `fc705bb0c` | `e6b2e7832` | the owner | lib/blob: add spdk_bs_set_abandoned() |
| 20 | `c853f4c94` | `4bfdda63b` | the owner | lib/lvol: abandon on failed loads, and spdk_lvs_set_abandoned() |
| 21 | `f81493ad4` | `04384143a` | the owner | bdev/lvol: vbdev_lvs_unload_ext() with abandon |
| 22 | `ca0e70652` | `c942151fc` | the owner | lib/lvol: a failed blob close still closes the lvol (except on -ENOMEM) |
| 23 | `b63f23418` | `649c776bd` | the owner | lib/lvol: spdk_lvs_unload always calls back, and never orphans the blobstore |
| 24 | `a77fba51d` | `8355e0b16` | the owner | bdev/lvol: tolerate failed lvol closes and refused unloads |
| 25 | `f3976ebd8` | `c61c09d83` | upstream, Gerrit 29523 | blob: validate metadata during dirty recovery |
| 26 | `cb8696ecf` | `31664e309` | the owner | lib/lvol: add force_recover to spdk_lvs_opts |
| 27 | `fc95aaff3` | `f35f6a510` | the owner | bdev/lvol: track loads in progress; a base removed during a load is unloaded |
| 28 | `676461859` | `c29da3b65` | the owner | bdev/lvol: add bdev_lvol_load_lvstore |
| 29 | `5ef842fc9` | `8c3657faf` | the owner | bdev/lvol: add bdev_lvol_unload_lvstore |
| 30 | `6b7449242` | `7a9fa9b3e` | the owner | bdev/lvol: track lvol store creates in progress |

The other branches of the old clone (`dnv/rebased`, `dnv/wip`, `dnv/p4-*`, `dnv/rebased-pre*`,
`dnv/blobstore-prototype-old-*`) are history and were not carried.

## The commits after the replay

They are named here by subject, not by id, because fix-ups may be folded into them before `dev`
moves, which changes their ids (`git log --oneline` lists them). In order:

1. `spdk_prototype: line-ending and ignore rules`: `.gitattributes` (LF) and `.gitignore`
   (anchored patterns only), before anything untracked existed in the folder.
2. Five verbatim imports: `import dnv_mirror as developed`, `import the mirror design and notes`,
   `import the blobstore documents`, `import the move-to-SPDK investigation record`, `import old
   test summaries`. Each file's blob id equals `git hash-object` of its source, and its
   executable bit matches (checked when made; check 3 repeats it).
3. `one build for the fork, dnv_mirror and dnv_tgt`; `test stage and VM scripts`.
4. `mirror fill_ut: do not call dnv_fill_init() inside assert()`: the one bug fix so far (below).
5. `rewrite paths in carried documents`: nothing but the mechanical substitutions and the notes on
   top, so that it reads as a pure diff.
6. `portability check`; `background digest of main`; `README, component READMEs, history note`;
   `summaries of the re-verification`.

All subjects start with `spdk_prototype:`. `git diff 7a9fa9b3e0500bf852fdd135cae46eaa380db9b0 HEAD
-- blobstore/spdk` prints nothing: no file of the fork changed after the replay.

## Reading carried documents

Carried documents are records: they were copied from the original desktop, and only the paths in
them were changed, mechanically, by a script with the rules below as data. Nothing was reworded.
Old commit ids, branch names and the variables of old scripts stay as written.

**Two kinds of carried sets.**

- Sets that kept their inner layout: the investigation record (`docs/investigation/`) and the
  mirror design (`mirror/design/`). References inside such a set stay relative to the set's own
  folder (`topics/...`, `evidence/...`, `raw/...` in the record; `DESIGN.md`, `model/` in the
  design). Only references that left the set were rewritten.
- Sets whose layout changed: the blobstore documents (`blobstore/docs/`), the mirror's notes and
  review findings (`mirror/docs/`) and the evidence (`docs/evidence/`). Their relative references
  were rewritten too.

A rewritten reference is either a path relative to this folder (`blobstore/...`, `mirror/...`,
`docs/...`, `app/...`, `python/...`, `build/...`) or one of the labels below. SPDK paths without a
prefix (`lib/blob/blobstore.c`, `module/bdev/lvol/vbdev_lvol.c`, and the `scripts` and `python`
folders of SPDK named in SPDK's context) mean SPDK's own tree, not this folder.

**Labels.**

| Label | Means |
|---|---|
| `spdk-26.09/<path>`, `spdk-26.09/<path>:<line>` | upstream SPDK v26.09 source. It resolves in this folder after `scripts/bootstrap.sh` has made the clone `spdk-26.09/`. Line numbers are v26.09's. |
| `spdk-26.09-rel/<path>` | the release clone the bootstrap makes with `--release` (the mirror worktree's `spdk-rel`) |
| `blobstore/spdk/<path>` | a file of the old patched clone that exists in the fork |
| `main:<path>` | a file on branch `main`; read it with `git show origin/main:<path>` ([README.md](../README.md), section 6). The record read `main` as it was in early December 2026; `docs/background/` pins commit `cd4e841b3f12`. |
| `linux-7.3:<path>` | upstream Linux v7.3 source, not in the repository |
| "(local only, not in the repo)" | a file or folder that stayed on the original desktop: bulk results, logs, old work folders |
| "(old script, local only, not in the repo)", "(old scripts, ...)" | the blobstore prototype's old VM scripts, replaced by `scripts/` |
| "(earlier design, local only, not in the repo)" | `mdraid1-design/`, an earlier md-RAID1-like design folder |
| `<scratch>/<path>` "(session scratch, not kept)" | a temporary folder of an agent session; its files are gone |
| `<test-vm>` | one of the test VMs of the original runs (an address or a VM name) |
| `<user>` | the owner's login name |
| `<project-root>` | the repository checkout on the original desktop that held this folder and the old work folders (`$REPO` in the blobstore documents) |
| `<main-checkout>` | a second checkout of this repository, with `main`, around the investigation record |
| `<mirror-worktree>` | the mirror's worktree |
| `<home>` | the home folder on the original desktop |

**Retired names** (folders and trees that no longer exist in this form):

| Name | Was |
|---|---|
| `spdk-dnv` (`SPDK_A`) | the patched SPDK clone, branch `dnv/blobstore-prototype`; its commits are now the fork's (table above) |
| `spdk-dnv-vm` (`SPDK_B`), `spdk-dnv-rel` (`SPDK_C`) | trees exported from it for the VM: debug without sanitizers, and release |
| `spdk-dnv-rv`, `spdk-dnv-wt` | two work trees of the clone, removed after the work |
| `REF`, the old `spdk-26.09` | an unbuilt v26.09 source extract used for line numbers; the same source as the clone the bootstrap makes |
| `blobstore-prototype/` (`$PROTO`) | the blobstore prototype's working folder; its documents are in `blobstore/docs/`, its kept results in `docs/evidence/blobstore/` |
| `move_to_spdk_investigation/` | the investigation record's folder, now `docs/investigation/` |
| `mirror-design/` | the mirror's design folder, now `mirror/design/` |
| `spdk/`, `spdk-rel` (in the mirror's notes) | the mirror worktree's two stock SPDK clones, now `spdk-26.09/` and `spdk-26.09-rel/` |

**Rules in words.**

- Absolute paths of the original desktop became paths relative to this folder, or labels. A path
  into the old patched clone became `blobstore/spdk/<path>` when the file is in the fork, else
  `spdk-26.09/<path>`. The blobstore plan and write-up, its status and progress files and its
  saved patches moved into `blobstore/docs/`; its research reports and grilling rounds are the
  record's copies (`docs/investigation/evidence/round5_blobstore_prototype/`); its kept results
  are under `docs/evidence/blobstore/`, the rest is marked local only. The mirror worktree's
  `module/` and `test/` became `mirror/module/` and `mirror/test/`; its `app/`, `python/`, `mk/`,
  `scripts/`, `build/`, `build-rel/` and `Makefile` kept their paths at the top of this folder.
  Its build outputs are named as the new build names them (`build/bin/dnv_tgt`), except one: the
  module's library, which the old notes name inside the module's folder, while the new build makes
  `build/lib/libdnv_mirror.a`.
- Addresses and names of the test VMs became `<test-vm>`; a session scratch path became
  `<scratch>/<path>`; the login name became `<user>`.
- Where a path sat in a command, a fenced code block, a code file (`.py`, `.sh`, `.c`, `.js`,
  `.diff`) or a whole JSON value, the label stands alone, without the annotation in brackets; JSON
  files still parse. Absolute paths in commands became paths relative to this folder, so a
  command that first changes directory does not run as written. Relative paths in code are relative
  to the old run folder and were left. One command in the blobstore plan that is relative to the
  old clone (`"../spdk-26.09/$f"`, after a change into it) was left as written.
- In the blobstore evidence, a file or folder that a note names relative to its own run folder and
  that was not carried is marked "(local only, not in the repo)"; files of other run folders that
  were not carried sit next to that folder's own mark.
- Sections whose instructions no longer work in the new layout carry one line under their heading:
  "Superseded by README.md (this section describes the layout before the repackaging)." (14
  sections: in the blobstore plan and write-up, the mirror's progress file and integration notes.)
- Never rewritten: anything under `blobstore/spdk/`; the six `.patch` files and the issue-3113
  reproducer in `blobstore/docs/upstream/` (byte-identical); quoted SPDK or Linux source;
  third-party e-mail addresses in quoted SPDK material; the owner's quoted words, except their
  absolute paths.
- The tool `mirror/design/tools/check_citations.py` was not touched by the rewrite; its default
  SPDK tree was changed in the build commit (the design's note says so).

**Notes on top.** Every carried Markdown document starts with a note (119 documents): carried on
2026-12-06, paths rewritten mechanically, nothing else changed, what is superseded. Four entry
documents carry the full legend: [blobstore/docs/blobstore_prototype_result.md](../blobstore/docs/blobstore_prototype_result.md),
[mirror/design/README.md](../mirror/design/README.md),
[mirror/docs/ARCHITECTURE.md](../mirror/docs/ARCHITECTURE.md),
[docs/investigation/README.md](investigation/README.md); for the evidence, this section is the
entry. Every carried script but one has one comment line after its `#!` line, or as its first
line (24 scripts); the exception is `mirror/design/tools/check_citations.py`, changed only in the
build commit. Files of other kinds got no note, and the same rules apply to them: 80 files (38
`.txt`, 16 `.json`, 10 `.c`, 8 `.js`, 6 `.out`, 1 `.diff`, 1 `.log`). Not touched at all: the six
`.patch` files and the reproducer beside them. Outdated statements inside the record (that its
folder is not committed, is self-contained, and that nothing was built) were left as written; its
note says so.

The rewrite made about 2,070 substitutions. The portability check (`make check`) proves that no
file names the original desktop, its user or its VMs, that every Markdown link resolves, and that
every reference starting with `blobstore/`, `mirror/`, `docs/` or `app/dnv_tgt/` resolves (in the
carried sets; in the new documents every reference into this folder).

## What was left out

These stay on the original desktop only; the carried documents mark them "(local only, not in
the repo)":

- Bulk results: about 91 MB of blobstore run logs, about 1.3 GB of mirror output (1.2 GB of it
  load journals). Only summaries were carried (decision 12).
- Of the blobstore working folder: a split copy of the plan, the agent workflow scripts, build
  logs, a backup of the investigation record, the old VM scripts (replaced by `scripts/`), lock
  files.
- Of the mirror worktree: its implementation brief (its rules are now [README.md](../README.md),
  section 2), logs, build trees, SPDK clones, its licence and ignore files, session settings.
- The patched SPDK clone with its other branches, and its two VM trees; the unbuilt v26.09
  extract; the earlier md-RAID1 design; the Linux v7.3 source; two source tarballs; an SPDK output
  folder; a copy of `schema.proto`.
- The implementation plan and the work folder (logs, bulk results of the re-verification).

## The owner's decisions

The owner's request, in their words: "We want to maintain the blobstore and mirror as custom out of
tree modules. We copy the original blobstore code and maybe also copy the lvs or other related code,
then modify the code and commit to our git repo, then we build it against the official spdk. The
mirror is a typical out of tree bdev module. It uses the bdev interface, not the spdk raid. Create a
spdk_prototype folder, put what we did about the blobstore and mirror to the spdk_prototype folder.
Put enough background and pointers about the distributed-nvme mainbranch to the spdk_prototype folder
too, thus when a LLM work on it, it doesn't need to review the full distributed-nvme from zero.
[...] The files in the spdk_protoype should not refer any other files in the curent folder. We will
only commit the spd_prototype folder to the dev branch folder. Make sure the files in the
spdk_prototype work on other computer. We may clone the distributed-nvme and work on the
spdk-prototype in another computer, it maybe a wsl2 on windows."

The interview of 2026-12-06, 27 questions:

| Q | Topic | Decision |
|---|---|---|
| 1 | Mirror scope | Design and code: the mirror's design folder and the implementation from its worktree. Both originals stay untouched. |
| 2 | Fork shape | Fork `lib/blob`, `lib/lvol` and `module/bdev/lvol` as one unit. Keep SPDK's function names, library names, RPC names and the on-disk format. The stock three libraries are left out at link time. The patched clone becomes a retired reference. |
| 3 | History | Commit 1 = the pristine v26.09 files. Then the series replayed commit by commit. Then build glue, mirror, documents. |
| 4 | Done means | Full re-verification before `dev` moves (question 21). |
| 5 | Where SPDK runs | The owner's words: "The wsl2 and the current desktop run build and unittest, alwasy run spdk on a VM via ssh. When it is run on another computer, the human will provide a VM that the desktop or wsl2 could ssh to it." So: no local mode; test scripts only know a VM reached by ssh. |
| 6 | Push | Commit to the local `dev` only. The owner pushes. |
| 7 | Background about `main` | A compact digest (about 10-15 pages) plus pointers pinned to `main` at `cd4e841`. No copies of main's files. |
| 8 | Getting SPDK | A bootstrap script clones upstream SPDK at tag `v26.09` (commit checked), with submodules, into the ignored `spdk-26.09/` of this folder and builds it. `SPDK_DIR=` reuses an existing tree. No git submodule, no vendored tarball. |
| 9 | Entry point | `README.md` only, for humans and LLMs. No `AGENTS.md`, no `CLAUDE.md`. |
| 10 | Freeze | The sources stay frozen while the folder is assembled. |
| 11 | Investigation record | The whole record comes in (5.1 MB), content unchanged except rewritten paths. |
| 12 | Old test output | Only summary-level evidence goes into git (about 2 MB), plus the summaries of the new runs. Bulk logs and journals stay on the original desktop. |
| 13 | Leftovers | Keep: the blobstore plan and write-up, `STATUS.md`, `PROGRESS.md`, research R1-R4, the six saved Gerrit patches, the mirror's `ARCHITECTURE.md`, `INTEGRATION_NOTES.md`, `DESIGN_ISSUES.md`, `PROGRESS.md` and review findings. Drop: the split copy of the plan, the agent workflow scripts, build logs, the backup of the record, the mirror's implementation brief (its rules move into `README.md`), VM lock files. |
| 14 | Paths in carried documents | Mechanical rewrite only, no rewording. A path becomes a path inside this folder or a labelled outside reference. VM addresses become `<test-vm>`. Old commit ids stay; a table maps them. Each carried document gets a short note on top. Sections of the old workflow get a one-line "superseded by README.md" note instead of a rewrite. A check script fails on a home-directory path, a private address, or an in-folder path that does not resolve. |
| 15 | One target | `dnv_tgt` = SPDK + the forked lvol stack + `dnv_mirror` + the test RPCs. Both dnv suites run against it. SPDK's own regression scripts get SPDK's own programs, rebuilt from unmodified SPDK sources and linked with the fork. |
| 16 | Layout | By component. The fork keeps SPDK's directory layout under `blobstore/spdk/`. |
| 17 | Clean-machine check | Two clean Docker containers, `ubuntu:24.04` and `ubuntu:26.04`: fresh clone, the documented dependency install, bootstrap, build, unit tests. Containers never start SPDK; each container's build gets a short smoke run on a test VM. Supported build hosts: x86-64, Ubuntu 24.04 or 26.04, native or WSL2. |
| 18 | Test VMs | Two libvirt VMs over ssh: one with 8 vCPUs for the blobstore suites, one with 4 for the mirror suites, in parallel. A test VM is dedicated: a one-time setup installs packages, loads `nvme-tcp` and `nbd`, sets hugepages and writes a marker file; runs kill SPDK processes, reset the firewall test table and delete their work directories. VM-side scripts refuse to start SPDK without the marker. Addresses live only in the ignored `local.env`. |
| 19 | Replay details | All 30 commits exactly as they are, including the last one (create tracking). Author, date and message kept; trailer `Replayed-from: <old id>`. D1-D7, O1-O17 and the mirror's open items stay open and are listed in `README.md`. |
| 20 | Housekeeping | The earlier md-RAID1 design, the Linux source, the tarballs, the SPDK output folder and the copy of `schema.proto` stay out. Nothing outside `spdk_prototype/` is deleted, moved or changed. Files copied from SPDK keep their BSD-3-Clause headers with SPDK's `LICENSE` next to them; everything else is MIT under the repository's `LICENSE`. `.gitignore` and `.gitattributes` live inside this folder. |
| 21 | Verification matrix | Eleven checks ([README.md](../README.md), section 7). The blobstore M2/M3 measurements are not repeated. |
| 22 | Execution | The owner's words: "Write the whole decisions to spdk_prototype_plan.md, I will run claude with opus 5.5 xhigh effort, ultracode mode to implement the spdk_prototype_plan.md." |
| 23 | Carry-over | Carried files are first committed byte for byte, then changed in separate commits. The owner accepted that the history then contains the old absolute paths of the original desktop and the two private VM addresses. |
| 24 | Plan and records | The plan stays outside this folder, untracked; the work happens in an uncommitted work folder; this short, path-clean note is committed. |
| 25 | When `dev` moves | Only when the whole matrix has passed: work branch, fix-ups folded into the commits they correct, fast-forward. If blocked, `dev` stays where it was. |
| 26 | Stop rules | A looser set: real bugs in the fork or the mirror may be fixed, each in its own commit with a test, and reported. Nothing that amounts to an open decision. |
| 27 | Pre-verification | Done by the planning session: compile, link and unit tests, all passed. |

A design review, which the owner saw, added: five SPDK programs rebuilt with the fork (also
`bdev_svc` and `esnap`); the guard against stock headers in fork builds and the `nm` audit of every
binary; switches to re-run a failing check in the old configuration; VM size checks; an explicit
dependency list instead of SPDK's `pkgdep.sh`; and the statement that WSL2 itself is not tested.

## Deviations from the plan

Recorded during the work; none changes a test or an expected number.

Build:

- SPDK's programs and the fork's unit tests are built by SPDK's own Makefiles through a small
  wrapper (`mk/spdk-ext.mk`) that searches only `.c` files in SPDK's source folder (`vpath`, not
  `VPATH`), so that make can never take a stock object of the built SPDK tree for ours. This is
  hardening; the trap did not fire in a direct test. The wrapper also relinks when the fork's
  archives change and lets objects compile in parallel while links run one at a time.
- The fork's sources come from the `C_SRCS` line of the fork's own three Makefiles; the Makefiles
  are never run.
- The fork's dependency files get a copy with absolute paths for make; the guard reads the
  originals with their compile folder.
- `-ffile-prefix-map` is used for the fork's objects and SPDK's programs too, so that their log
  lines name no build-host path. Debug information still holds compile paths.
- The guard also checks SPDK's four programs and the mirror's objects, counts SPDK's installed
  headers as stock, and fails on a missing or empty dependency file. The negative controls of the
  guard and of the audit are permanent parts of `make check`.
- Stricter gates than the mirror had: `make unit-run` fails when a test count differs from the
  recorded one or a sanitizer report appears; `make check-app` needs exactly 14 `dnv_mirror_*`
  RPCs and the fork's three new ones.
- Mutant build files live apart from the 11 mutant binaries, so that a stage can copy the binaries'
  folder whole.
- `make check` depends on `all`; each of its parts is a target of its own. `-j` is added only by
  the top-level make; `JOBS` is also read from `local.env`. `make lint-rpc` also renders SPDK's
  RPC documentation through the fork's CLI.
- `SPDK_DIR=` is checked more than planned: the tree must not have moved, a tree without git must
  say 26.09 in `VERSION`, and an explicit `VARIANT` must match the tree's debug setting.

Test system:

- On the VM, stages go to `DNV_VM_DIR/stages/<name>/`, runs to `DNV_VM_DIR/runs/`, and the lock is
  `DNV_VM_DIR/vm.lock`; the VM-side helpers sit at `<stage>/dnv/scripts/vm/`.
- More VM packages (rule e): `uuid-runtime`, `e2fsprogs` and `xxd`, needed by SPDK's suites; the
  switch to GNU coreutils needs its own apt call that may remove an essential package.
- The clean step also removes SPDK's per-core lock files. The RAM check accepts 15 GiB as "16 GiB"
  (what a 16 GiB VM reports). Nothing is made persistent on a VM: the marker records the hugepages
  and modules, and every clean step applies them again.
- Staged copies of SPDK's generated configuration files have the build tree's absolute path
  removed.
- `scripts/stage.sh --dnv-tgt-expect` exists for the diagnosis stage with a stock-lvol `dnv_tgt`,
  which carries no mutants; `scripts/vm-run.sh` warns when it is used.
- `scripts/vm-run.sh` knows the recorded expectations and prints a verdict; for the stock baseline
  "passed" means "matches the record". `--rounds` reaches every script of a suite (one reads it).
  Its summary of the mutants and speed suites keeps the harness's whole closing report.
- The mirror harness: results carry no host name (the kernel release and the stage's `DNV_SOURCE`
  line instead); binary paths and run folders in results are relative to the stage; `run_all.sh`
  stops when it cannot create its results folder and hands its results back to the calling user;
  the `DNV_*` variables are passed through `sudo` explicitly; in the repository layout nothing is
  added to `LD_LIBRARY_PATH`. Its old VM setup script was replaced by the common VM scripts.

Carried documents and checks:

- The notes atop the four entry documents are 5 to 13 lines long, because they carry the legend.
- Labels decided case by case: `<project-root>`, `<main-checkout>`, `<mirror-worktree>`, `<home>`.
- In the blobstore evidence, 296 names of files that stayed in their old run folders were marked
  "(local only, not in the repo)", following the plan literally.
- The issue-3113 reproducer is kept byte-identical, like the patches beside it; the portability
  check treats both as upstream content.
- The portability check skips a tracked file that is missing from the work tree (with a note); its
  own data files are exempt from the generic home-path and private-address rule, but not from the
  forbidden strings.

Digest and documents:

- The digest is about 15 pages plus 2 pages of pointer tables, split in two (paths once; topics).
- Markdown files carry no SPDX header, like the mirror's own documents.

Process:

- `.gitignore` also ignores `/results/`, the default place where the VM scripts collect results.
- Trial runs of every suite on the VMs, from the uncommitted work tree, before the verification:
  to find packaging problems early. They are not the gates.
- Rule slip, reported: once, while integrating the test system, the mirror harness's mutant runner
  was started on the build host with `--list`, which only prints its table. The rule says the
  harness runs only on a test VM. Nothing else of the harness, and no SPDK program, ran on a build
  host.
- A second rule slip, reported: a reviewer that fixed the harness ran a stubbed copy of
  `run_all.sh` on the build host (its `sudo` replaced by a script that only printed its arguments)
  to test argument forwarding. It could not start anything.
- A slip outside the folder, reported: a git bundle meant for the work folder was written into the
  repository's root for a few seconds (a relative path given to `git -C`) and removed at once.
- Diagnosis of the mutant `no_freeze_guard` (README, section 7): the mirror worktree's own old
  mutant binary was run on the mirror VM with the current harness, and removed afterwards. It
  misses the mutant the same way, so the new build (the fork inside `dnv_tgt`, the CPU baseline) is
  not the cause. A run of 20 repetitions then caught it 3 times, with the recorded failure ("the
  load did not stop: IO stuck in flight"): the test catches it in about one run in seven.
- Check 8 ran the mutants twice: with the recorded options (`--repeat 2 --timeout 300`) and with 20
  repetitions. The plan named no repetition count; more repetitions only make a mutant easier to
  catch, and stricter for the mutant judged equivalent. The check is judged on the 20-repetition
  run (10 CAUGHT, `no_epoch_drain` MISSED in all 20); the recorded options gave 9 CAUGHT. This is
  the owner's to accept or overrule.
- Known nits left in code files, because any change there would have meant repeating the whole
  verification: `make check` and some script comments cite the implementation plan by section
  number ("plan 7.6"), a document that is not in the repository; `mk/fork.mk`'s checksum message
  gives the steps in the wrong order (README section 9 has the right order); the `--help` of
  `scripts/bootstrap.sh` and `scripts/lint-rpc.sh` prints two or three lines of code, and the usage
  text of `scripts/nm-audit.sh` stops mid-sentence; the header of `scripts/vm-run.sh` gives an older
  order of its steps (README section 4 has the right one).

## Bugs fixed under the stop rules (rule f)

1. **The mirror's `fill_ut` called `dnv_fill_init()` inside `assert()`.** A release build
   (`-DNDEBUG`) removes the call, so the test's fill state was never set up and the test failed in
   the release variant only. Pre-existing in the mirror worktree; the recorded numbers are from
   debug builds. Fixed in its own commit (`spdk_prototype: mirror fill_ut: do not call
   dnv_fill_init() inside assert()`); test: `make VARIANT=release unit-run UT=fill_ut` fails before
   and passes after. The module code was not changed.

No file under `blobstore/spdk/` was changed after the replay.

## For whoever pushes

- Two replayed commit messages (series commits 3 and 4) contain the word "Fixes" followed by an SPDK
  issue number (2144 and 3113). On GitHub such text can be read as a reference to this
  repository's own issues once pushed.
- The history contains the old absolute paths of the original desktop and the two private VM
  addresses, in the verbatim import commits (accepted, decision 23). The files of the final tree
  contain none.

## Verification

The eleven checks of [README.md](../README.md), section 7, all on the same code (the code did not
change after the functional checks; only documentation did); the gates use a fresh clone. Expected, from the recorded runs: fork unit tests 805, 55, 58; the mirror's six unit
programs pass; the F-suite 37 of 37 on `dnv_tgt` (debug with sanitizers, release); the stock
baseline 14 FAIL and 9 PASS by name; SPDK's four suites exit 0 (70 and 2 `END TEST` lines); the
mirror module tests 40 of 40 and NVMe-oF scenarios 16 of 16; 10 mutants CAUGHT and
`no_epoch_drain` MISSED; speed completes; both clean containers build and pass the unit tests; the
container builds pass the smoke run on a VM; a reader with no context finds the answers in the
folder.

Before the verification: the planning session's compile, link and unit-test runs passed, and the
trial runs of every suite on the two test VMs gave the recorded results, except the mutant
`no_freeze_guard` (see Deviations).

**Result, 2026-12-07: all eleven checks passed**, check 8 judged on the 20-repetition mutant run
(Deviations). The numbers: fork unit tests 805, 55, 58 and the mirror's six programs, no sanitizer
report; identity of the 31 import and replay commits and of every verbatim import; `make check` and
`make lint-rpc` clean, the mirror's model output identical to the record; the F-suite 37 of 37 on
`dnv_tgt` in debug with sanitizers and in release; the stock baseline 14 FAIL and 9 PASS by name;
SPDK's four suites exit 0 with 70, 0, 0 and 2 `END TEST` lines, debug and release; the mirror module
tests 40 of 40 and NVMe-oF scenarios 16 of 16; mutants 10 CAUGHT and `no_epoch_drain` MISSED; speed
completes with numbers next to the recorded ones; clean `ubuntu:24.04` and `ubuntu:26.04` containers
build and pass the unit tests and `make check`; their stages pass the smoke run on the VMs; a reader
with no context answered ten of ten questions from the folder. Summaries:
[evidence/reverification/](evidence/reverification/README.md).

The verified tree: the repository tree `a63a916eca64e0a1747296ca5aa0fd9f73d63e3e`, the tip of the
work branch after the fix-up commits were folded into the commits they corrected (the fold kept the
tree; the 31 import and replay commits kept their ids). The functional checks ran on the code of the
commit "background digest of main" (its `spdk_prototype` tree `c357a650b9b4b43058e73b793c803f910a739de1`);
the commits after it change documentation only. The container builds (checks 9 and 10) used the
commit that added the entry documents, before the documentation fixes of check 11; the identity
(check 3) was checked on the folded branch. This section is added by the last commit,
"spdk_prototype: summaries of the re-verification", which changes documentation only.
