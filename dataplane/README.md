# dataplane: dnv's data plane on SPDK

This is the one entry point, for people and for LLMs. Read it first. Commands are run from this
folder (`dataplane/`) unless a line says otherwise.

## 1. What this folder is

dnv (distributed-nvme) is a distributed NVMe-oF block storage system. This folder is its data
plane: the program `dnv_tgt` that every disk node (DN) and controller node (CN) runs, built from
SPDK v26.09 with dnv's own lvol stack and bdev modules, and the suites that test it; dnv builds
it from this source and ships it with its Go programs. The folder holds, in one build:

- **The blobstore fork** ([blobstore/](blobstore/README.md)), the thin-provisioning layer: copies of
  SPDK's `lib/blob`, `lib/lvol` and `module/bdev/lvol` with 69 changes of fixes and additions, one
  row each in the fork's change table, built out of tree against an unmodified SPDK.
- **`dnv_mirror`** ([mirror/](mirror/README.md)), the redundancy layer: an out-of-tree RAID1-like
  bdev module with its design, unit tests and a VM test harness.
- **Four more bdev modules:** `dnv_concat` ([concat/](concat/README.md)), a slice's groups as one
  device under its lvol store; `dnv_gate` ([gate/](gate/README.md)), suspend and resume at the top
  of each exported namespace; `dnv_stripe` ([stripe/](stripe/README.md)), a volume striped over its
  slices, with member views for clones; `dnv_blk4k` ([blk4k/](blk4k/README.md)), 4096-byte blocks
  over a drive of 512-byte blocks.
- **The lab** ([lab/](lab/README.md)): the data-plane suite of dnv's Go agents. It starts each
  node's `dnv_tgt` with its role's start-up config and the agents beside it, and drives them over
  their gRPC as a scripted worker over the full stack; with it the consistency campaign, which
  judges crash and fault scenarios by one oracle.
- **The performance kit** ([perf/](perf/README.md)): the stacks measured side by side (raw drives,
  stock SPDK, the dnv stack, and a kernel stack built by hand as a baseline), the unclean-load
  measurement and the AWS runbook ([perf/aws/](perf/aws/README.md)).

One program, `dnv_tgt` ([app/dnv_tgt/](app/dnv_tgt/)), holds SPDK, the forked lvol stack, the five
bdev modules, its own RPCs `dnv_tgt_get_info` (its version, API version, build and instance, by
which an agent checks it and tells a restart: row 145) and `dnv_tgt_probe_bdev` (a read of one
block of a bdev, by which a disk node's agent probes its disk: row 160) and a few test RPCs; the F-suite, the mirror
harness, the modules' lane suites, the lab, the campaign and the kit run against it (SPDK's own
suites run SPDK's programs linked with the fork, the stock baseline stock SPDK programs). Its
product build, without the test RPCs and SPDK's other bdev modules, is the one the release ships
(section 3). The folder holds no control-plane code: dnv's Go agents in the repository around it
drive each node's `dnv_tgt` over its JSON-RPC (section 6). Apart from the repository's `LICENSE`
(one level up), the inputs of rule 6's exception and what section 3 downloads (SPDK v26.09 from
github.com, Ubuntu packages), the folder needs nothing outside itself.

What it holds, in numbers (sections 3 and 4 give the commands and the expected results):

| Part | Tests |
|---|---|
| the fork | 69 changes against SPDK v26.09 (`scripts/fork-diff.sh --stat`: 93 files, about +37,800 and -510 lines); its unit tests `blob_ut` 1021, `lvol_ut` 59, `vbdev_lvol_ut` 65; the F-suite, 20 scripts with 67 cases; the stock baseline, 12 of those scripts on stock SPDK, 23 outcomes |
| the C unit tests | 21 CUnit programs: the fork's 3, the mirror's 9 (`tgt_probe_ut`, of `dnv_tgt`'s probe, among them), 2 each of the concat, the gate and the stripe, 3 of the adapter |
| the mirror harness | 45 tests (37 module tests, 8 NVMe-oF scenarios); the mutants: 19 broken builds of `dnv_tgt` (the mirror's 11, the gate's 7, the stripe's 1), 18 caught and `no_epoch_drain` judged equivalent |
| the module lane suites | concat 7 cases, gate 20, stripe 11, blk4k 10 |
| the lab | 65 cases at one slice, 30 of them also at four slices, each on dnv's Go agents; the campaign's 13 scenarios; 749 unit tests on the build host |
| the performance kit | the lane matrix's 19 cases, its run on 512-byte blocks 3, its `failover` matrix 3 (`x_failover`, `x_unclean`, `x_stale_read`); 575 unit tests on the build host |

**Failover**, as the lab and the kit run it: a lease of 4 s, a leg deadline of 2 s and a margin of 3
s (decision row 140). A new primary skips the lease wait only on the evidence of decision row 139:
every leg of the pool confirmed at the term in the request it converges, and every mirror of the
pool running at that term with a clean start, not forced (`lease_skipped`); otherwise it waits one
lease and the margin from its own receipt of the confirmations (`lease_waited`; row 150). The mirror's
lease flag, which the gate reads on every host IO, is 0 held and serving, 1 lost, 2 held but not
serving (no mirror of the pool's term running). The slice stores are made at metadata ratio 10 (row
138; the leg-operation cases' pool pins 100, `flows_m6.M6_RATIO`), and every lvol store load
recovers with upstream's batched scan, 16 reads at a time (`recovery_qd`; fork changes 61 and 62,
row 137). What stays open about it is in [open_questions.md](open_questions.md), section A.

**The documents beside the code:** the decisions in force, each with its reason, are
[docs/DECISIONS.md](docs/DECISIONS.md) (cited as "row N" or "decision row N"); every measured
figure, with the machine, build and settings it was measured with, is
[docs/MEASURED_VALUES.md](docs/MEASURED_VALUES.md); the stock SPDK defects found here are written up
as ready-to-post reports in [docs/upstream/](docs/upstream/README.md) (none is posted); everything
still unresolved is [open_questions.md](open_questions.md) (section 7).

## 2. Rules

These rules hold for every change to this folder.

1. **SPDK programs run only on a test VM, reached by ssh. Never on the build host** (a desktop, a
   container, WSL2), not even with `--help`. SPDK programs are `dnv_tgt`, `spdk_tgt`, `nvmf_tgt`,
   `bdevperf`, `bdev_svc`, `esnap`, `spdk_trace`, SPDK's `setup.sh`, every script under SPDK's
   `test/lvol/` and `test/nvmf/`, and the mirror harness. The build host compiles, links, and runs
   the CUnit unit tests and pure-Python tools (the checks, the mirror's model). How this is enforced:
   - On the build host, `make` and the scripts only build binaries and read them (`nm`, `ldd`).
   - Tests run only from a *stage* (a directory shaped like an SPDK tree) that
     [scripts/vm-run.sh](scripts/vm-run.sh) copies to the VM named in `local.env`.
   - [scripts/vm-setup.sh](scripts/vm-setup.sh) writes the marker file `/etc/dnv-test-vm` on the VM.
     Without it none of the scripts starts SPDK (the binaries themselves carry no check): the
     VM-side wrapper ([scripts/vm/run.sh](scripts/vm/run.sh)), the staged copies of SPDK's
     `test/common/autotest_common.sh` and of the fork's `test/lvol/dnv/issue3113_md0_race.sh`, and
     the mirror harness (`run_all.sh`, `common.py`) all refuse. Only the staged copies get the
     check; `blobstore/spdk/` stays as it is.
   - A preflight checks the VM before every suite (marker, CPUs, memory, hugepages, modules, tools,
     `ldd` of every staged binary) and stops when something is missing.
2. **Never push without the owner.** Work is committed to a local branch; the owner reviews and
   pushes. The repository's `origin` is public.
3. **Every change to the fork gets a row in the fork's change table and a test, and keeps SPDK's
   layout and names.** The fork is `blobstore/spdk/`; its change table is "The fork's changes
   against SPDK v26.09" in [blobstore/README.md](blobstore/README.md), a row's title an SPDK-style
   subject (`lib/blob: ...`); `scripts/fork-diff.sh` prints the whole difference from upstream. See
   [section 9](#9-how-to).
4. **Open decisions are the owner's** ([open_questions.md](open_questions.md), section A, and the
   product design questions of its section D; [section 8](#8-open-decisions)). Do not settle one in
   code. A "bug fix" that amounts to one of them is a decision.
5. **The mirror's design is changed in the open.** Where the design is wrong or unclear, write it
   down in [mirror/docs/DESIGN_ISSUES.md](mirror/docs/DESIGN_ISSUES.md) with the reading you chose.
   The rules its model checked (superblock changes, the start rule, the anchor rule, a start being
   all or nothing) must not be weakened; `make check` runs the model on the configurations that
   finish ([section 3](#3-quick-start-on-a-build-host)). No code is copied from Linux or any GPL
   source.
6. **The folder stays self-contained and anonymous:** no path outside it, no user name, host name,
   VM address or build-host path in any file, and no symbolic link or gitlink that leads out of
   it. Outside things are named with the labels below. The folder lives in dnv's repository
   beside the repository's other files, which this rule does not cover. `make check` enforces
   this ([scripts/check_portable.py](scripts/check_portable.py)); run it before every commit.
   **The exception:** the build reads a few inputs from dnv's repository around the folder, for
   the lab, which drives dnv's Go agents: `make agents` builds the Go programs `dnv-agent` and
   `dnv-agent-test` from the repository's Go module (its `cmd/dnv-agent`), `make pb` makes the
   lab's Python message classes from its `pb/schema.proto`, and the stage takes its role start-up
   configs `deploy/dnv/dnv-tgt-dn.json` and `deploy/dnv/dnv-tgt-cn.json` (the stage list's source
   `root`). `[root-inputs]` of [scripts/check_portable.conf](scripts/check_portable.conf) lists
   them; the stage list may read nothing else of the repository, and `make check` holds it to the
   list.

**Labels for things outside the folder** (rule 6):

| Label | Means |
|---|---|
| `spdk-26.09/<path>`, `spdk-26.09/<path>:<line>` | upstream SPDK v26.09 source. It resolves in this folder after `scripts/bootstrap.sh` has made the clone `spdk-26.09/`; line numbers are v26.09's |
| `spdk-26.09-rel/<path>` | the release clone that `scripts/bootstrap.sh --release` makes |
| an SPDK path without a prefix (`lib/blob/blobstore.c`, `module/bdev/lvol/vbdev_lvol.c`; also a path into SPDK's own scripts and python folders where the text speaks of SPDK, such as its rpc.py) | SPDK's own tree, not this folder; `blobstore/spdk/<path>` is the fork's file of that path |
| `<user>@<host>` | a test machine's ssh destination; the real one is written only into the ignored `local.env` |
| the repository's `<path>` (`pb/schema.proto`, `deploy/dnv/`, `cmd/dnv-agent`, `doc/llm/dataplane.md`) | a file or folder of dnv's repository around this folder, by its path from the repository's root: the inputs of rule 6's exception, and the agents, suites and documents the text points to |

## 3. Quick start on a build host

Supported build hosts: x86-64 with AVX2, Ubuntu 24.04 (gcc 13) or 26.04 (gcc 15), native, in a
container or on WSL2 (on WSL2, read [section 10](#10-wsl2-and-a-first-run-on-a-new-machine)
first). The build needs disk (about 4.5 GB with both variants built and no stages, about 9.5 GB
with the mutants and the stages of [section 4](#4-functional-tests-on-a-test-vm) of both variants),
network access to github.com during the bootstrap, and no root except for installing packages.

```
git clone https://github.com/distributed-nvme/distributed-nvme.git
cd distributed-nvme/dataplane
scripts/install-deps.sh               # prints the apt command line
scripts/install-deps.sh --yes         # runs it (as root or through sudo)
scripts/bootstrap.sh                  # clones SPDK v26.09 into spdk-26.09/ and builds it (debug, ASan, UBSan)
scripts/bootstrap.sh --release        # adds spdk-26.09-rel/ (release); needed for VARIANT=release
make                                  # everything, debug variant, into build/ (both dnv_tgt builds)
make unit-run                         # the fork's 3, the mirror's 9, 2 each of the concat, the gate and the stripe, 3 of the adapter
make check                            # static checks
make VARIANT=release                  # the release variant, into build-rel/
```

`make help` lists every target and knob (`JOBS=`, `V=1`, `WERROR=0`, `SPDK_DIR=` to reuse a built
v26.09 tree, `WITH_FORK=0` for diagnosis). Run one `make` at a time per build folder (`build/`,
`build-rel/`): two at once in the same folder write the same objects and stages, and nothing locks
them against each other (`make` and `make VARIANT=release` may run together). The bootstrap pins
SPDK to commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9` and refuses anything else. A built SPDK
tree cannot be moved afterwards: clone the repository where it will stay.

From the repository's root the same goals run through its `Makefile`: `make dataplane` (this
folder's default goal), `make dataplane-product`, `make dataplane-release` (the release variant's
product build), `make dataplane-unit` (`unit-run`), `make dataplane-check` and `make
dataplane-stage`; the root's `make release` puts `build-rel/product/bin/dnv_tgt` into dnv's
release archive beside the Go programs. The repository's own suites that run `dnv_tgt` (the Go
agents' unit tests on a fake of its JSON-RPC, the conformance suite that sends the same RPC
scripts to the fake and to a real `dnv_tgt`, and the system suites on the lane) are the
repository's, described in its `doc/llm/`.

`dnv_tgt` is built twice ([decision row 146](docs/DECISIONS.md)), and `make` builds both:

| Build | Target | Output | What it links |
|---|---|---|---|
| test | `make app` | `build/bin/dnv_tgt` | every bdev module SPDK built (`spdk_bdev.pc` pulls them in), SPDK's accel and keyring modules, dnvtest's test RPCs ([app/dnv_tgt/dnvtest.c](app/dnv_tgt/dnvtest.c)) and the five dnv modules; the lane suites run it |
| product | `make product` | `build/product/bin/dnv_tgt` | the same program without dnvtest, the five dnv modules and an explicit list of SPDK libraries (`PRODUCT_SPDK_LIBS` in the [Makefile](Makefile)): the event framework, the bdev and NVMe-oF subsystems with the subsystems they depend on, the NVMe-oF target, `bdev_nvme`, `bdev_aio` and the fork's lvol stack; no other bdev module, no keyring module and no accel module but the software one |

The release ships `build-rel/product/bin/dnv_tgt` (`make VARIANT=release product`); the dnv stage
carries it as `dnv/build/product/bin/dnv_tgt` ([scripts/stage-files.txt](scripts/stage-files.txt)).
Both builds carry their version, `git describe --tags --always --dirty` of the repository
("unknown" without git), as `DNV_TGT_VERSION`; a new version rebuilds the app's objects. Each says
which it is: `dnv_tgt_get_info` answers `"build": "product"` or `"test"` (row 145), and the start
notice in the log names the build. No macro tells the two apart (both builds compile the same
objects, and the product link leaves out `dnvtest.o`): the value follows from whether dnvtest is
linked.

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
  blob_ut          PASS      1021    1021       0    408197          0       15  1021 tests
  lvol_ut          PASS        59      59       0      2689          0        0  59 tests
  vbdev_lvol_ut    PASS        65      65       0      4738          0        0  65 tests
  concurrency_ut   PASS        13      13       0      2039          0        0  13 tests
  core_ut          PASS         4       4       0       257          0        1  4 tests
  dnvtest_ut       PASS        12      12       0      3253          0        0  12 tests
  fill_ut          PASS         -       -       -         -          0        2  "all ok"
  format_ut        PASS        32      32       0      3099          0        0  32 tests
  io_ut            PASS        16      16       0       481          0        0  16 tests
  lease_ut         PASS        13      13       0       185          0        0  13 tests
  owner_ut         PASS         -       -       -         -          0        0  "all ok"
  tgt_probe_ut     PASS         8       8       0       796          0        0  8 tests
  concat_ctl_ut    PASS         9       9       0      5975          0        0  9 tests
  concat_io_ut     PASS         8       8       0      7875          0        0  8 tests
  gate_ctl_ut      PASS        15      15       0      5585          0        0  15 tests
  gate_io_ut       PASS        15      15       0      4251          0        0  15 tests
  stripe_ctl_ut    PASS         6       6       0      3342          0        0  6 tests
  stripe_io_ut     PASS        11      11       0     26165          0        0  11 tests
  blk4k_ctl_ut     PASS         6       6       0      1401          0        0  6 tests
  blk4k_io_ut      PASS         8       8       0     76631          0        0  8 tests
  blk4k_layer_ut   PASS         7       7       0     66043          0        1  7 tests
all 21 unit-test programs passed (logs: unit-logs)
```

Paths in this output are relative to `build/` (`build-rel/` for `VARIANT=release`): each program's
log is `build/unit-logs/<program>.log`. The expected "all ok" is matched without regard to case
([mk/unit-run.sh](mk/unit-run.sh)): `owner_ut` prints "all ok", `fill_ut` "ALL OK". The unmodified
SPDK v26.09 has 500, 37 and 23 tests in the first three. `make check` runs the portability check,
the citation check (every quote of SPDK source in the `CITATIONS.md` of `mirror/design/`, 131
quotes, and of the `design/` folder of each other module, against `spdk-26.09/`), the mirror's
model (`make check-model`, which needs no SPDK tree: [the model](mirror/design/model/README.md) of
the superblock and start rules on its three configurations that finish below its state limit,
each of which must end with an `ok:` line, and the mutant `any-start`, a negative control it must
catch; about two minutes), the checksum of the generated RPC header, the third-party notices
(`make check-notices`: `THIRD_PARTY_NOTICES` made again from the SPDK tree and compared, and no
static archive in the link that it does not cover; section 11), the guard and the `nm` audit
(these two each with a negative control that must fire), and the product audit
(`make check-product`, [scripts/nm-audit.sh](scripts/nm-audit.sh) `product`: the product's bdev
modules, the RPCs it must carry and the RPC families it must not, with two negative
controls: the test build's `dnv_tgt` and SPDK's own `spdk_tgt` must be refused, each rule firing);
it ends with `make check: all checks passed`.

The Python unit tests of the lab and of the performance kit also run on the build host (no SPDK,
no socket, no device), from this folder, after `make pb` (the lab's message classes of the
repository's `pb/schema.proto`, made by `/usr/bin/protoc` into `build/pb/`):
`python3 -m unittest discover -s lab/tests/unit` (749 tests) and
`python3 -m unittest discover -s perf/tests/unit` (575 tests); `make pyunit` makes the classes and
runs both.

## 4. Functional tests on a test VM

You need a dedicated test machine reached by ssh: key-based login in batch mode, passwordless
sudo, apt access, Ubuntu 26.04 (the only release tested), x86-64 with AVX2, a few GB of free disk.
The scripts may install packages, load modules, reserve hugepages, kill SPDK processes, disconnect
every kernel NVMe-oF host connection (`nvme disconnect-all`), delete the nftables table `inet
dnvtest`, remove SPDK's sockets, lock, shared-memory and hugepage files, and create and delete their
own directories (`DNV_VM_DIR` of `local.env`, `/var/lib/dnvtest`, `/var/tmp/dnvtest`); nothing
else. One VM can serve both kinds of suites; two VMs let them run at the same time. The machine of
the performance kit (`scripts/vm-setup.sh --perf`, refused on a WSL2 kernel: not the lane) also
gets `AUTO -all` in `/etc/mdadm/mdadm.conf`, and the clean step undoes the kernel stack (md, dm,
nvmet) a perf run left from its registry ([perf/README.md](perf/README.md)). A perf run whose
layout asks for it (`cpufreq.governor`: `aws-stage-a.json` and `aws-rehearsal.json`, the
bare-metal box's) sets every CPU to the `performance` frequency governor and leaves it so; one
whose DNs take NVMe drives deletes the lvol stores earlier runs left on the drives its layout
gives them.

| | Blobstore suites | Mirror suites |
|---|---|---|
| vCPUs | at least 8 (core masks 0xF, 0x10, 0x20, 0x40; core 7 for host tools) | at least 4 |
| RAM | at least 16 GiB | 16 GiB (less: a warning) |
| Hugepages | 4096 x 2 MiB | 2048 x 2 MiB |
| Kernel | `nvme-tcp`, `nvme-fabrics`, `nbd`; veth, bridge, network namespaces, iptables `comment` | hugetlbfs |
| Tools | `nvme-cli`, `fio`, `jq`, `bc`, `python3`, `iproute2`, `iptables`, GNU coreutils `dd` (Ubuntu 26.04's default uutils `dd` fails every O_DIRECT IO; the setup installs GNU coreutils) | `python3`, `nftables` or `iptables` |

The performance kit's suite (`perf`) needs at least 8 vCPUs, 15 GiB and 4096 hugepages, and what
its layout's processes take ([perf/README.md](perf/README.md)). A smaller machine may run it (the
small-machine allowance, decision row 143 of [docs/DECISIONS.md](docs/DECISIONS.md)): for the perf
suite only, a layout whose numbers are discarded (`"numbers": "discard"`) and that has a `machine`
entry (`cpus`, `mem_mib`) gives the minimums itself, the entry's vCPUs and memory and the layout's
own hugepages. [perf/layouts/tiny-2cpu.json](perf/layouts/tiny-2cpu.json) is one: 2 vCPUs, 7000
MiB, 1824 pages.
Such a machine is prepared with `scripts/vm-setup.sh --vm blobstore --hugepages-exact N` (exactly N
pages, which the clean step of every run keeps; 1824 for `tiny-2cpu.json`). Every other suite
keeps the minimums of the table.

```
cp local.env.example local.env        # set DNV_TEST_VM=<user>@<host> (and DNV_TEST_VM_MIRROR, optional)
scripts/vm-setup.sh [--hugepages N | --hugepages-exact N]   # once per VM: packages, modules, hugepages, the marker
make stage                            # debug: all, mutants, the Go agents, the lab's classes, build/stage-dnv, -spdk, -stock
make VARIANT=release stage            # release: the same under build-rel/
scripts/vm-run.sh --stage build/stage-dnv preflight
```

`make stage` builds dnv's Go agents from the repository around this folder (`make agents`: Go,
the version the repository's `go.mod` names, on the `PATH`) and the lab's message classes (`make
pb`: `/usr/bin/protoc` of Ubuntu's protobuf-compiler, whose classes run on the lane's
python3-protobuf), and the dnv stage carries both with the roles' start-up configs (rule 6's
exception); `scripts/vm-setup.sh` installs the lane's python3-grpcio and python3-protobuf, which
the preflight checks.

Then the suites, one at a time per VM (each script has `--help`). The table gives each command,
what it runs and its expected result; [the regression](#the-regression), after it, runs the
regression's list of them in one call.

| Command | Runs | Expected |
|---|---|---|
| `scripts/vm-run.sh f-smoke` | one F-suite script (`f-<name>` for any of the 20) | `DNV-RESULT smoke.smoke PASS` |
| `scripts/vm-run.sh --rounds 1 fsuite` | the 20 F-suite scripts ([blobstore/README.md](blobstore/README.md), "Tests") on `dnv_tgt`, debug with sanitizers, one round of `snapshot_md0_race` (its default is 10) | 67 of 67 `DNV-RESULT` lines PASS, no sanitizer report |
| `scripts/vm-run.sh --variant release --rounds 30 fsuite` | the same on the release stage, 30 rounds of `snapshot_md0_race`; not in the regression ([open_questions.md](open_questions.md) C8) | 67 of 67 PASS, no sanitizer report |
| `scripts/vm-run.sh stock-baseline` | the 12 F-suite scripts of `PHASE1` ([scripts/vm-run.sh](scripts/vm-run.sh)), as they are in this folder, on stock SPDK programs | 23 outcomes, each the one `STOCK_EXPECTED` lists: the 14 cases that detect a stock defect the fork fixes FAIL (the expected outcome here), the 9 control cases PASS; the verdict is PASS when all 23 match |
| `scripts/vm-run.sh spdk-all` (also with `--variant release`) | SPDK's `lvol.sh`, `blobstore_grow.sh`, `max_growable.sh`, `nvmf_lvs_grow.sh` with fork-linked programs | each exits 0; `END TEST` lines 70, 0, 0, 2 |
| `scripts/vm-run.sh mirror --repeat 1` | the mirror harness: 37 module tests and 8 NVMe-oF scenarios, once ([mirror/test/harness/README.md](mirror/test/harness/README.md)) | 45 passed (module 37 of 37, NVMe-oF 8 of 8), no sanitizer report |
| `scripts/vm-run.sh mutants --repeat 2 --timeout 300` | 19 broken builds of `dnv_tgt` (the mirror's 11, the gate's 7 and the stripe's `stripe_view_member`, a member view that maps another member's blocks), each against the tests that should catch it, up to twice: a mutant stops at its first catch | 18 CAUGHT, `no_epoch_drain` MISSED (judged equivalent: [open_questions.md](open_questions.md) B14); any other MISSED mutant makes the run exit 1 (VERDICT FAIL). Module test 28 (`freeze_fails_parked_writes`) catches `no_freeze_guard` (a frozen mirror still writes) in every run (row 30), `stripe.view_clone` catches `stripe_view_member` (all 4096 blocks of the stripe over the views' clones read wrong). `--bdev-module mirror` runs the mirror's 11 alone (10 CAUGHT, `no_epoch_drain` MISSED), `--bdev-module gate` the gate's 7 (7 CAUGHT). Two more mutants are not builds of `dnv_tgt`: `make mutant-hydrate-race` (the fork's `blob_ut` on a patched copy, on the build host: CAUGHT, its test failing in 5 of 5 configurations) and the CN agent's test-build mutant `DNV_LAB_MUTANT=clone_no_final_check` (`agent/cnagent`'s `TestClonesMutantNoFinalCheck`: a served clone detached at once, before its copy ends, with no final check) |
| `scripts/vm-run.sh concat --repeat 1` | the concat's lane suite (7 cases, [concat/README.md](concat/README.md)), once | 7 of 7 `DNV-RESULT concat.*` lines PASS, no sanitizer report |
| `scripts/vm-run.sh gate --repeat 1` | the gate's lane suite (20 cases, 4 of them through the lane's kernel NVMe/TCP host, [gate/README.md](gate/README.md)), once | 20 of 20 `DNV-RESULT gate.*` lines PASS, no sanitizer report |
| `scripts/vm-run.sh stripe --repeat 1` | the stripe's lane suite (11 cases: 8 on stripes, 3 on member views, [stripe/README.md](stripe/README.md)), once | 11 of 11 `DNV-RESULT stripe.*` lines PASS, no sanitizer report |
| `scripts/vm-run.sh blk4k --repeat 1` | the block-size adapter's lane suite (10 cases over AIO bases of 512-byte blocks, one with a mirror over NVMe/TCP on adapter-backed lvols, the last two the lab's DN role, the Go DN agent, with the adapter under every DN's store and the kit's clear of a store an earlier run left on a DN's drive, [blk4k/README.md](blk4k/README.md)), once | 10 of 10 `DNV-RESULT blk4k.*` lines PASS, no sanitizer report |
| `scripts/vm-run.sh lab` | the lab's suite ([lab/README.md](lab/README.md)): dnv's Go agents (the stage's `dnv-agent-test`) beside every node's `dnv_tgt`, driven by the lab's scripted worker over their gRPC, over the full stack, through the lane's kernel NVMe/TCP host and an SPDK host process, 65 cases at one slice: the 12 of `flows.py` (pools, volumes, host IO, growth, the converge), the 9 failover cases of `flows_m5.py` (every part of them runs: `lab.takeover` gives its processes loopback addresses of their own), the 10 leg-operation cases of `flows_m6.py` (a raw compare of every leg after each operation), the 4 snapshot cases of `flows_m7.py`, `stripe_no_space` of `flows_m8.py` (always at four slices), the 7 clone and transfer cases of `flows_m10.py`, `single_path` of `flows_m11.py` (a Linux host on one path) and the 21 of `flows_go.py` (the agents' own rules: an agent's restart and the data plane's, the reply codes, the planned handover's hold and flip, the non-destructive creation, the served term before a handover, the forced start's one attempt, the faults under them, a new slice over a crafted store super block on reused extents, the gate watch's resume of a held gate, and two namespaces of one volume); `--only NAME[,NAME...]` runs a subset, `lab-<case>` one case | 65 of 65 `DNV-RESULT lab.*` lines PASS, no sanitizer report and no assertion line |
| `scripts/vm-run.sh lab --slices=4` | the same suite at four slices (one `dnv_stripe` per volume over the slices' lvols): 30 cases, those of `flows.py`, `flows_m5.py` and `flows_m7.py`, `stripe_no_space`, `clone`, `clone_takeover` and `clone_force_delete` (through member views), and `shared_volume` of `flows_go.py` (two gates on the volume's stripe); the leg-operation cases, the other four clone and transfer cases, `single_path` and the other cases of `flows_go.py` run at one slice only (`LAB_ONE_SLICE` of `scripts/vm-run.sh`) | 30 of 30 `DNV-RESULT lab.*` lines PASS, no sanitizer report and no assertion line |
| `scripts/vm-run.sh campaign` (`--repeat N` runs each scenario N times; on the release stage with `--variant release`) | the consistency campaign ([lab/README.md](lab/README.md), "The consistency campaign"): 13 scenarios, each a case `campaign.<scenario>` in a World of the lab's, on dnv's Go agents: kill -9 or SIGSTOP of the CN primary, every process killed at once, a DN killed or cut from the primary past the lease, kills inside a snapshot create, a merge, a large delete, a leg replace's copy, a growth and a clone's hydration, a failed metadata write at an allocation, a snapshot, a clone and a merge, an error bdev under one leg; under steady writes and allocation storms, every scenario judged by one oracle (the journals: no acknowledged write lost, no read back in time; a raw compare of every leg; `bsinspect.py` on the stores' metadata; the cluster owners after the snapshot and clone scenarios) | 13 of 13 `DNV-RESULT campaign.*` lines PASS, no sanitizer report and no assertion line; in `dn_cut` every mirror of the cut primary loses its lease or freezes, and the lease losses and the legs out are counted ([lab/README.md](lab/README.md), "The consistency campaign") |
| `scripts/vm-run.sh --variant release speed --reps 3` | the mirror's speed measurements ([mirror/README.md](mirror/README.md)) | completes (a measurement, not a gate); with 2048 hugepages item 5 ends "Cannot allocate memory" and the run exits 1 (VERDICT FAIL): measure it with `--only 5 --replace-leg-mb 256` ([open_questions.md](open_questions.md) B27) |
| `scripts/vm-run.sh --variant release measure-unclean` | [perf/unclean_load.py](perf/README.md): the load time of an lvol store after a clean unload and after a kill, against the size of its metadata region (ratios 10, 25, 100 on a 256 GiB aio store); `-- --quick` for a smoke; on a machine with drives `-- --bases nvme,malloc --nvme-traddr <bdf>`, with `--nvme-blk4k` for a drive of 512-byte blocks (its base under `dnv_blk4k`) | numbers, no pass bar: `DNV-RESULT measure.unclean PASS` when every configuration ran to the end with its checks, no sanitizer report; release stage (a debug stage gets a warning) |
| `scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix lane` | [perf/run_perf.py](perf/README.md), the performance kit: one case per configuration of the lane matrix, 19 cases (the stacks: raw drives, stock SPDK, the dnv stack on dnv's Go agents and the kernel stack built by hand; each cost of the dnv stack switched; the extended metrics, the failover rows among them), fio through the lane's kernel NVMe/TCP host and spdk_nvme_perf, one table; numbers discarded on the lane | 19 of 19 `DNV-RESULT perf.*` lines PASS, no sanitizer report; the table 333 rows, 210 with numbers, the rows that cannot run on the lane saying why (the kernel stack, two cases: `n/a: lane`; the raw case's 12 `blk4k` rows: `n/a`, the lane's disks have no option; `dnv_zoa_off`, `dnv_md_inline` and `dnv_floor`: `n/a`, the Go agents run no dnv stack with zero-on-allocate off or the metadata inline; [perf/README.md](perf/README.md), "On the lane"); its header records the CPU frequency governor (the lane: no frequency control); release stage (a debug stage gets a warning) |
| `scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane-blk4k.json --matrix lane --only raw,stock,dnv_base` | the kit's second lane run: the lane's layout over image disks of 512-byte blocks under the disk option `blk4k` (each DN's store on `dnv_blk4k`, the raw case's bare rows on the 512-byte image and its 12 rows through the adapter), numbers discarded | 3 of 3 `DNV-RESULT perf.*` lines PASS, no sanitizer report, the raw case's 12 `blk4k` rows filled; release stage |
| `scripts/vm-run.sh --variant release perf -- --layout perf/layouts/lane.json --matrix failover` | the kit's matrix `failover` on the lane: `x_failover` (three handovers, three takeovers after a `kill -9`), `x_unclean` (a dirty load at ratios 10, 25 and 100), `x_stale_read` (the hazard case, parts 1, 1n, 2 and 3); numbers discarded | 3 of 3 `DNV-RESULT perf.*` lines PASS, no row problem (the rows check the lease wait or its skip, the mirrors' `clean_start` and timers, the batched scan's log lines and the slice stores' metadata pages: [perf/README.md](perf/README.md), working choice 83), no sanitizer report |
| `scripts/vm-run.sh --timeout 7200 --variant release perf -- --layout perf/layouts/tiny-2cpu.json --matrix failover` | the same matrix on a 2-vCPU test machine under the small-machine allowance (above; [perf/README.md](perf/README.md), "On a small machine"): every CN and DN on CPU 1, fio alone on CPU 0; numbers discarded; on the debug stage the same call without `--variant release`; not run on dnv's Go agents ([open_questions.md](open_questions.md) C1) | 3 of 3 cases PASS, no row problem, no sanitizer report |

The mirror suites and `measure-unclean` use `DNV_TEST_VM_MIRROR` when it is set, else
`DNV_TEST_VM`. Each call locks the build host, checks the VM's marker, locks the VM, deploys the
stage, cleans the VM, runs the preflight and the suite, collects the logs and cleans again. Results
land on the build host in `results/<time>-<vm>-<stage>-<suite>/` (ignored by git;
`DNV_RESULTS_DIR` moves them): `summary.txt` holds the result lines, the comparison with the
expected cases and a `VERDICT`. After a run whose verdict is PASS the script deletes the disk images
(`*.img`) the suites left in the collected run directory, which can add up to gigabytes per lane
run; a failed run keeps them for the diagnosis. The scan of the collected logs counts glibc's
failed-assert line (`Assertion ... failed.`) as a sanitizer report line (`SANITIZER_RE` of
`scripts/vm-run.sh`; reported only for `stock-baseline` and `mutants`, as a sanitizer line is), and
the suites' process checks fail a case on a planned kill -9 or SIGSTOP of a process that is not
running and on an unexpected exit kept across a restart
([mirror/test/harness/README.md](mirror/test/harness/README.md)). The VM's lock is
`DNV_VM_DIR/vm.lock`, held on the VM by a `flock` that the run's ssh lock session starts, and by
the `cat` it runs: a lock left by a run that vanished (its ssh session cut, the build host
restarted) is cleared by killing, on the test machine, the processes that hold it (`sudo fuser -v
<DNV_VM_DIR>/vm.lock` lists them, `sudo fuser -k` kills them), or by restarting the test machine.
Exit status: 0 passed, 1 failed, 2 wrong use, 75 the VM stayed busy. The F-suite:
[blobstore/README.md](blobstore/README.md); the harness: [mirror/README.md](mirror/README.md),
[mirror/test/harness/README.md](mirror/test/harness/README.md).

### The regression

[scripts/regression.sh](scripts/regression.sh) runs suites of the table one after the other on the
test VM(s) of `local.env` (or of the environment), each to its end whatever the one before did. With
no argument it runs the canonical list below; with arguments, each argument is the arguments of one
`scripts/vm-run.sh` call in one word, and only those run (`scripts/regression.sh "--rounds 1 fsuite"
"mirror --repeat 1"`). `--list` prints the canonical list and runs nothing; `--log FILE` sets the
log, which holds every suite's output (default `DNV_RESULTS_DIR/regression-<time>.log`);
`--release-hugepages` gives a WSL2 lane's hugepages back at the end
([section 10](#10-wsl2-and-a-first-run-on-a-new-machine)). Before the first suite it reserves each
test VM's 2 MiB hugepage pool to the count of the VM's marker (it drops the page cache and compacts
memory, up to 6 tries: right after a build the pool may not fill), and the log names each stage's
`DNV_SOURCE` (`dataplane tree=<id> variant=... kind=... dnv_tgt=... fsuite=...
spdk=<version>@<upstream id> arch=...`, with ` dirty` at the end for a stage built from a tree with
uncommitted changes). Per suite it prints one line, at the end the total, and it exits 1 when a
suite failed:

```
SUITE [<suite string>] exit=<vm-run.sh's status> seconds=<s> results=[<folders>] verdict=<v>
TOTAL suites=<n> failed=<n> seconds=<s>
```

Build both stages from a clean tree first (`make stage`, `make VARIANT=release stage`). The
regression passes when every suite exits 0 with `VERDICT: PASS` (the preflights have no verdict)
and no summary reports a sanitizer line (the stock baseline and the mutants report theirs for
information only). The lab at one and at four slices, the campaign, blk4k's last two cases and the
kit's dnv stacks run dnv's Go agents beside each `dnv_tgt`, driven by the lab's scripted worker.
The canonical list, in its order (`lab/tests/unit/test_regression.py` checks every suite it names
against `scripts/vm-run.sh`, and that the list runs every lane suite, the lab at one and at four
slices and the campaign with all their recorded cases, and the kit's three runs on the release
stage):

| Suite string | Cases | Expected | Seconds |
|---|---|---|---|
| `--stage build/stage-dnv preflight` | the debug dnv stage deployed; the VM and `ldd` of every staged binary checked | exit 0 | 2 |
| `--rounds 1 fsuite` | the 20 F-suite scripts, 67 cases | 67 of 67 PASS | about 390 |
| `spdk-all` | SPDK's four suites | each exits 0; `END TEST` lines 70, 0, 0, 2 | about 225 |
| `mirror --repeat 1` | 37 module tests, 8 NVMe-oF scenarios | 45 passed | about 390 |
| `mutants --repeat 2 --timeout 300` | 19 mutant builds | 18 CAUGHT, `no_epoch_drain` MISSED | about 335 |
| `concat --repeat 1` | 7 | 7 of 7 PASS | about 20 |
| `gate --repeat 1` | 20 | 20 of 20 PASS | about 145 |
| `stripe --repeat 1` | 11 | 11 of 11 PASS | about 50 |
| `blk4k --repeat 1` | 10 | 10 of 10 PASS | about 135 |
| `--timeout 7800 lab` | 65 at one slice | 65 of 65 PASS | about 5,050 (84 min) without `crafted_store_image`, `gate_hold_resumed`, `shared_volume`, `clone_force_delete` and part (e) of `clone_source`, which no timed run holds |
| `--timeout 4800 lab --slices=4` | 30 at four slices | 30 of 30 PASS | about 3,220 (54 min) without `shared_volume` and `clone_force_delete`, which no timed run holds |
| `--timeout 2400 campaign` | 13 scenarios, once each | 13 of 13 PASS | about 1,060 (18 min) |
| `stock-baseline` | 12 scripts on stock SPDK, 23 outcomes | 14 FAIL and 9 PASS, as `STOCK_EXPECTED` lists them | about 335 |
| `--stage build-rel/stage-dnv preflight` | the release dnv stage deployed and checked | exit 0 | 2 |
| `--timeout 2400 --variant release perf -- --layout perf/layouts/lane.json --matrix lane` | the lane matrix, 19 cases | 19 of 19 PASS | about 1,190 (20 min) |
| `--timeout 1200 --variant release perf -- --layout perf/layouts/lane-blk4k.json --matrix lane --only raw,stock,dnv_base` | 3 cases on 512-byte blocks | 3 of 3 PASS | about 510 |
| `--timeout 1200 --variant release perf -- --layout perf/layouts/lane.json --matrix failover` | the `failover` matrix, 3 cases | 3 of 3 PASS, no row problem | about 310 |
| total | 17 suites | none failed | about 13,370 (3 h 43 min) |

A `--timeout` before the suite's name is `scripts/vm-run.sh`'s per-script timeout, a backstop above
the suite's time; in `mutants --repeat 2 --timeout 300` it is the harness's limit for one run of a
catching test against a mutant (`run_mutants.py`).

## 5. Map of the folder

```
Makefile  mk/           the one build (make help); mk/fork.mk builds the fork, mk/unit.mk the unit
                        tests of the bdev modules besides the mirror (section 9)
scripts/                the build host's scripts and the checks; scripts/vm/ runs on the VM;
                        regression.sh runs the regression (section 4), fork-diff.sh prints the
                        fork's difference from SPDK v26.09 (section 9)
local.env.example       template for the ignored local.env (test VMs, jobs)
open_questions.md       everything still unresolved: decisions for the owner, known limits and
                        defects, work not done, product design questions
THIRD_PARTY_NOTICES     the licence notices of the code dnv_tgt links statically, which the
                        release archive carries (section 11)
blobstore/README.md     the fork: what, why, its change table, how it is built, tested and changed
blobstore/spdk/         the fork, in SPDK's own layout (BSD-3-Clause, SPDK's LICENSE)
blobstore/docs/upstream/  the six upstream Gerrit reviews the fork carries, as saved from Gerrit,
                        and the reproducer of SPDK issue 3113 (byte-identical)
mirror/README.md        dnv_mirror: what, how it is built and tested, the design reading order
mirror/module/          the module's C sources and its public header
mirror/test/unit/       nine CUnit programs (tgt_probe_ut tests app/dnv_tgt/dnv_tgt_probe.c)
mirror/test/harness/    the Python VM tests (module, NVMe-oF, mutants, speed)
mirror/design/          the design: requirements, decisions, design, contracts, test plan, model
mirror/docs/            how the code realizes the design (ARCHITECTURE.md), the design issues
                        (DESIGN_ISSUES.md), integration notes (INTEGRATION_NOTES.md)
concat/                 dnv_concat: README, design/, module/, test/unit/, test/lane/
gate/                   dnv_gate: README, design/, module/, test/unit/, test/lane/
lab/                    the lab: the scripted worker that drives dnv's Go agents and the flows
                        (dnvlab/), the suite lab (tests/) with what each case does and checks
                        (README.md, "The cases"), the consistency campaign's suite campaign
                        (campaign/)
stripe/                 dnv_stripe and its member views: README, design/, module/, test/unit/,
                        test/lane/
blk4k/                  dnv_blk4k, 4096-byte blocks over a 512-byte drive: README, design/,
                        module/, test/unit/, test/lane/
app/dnv_tgt/            dnv_tgt, its RPCs dnv_tgt_get_info (dnv_tgt_info.c) and
                        dnv_tgt_probe_bdev (dnv_tgt_probe.c) and its test RPCs (dnvtest); built
                        twice, the test build (bin/) and the product build (product/bin/;
                        section 3)
python/                 dnv_rpc.py: a JSON-RPC client for SPDK, dnv_mirror, dnv_concat, dnv_gate,
                        dnv_stripe, dnv_blk4k and dnv_tgt's own RPCs; dnv_lane.py: the runner of
                        the other modules' and the lab's VM tests
perf/                   measurements on a test VM (README.md): unclean_load.py; the performance
                        kit: run_perf.py, its package dnvperf/, layouts/; aws/, the AWS runbook,
                        its plan printer, facts collector and drive-sanity check
docs/DECISIONS.md       the decisions in force, each with its reason, by row number
docs/MEASURED_VALUES.md every measured figure, with the machine, build and settings of its run
docs/upstream/          ready-to-post reports of stock SPDK defects, with their index (none is
                        posted; posting them is the owner's)
ignored, made by the scripts: spdk-26.09/, spdk-26.09-rel/ (SPDK clones), build/, build-rel/,
                        results/, local.env
```

Start here, by task:

- **Change the fork:** [blobstore/README.md](blobstore/README.md): its change table, "How to change
  the fork" and "Known limits and the fork's choices".
- **Change the mirror:** [mirror/README.md](mirror/README.md), then [mirror/design/DESIGN.md](mirror/design/DESIGN.md)
  and [mirror/docs/ARCHITECTURE.md](mirror/docs/ARCHITECTURE.md) (how the code realizes the design).
- **Add a test:** a fork unit test into `blobstore/spdk/test/unit/lib/...` (SPDK's own, extended);
  a fork functional test into `blobstore/spdk/test/lvol/dnv/` (read its `common.sh`), its name into
  `FSUITE` and its cases into `FSUITE_CASES` of `scripts/vm-run.sh`; a mirror unit test into
  `mirror/test/unit/`; a mirror VM test into `mirror/test/harness/` ([its README](mirror/test/harness/README.md));
  a lab case into `lab/dnvlab/` ([lab/README.md](lab/README.md)), its name into `LANE_CASES[lab]`
  of `scripts/vm-run.sh` (and into `LAB_ONE_SLICE` when it runs at one slice only). A new expected
  number needs a reason in the commit.
- **Read the design:** section 6, [docs/DECISIONS.md](docs/DECISIONS.md),
  [mirror/design/README.md](mirror/design/README.md), the modules' `design/DESIGN.md`, and what the
  lab's cases show of the whole stack ([lab/README.md](lab/README.md), "The cases"). The agents'
  side is the repository's `doc/llm/dataplane.md`, `doc/llm/dnagent.md` and `doc/llm/cnagent.md`.
- **Work on the build or the test scripts:** `make help`, and `--help` of each script in `scripts/`;
  the READMEs are the reference.

## 6. dnv's data plane in one page

dnv has a Go control plane: a gateway (the API), a worker that makes nodes follow etcd, and agents
on each node. Agents never talk to etcd. A **disk node (DN)** gives one raw disk, handed out in
extents; a machine with several disks runs a DN per disk. A **controller node (CN)** runs the volume logic and exports volumes to hosts over
NVMe/TCP with ANA multipath. All data lives on DNs.

The words you meet everywhere:

- **storage pool**: the unit that serves volumes. **cntlr**: one instance of a pool on one CN; the
  primary serves IO, the standbys wait ANA inaccessible for a failover. **term**: the pool's
  primary revision; a host NQN per cntlr and term, which the DNs' fence admits.
- **slice**: a vertical shard of a pool, one lvol store on the primary; volumes are striped across
  the slices. A slice is built from **groups**: its metadata group holds the store's metadata,
  its data groups the data.
- **leg**: one copy of a group's data; a group is a mirror over 1 to 3 legs. **side**: the part of
  a leg on one DN, a thick lvol exported by a subsystem of its own.

A controller node's stack, from the legs up:

| Job | Module |
|---|---|
| reaching the legs | SPDK's `bdev_nvme`, one controller per leg |
| redundancy | **`dnv_mirror`** over a group's legs (not SPDK's raid1; row 4): [mirror/README.md](mirror/README.md) |
| a slice's groups as one device | `dnv_concat` under the lvol store, member 0 the metadata mirror (row 13): [concat/README.md](concat/README.md); a lane suite of 7 cases |
| thin provisioning, snapshots, clones | thin lvols in SPDK lvol stores: **the blobstore fork**; one lvol store per slice, above the mirror (row 13) |
| striping across slices | `dnv_stripe` (not SPDK's raid0; rows 16 and 19), with member views for clones (row 24): [stripe/README.md](stripe/README.md); a lane suite of 11 cases |
| a device under each namespace that holds, fails and replays IO | `dnv_gate` at the top of each namespace (rows 14 and 27): [gate/README.md](gate/README.md); a lane suite of 20 cases, and seven mutants that its tests catch |
| export to hosts | SPDK's NVMe-oF target |

On a data node the side is a thick lvol in one lvol store per disk, whose cluster is the disk's
extent. A drive that offers only 512-byte blocks (the instance-store drives of the AWS machines
that the kit's AWS layouts describe) gets `dnv_blk4k` between it and the store: 4096-byte blocks
over it, one IO in for one IO out, no format of its own ([blk4k/README.md](blk4k/README.md); a lane
suite of 10 cases, the last two the lab's DN role with the adapter under its stores and the kit's
clear of a store an earlier run left on a DN's drive). The DN agent takes it through its disk
option `--blk4k`, and the kit's AWS layouts put it under every DN's drive.

A machine runs one `dnv_tgt` per role, started with its role's start-up config (the repository's
`deploy/dnv/dnv-tgt-dn.json` and `deploy/dnv/dnv-tgt-cn.json`), and its agents beside it: one DN
agent per disk, one CN agent. dnv's Go agents, in the repository around this folder
(`agent/dnagent`, `agent/cnagent`, the program `cmd/dnv-agent`), drive their `dnv_tgt` over its
JSON-RPC; the repository's `doc/llm/dataplane.md` owns that contract (the process model, the
start-up configs, the RPCs the agents call, the names of the SPDK objects, the timers), and
`doc/llm/dnagent.md` and `doc/llm/cnagent.md` the agents' rules. The lab (`lab/dnvlab/`) drives the
agents over their gRPC as a scripted worker, its control-plane record its stand-in for etcd. The
decisions that shape the data plane, each with its reason: [docs/DECISIONS.md](docs/DECISIONS.md).

## 7. State

The folder builds as section 3 says, and every suite of section 4 gives the expected result of its
row; [the regression](#the-regression) runs them all. The figures measured on real drives and on
small machines, each with the machine, build and settings it was measured with, are
[docs/MEASURED_VALUES.md](docs/MEASURED_VALUES.md). What each of the lab's cases does and checks
over the whole stack: [lab/README.md](lab/README.md), "The cases".

Everything still unresolved is in [open_questions.md](open_questions.md), one entry each, in four
sections: A, decisions for the owner; B, known limits and defects (the stock SPDK defects that the
fork leaves unfixed are B1 to B8, B33 and B34, with their reports in
[docs/upstream/](docs/upstream/README.md) but for B4's failed metadata write of a set external
parent, and B35 and B36, read and not run, with none; B37, read
and not run, is a latent defect of fork change 4, an upstream review the fork carries); C, work
not done; D, product design
questions. An entry
closed keeps its id unused. The fork's own limits and choices are also in
[blobstore/README.md](blobstore/README.md), "Known limits and the fork's choices"; the mirror's
design readings in
[mirror/docs/DESIGN_ISSUES.md](mirror/docs/DESIGN_ISSUES.md).

## 8. Open decisions

Nothing in this folder settles them (rule 4). The decisions in force are the rows of
[docs/DECISIONS.md](docs/DECISIONS.md), each with its reason; the code follows them, and the
documents cite one as "row N". The choices that wait for the owner are
[open_questions.md](open_questions.md) section A, each with what the code does until then, the
options and a recommendation where there is one, and the product questions of its section D.

Where no decision row speaks, the code takes a working choice, described where it lives: the
modules' design documents ([concat/design/DESIGN.md](concat/design/DESIGN.md) section 13,
[gate/design/DESIGN.md](gate/design/DESIGN.md) section 15,
[stripe/design/DESIGN.md](stripe/design/DESIGN.md) section 15,
[blk4k/design/DESIGN.md](blk4k/design/DESIGN.md) section 14), the lab's
([lab/README.md](lab/README.md), its "Working choices" sections) and the kit's numbered working
choices ([perf/README.md](perf/README.md)). Row 108 keeps
those it lists as built; each stays the owner's to revisit.

## 9. How to

**Change the fork and keep it comparable with upstream.** Edit the files under `blobstore/spdk/` as
you would in SPDK itself, in SPDK's layout and with its names, and add the change's row to the
change table of [blobstore/README.md](blobstore/README.md) ("The fork's changes against SPDK
v26.09"): the next number, an SPDK-style subject (`lib/blob: ...`) as its title, what it changes
and why, and its tests (a unit test in the fork's `test/unit/`, or an F-suite case, that fails
before the change and passes after it). The difference from upstream is always one command away;
`scripts/fork-diff.sh` compares every file under `blobstore/spdk/` with the same path in the
unmodified clone `spdk-26.09/` (`--spdk-dir DIR` for another tree), reads the files on disk and
uses no git:

```
scripts/fork-diff.sh --stat                 # one line per changed file, "(new)" for a file upstream lacks; 93 files, about +37,800 -510
scripts/fork-diff.sh                        # the unified diff, file by file
scripts/fork-diff.sh > fork.patch           # one patch of the whole fork: patch -p1 < fork.patch at the top of an SPDK v26.09 tree
```

Details: [blobstore/README.md](blobstore/README.md), "How to change the fork".

**Move to a new SPDK version.** Keep the v26.09 tree (`spdk-26.09/`), the base of the fork's
difference, and put the new version's tree beside it; carry each file the fork changes onto the new
version with `git merge-file` and resolve each conflict so that every change of the table keeps its
meaning; take the new version's files that the fork does not change; pin the new version; run
sections 3 and 4 again against the expected results. Steps: [blobstore/README.md](blobstore/README.md),
"How to move to a new SPDK version". The data plane stays on SPDK v26.09: a move to a newer SPDK
is a project of its own (row 101).

**Add an RPC to the fork.** Four files change together and the decoder header's SHA-256 is pinned
in [mk/fork.mk](mk/fork.mk): the steps are in [blobstore/README.md](blobstore/README.md), "How to add an RPC".

**Add an RPC to `dnv_tgt` itself.** Name it `dnv_tgt_<name>` (its function `rpc_dnv_tgt_<name>`)
and put it in a source of [app/dnv_tgt/](app/dnv_tgt/) other than `dnvtest.c`, so that both builds
carry it; add the function's name to `CHECK_PRODUCT_DNV_RPCS` in the top `Makefile`. The product
audit counts the `rpc_dnv_tgt_` registrations against that list, and `make check-app` requires each
name in the test build. A module's RPC that the agents need by name goes into the same list.

**Add a bdev module besides the mirror.** A module `<m>` (a name of lower-case letters and digits)
lives in the folder `<m>/`: its C sources in `module/` (public headers in `module/include/`),
`design/DESIGN.md` with a `design/CITATIONS.md` beside it (`make check-citations` checks every
`<folder>/design/` that has one), CUnit programs `test/unit/<m>_<stem>_ut.c` with a three-line
`test/unit/Makefile` around [mk/unit.mk](mk/unit.mk) (its header lists the per-test settings), and
VM tests `test/lane/test_<m>.py` on [python/dnv_lane.py](python/dnv_lane.py). The commit that adds
its first source puts the name into `DNV_NEW_MODULES` of the top `Makefile` and sets there
`CHECK_APP_RPCS_<m>` (the number of its RPCs, whose functions are named `rpc_dnv_<m>_*`),
`CHECK_APP_BDEV_MODULES_<m>`, a `UNIT_EXPECT_<name>` for each CUnit program and, for mutants,
`DNV_MUTANTS_<m>` (named `<m>_<rule>`); `scripts/vm-run.sh` gets the suite's recorded cases in
`LANE_CASES` (a suite without them fails), `scripts/stage-files.txt` its `test/lane/` folder, and
the canonical list of `scripts/regression.sh` its suite string. The product audit takes the
module's RPC count and bdev module names from the same two settings. The module is linked into
both `dnv_tgt` builds and every mutant, so the expected results of the other suites hold only
while it stays passive when unused: no examine callback, nothing large allocated in `module_init`, no
`config_json` output without objects, and a per-IO context no larger than the largest one today
(bdev_nvme's or the mirror's).

## 10. WSL2 and a first run on a new machine

The build works on a WSL2 build host (Ubuntu 26.04, gcc 15), and the suites run on the WSL2 lane
below. Checklist for a new machine:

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
7. Then: section 3, `make check` clean, section 4. The build host needs no hugepages and must
   never start an SPDK program.

**The WSL2 lane.** The test machine can also be a second WSL2 distribution in the same WSL2 virtual
machine as the build host. Such a distribution has its own root file system and PID namespace, and
shares everything else with the build host: the kernel (one boot ID), the CPUs, the memory, the one
pool of 2 MiB hugepages, the block devices, the modules and the network stack. It is reached by ssh
on the build host's own address, one port per distribution, set up outside this folder;
`scripts/vm-setup.sh` prepares it like any test VM. What follows from the sharing, as rules:

- **One serial lane.** Run one suite at a time on one such distribution, and never suites on two of
  them at once. Point both kinds of suites at it through the environment, which wins over
  `local.env` (`scripts/lib/common.sh`): `DNV_TEST_VM` and `DNV_TEST_VM_MIRROR` set to the same ssh
  destination, and `DNV_RESULTS_DIR` to a results folder of its own. Machine names stay out of
  every file of this folder.
- **No build while a suite runs.** CPUs and memory are shared, and the tests are timing-sensitive.
- **Run suites through `scripts/regression.sh --release-hugepages`.** The clean step of every run
  sets the pool to the marker's size (4096 pages, 8 GiB, for a lane set up for the blobstore suites)
  and leaves it there, which the build host then lacks; right after a build the pool may not fill.
  `scripts/regression.sh` reserves the pool before its first suite (it drops the page cache,
  compacts memory and tries again, up to 6 times), and with `--release-hugepages` it gives the pool
  back at the end, also when it is interrupted: it sets `nr_hugepages` to 0 on each test VM and
  deletes the nftables table `ip filter`, which SPDK's NVMe-oF test scripts can leave behind in the
  network stack the build host shares, when its chains hold no rule (only their `type ... policy
  accept;` lines); a table with rules belongs to someone else and stays. Both steps run as root on
  the VM under its lock, and only on a machine with the marker. One suite runs the same way:
  `scripts/regression.sh --release-hugepages "--rounds 1 fsuite"`. After a bare `scripts/vm-run.sh`
  call, give the pool back by hand on the lane (`sudo sh -c 'echo 0 >
  /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages'`), and delete the table (`sudo nft delete
  table ip filter`) only when `sudo nft list table ip filter` shows no rule in its chains.
- **A kernel that cannot give 4096 pages.** The lane shares a kernel that runs for weeks; its memory
  can end too fragmented for 4096 free 2 MiB blocks, though most of it is free, and then every
  reserve step stops short and the preflight of the blobstore and fullstack suites fails. Two
  marker lines, edited on the lane by hand, let such a lane run: `hugepages=N` (the pool the clean
  and reserve steps aim at) and `hugepages_floor=N` (the preflight's minimum in place of 4096; the
  preflight refuses a floor below 3456, what the processes of the largest suite take at once).
  Restore both to 4096 once the kernel is fresh.
- **Kernel-wide effects.** The clean step's `nvme disconnect-all` and the module unloads of SPDK's
  NVMe-oF test scripts act on the shared kernel, so the build host never holds a kernel NVMe-oF
  connection of its own. The Go-driven suites' lane mode deploys with `scripts/vm-run.sh
  --keep-kernel-hosts`, whose clean steps leave the kernel's NVMe hosts connected: a suite
  disconnects only its own controllers, by host NQN.
- **Several nodes are processes** on the one distribution, over 127.0.0.1.
- **Feature tests only.** Numbers measured there are not performance numbers.

## 11. Licences

- `blobstore/spdk/` is SPDK's code under SPDK's BSD-3-Clause licence,
  [blobstore/spdk/LICENSE](blobstore/spdk/LICENSE). Every file there keeps its own header, also the
  23 files of `test/lvol/dnv/`, which the fork's changes wrote with the same identifier.
- Everything else is MIT, under the repository's `LICENSE` file one level above this folder. New
  source files carry `SPDX-License-Identifier: MIT`. Nothing is copied from the Linux kernel.
- The binaries link SPDK, the DPDK that SPDK builds and ISA-L statically: whoever distributes them
  must meet the licences of all three. [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES) carries their
  notices, each project's version and licence files copied whole from the SPDK tree, and the
  repository's release copies it into its archive beside `LICENSE`. ISA-L's licence file holds its
  copyright notice; SPDK and DPDK keep theirs in the header of each source file, so the parts of
  these two end with the copyright notices of the C sources and headers under `include/` and the
  folders of the product's SPDK libraries (`PRODUCT_SPDK_LIBS`), and under `dpdk/config/`,
  `dpdk/kernel/linux/` and the folders of SPDK's DPDK libraries (`spdk_dpdklibs`), each notice
  once. The file is tracked, since a release build has no SPDK tree. `make notices` writes it with
  [scripts/gen-notices.sh](scripts/gen-notices.sh) from `SPDK_DIR` and those two lists of
  libraries; `make check-notices`, a part of `make check`, fails when the tracked file differs from
  what the SPDK tree gives, and when the link's system libraries hold a static archive besides
  ISA-L's `libisal.a`. A new SPDK release or a change to the product's libraries changes the file:
  run `make notices` and commit it.
