# The blobstore fork

The fork holds SPDK's lvol stack with dnv's fixes and additions: copies of SPDK v26.09's
`lib/blob` (the blobstore), `lib/lvol` (lvol stores) and `module/bdev/lvol` (the lvol bdev and its
RPCs), with 30 commits on top. It is built out of tree against an unmodified, built SPDK v26.09 and
linked into `dnv_tgt` and into rebuilds of SPDK's own programs. Start with the top-level
[README.md](../README.md) for the rules and the quick start.

## Why it exists

dnv's SPDK data plane puts thin volumes in SPDK lvol stores, in place of the kernel's dm-thin. The
investigation ([docs/investigation/](../docs/investigation/README.md)) found defects in stock SPDK
v26.09 that matter for that use: a write acknowledged before its new cluster's mapping is on disk,
a snapshot race that overwrites metadata page 0, metadata persist errors reported as success,
leaked clusters after a failed allocation, a store on a failing base that cannot be torn down,
old bytes visible in a new thin cluster, a full store that answers a generic error, and more. The
blobstore prototype reproduced each one on stock first (14 of 23 test cases fail on stock), then
fixed it. The owner decided to keep the work as a fork of the three directories, with SPDK's own
function, library and RPC names and its on-disk format, rather than as a patched SPDK clone.

## What it is

| | |
|---|---|
| Base | SPDK `v26.09` = commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9` (the tag is an annotated tag; compare with `v26.09^{commit}`) |
| Import | commit `f2d82738aa039f220c19aeeb8e3285a254eb18f1`: the 27 upstream files, byte-identical to the base |
| Series | 30 commits replayed from the old patched clone, each with a trailer `Replayed-from: <old id>`; 26 are the owner's, 4 are carried upstream reviews (Gerrit 29522, 29555, 29556, 29523) that keep their upstream authors |
| First replayed commit | `220bc1f52e5f163cee1e00f099607c9cf55d091c`: the functional tests as first written (phase 1); the stock stage takes its tests from this commit |
| Replay tip | `7a9fa9b3e0500bf852fdd135cae46eaa380db9b0` |
| Files | 65 under `spdk/`: the 27 imported (the 20 files the series modifies, the 6 other files of the three directories, SPDK's `LICENSE`) and 38 the series adds (17 in `test/lvol/dnv/`, 21 in `changelog.d/`) |

The table old commit id -> new commit id -> subject is in
[docs/HISTORY.md](../docs/HISTORY.md). The carried documents cite the old ids.

`spdk/` keeps SPDK's own directory layout, so a path under it is the same path in an SPDK tree, and
an upstream diff applies by path. It holds:

- `lib/blob/`, `lib/lvol/`, `module/bdev/lvol/`: the complete three directories;
- `include/spdk/blob.h`, `include/spdk/lvol.h`, `include/spdk_internal/lvolstore.h`;
- the three unit tests (`test/unit/lib/blob/blob.c/blob_ut.c`, `test/unit/lib/lvol/lvol.c/lvol_ut.c`,
  `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`; the directories are named like C files, as in
  SPDK);
- `test/lvol/dnv/`: the functional tests (the F-suite), their helpers `common.sh` and the on-disk
  inspector `bsinspect.py`, and the upstream reproducer `issue3113_md0_race.sh`;
- `test/json_config/config_filter.py`, `schema/schema.yaml`, `doc/jsonrpc.md.jinja2`, `doc/lvol.md`,
  the lvol part of SPDK's Python RPC client (`spdk/python/spdk/cli/lvol.py`), and `changelog.d/`.

The three upstream `Makefile`s in `lib/blob/`, `lib/lvol/` and `module/bdev/lvol/` are never run.
The build reads only their `C_SRCS` line (which C files make each library). They are kept so that
the three directories stay complete copies of SPDK's.

`blobstore/docs/` holds the prototype's own documents, carried from the original work and changed
only in their paths: the plan, the result write-up (the best single entry), the owner's 35
decisions (`STATUS.md`), the day-by-day log (`PROGRESS.md`), six saved upstream Gerrit patches and
the issue-3113 reproducer (`blobstore/docs/upstream/`, byte-identical; four of the patches are in
the series, 29524 and 29525 were left out), and the old measurement and ad hoc scripts
(`blobstore/docs/measure/`, `blobstore/docs/adhoc/`; historical, not ported to the new layout).

## What it changes, by topic

The full account, with each defect, its patch, its test and its numbers, is the write-up
[blobstore/docs/blobstore_prototype_result.md](./docs/blobstore_prototype_result.md). Its section 4 numbers the
defects D1-D10; those are not the decisions D1-D7 of its section 2.

Commit numbers are the series' order (1-30), as in the table of
[docs/HISTORY.md](../docs/HISTORY.md); "4, D2" means the write-up's section 4, defect D2. The
write-up also says "patch 7" or "P7a": those are the patches 1-14 of the blobstore plan
(`blobstore/docs/blobstore_prototype_plan.md`, section 6; letters for parts), not series commits.
The column "Plan" of the write-up's section 3.2 gives each commit's patch; the column "Patches"
below sums it up (a dash: no patch of the plan, as for the tests and for commit 30, an addition).

| Topic | Series commits | Patches | Write-up |
|---|---|---|---|
| The functional tests (reproducers of every defect, written first) | 1 | - | 6.2 |
| No acknowledgement before a new cluster's mapping is durable | 4 (review 29556) | 3 | 4, D2 |
| A snapshot can no longer write over metadata page 0 | 3 (review 29555), 5 | 2, 3a | 4, D3 |
| Metadata persist errors reach every waiter; a failed snapshot, delete-snapshot or rename is undone | 2 (review 29522), 6, 7, 8 | 1, 4 (6 and 8: from patch 4's review) | 4, D4 and D10 |
| A failed allocation releases its cluster and metadata page | 9 | 5 | 4, D5 |
| lib/lvol uses its validated copy of the options | 10 | 6 | 4, D10 |
| Optional zero-on-allocate for thin clusters (`bdev_lvol_set_options`) | 11, 12, 13 | 7a-7c | 4, D1 |
| No space completes as NVMe Capacity Exceeded | 14 | 8 | 4, D8 |
| The real growth limit, and an optional growth reserve at creation | 15, 16 | 9a, 9b | 4, D7 |
| Metadata page count in 64 bits; page counters (`total_md_pages`, `used_md_pages`) | 17, 18 | 10a, 10b | 4, D10 |
| "Abandon" mode and a tolerant close, so one stuck store can be dropped without restarting the process | 19 to 24 | 11a-11c, 12a-12c | 4, D6 |
| Stricter dirty recovery | 25 (review 29523), 26 (`force_recover`) | 13, 14a | 4, D10 and D9; 2, D1 |
| Loads in progress tracked; load and unload RPCs | 27, 28, 29 | 14b-14d | 4, D9 |
| Creates in progress tracked | 30 | - | 2, D3 |

New RPCs: `bdev_lvol_set_options`, `bdev_lvol_load_lvstore`, `bdev_lvol_unload_lvstore`. Changed:
`bdev_lvol_create_lvstore` (`max_growable_size`), `bdev_lvol_get_lvstores` (`total_md_pages`,
`used_md_pages`). **No on-disk format change.** `spdk_bs_opts` grows from 88 to 104 bytes and
`spdk_lvs_opts` from 92 to 102, appended and copied by `opts_size`; `struct spdk_bs_dev` is
unchanged. What a stock user sees: write-up section 5.

## How it is built

`make` does all of this (top-level [Makefile](../Makefile) and [mk/fork.mk](../mk/fork.mk));
everything lands in `build/` (or `build-rel/`), nothing is written into an SPDK tree.

1. **Generated RPC decoders.** `vbdev_lvol_rpc.c` includes `spdk_internal/rpc_autogen.h`, which
   SPDK generates from `schema/schema.yaml`. The stock header does not know the fork's RPCs. The
   build runs SPDK's own generator on the fork's schema, writes the header to
   `build/gen/spdk_internal/`, and puts that folder first on the include path. Its SHA-256 must
   equal `RPC_AUTOGEN_SHA256` in `mk/fork.mk` (the header the patched tree generated in place);
   the build stops otherwise.
2. **The fork's objects.** The seven C files are compiled with SPDK's own compiler and flags (read
   from SPDK's make fragment), from inside their directories, so that SPDK's log lines read
   `blobstore.c:<line>` as in an in-tree build. Include order: the generated header, the fork's
   `include/`, then SPDK's.
3. **forklib and link order.** The objects go into `build/forklib/libspdk_blob.a`,
   `libspdk_lvol.a` and `libspdk_bdev_lvol.a`: SPDK's own library names. That folder comes first on
   every link path, so each `-lspdk_blob`, `-lspdk_lvol`, `-lspdk_bdev_lvol` that pkg-config or
   SPDK's Makefiles emit resolves to the fork, and the stock three are left out. No flag is
   filtered and no SPDK make logic is copied.
4. **SPDK's programs with the fork.** `spdk_tgt`, `nvmf_tgt`, `bdevperf`, `bdev_svc` and `esnap`
   are built by SPDK's own Makefiles, driven from our output folders
   ([mk/spdk-ext.mk](../mk/spdk-ext.mk)), into `build/spdk/<name>/`. SPDK's own suites run them.
   The fork's three unit tests are built the same way from the fork's test sources, into
   `build/fork-unit/<name>/`.
5. **The guard** ([scripts/fork-guard.py](../scripts/fork-guard.py)) reads the compiler's
   dependency files and fails the build when a fork object, or a program that compiles fork
   sources into itself, depends on a stock SPDK file whose path also exists in the fork.
6. **The `nm` audit** ([scripts/nm-audit.sh](../scripts/nm-audit.sh)) checks every linked binary,
   and later every binary of a test stage: the fork's lvol stack is in it when it defines
   `spdk_bs_set_abandoned` (which only the fork has), exactly once, beside one `spdk_bs_init`.

**Why the guard matters.** The fork changes the layout of the private `struct spdk_blob_store`: a
field is inserted in the middle. An object compiled against the stock `lib/blob/blobstore.h` and
linked with fork objects links cleanly, and then reads and writes the wrong fields at run time:
silent data corruption, with no error from the compiler or the linker. That is why the complete
three directories were imported (every private header comes from the fork), and why the guard
runs on every build. `make check` also proves that the guard fires on SPDK's own
`lib/blob/zeroes.c` compiled from SPDK's folder, and that the audit refuses SPDK's stock
`spdk_tgt` as a fork build. The audit covers the other trap: a stock binary under a fork label (a
wrong `-L` order, or a stock program copied into a stage).

## Tests

**Unit tests**, on the build host: `make unit-run UT="blob_ut lvol_ut vbdev_lvol_ut"` (or
`make unit-run` for all nine programs). Expected: `blob_ut` 805 tests, `lvol_ut` 55,
`vbdev_lvol_ut` 58, all pass, no sanitizer report (stock v26.09: 500, 37, 23). The runner fails
when a count differs from the recorded one. (The write-up also counts `blob_bdev_ut`, 8 tests: it
tests SPDK's `module/blob/bdev`, which the series does not change, so it is not built here.)

**The F-suite**, on a test VM only: 14 scripts, 37 cases, in `spdk/test/lvol/dnv/`. Each prints
`DNV-RESULT <script>.<case> PASS|FAIL|INCONCLUSIVE <detail>` and exits non-zero when a case did not
pass. The tests start one CN process (core mask 0xF, NVMe/TCP port 4420) that holds the store and
up to three DN processes (0x10, 0x20, 0x40, ports 4421-4423), and do host IO through the VM's
kernel NVMe/TCP host on 127.0.0.1. They run from a **dnv stage**, in which `build/bin/spdk_tgt` is
`dnv_tgt`: the unchanged scripts start whatever has that name.

| Script | Cases | What it checks |
|---|---|---|
| `smoke` | 1 | the harness itself |
| `bsinspect_selftest` | 4 | the on-disk inspector |
| `zero_on_alloc` | 3 | old bytes in a new thin cluster; Write Zeroes on unwritten space |
| `alloc_window` | 1 | a second write acknowledged before the mapping is durable |
| `snapshot_md0_race` | 1 | the snapshot race on metadata page 0 (rounds from `ROUNDS`) |
| `failing_base_teardown` | 2 | teardown of a store on a failing base |
| `growth_reserve` | 2 | growth past one bitmap page; the reported limit |
| `no_space_status` | 3 | Capacity Exceeded on a full store |
| `md_exhaustion` | 2 | acknowledged writes when metadata pages run out; the page counters |
| `failed_load_clean_flag` | 2 | a failed load must not mark the store clean |
| `hotremove_during_load` | 1 | a base removed during a load is released |
| `load_unload_rpc` | 8 | the load and unload RPCs, abandon, `force_recover` |
| `options_config` | 5 | `bdev_lvol_set_options` in a saved configuration |
| `recovery_validation` | 2 | dirty recovery rejects a broken metadata chain |

Run them from the top-level folder (`spdk_prototype/`), after the setup of the top-level README,
section 4:

```
scripts/vm-run.sh f-smoke                                # one script: f-<name>
scripts/vm-run.sh --rounds 5 fsuite                      # all 14, debug with sanitizers
scripts/vm-run.sh --variant release --rounds 30 fsuite   # all 14, release
scripts/vm-run.sh --env DNV_KEEP=1 f-zero_on_alloc       # a knob (keep the images): --env NAME=VALUE
```

Expected: 37 of 37 PASS on each variant. The recorded runs used 5 rounds of `snapshot_md0_race`
(debug) and 30 (release). Each script's knobs are documented at its top and at the top of
`common.sh`. The scripts and their expected cases are listed in
[scripts/vm-run.sh](../scripts/vm-run.sh): a new script goes into `FSUITE` (else `fsuite` never
runs it), its cases into `FSUITE_CASES`.

**The stock baseline**: `scripts/vm-run.sh stock-baseline` runs the 12 scripts of the first
replayed commit on stock SPDK programs (a **stock stage**). Expected: 23 cases, 14 FAIL and 9 PASS,
by name as recorded. The tests detect the defects; FAIL is the expected outcome on stock. The stage
takes those tests with `git archive` of commit `220bc1f52e5f163cee1e00f099607c9cf55d091c`, so it
needs a clone with that history (not a shallow one).

**SPDK's own suites** with the fork-linked programs (a **spdk stage**): `scripts/vm-run.sh
spdk-all` runs `test/lvol/lvol.sh`, `test/blobstore/blobstore_grow/blobstore_grow.sh`,
`max_growable.sh` and `NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp`. Expected:
each exits 0, with 70, 0, 0 and 2 `END TEST` lines; the same with `--variant release`.

**Diagnosis**: the F-suite with SPDK's own `spdk_tgt` (fork-linked, the old program) instead of
`dnv_tgt`: `scripts/vm-run.sh --stage build/stage-spdk --rounds 5 fsuite`. A failure that shows only
with `dnv_tgt` is an interaction of the two prototypes.

## Open decisions

The owner's; nothing here settles them. Details and options: write-up section 2.

- **D1** Review 29523 makes a dirty load of the whole store fail after an interrupted multi-page
  blob delete. Options: add the draft fix "13a" before it (recommended in the write-up; the draft
  is in [docs/evidence/blobstore/20261206-0234-p13-29523/fixer/](../docs/evidence/blobstore/20261206-0234-p13-29523/fixer/) (from the top of the folder), tested only on an older base),
  record the risk, or drop 29523. (The replayed commits are not rewritten: A or C would now be new
  commits on top of the fork.)
- **D2** Keep the snapshot-failure commit and the rename commit (kept)? Fix seven more failure-path
  bugs of stock snapshot and clone, or leave them recorded (recorded)?
- **D3** The create-tracking commit (the last of the series): keep (current), drop, or reduce.
- **D4** After a failed metadata write that may have reached the disk: keep releasing the cluster
  and page (current), or keep the claim.
- **D5** Stock lib/lvol leaks the base descriptor when a store's creation fails after the blobstore
  was created: add a fix, or record it (recorded).
- **D6** Update the investigation record's topic briefs beyond the results already added (not done).
- **D7** Change a VM (NVMe disks, sysrq) for measurement M1 and the crash model (not done).
- Also open: report the stock bugs of the write-up's section 9.2 upstream (nothing was posted).

Rule: a "bug fix" that amounts to one of these is a decision, not a fix.

## How to change the fork

- Edit under `spdk/` as you would in SPDK. One logical change per commit; an SPDK-style subject
  (`lib/blob: ...`, `bdev/lvol: ...`); a body that says the problem, the fix and the test; a unit
  test or an F-suite case that fails before and passes after; a `changelog.d/` fragment for a
  visible change, as SPDK asks.
- Build and test: `make`, `make unit-run`, `make check`; for RPC changes the header checksum, then
  `make lint-rpc`, in the order of "How to add an RPC" below; then the VM suites.
- Review the whole difference from upstream at any time, from the top-level folder:

  ```
  git log --oneline f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- blobstore/spdk
  git diff --stat f2d82738aa039f220c19aeeb8e3285a254eb18f1 HEAD -- blobstore/spdk
  git diff 7a9fa9b3e0500bf852fdd135cae46eaa380db9b0 HEAD -- blobstore/spdk
  ```

  The first two show the series and everything after it; the last shows only what changed after
  the replay (the fixes are listed in [docs/HISTORY.md](../docs/HISTORY.md)).
- Patches for upstream review or for an SPDK tree, with SPDK's paths:

  ```
  cd blobstore/spdk && git format-patch --relative -o /tmp/fork-patches f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- .
  ```

## How to add an RPC

Change, together, `blobstore/spdk/schema/schema.yaml` (the schema SPDK generates the decoders
from), the Python CLI `blobstore/spdk/python/spdk/cli/lvol.py`, the C handler in
`blobstore/spdk/module/bdev/lvol/vbdev_lvol_rpc.c`, and the documentation template
`blobstore/spdk/doc/jsonrpc.md.jinja2`. Then, from the top-level folder, in this order:

1. `make gen` (or `make`) regenerates the decoder header and stops with its new SHA-256. The new
   header is kept as `rpc_autogen.h.tmp` beside the old one in `build/gen/spdk_internal/`: compare
   them.
2. Put that value into `RPC_AUTOGEN_SHA256` in [mk/fork.mk](../mk/fork.mk).
3. `make lint-rpc` runs SPDK's own consistency lints over the four files and checks that its header
   equals the build's. It needs the header too, so it stops at the same message until step 2 is
   done.

Add a changelog file under `blobstore/spdk/changelog.d/` and a test, as SPDK would.

## How to move to a new SPDK version

1. Branch. Note the commits to carry: `git log --reverse --format=%H
   f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- blobstore/spdk`, and export them:
   `git format-patch -o /tmp/fork-series f2d82738aa039f220c19aeeb8e3285a254eb18f1..HEAD -- blobstore/spdk`.
2. One commit, "import SPDK <version> blobstore and lvol files (pristine)": the same upstream files
   as the import commit (`git ls-tree -r --name-only f2d82738aa039f220c19aeeb8e3285a254eb18f1
   blobstore/spdk` lists them), each replaced by the new version's file, plus any file the new
   version added to the three directories; remove the files the series added
   (`test/lvol/dnv/`, the fork's `changelog.d/` fragments). After it, `blobstore/spdk/` equals the
   new upstream exactly.
3. Re-apply: `git am -3 /tmp/fork-series/*.patch`, resolving conflicts commit by commit, so that
   each commit keeps its meaning. A commit that upstream made unnecessary is dropped, with a note.
4. Pin the version: `TAG` and `COMMIT` in [scripts/bootstrap.sh](../scripts/bootstrap.sh),
   `DNV_SPDK_VERSION` and `DNV_SPDK_COMMIT` in [mk/dnv.mk](../mk/dnv.mk). The tree names
   `spdk-26.09/` and `spdk-26.09-rel/` are written into the bootstrap, `mk/dnv.mk` and the scripts:
   rename them there, or decide to keep them. In
   [scripts/stage-files.txt](../scripts/stage-files.txt), check which SPDK files a stage takes, and
   point the stock stage's `git:<id>` line at the re-applied first commit (the phase-1 tests). Run
   the bootstrap. If the new generator changes the header, `make gen` stops with its new SHA-256:
   put it into `RPC_AUTOGEN_SHA256` in `mk/fork.mk` first, then run `make lint-rpc` (it needs the
   header too).
5. Run everything: unit tests (the expected counts in the top-level `Makefile`, `UNIT_EXPECT_*`,
   change only with a reason), `make check`, every VM suite, the stock baseline on the new stock
   (its expected results, `STOCK_EXPECTED` and `PHASE1` in `scripts/vm-run.sh`, change only with a
   reason).
6. The carried documents and the mirror design cite SPDK v26.09 by line (`spdk-26.09/<path>:<line>`):
   keep a v26.09 tree to read them, or decide how to re-check the citations
   (`mirror/design/tools/check_citations.py`).
