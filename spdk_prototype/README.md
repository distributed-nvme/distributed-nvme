# spdk_prototype: the blobstore fork and dnv_mirror for dnv's SPDK data plane

This is the one entry point, for people and for LLMs. Read it first. Commands are run from this
folder (`spdk_prototype/`) unless a line says otherwise.

## 1. What this folder is

dnv (distributed-nvme) is a distributed NVMe-oF block storage system. On the `main` branch its data
plane is the Linux kernel: dm-thin, md RAID1, the kernel NVMe target and host. The data plane is
moving to SPDK v26.09, so that dnv can change its data plane's source and ship it with the project
instead of relying on a kernel it does not control (the owner's reason, in
[docs/investigation/context/author_messages.md](docs/investigation/context/author_messages.md)).
This folder holds the two prototypes of that move, in one build:

- **The blobstore fork** ([blobstore/](blobstore/README.md)), the thin-provisioning layer: copies of
  SPDK's `lib/blob`, `lib/lvol` and `module/bdev/lvol` with 30 commits of fixes and additions on
  top, built out of tree against an unmodified SPDK.
- **`dnv_mirror`** ([mirror/](mirror/README.md)), the redundancy layer: an out-of-tree RAID1-like
  bdev module with its design, unit tests and a VM test harness.

One program, `dnv_tgt` ([app/dnv_tgt/](app/dnv_tgt/)), holds SPDK, the forked lvol stack,
`dnv_mirror` and a few test RPCs; both test suites run against it. Apart from the repository's
`LICENSE` (one level up), the `main` branch, the public repository and what section 3 downloads
(SPDK v26.09 from github.com, Ubuntu packages), the folder needs nothing outside itself. The carried documents still name files of the original work that were not carried,
marked "(local only, not in the repo)" ([docs/HISTORY.md](docs/HISTORY.md), "Reading carried documents").

**Status:** assembled on 2026-12-06 and 2026-12-07 from the two prototypes and re-verified on
2026-12-07: all eleven checks of [section 7](#7-state) passed on this code (repository tree
`a63a916e`; one deviation: the mutants ran 20 times, see section 7).

## 2. Rules

These rules outlive the job that assembled the folder; they replace the mirror's old brief.

1. **SPDK programs run only on a test VM, reached by ssh. Never on the build host** (a desktop, a
   container, WSL2), not even with `--help`. SPDK programs are `dnv_tgt`, `spdk_tgt`, `nvmf_tgt`,
   `bdevperf`, `bdev_svc`, `esnap`, `spdk_trace`, SPDK's `setup.sh`, every script under SPDK's
   `test/lvol/` and `test/nvmf/`, and the mirror harness. The build host compiles, links, and runs
   the CUnit unit tests and pure-Python tools (the checks, the mirror's model). How this is enforced:
   - On the build host, `make` and the scripts only build binaries and read them (`nm`, `ldd`).
   - Tests run only from a *stage* (a directory shaped like an SPDK tree) that
     [scripts/vm-run.sh](scripts/vm-run.sh) copies to the VM named in `local.env`.
   - [scripts/vm-setup.sh](scripts/vm-setup.sh) writes the marker file `/etc/dnv-test-vm` on the VM.
     Without it none of the scripts starts SPDK (the binaries themselves carry no check): the VM-side wrapper ([scripts/vm/run.sh](scripts/vm/run.sh)),
     the staged copies of SPDK's `test/common/autotest_common.sh` and of the fork's
     `test/lvol/dnv/issue3113_md0_race.sh`, and the mirror harness (`run_all.sh`, `common.py`) all
     refuse. Only the staged copies get the check; `blobstore/spdk/` stays as it is.
   - A preflight checks the VM before every suite (marker, CPUs, memory, hugepages, modules, tools,
     `ldd` of every staged binary) and stops when something is missing.
2. **Never push without the owner.** Work is committed to a local branch; the owner reviews and
   pushes. The repository's `origin` is public.
3. **Nothing under `blobstore/spdk/` changes except through a commit that keeps the difference from
   upstream reviewable:** SPDK's layout and names, one change per commit, an SPDK-style subject
   (`lib/blob: ...`), a test. See [section 9](#9-how-to).
4. **Open decisions are the owner's** ([section 8](#8-open-decisions)). Do not settle one in code. A
   "bug fix" that amounts to one of them is a decision.
5. **The mirror's design is changed in the open.** Where the design is wrong or unclear, write it
   down in [mirror/docs/DESIGN_ISSUES.md](mirror/docs/DESIGN_ISSUES.md) with the reading you chose.
   The rules its model checked (superblock changes, the start rule, the anchor rule, a start being
   all or nothing) must not be weakened. No code is copied from Linux or any GPL source.
6. **The folder stays self-contained and anonymous:** no path outside it, no user name, host name,
   VM address or build-host path in any file. Outside things are named with the labels of
   [docs/HISTORY.md](docs/HISTORY.md), "Reading carried documents". `make check` enforces this
   ([scripts/check_portable.py](scripts/check_portable.py)); run it before every commit.
7. **Carried documents are records.** They were copied and only their paths were rewritten. Correct
   them in their own commit and say why; do not reword them in passing.

## 3. Quick start on a build host

Supported build hosts: x86-64 with AVX2, Ubuntu 24.04 or 26.04, native or WSL2 (WSL2 itself is not
tested; read [section 10](#10-wsl2-and-a-first-run-on-a-new-machine) first). The build needs about
10 GB of disk, network access to github.com during the bootstrap, and no root except for installing packages.

```
git clone https://github.com/distributed-nvme/distributed-nvme.git
cd distributed-nvme
git checkout dev
cd spdk_prototype
scripts/install-deps.sh               # prints the apt command line
scripts/install-deps.sh --yes         # runs it (as root or through sudo)
scripts/bootstrap.sh                  # clones SPDK v26.09 into spdk-26.09/ and builds it (debug, ASan, UBSan)
scripts/bootstrap.sh --release        # adds spdk-26.09-rel/ (release); needed for VARIANT=release
make                                  # everything, debug variant, into build/
make unit-run                         # the fork's 3 and the mirror's 6 unit-test programs
make check                            # static checks
make VARIANT=release                  # the release variant, into build-rel/
```

`make help` lists every target and knob (`JOBS=`, `V=1`, `WERROR=0`, `SPDK_DIR=` to reuse a built
v26.09 tree, `WITH_FORK=0` for diagnosis). The bootstrap pins SPDK to commit
`0bbb7fe4dccfb31e8d446da8822360704949d1e9` and refuses anything else. A built SPDK tree cannot be
moved afterwards: clone the repository where it will stay.

Two warnings are harmless. A newer git prints "warning: refs/tags/v26.09 e1a7838a1213... is not a
commit!" while the bootstrap clones: v26.09 is an annotated tag (tag object `e1a7838a`, commit
`0bbb7fe4`), and the bootstrap checks the commit right after. On Ubuntu 26.04 (gcc 15) every
compile with SPDK's flags prints "cc: warning: '-mavx10.1' is aliased to 512 bit since GCC14.3 and
GCC15.1 ..." (about 900 lines in `spdk-26.09/.dnv-build.log`, about 40 in `make`): the compiler
driver's note on SPDK's own flag `-mno-avx10.1` (`spdk-26.09/mk/spdk.common.mk`), not a diagnostic
of the code; `-Werror` is not affected. gcc 13 (Ubuntu 24.04) prints nothing.

`make unit-run` must end like this (asserts and seconds vary a little; the test counts may not):

```
  program          result   tests  passed  failed   asserts  sanitizer  seconds  expected
  blob_ut          PASS       805     805       0    246888          0        3  805 tests
  lvol_ut          PASS        55      55       0      2370          0        0  55 tests
  vbdev_lvol_ut    PASS        58      58       0      4000          0        0  58 tests
  concurrency_ut   PASS        13      13       0      2037          0        0  13 tests
  dnvtest_ut       PASS        12      12       0      3253          0        0  12 tests
  fill_ut          PASS         -       -       -         -          0        2  "all ok"
  format_ut        PASS        22      22       0      2913          0        0  22 tests
  io_ut            PASS        16      16       0       480          0        0  16 tests
  owner_ut         PASS         -       -       -         -          0        0  "all ok"
all 9 unit-test programs passed (logs: unit-logs)
```

Paths in this output are relative to `build/` (`build-rel/` for `VARIANT=release`): each program's
log is `build/unit-logs/<program>.log`. The expected "all ok" is matched without regard to case
([mk/unit-run.sh](mk/unit-run.sh)): `owner_ut` prints "all ok", `fill_ut` "ALL OK". The unmodified
SPDK v26.09 has 500, 37 and 23 tests in the first three. `make check` runs the portability check,
the citation check of the mirror design (130 quotes of SPDK source), the checksum of the generated
RPC header, the guard and the `nm` audit (these two each with a negative control that must fire);
it ends with `make check: all checks passed`.

## 4. Functional tests on a test VM

You need a dedicated test machine reached by ssh: key-based login in batch mode, passwordless
sudo, apt access, Ubuntu 26.04 (the only release tested), x86-64 with AVX2, a few GB of free disk.
The scripts may install packages, load modules, reserve hugepages, kill SPDK processes, disconnect
every kernel NVMe-oF host connection (`nvme disconnect-all`), delete the nftables table `inet
dnvtest`, remove SPDK's sockets, lock, shared-memory and hugepage files, and create and delete their
own directories (`DNV_VM_DIR` of `local.env`, `/var/lib/dnvtest`, `/var/tmp/dnvtest`); nothing
else. One VM can serve both kinds of suites; two VMs let them run at the same time.

| | Blobstore suites | Mirror suites |
|---|---|---|
| vCPUs | at least 8 (core masks 0xF, 0x10, 0x20, 0x40; core 7 for host tools) | at least 4 |
| RAM | at least 16 GiB | 16 GiB was used so far (less: a warning) |
| Hugepages | 4096 x 2 MiB | 2048 x 2 MiB |
| Kernel | `nvme-tcp`, `nvme-fabrics`, `nbd`; veth, bridge, network namespaces, iptables `comment` | hugetlbfs |
| Tools | `nvme-cli`, `fio`, `jq`, `bc`, `python3`, `iproute2`, `iptables`, GNU coreutils `dd` (Ubuntu 26.04's default uutils `dd` fails every O_DIRECT IO; the setup installs GNU coreutils) | `python3`, `nftables` or `iptables` |

```
cp local.env.example local.env        # set DNV_TEST_VM=<user>@<host> (and DNV_TEST_VM_MIRROR, optional)
scripts/vm-setup.sh                   # once per VM: packages, modules, hugepages, the marker
make stage                            # debug: all, mutants, build/stage-dnv, -spdk, -stock
make VARIANT=release stage            # release: the same under build-rel/
scripts/vm-run.sh --stage build/stage-dnv preflight
```

Then the suites, one at a time per VM (each script has `--help`):

| Command | Runs | Expected (the recorded result) |
|---|---|---|
| `scripts/vm-run.sh f-smoke` | one F-suite script (`f-<name>` for any of the 14) | `DNV-RESULT smoke.smoke PASS` |
| `scripts/vm-run.sh --rounds 5 fsuite` | the 14 F-suite scripts on `dnv_tgt`, debug with sanitizers | 37 of 37 `DNV-RESULT` lines PASS, no sanitizer report |
| `scripts/vm-run.sh --variant release --rounds 30 fsuite` | the same, release (about 25 minutes) | 37 of 37 PASS |
| `scripts/vm-run.sh stock-baseline` | the 12 first-version F-suite scripts on stock SPDK | 23 cases, 14 FAIL and 9 PASS by name, as recorded (FAIL is the expected outcome here) |
| `scripts/vm-run.sh spdk-all` (also with `--variant release`) | SPDK's `lvol.sh`, `blobstore_grow.sh`, `max_growable.sh`, `nvmf_lvs_grow.sh` with fork-linked programs | each exits 0; `END TEST` lines 70, 0, 0, 2 |
| `scripts/vm-run.sh mirror --repeat 2` | the mirror harness: 20 module tests and 8 NVMe-oF scenarios, twice | 56 passed (module 40 of 40, NVMe-oF 16 of 16), no sanitizer report |
| `scripts/vm-run.sh mutants --repeat 2 --timeout 300` | 11 broken builds of the module against the tests that should catch them | 10 CAUGHT, `no_epoch_drain` MISSED (judged equivalent; recorded over two runs, 8 + 2, after tests 19 and 20 were added); any other MISSED mutant makes the run exit 1 (VERDICT FAIL). `no_freeze_guard` is caught only by a timing window (about one run in seven): use `--repeat 20`, section 7 |
| `scripts/vm-run.sh --variant release speed --reps 3` | the mirror's speed measurements | completes (a measurement, not a gate); with 2048 hugepages item 5 ends "Cannot allocate memory" and the run exits 1 (VERDICT FAIL) as recorded: measure it with `--only 5 --replace-leg-mb 256` ([mirror/README.md](mirror/README.md)) |

The mirror suites use `DNV_TEST_VM_MIRROR` when it is set, else `DNV_TEST_VM`. Each call locks the
build host, checks the VM's marker, locks the VM, deploys the stage, cleans the VM, runs the
preflight and the suite, collects the logs and cleans again. Results land on the build host in
`results/<time>-<vm>-<stage>-<suite>/` (ignored by git; `DNV_RESULTS_DIR` moves them): `summary.txt`
holds the result lines, the comparison with the record and a `VERDICT`. Exit status: 0 passed, 1
failed, 2 wrong use, 75 the VM stayed busy. The F-suite: [blobstore/README.md](blobstore/README.md);
the harness: [mirror/README.md](mirror/README.md), [mirror/test/harness/README.md](mirror/test/harness/README.md).

## 5. Map of the folder

```
Makefile  mk/           the one build (make help); mk/fork.mk builds the fork
scripts/                the build host's scripts and the checks; scripts/vm/ runs on the VM
local.env.example       template for the ignored local.env (test VMs, jobs)
blobstore/README.md     the fork: what, why, how it is built and tested, how to change it
blobstore/spdk/         the fork, in SPDK's own layout (BSD-3-Clause, SPDK's LICENSE)
blobstore/docs/         the prototype's plan, write-up, status, progress, upstream patches, old scripts
mirror/README.md        dnv_mirror: what, how it is built and tested, the design reading order
mirror/module/          the module's C sources and its public header
mirror/test/unit/       six CUnit programs
mirror/test/harness/    the Python VM tests (module, NVMe-oF, mutants, speed)
mirror/design/          the design: requirements, decisions, design, contracts, test plan, model
mirror/docs/            implementation notes, design issues, progress, review findings
app/dnv_tgt/            dnv_tgt and its test RPCs (dnvtest)
python/                 dnv_rpc.py: a JSON-RPC client for SPDK and dnv_mirror
docs/background/        a digest of dnv's main branch, with pointers into it
docs/investigation/     the record of the move-to-SPDK investigation (carried whole)
docs/evidence/          summaries of test runs: blobstore/ and mirror/ (old runs), reverification/
docs/HISTORY.md         how this folder was assembled; how to read carried documents
ignored, made by the scripts: spdk-26.09/, spdk-26.09-rel/ (SPDK clones), build/, build-rel/,
                        results/, local.env
```

Start here, by task:

- **Change the fork:** [blobstore/README.md](blobstore/README.md), then the write-up
  [blobstore/docs/blobstore_prototype_result.md](blobstore/docs/blobstore_prototype_result.md).
- **Change the mirror:** [mirror/README.md](mirror/README.md), then [mirror/design/DESIGN.md](mirror/design/DESIGN.md)
  and [mirror/docs/ARCHITECTURE.md](mirror/docs/ARCHITECTURE.md) (how the code realizes the design).
- **Add a test:** a fork unit test into `blobstore/spdk/test/unit/lib/...` (SPDK's own, extended);
  a fork functional test into `blobstore/spdk/test/lvol/dnv/` (read its `common.sh`), its name into
  `FSUITE` and its cases into `FSUITE_CASES` of `scripts/vm-run.sh`; a mirror unit test into
  `mirror/test/unit/`; a mirror VM test into `mirror/test/harness/` ([its README](mirror/test/harness/README.md)).
  A new expected number needs a reason in the commit.
- **Read the design and the background:** [docs/background/README.md](docs/background/README.md),
  [mirror/design/README.md](mirror/design/README.md), [docs/investigation/README.md](docs/investigation/README.md).
- **Work on the build or the test scripts:** `make help`, and `--help` of each script in `scripts/`.
  Comments and messages in `Makefile`, `mk/` and `scripts/` (also `make check`'s headings) that
  cite "plan N.M" refer to the implementation plan that assembled this folder. It is not in the
  repository ([docs/HISTORY.md](docs/HISTORY.md), decision 24) and is not `blobstore/docs/blobstore_prototype_plan.md`.
  The comment beside each citation says what the code does; the READMEs are the reference.

## 6. Background in one page

dnv has a Go control plane: a gateway (the API), a worker that makes nodes follow etcd, and one
agent per node that drives the local kernel. Agents never talk to etcd. A **disk node (DN)** gives
one raw disk, handed out in extents. A **controller node (CN)** runs the volume logic and exports
volumes to hosts over NVMe/TCP with ANA multipath. All data lives on DNs.

The words you meet everywhere ([digest](docs/background/dnv_main_digest.md), section 2):

- **storage pool**: the unit that serves volumes. **cntlr**: one instance of a pool on one CN; the
  primary serves IO, the standbys wait ANA inaccessible for a failover.
- **slice**: a vertical shard of a pool, one thin pool on the primary; volumes are striped across
  the slices. A slice is built from **groups**.
- **leg**: one copy of a group's data; a group is one leg or a RAID1 over its legs. **side**: the
  part of a leg on one DN (two sides while a leg migrates).

What a controller node uses today and what replaces it (digest section 5.1, from the record):

| Job | Kernel on `main` | SPDK data plane |
|---|---|---|
| thin provisioning, snapshots | dm thin-pool per slice, dm-thin volumes | thin lvols in SPDK lvol stores: **the blobstore fork**; where the thin layer sits is open (O1) |
| striping across slices | dm-striped | open (O16), not built |
| concat of a slice's groups | dm-linear | a concat module under the lvol store: designed, not built |
| redundancy | md RAID1 over legs | **`dnv_mirror`** (not SPDK's raid1) |
| reaching the legs | the kernel NVMe host | `bdev_nvme` |
| export to hosts | the kernel NVMe target (nvmet) | SPDK's NVMe-oF target |

Neither prototype touches the control plane; the agents on `main` know nothing about SPDK. The seam
an SPDK back end would replace is the agents' path down to the kernel: the `OsClient` interface
(`common/osclient.go` on `main`), the wrappers the agents hold, and the agent gRPC contract (digest
section 4). Read a file of `main` from this branch:

```
git fetch origin main:refs/remotes/origin/main     # a full clone has origin/main already
git show origin/main:common/osclient.go
```

The digest is pinned to `main` at `cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38`; [docs/background/README.md](docs/background/README.md)
says how to follow its pointers and check for later changes. The investigation that chose this
path: [docs/investigation/](docs/investigation/README.md) (start with `SUMMARY.md` and `DECISIONS.md`).

## 7. State

The re-verification (the owner's decision) is eleven checks on the same code (the functional ones
from stages built in a fresh clone, the containers one documentation commit later, the identity on
the final branch; the differences are documentation only). All passed on 2026-12-07; the summaries are in
[docs/evidence/reverification/](docs/evidence/reverification/README.md).

| # | Check | Pass when | Result |
|---|---|---|---|
| 1 | fresh clone, bootstrap both variants, `make` both | builds finish, `-Werror` clean, guard and audit clean | PASS |
| 2 | unit tests (debug) | 805, 55, 58 tests and the mirror's six programs pass; no sanitizer report | PASS |
| 3 | identity of the replay and the imports | the fork equals the old series commit by commit; imports byte-identical | PASS |
| 4 | `make check`, `make lint-rpc`, the mirror model | all clean; 130 citations found; model results as its README states | PASS |
| 5 | F-suite on `dnv_tgt`, debug (5 rounds) and release (30 rounds) | 37 of 37 PASS each; no sanitizer report | PASS: 37 / 37 both |
| 6 | stock baseline | the 14 FAIL and 9 PASS of the record, by name | PASS: 14 FAIL, 9 PASS |
| 7 | SPDK's four suites, debug and release | each exits 0; `END TEST` lines 70 and 2 | PASS: 70, 0, 0, 2 |
| 8 | mirror harness, mutants, speed | 40 of 40, 16 of 16; 10 CAUGHT, `no_epoch_drain` MISSED; speed completes | PASS: 40, 16; mutants with `--repeat 20` (below) |
| 9 | clean containers `ubuntu:24.04` and `ubuntu:26.04` | clone, deps, bootstrap, `make`, `make unit-run`, `make check` succeed | PASS (gcc 13, gcc 15) |
| 10 | the container builds on a VM (smoke) | preflight, two F-suite scripts, two mirror tests pass | PASS |
| 11 | a reader with no context follows this README | answers from the folder alone; builds and runs the unit tests | PASS: 10 of 10 |

Check 8: `no_freeze_guard` (a frozen mirror still writes) is caught only when writes are parked as
the lease freezes the mirror, about one run in seven; the recorded run caught it in 1 of 2. With the
recorded `--repeat 2` it was missed (9 caught); with `--repeat 20` all 10 were caught and
`no_epoch_drain` was missed in all 20. The check is judged on the 20-repetition run; the owner may
decide otherwise. Verified tree and dates: [docs/HISTORY.md](docs/HISTORY.md), "Verification".

Old summaries: [docs/evidence/](docs/evidence/) (`blobstore/`, `mirror/`); the re-verification's:
[docs/evidence/reverification/](docs/evidence/reverification/README.md). Build hosts: one desktop (Ubuntu 24.04 userland,
gcc 13), clean Ubuntu 24.04 and 26.04 containers (checks 9 and 10). **WSL2 itself is not tested.**

Known gaps:

- New compared with the old runs: the combined `dnv_tgt`; sanitizers on the F-suite (the old
  blobstore runs used a patched `spdk_tgt`, debug without sanitizers, and release); one SPDK
  configure for both; the `x86-64-v3` baseline for the mirror (it used `-march=native`); the fork's
  lvol stack under the mirror's tests (they linked stock lvol; NVMe-oF scenario 8 now puts the
  fork's lvol store on a mirror, the first joint test).
- The mirror: `TEST_PLAN.md` items 4.21-4.27 have no test of their own; a multipath leg is not
  tested; the full stack only by a stand-in; only malloc legs on one VM over loopback.
- The blobstore: measurement M1 and the crash model never ran (the VM has no NVMe disks); M2/M3
  were not repeated and stay labelled "measured on the patched tree".
- gcc 15 only through the Ubuntu 26.04 container (it prints the `-mavx10.1` note of section 3).
  Debug information holds the build host's compile paths (stages are otherwise path-free).

## 8. Open decisions

Nothing in this folder settles them. Each line names the document that explains it.

Blobstore, section 2 of [blobstore/docs/blobstore_prototype_result.md](blobstore/docs/blobstore_prototype_result.md)
(decisions D1-D7; the same write-up numbers the defects D1-D10 in its section 4 and its patches
1-14, which are not the series commits 1-30; [blobstore/README.md](blobstore/README.md) "What it
changes, by topic" maps them):

- **D1** Review 29523 fails a whole dirty load after an interrupted multi-page blob delete: add the
  draft fix "13a" before it (recommended there), record the risk, or drop 29523.
- **D2** Keep the snapshot-failure and rename-revert commits (kept)? Fix seven more stock
  failure-path bugs of snapshot and clone, or leave them recorded (recorded)?
- **D3** The create-tracking commit (the last one): keep (current), drop, or reduce.
- **D4** After a failed md write that may have landed: release cluster and page (current), or keep.
- **D5** A stock lib/lvol leak when a store's creation fails late: fix it, or record it (recorded).
- **D6** Update the investigation record's topic briefs beyond the results added (not done).
- **D7** Change a VM (NVMe disks, sysrq) for measurement M1 and the crash model (not done).
- Also: report the stock bugs of the write-up's section 9.2 upstream (nothing was posted).

The investigation, part 2 of [docs/investigation/DECISIONS.md](docs/investigation/DECISIONS.md) (a
heading each). Part 2 keeps its numbering, so it also lists O12 and O13, which the author has
settled, and O7 and O11, settled in part; each line says which.

- **O1** Where thin provisioning lives: above or under the mirror (decide this first).
- **O2** The mirror's rule when legs fail.
- **O3** Where the truth about leg membership lives.
- **O4** The scope of the term: per slice, or per data-plane process.
- **O5** Sizes: lvol cluster, metadata ratio, mirror region.
- **O6** Slices per volume under CSI, and pools.
- **O7** How a slice grows. Partly settled (part 1, row 10); legs in place or appended stays open.
- **O8** Snapshots and clones in the first release (the answer decides O1).
- **O9** How a disk node reaches its disk.
- **O10** Hosts: which kernels, and whether dnv manages them.
- **O11** SPDK base and branch. Settled for the prototype (part 1, row 11); the final pin is open.
- **O12**, **O13** Settled by the author: "acknowledged means durable", yes (part 1, row 8); a
  process restart to drop one stuck slice, no (row 9).
- **O14** Multi-active, when it is taken up again.
- **O15** A question to the author: which "dm raid1" is meant.
- **O16** Smaller open points that the briefs list.
- **O17** Points of the mirror's protocol that the evidence leaves open.

The mirror, "Open items" of [mirror/README.md](mirror/README.md):

- `TEST_PLAN.md` items 4.21-4.27 have no test of their own.
- `DESIGN_ISSUES.md` items 8 (an accepted cost), 10 (choices the design left open) and 13 (the
  shutdown behaviour, described only in `IMPLEMENTATION.md`).
- The mutant `no_epoch_drain` is not caught and was judged equivalent.
- The concat, the gate and the agents are not built; `CONTRACTS.md` says what each must provide.
- No durable write-intent map and no two-leg floor in the first version, unlike the investigation
  (`REQUIREMENTS.md` section 6).

## 9. How to

**Change the fork and keep it comparable with upstream.** Edit the files under `blobstore/spdk/` as
you would in SPDK itself, one change per commit with an SPDK-style subject, a body that says why,
and a test (a unit test in the fork's `test/unit/`, or an F-suite case). The difference from
upstream is then always one command away:

```
git log --oneline f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- blobstore/spdk
git diff f2d82738aa039f220c19aeeb8e3285a254eb18f1 HEAD -- blobstore/spdk
cd blobstore/spdk && git format-patch --relative -o /tmp/fork-patches f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- .
```

`f2d82738` is the pristine import of v26.09; the patches of the last line apply to an SPDK v26.09
tree with `git am`. Details: [blobstore/README.md](blobstore/README.md).

**Move to a new SPDK version.** One commit replaces the fork's upstream files (those of the import
commit) with the new version's, exactly, and removes ours; our commits are re-applied with `git am
-3`, conflicts resolved per commit; the new version is pinned; sections 3 and 4 run again against
the numbers above. Steps, and why to keep a v26.09 tree: [blobstore/README.md](blobstore/README.md).

**Add an RPC to the fork.** Four files change together and the decoder header's SHA-256 is pinned
in [mk/fork.mk](mk/fork.mk): the steps are in [blobstore/README.md](blobstore/README.md), "How to add an RPC".

## 10. WSL2 and a first run on a new machine

WSL2 is designed for, not tested. Checklist:

1. x86-64 with AVX2 (`grep -c avx2 /proc/cpuinfo` is not 0), Ubuntu 24.04 or 26.04. Without AVX2,
   `scripts/bootstrap.sh --arch x86-64-v2`, and the VM's CPU must match.
2. On WSL2, clone inside the Linux file system (the home directory), never under `/mnt/c`: there the
   build is slow and loses executable bits. `scripts/bootstrap.sh` refuses such a folder.
3. Prefer the git inside WSL2. A Windows-side checkout keeps LF endings (`.gitattributes`), not modes.
4. WSL2 gives the distribution half of the machine's memory by default. Sanitizer links are large;
   lower `JOBS` on a small machine (`make JOBS=4`, `scripts/bootstrap.sh --jobs 4`).
5. After the Windows host slept, the clock can jump and `make` warns of files "in the future". Rerun.
6. The test VM must be reachable by ssh from inside WSL2 (a VM on the same Windows host, or a remote
   machine); creating one is outside this folder. Put its address only in `local.env`.
7. Then: section 3, `make check` clean, section 4 (to read `main`, section 6). The build host needs
   no hugepages and must never start an SPDK program.

## 11. Licences

- `blobstore/spdk/` is SPDK's code under SPDK's BSD-3-Clause licence,
  [blobstore/spdk/LICENSE](blobstore/spdk/LICENSE). Every file there keeps its own header, also the
  17 files of `test/lvol/dnv/`, which the series wrote with the same identifier.
- Everything else is MIT, under the repository's `LICENSE` file one level above this folder. New
  source files carry `SPDX-License-Identifier: MIT`. Nothing is copied from the Linux kernel.
- The binaries link SPDK statically: whoever distributes them must meet the licences of SPDK and
  the libraries it bundles.
