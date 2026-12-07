# Open questions and known issues

State on 2026-12-07, after the re-verification ([README.md](README.md), section 7). This file lists
in one place every question still open for the owner, and every issue found while this folder
was assembled and verified that was not fixed. Nothing here settles a question: each item says
what is open and where it is explained. No issue below changes a recorded result.

1. Questions for the owner: the decisions this work could not take.
2. Issues found and not fixed: each with when it shows and why it was left.
3. Limits of what was tested, and harmless messages.

## 1. Questions for the owner

### 1.1 Check 8: accept the 20-repetition mutant run?

The mutant `no_freeze_guard` (a frozen mirror still writes to its legs; the rule of
`mirror/design/DESIGN.md` 11.3) is caught only by a timing window of the NVMe-oF scenario
`deposed_primary`: when writes are parked as the lease freezes the mirror. That happens about one
run in seven.

- The recorded run (`run_mutants.py --repeat 2`) caught it in 1 of 2 runs.
- In the re-verification:
  - with `--repeat 2` it was missed: 9 of 10 caught, VERDICT FAIL;
  - with `--repeat 20` all 10 were caught, and `no_epoch_drain` (judged equivalent) was missed
    in all 20 repetitions: VERDICT PASS.
- The mirror worktree's own old binary misses it the same way, so the repackaging is not the cause.
- The plan named no repetition count. Check 8 was judged on the 20-repetition run.

Details: [docs/evidence/reverification/README.md](docs/evidence/reverification/README.md), and
[docs/HISTORY.md](docs/HISTORY.md), "Deviations from the plan".

Open:

- **Accept or overrule.** Nothing was pushed. To overrule, check out another branch, then:
  1. Keep the work: `git branch spdk-prototype-candidate dev`.
  2. Move `dev` back to where it was before (the initial commit, `376a32fa`):
     `git branch -f dev 376a32fa`.
- **Should one run always catch `no_freeze_guard`?** Today only the timing window catches it. A
  test that reliably freezes the mirror while writes are parked would be a new test in
  [mirror/design/TEST_PLAN.md](mirror/design/TEST_PLAN.md) and the harness. Tests are the owner's
  to change.
- **Which repetition count is the record from now on?** Two sources give `--repeat 20`:
  - [mirror/README.md](mirror/README.md), "The mutants";
  - the command line in [mirror/test/harness/README.md](mirror/test/harness/README.md).

  The recorded result in [docs/evidence/mirror/](docs/evidence/mirror/) came from `--repeat 2`.

### 1.2 Pushing `dev`

`dev` is local only. Before `git push origin dev`, three points to know:

- Series commits 3 and 4 contain the word "Fixes" followed by an SPDK issue number (2144 and
  3113). Once pushed, GitHub may read that text as a reference to this repository's own issues of
  those numbers. The replayed commits are never rewritten: rewording them would break check 3.
- The verbatim import commits hold the original desktop's absolute paths and the two private VM
  addresses (accepted, decision 23 in [docs/HISTORY.md](docs/HISTORY.md)). The files of the final
  tree hold none, and `make check` keeps it so. Once pushed, that history is public.
- The quick start in [README.md](README.md), section 3 (`git clone` from GitHub, then
  `git checkout dev`) works only after the push.

### 1.3 Cleaning up

Nothing was deleted. What can go, when the owner chooses:

- **On the original desktop** (local only, not in the repo):
  - the superseded sources: the patched SPDK clones, the blobstore working folder, the mirror's
    design folder and worktree, and the two blobstore write-ups at the top of the repository;
  - the work folder of this assembly (about 17 GB with the verification clones and results).
- **Docker volumes** of checks 9 and 11 (about 17 GB together): `dnv-verify-c2404`,
  `dnv-verify-c2604` and `dnv-fresh-eyes`.
- **On the test VMs:** the deployed stages under `/var/tmp/dnv-spdk-prototype/stages/`. They
  include `fixtest-dnv-release`, a 177 MB stage that a reviewer left on the blobstore VM.
  `scripts/vm-run.sh` has no command that deletes a stage.

### 1.4 The blobstore fork: D1-D7

Explained in section 2 of
[blobstore/docs/blobstore_prototype_result.md](blobstore/docs/blobstore_prototype_result.md), with
the options summarized in [blobstore/README.md](blobstore/README.md), "Open decisions".

Two other numberings in the same write-up are not these decisions:
- the defects D1-D10 of its section 4;
- its patches 1-14, which are not the series commits 1-30.

The decisions:

- **D1** Review 29523 makes a dirty load of the whole store fail after an interrupted multi-page
  blob delete. Options:
  - add the draft fix "13a" before it (recommended there; tested only on an older base);
  - record the risk;
  - drop 29523.

  The replayed commits are not rewritten, so any change would now be a new commit on top of the
  fork.
- **D2** Two parts:
  - keep the snapshot-failure commit and the rename-revert commit? (Kept today.)
  - fix seven more stock failure-path bugs of snapshot and clone, or leave them recorded?
    (Recorded today.)
- **D3** The create-tracking commit (the last of the series): keep (current), drop, or reduce.
- **D4** After a failed metadata write that may have reached the disk: release the cluster and the
  page (current), or keep the claim.
- **D5** Stock lib/lvol leaks the base descriptor when a store's creation fails after the blobstore
  was created: fix it, or record it (recorded).
- **D6** Update the investigation record's topic briefs beyond the results already added (not done).
- **D7** Change a VM (NVMe disks, sysrq) for measurement M1 and the crash model (not done).
- **Also open:** report upstream the stock bugs of the write-up's section 9.2. Nothing was posted.

### 1.5 The investigation: O1-O17

Explained in part 2 of [docs/investigation/DECISIONS.md](docs/investigation/DECISIONS.md), one
heading each. Some of them are settled, in whole or in part:
- O12 and O13 are settled by the author;
- O7 and O11 are settled in part.

| Item | Question | State |
|---|---|---|
| **O1** | Where thin provisioning lives: above or under the mirror. Decide this first. | open |
| **O2** | The mirror's rule when legs fail. | open |
| **O3** | Where the truth about leg membership lives. | open |
| **O4** | The scope of the term: per slice, or per data-plane process. | open |
| **O5** | Sizes: lvol cluster, metadata ratio, mirror region. | open |
| **O6** | Slices per volume under CSI, and pools. | open |
| **O7** | How a slice grows. | partly settled (part 1, row 10); legs in place or appended is open |
| **O8** | Snapshots and clones in the first release. The answer decides O1. | open |
| **O9** | How a disk node reaches its disk. | open |
| **O10** | Hosts: which kernels, and whether dnv manages them. | open |
| **O11** | The SPDK base and branch. | settled for the prototype (part 1, row 11); the final pin is open |
| **O12** | "Acknowledged means durable". | settled: yes (part 1, row 8) |
| **O13** | A process restart to drop one stuck slice. | settled: no (part 1, row 9) |
| **O14** | Multi-active, when it is taken up again. | open |
| **O15** | A question to the author: which "dm raid1" is meant. | open |
| **O16** | The smaller open points that the briefs list. | open |
| **O17** | The points of the mirror's protocol that the evidence leaves open. | open |

### 1.6 The mirror

Explained in [mirror/README.md](mirror/README.md), "Open items".

- **Plan items without a test.** Items 4.21-4.27 of
  [mirror/design/TEST_PLAN.md](mirror/design/TEST_PLAN.md) have no test of their own. The harness
  has module tests 1-20. The seven items:
  - 4.21 a partly written remove (F16);
  - 4.22 a source change, then a crash (F17);
  - 4.23 a hung superblock write (F18);
  - 4.24 a forced start's term and lineage (F19);
  - 4.25 the saved map of a leg another lineage wrote (F20);
  - 4.26 a create or add with `wipe` over legs that hold an old or newer superblock;
  - 4.27 a fill under a steady read load on the same regions finishes.
- **Untested setups.** A multipath leg (TEST_PLAN 5.7) is not tested. The full stack (5.8) is
  tested only through a stand-in. All tests use malloc legs, on one VM, over loopback.
- **Items of [mirror/docs/DESIGN_ISSUES.md](mirror/docs/DESIGN_ISSUES.md):**
  - 8: an accepted cost. A failed write may be seen by a concurrent read and then lost; an
    acknowledged write is never lost.
  - 10: choices the design left open, for example that the failure time in the status is
    wall-clock milliseconds.
  - 13: the shutdown behaviour, described only in
    [mirror/design/IMPLEMENTATION.md](mirror/design/IMPLEMENTATION.md).
- **The mutant `no_epoch_drain`** is not caught and was judged equivalent: the per-region copy
  barrier already drains. The drain stays in the design.
- **The parts around the mirror** are specified only by what they must provide
  ([mirror/design/CONTRACTS.md](mirror/design/CONTRACTS.md)). The concat, the gate and the agents
  are not built. Clone features are out of scope
  ([mirror/design/REQUIREMENTS.md](mirror/design/REQUIREMENTS.md), section 7).
- **Deliberate differences from the investigation record:** no durable write-intent map and no
  two-leg floor in the first version (REQUIREMENTS.md, section 6). The record's open items on the
  mirror are O2, O3 and O17.

### 1.7 Code changes that wait for a decision

Under the plan's rule 9.2, any change to the Makefile, `mk/` or `scripts/` means running checks
1-10 again. That rule kept the small code issues of section 2.1, and the hardening ideas of
section 2.2, out of this work. Two questions follow:

- Fix the issues of 2.1 now in one commit with a full re-run, or with the next real code change?
- Which items of 2.2, if any, are worth taking up?

## 2. Issues found and not fixed

### 2.1 Small issues in code files

Each was checked against the files of this commit:

- **Citations of the plan.** 17 comments and messages cite the implementation plan by section
  ("plan 7.6"). That plan is local only, not in the repo. Where they are:
  - [Makefile](Makefile): 9, including `make check`'s headings ("== portability (plan 7.6)",
    "== guard ... (plan 5.6)", "== nm audit (plan 5.9)");
  - `mk/dnv.mk`: 2;
  - `mk/fork.mk`, `mk/spdk-ext.mk`, `mk/spdk-flags.mk`, `scripts/fork-guard.py`,
    `scripts/lint-rpc.sh` and `scripts/nm-audit.sh`: 1 each.
- **The RPC checksum message.** When the SHA-256 of the generated RPC header does not match,
  [mk/fork.mk](mk/fork.mk) says to run `make lint-rpc` and then update `RPC_AUTOGEN_SHA256`; the
  comment above that variable says the same. That order cannot work: `lint-rpc` needs the header
  and stops at the same check. The working order is in [blobstore/README.md](blobstore/README.md),
  "How to add an RPC": put the printed value into `RPC_AUTOGEN_SHA256` first, then run
  `make lint-rpc`.
- **The header of [scripts/vm-run.sh](scripts/vm-run.sh)** lists the steps as "deploy the stage,
  lock the VM, clean, ...". The code locks the build host, checks the VM's marker and locks the VM
  before it deploys. README.md section 4 gives the code's order.
- **The unit-run comment.** The Makefile comment above the unit-run expectations says "ok" stands
  for a program that prints "all ok". It does not say that the match ignores case (`fill_ut`
  prints "ALL OK"). `mk/unit-run.sh` says so.

A note that is out of date: [docs/HISTORY.md](docs/HISTORY.md), "Deviations from the plan", and
the work folder's report (local only, not in the repo) still list two problems that no longer
exist:
- the `--help` of `scripts/bootstrap.sh` and `scripts/lint-rpc.sh` printing lines of code;
- the usage of `scripts/nm-audit.sh` stopping mid-sentence.

Both were fixed by the review of the build system (finding BLD-17) before the verification. These
three scripts, and `scripts/build.sh`, now print exactly their comment block.

### 2.2 Review findings judged real and left

Before the verification, independent reviews covered the build system, the test system, the
mirror harness's adaptation and the portability check. They reported 79 findings:

| Outcome | Findings |
|---|---|
| fixed | 53 |
| confirmed and left | 24 (23 judged not worth a change now, plus H4) |
| not confirmed | 2 |

H4 was judged worth fixing, but its file belonged to another fixer, and it was never taken up.

The 24 findings left are listed here. The ids are the reviews' own; the records are in the work
folder (local only, not in the repo). None of them affects a gate. Most are latent, or need a
deliberate unusual setting.

**Build system**

- **BLD-11.** A `-j` in an inherited `MAKEFLAGS` environment variable is overridden by the
  injected `-j$(JOBS)`: with `MAKEFLAGS=-j2` in the environment, `make` still runs `JOBS` jobs at
  once. `JOBS=` and a `-j` on the command line work as documented.
- **BLD-14.** The nm audit passes a binary without `spdk_bs_init` as "no lvol stack", even where
  "fork" is expected. A stripped binary falls back to `nm -D`. No binary is stripped today, and
  `make check-app` covers `dnv_tgt`.
- **BLD-22.** There is no lock around a build folder. Two `make` runs on the same `BUILD_DIR` with
  different flags can remove each other's objects, and the generated header uses a fixed `.tmp`
  name. Run one `make` per build folder at a time. That rule is not written in README.md.

**Test system** (`scripts/vm-run.sh`, `scripts/stage.sh`, `scripts/vm/`)

- **R3: a stale VM lock.** If the build host vanishes without closing its connection (for example
  a WSL2 machine shut down, or the network lost), the VM lock can stay held for about 2 h 11 min.
  The cause: sshd's default sends no keepalive, so only the kernel's TCP keepalive ends the
  connection. Meanwhile the next run stops with "held by another build host", exit 75. No
  recovery is written down. The recovery is to kill, on the VM, the process holding
  `DNV_VM_DIR/vm.lock`, or to reboot the VM.
- **R5: harness verdicts.** For the mirror harness suites, the verdict in `summary.txt` is the
  harness's exit status plus the sanitizer scan, with no count check. At the gates the counts
  were checked by hand. Three cases are not covered:
  - a run with `--only`;
  - a wrong `--repeat`;
  - `no_epoch_drain` turning CAUGHT.
- **N3: a case reported twice** counts by its last line. Only a stock stage, which accepts exit
  status 1, could hide a FAIL this way, and no script reports a case twice.
- **N4: an ssh message in the results.** The run ssh's own messages (for example
  `Connection to <host> closed by remote host.`) can reach `out.log` and the 40-line fallback in
  `summary.txt`. These are build-host files. `make check` would catch a VM name or address before
  a commit.
- **N5: odd values of `DNV_VM_DIR`.** The check of `DNV_VM_DIR` accepts some odd values, for
  example a folder under `/var/lib` or `/opt`. Also, `scripts/vm/clean.sh` does not compare
  `--vm-dir` with the marker's `vm_dir`.
- **N6: CRLF in `local.env`.** A `local.env` with CRLF line endings gives confusing errors
  (`$'\r': command not found`, a path with an invisible CR). Nothing detects the CR. This matters
  on WSL2 with a Windows editor.
- **N7: an unquoted glob in `scripts/stage.sh`.** A loop whose last copy is skipped returns 1 and
  stops the script without a message. Latent: today every glob entry matches regular files only.
- **N8: symlinks in the leak checks.** In `scripts/stage.sh`, the `test/` rule is a string test,
  and the leak check does not follow symbolic links. Each stage holds 5 relative links, all of
  them SPDK's own (in `spdk-26.09/scripts/pkgdep/`).
- **N9: sanitizer runtimes.** A sanitizer runtime that the build host cannot resolve ("not found")
  is silently not copied into the stage, and the binary classification lacks the nm audit's
  `nm -D` fallback. The VM's preflight `ldd` would still report the missing library.
- **N10: unlisted F-suite scripts.** An `f-<name>` script whose cases are not listed in
  `FSUITE_CASES` always fails. `issue3113_md0_race.sh` prints no `DNV-RESULT` line; run it
  through `run --`. On stock stages, exit status 1 is accepted for every script.
- **Binary text in the leak check** (noted by the test-system fixer, not numbered). The leak check
  of `scripts/stage.sh` uses `grep -rI`, so a NUL byte in a staged text file would hide a
  host-path leak in that file.

**Mirror harness** (`mirror/test/harness/`)

- **H4: copying missing libraries.** `scripts/vm-run.sh --copy-missing-libs` copies the libraries
  the VM lacks and runs the preflight once, not in a loop of up to three rounds as the plan asked.
  Its `--help` does not say that the copies last only until the next deploy. Neither VM needs it
  today.
- **H8: `DNV_RESULTS_DIR` overridden.** `scripts/vm-run.sh --env DNV_RESULTS_DIR=...` redirects
  the harness's results away from the folder that is collected. The results then stay on the VM,
  and `summary.txt` falls back to the end of `out.log`. On the build host `DNV_RESULTS_DIR` is
  the collection folder; on the VM the wrapper sets it for the harness. The two meet only through
  a deliberate `--env`.
- **H9: absolute `run_dir` fields.** Under `scripts/vm-run.sh` the harness's results folder lies
  outside the stage, so the `run_dir` fields of `summary.json` stay absolute
  (`/var/tmp/dnv-spdk-prototype/runs/...`). The harness README says so, but the docstring of
  `display_path` in `mirror/test/harness/common.py` ("results files keep no absolute path") claims
  too much.
- **Small leftovers** (noted by the harness fixer, not numbered):
  - after the re-exec under sudo, the `SUDO=()` lines of `mirror/test/harness/run_all.sh` are dead
    code;
  - the VM's sudo prints "'-E' is ignored" for `sudo -E`. That is harmless: the `DNV_*` values
    are passed through `env`.

**Portability check** (`scripts/check_portable.py`)

- **PORT-R8: home paths.** The only generic home path it looks for is the Linux home folder
  prefix. The check misses:
  - home-relative forms: `~/...` and `$HOME/...`;
  - `/root/...`;
  - macOS and Windows homes: `/Users/...` and `/mnt/c/Users/...`.

  Today the tree has none of them. Run-time user or host names were rejected as patterns: they
  would match ordinary words such as "dev" or "build".
- **PORT-R11: link forms not checked.** Reference-style Markdown links, `href`/`src` attributes
  and link targets containing parentheses are not checked. The tree has none.
- **PORT-R12: the working copy, not the index.** The check reads the working copy, not the staged
  content, so a leak that is staged while the working copy is clean passes. `make check` in a fresh
  clone (checks 1 and 9) reads the committed content.
- **PORT-N7: the check's own files.** The check's own three files are exempt from the generic
  home-folder and private-address rules. They are still scanned for the original login, subnet
  and VM names.
- **PORT-N8: encoded forms.** Escaped forms (`\/`, `%2F`), UTF-16 and compressed content are not
  decoded. The tree has none.
- **PORT-N9: configuration mistakes.** A misspelt section name in
  [scripts/check_portable.conf](scripts/check_portable.conf) silently disables its rule, and a
  glob that matches nothing is not reported.
- **PORT-N10: only one SPDK tree for citations.** Citations are checked only against
  `spdk-26.09/`. After `scripts/bootstrap.sh --release-only` (which creates only
  `spdk-26.09-rel/`), `make check` skips every citation with a note.

### 2.3 Documentation notes (optional precision)

- **The syncup row of the digest.** The row in
  [docs/background/dnv_main_digest.md](docs/background/dnv_main_digest.md), 2.2, says that a change
  of a pool is sent as syncups to all its sides and cntlrs. That is true, but its pointer
  (`architecture.md`, Common agent rules, Full sync) does not say it. On `main`, `core_glossary.md`
  (syncup) and `dnv-worker.md` RW14 do.
- **The deterministic-names row** of the same section summarizes `cnagent.md` CN21 without its
  first step: an NQN that the stored requests of two cntlrs name belongs to no pool. This is an
  omission, not an error.
- **The fallback fetch.** [docs/background/README.md](docs/background/README.md), step 1, and
  README.md section 6 fetch `main` from `origin`. A clone whose `origin` has no `main` (a fork, or
  a clone made from a bundle) needs the GitHub URL instead:
  `git fetch https://github.com/distributed-nvme/distributed-nvme.git main:refs/remotes/origin/main`.
- **The disk estimate.** README.md section 3 asks for about 10 GB of disk. Measured:
  - both variants built, without stages: 4.4 GB;
  - the verification clone with the stages of section 4: 7.3 GB.

### 2.4 Rule slips during the assembly

None started an SPDK program on a build host, and none changed a result or a committed file.

- The mirror harness's mutant runner was started on the build host with `--list`, which prints a
  table. The rule says the harness runs only on a test VM, "not even with `--help`".
- A reviewer ran a stubbed copy of `run_all.sh` on the build host, with its `sudo` replaced by a
  script that only printed its arguments. This included a `--help` call.
- A git bundle was written into the repository's root for a few seconds and removed at once.
- The agent that wrote the digest extracted copies of `main`'s documents into its session scratch
  folder. That folder is outside the two folders the work could write to. The copies were deleted
  at the end. This one is not in [docs/HISTORY.md](docs/HISTORY.md); the first three are.

## 3. Limits of what was tested, and harmless messages

**Not tested:**

- **WSL2 itself.** It is designed for, not tested. See [README.md](README.md), section 10.
- **The blobstore measurements.** Measurement M1 and the crash model never ran: the VMs have no
  NVMe disks (D7). M2 and M3 were not repeated and stay labelled "measured on the patched tree".
- **gcc 15** was used only through the `ubuntu:26.04` container (checks 9 and 10).
- **The mirror** ran only on malloc legs, one VM, over loopback (1.6).

**Known and harmless:**

- **Speed item 5** (replace copy) ends "Cannot allocate memory" with the default leg size on a VM
  with 2048 hugepages, so a full speed run exits 1. That is the same as the recorded run, and it
  was measured the same way: `--only 5 --replace-leg-mb 256`.
- **gcc 15 driver note.** gcc 15 prints a note about `-mavx10.1` on every compile that uses SPDK's
  own `-mno-avx10.1` flag. The flag is SPDK's, and `-Werror` is not affected.
- **git warning on Ubuntu 26.04.** The git of Ubuntu 26.04 prints
  "warning: refs/tags/v26.09 ... is not a commit!" when the bootstrap clones the tag. The bootstrap
  checks the commit id.
- **Debug information** inside the ELF files holds the build host's compile paths. Stages are
  otherwise free of host paths.
- **`make check` and git errors.** `make check` stops with status 2 when git fails for any reason
  other than "not a git repository". An example is a clone owned by another user, as in a
  root-owned container mount. Set `git config --global --add safe.directory <path>` there.
