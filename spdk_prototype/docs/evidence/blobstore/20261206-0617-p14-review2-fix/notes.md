# Patch 14 port: fixes after review round 2 (lenses A and B)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-rv`, branch `dnv/rebased`. I worked on the desktop only and started no SPDK
application (only unit-test binaries, `genrpc.py --schema` and `bash -n`). `spdk-dnv-wt` and
`spdk-dnv` were not touched, and I did not run `git clean`.

Backup of the state before this pass: branch `dnv/rebased-pre-p14fix2` = 707d89abe.
(`dnv/rebased-pre-p14fix` = 4c4775b77 and `dnv/rebased-pre14` = f3976ebd8 are unchanged.)

Method:
- fixup commits (`--fixup`) and `amend!` commits for the messages;
- then `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash cb8696ecf`, twice. The second pass
  removed two forward references to `vbdev_lvs_load_bdev()` from 14b, and fixed one long line
  in the 14b message.
- One `exec` pass ran `git commit --amend --cleanup=whitespace -F -` on each commit. It only
  stripped a trailing blank line that the verbatim `amend!` messages had added.
- There were no conflicts. The top tree is the same as the tree of the fixup stack
  (d8dfcaa09c88...). cb8696ecf (14a) and everything below it keep their hashes, f3976ebd8
  (29523) included.

| New | Was | Subject |
|---|---|---|
| cb8696ecf | cb8696ecf | lib/lvol: add force_recover to spdk_lvs_opts (14a, unchanged) |
| a54f21b65 | a455c722c | bdev/lvol: track loads in progress; a base removed during a load is unloaded (14b) |
| 52a46cfe4 | 8b153123a | bdev/lvol: add bdev_lvol_load_lvstore (14c) |
| bed4732ab | 707d89abe | bdev/lvol: add bdev_lvol_unload_lvstore (14d) |

Files in this folder:
- `patches/` (local only, not in the repo): format-patch of the 3 new commits.
- `range-diff.txt` (local only, not in the repo): `git range-diff cb8696ecf..707d89abe cb8696ecf..bed4732ab`.
- `delta-707-to-top.diff` (local only, not in the repo): `git diff 707d89abe bed4732ab`.
- `red/` (local only, not in the repo): `mutants.py`, `run_mutants.sh`, and the logs under `red/top/` (local only, not in the repo) (summary in
  `red/top/summary.txt` (local only, not in the repo)).
- `unit_each/` (local only, not in the repo) and `unit_each.out` (local only, not in the repo).
- `lint.txt` (local only, not in the repo): genrpc and `bash -n` at each commit.

## Review issues: verdict and what was done

### A1 (minor, stock behaviour change): a create during a load got -EBUSY. Confirmed. Fixed in 14b with the reviewer's preferred option.

How I checked it:
- `spdk_bdev_register()` calls `bdev_examine()`, which calls `examine_disk` synchronously
  (lib/bdev/bdev.c). `vbdev_lvs_examine_disk()` puts the load in `g_lvs_loads` and starts an
  asynchronous `spdk_lvs_load_ext()`. The entry stays until the first read completes, and that
  takes at least one poll.
- `scripts/rpc.py --batch-mode` sends a single JSON-RPC batch array
  (`python/spdk/rpc/client.py`). The server dispatches every element without polling in between.
- So `bdev_malloc_create` followed by `bdev_lvol_create_lvstore` in one batch got -EBUSY at
  707d89abe, every time. Stock let that create through: the empty bdev's load failed and closed
  its descriptor long before the create's RWO claim.

SPDK's own suites never hit this window. The VM run of 707d89abe agrees: no "load or create is in
progress" line appears in its logs. It still breaks stock batch clients, and clients on slow
bases.

What changed (14b):
- `vbdev_lvs_create_ext()` no longer refuses a bdev with a load in progress. It returns 0 and
  parks the create (`struct vbdev_lvs_create`):
  - new fields `waiting`, `base_bdev_name` (strdup), `opts` (the full `spdk_lvs_opts`, with
    `zero_on_alloc` taken now) and `resume_posted`;
  - nothing is opened yet;
  - the create counts in `g_lvs_inflight` from that moment.
- `_vbdev_lvs_examine_done()` runs on every path at the end of a load. It now calls
  `vbdev_lvs_create_resume_later(bdev)`, which posts one message to `vbdev_lvs_create_resume()`.
- When it runs, the create starts as if it had been sent then (`vbdev_lvs_create_start()`, the
  old open + `spdk_lvs_init()` code moved into a helper):
  - The load found a store: the bdev is claimed, the open fails (-EPERM in lib/bdev), and the
    callback gets that error. A create sent after the load gets the same answer.
  - The load found none (an empty bdev, -EILSEQ): the create goes ahead, as in stock.
  - The base was hot-removed meanwhile (`remove_pending`): -ENODEV, without opening anything.
  - Module fini has started (`g_shutdown_started`): -ESHUTDOWN, without opening anything. Fini
    already waits for loads, and the resume message is posted before fini's continue message.
- A waiting create has no descriptor, so it gets no event. `vbdev_lvs_hotremove_cb()` therefore
  marks a waiting create first, and then still hands the event on: to the load if there is one,
  otherwise (load over, resume not yet run) to the store that the load listed. While writing the
  tests I found that this second case must not stop at the create. An early version did, and the
  listed store's REMOVE was lost (mutant M5).
- -EBUSY is kept only for create-on-create (another create in progress, a waiting one included),
  and it still comes before the bdev is opened. Examine still skips a bdev with any create, and
  `vbdev_lvs_load_bdev()` still refuses one (14c). So no load can start while a create waits, and
  `resume_posted` makes sure the resume is posted only once. Without that guard, mutants M9/M10
  (a load allowed during the window) ended in a use after free from a double resume.
- Docs:
  - `bdev_lvol_create_lvstore` schema description, the `doc/lvol.md` create entry and the 14b
    changelog describe the wait, -ENODEV, -ESHUTDOWN and -EBUSY, and say that errors after the
    start are answered as -32602 with the errno text, as before;
  - 14c adds `bdev_lvol_load_lvstore` to those texts.
- Commit message: the 14b bullet is rewritten. It now explains why a refusal would break stock
  clients (batch, pipelined, slow base), which is the reason for parking instead.

Stock safety:
- The only behaviour difference from stock is on creates that would have overlapped a load. Those
  were a race in stock, and they are a race no more:
  - empty bdev: stock behaviour, with a later answer;
  - bdev that holds a store: the create fails cleanly instead of writing over the store being
    loaded.
- The test/lvol/*.sh, nvmf_lvs_grow.sh, blobstore_grow.sh, nvmf_lvol.sh, bdev_raid.sh and
  test/dd/sparse.sh flows the reviewers listed never reach the waiting path (sequential clients
  on malloc/aio). If one did, it would now wait rather than fail.
- Two creates at once on one bdev (-EBUSY) do not occur in SPDK's tests.

New / changed unit tests (vbdev_lvol_ut; the `spdk_bdev_create_bs_dev()` stub now counts its
calls in `g_create_bs_dev_count`):
- `ut_lvs_create_during_load` (14b) replaces `ut_lvs_create_during_load_refused`. Cases:
  - empty bdev: the create returns 0 and waits (no open, no `spdk_lvs_init()`, in flight, and
    `zero_on_allocate` cannot change); a second create, by UUID, gets -EBUSY with no open; the
    load fails with -EILSEQ; examine is still skipped until the message runs; then the store is
    created and listed;
  - bdev with a store: the create waits through the lvol opens, then fails at the open with no
    `spdk_lvs_init()`, and the loaded store is untouched;
  - hot-remove during the load: -ENODEV, no open;
  - hot-remove after the load listed its store but before the resume: the store is unloaded, and
    the create gets -ENODEV;
  - fini during the wait: -ESHUTDOWN, no open, and fini completes;
  - the earlier create-on-create, examine-skip and failed-claim cases, with the open counted.
- `ut_lvs_load_bdev_refused` (14c), new case: a create waiting for the RPC's own load. The load
  answers first. A load in the window before the resume gets -EBUSY. After the resume, the store
  is listed and a load gets -EEXIST.
- Red: `ut_lvs_create_during_load` fails on the 707d89abe behaviour (mutant M1: `rc == -EBUSY`
  where 0 is expected), and the 14c case fails without the create check in `load_bdev` (M9).

### A2 (minor, pre-existing in stock): a failed `spdk_lvs_init()` may leave the base open. Confirmed. Not fixed in code; documented as a known gap.

How I checked it:
- `exit_error_lvs_req()` is identical to stock v26.09. It calls back first, then calls
  `spdk_bs_destroy()` and ignores the result, then `lvs_free()`.
- `spdk_bs_destroy()` returns -EBUSY while any blob is open.
- The super blob is opened in `super_blob_create_open_cb()` and closed only on the success path,
  so the `super_blob_init_cb()` and `super_blob_set_cb()` failures always orphan the blobstore.
- `bs_destroy_trim_cpl()` also returns without `bs_free()` when the write zeroes of the super
  block fails, which a failing base does. So on a failing or removed base, every create failure
  after `spdk_bs_init()` leaks the base's write descriptor.
- This is also the most likely end of a "hot-remove during a create" on a base that fails IO
  (for example an NVMe-oF path loss). After it, the base's unregister never completes.

Why it is not fixed here:
- The fix belongs in lib/lvol, in the spirit of 12b: close the super blob first, call back only
  after the destroy completes, and if the destroy fails, abandon and unload. 12b is below
  f3976ebd8 and must keep its hash.
- 14a (force_recover) is the wrong topic, and the vbdev layer has no handle on that blobstore.
- So the fix needs a new lib/lvol commit in the series. Plan 0.3 says to stop and ask the user
  before adding a patch.

What changed (14b): a documented known gap.
- The `struct vbdev_lvs_create` comment now reads "until the store is listed, or until the create
  has failed", and says the descriptor may still be open, or stay open, after a failed
  `spdk_lvs_init()`.
- The `vbdev_lvol.h` comment says the same.
- The 14b message has a "Known gap of lib/lvol (stock), not fixed here" bullet.

For the orchestrator / user: a candidate new commit between 14a and 14b, "lib/lvol: a failed
spdk_lvs_init() releases the blobstore before calling back":
- close the super blob if open (`lvs_close_super_blob`);
- call `spdk_bs_destroy()` and report from its completion;
- if the destroy fails, call `spdk_bs_set_abandoned()` and `spdk_bs_unload()`, with 12b's retry
  on -EBUSY;
- lvol_ut tests with a `spdk_bs_destroy` stub that can fail.

Appendix C row to add: "Create failure after spdk_bs_init (stock lib/lvol): blobstore destroyed
after the callback, result ignored; on -EBUSY (super blob open) or a failing base the base's
descriptor leaks and its unregister hangs."

### A3 (nit): the header promised -ENODEV after a hot-remove during a create. Fixed (wording).

- `vbdev_lvol.h` now says "cb_fn gets -ENODEV once the bdev is released; or, if spdk_lvs_init()
  itself failed, its own error". It adds that the bdev may then still be open (A2).
- The 14b changelog says "(or with the create's own error if it failed meanwhile)", and the
  create schema says the same.
- I did not map the error to -ENODEV. That would hide lib/lvol's real error, and
  `ut_lvol_hotremove_during_lvs_create` iteration 2 already asserts lib/lvol's error.

### B1 (minor): the doc/changelog -ENODEV text was wrong for a load that succeeds. Confirmed. Fixed in 14d.

- `doc/lvol.md` and `changelog.d/lvol/bdev_lvol_unload_lvstore.md` now say: "wait until that
  removal or load is over; a load that succeeds leaves the lvolstore listed and loaded, to be
  unloaded then".
- The 14d message bullet is updated the same way. The schema text was already right and is
  unchanged.

### B2 (minor): user-facing docs did not state the create -EBUSY. Confirmed; resolved by the A1 fix plus docs (14b, 14c).

- With A1 fixed, a create during a load (examine of an empty bdev included) no longer gets
  -EBUSY. The remaining -EBUSY (create-on-create), the wait, -ENODEV and -ESHUTDOWN are now in:
  - the `bdev_lvol_create_lvstore` schema description;
  - the `doc/lvol.md` create entry;
  - `changelog.d/lvol/hotremove_during_load.md`.
- The `bdev_lvol_load_lvstore` schema and changelog (14c) also say that a create sent during the
  load waits for it.

### B3 (nit): the -EEXIST/-EBUSY order in the load docs. Fixed in 14c.

- Schema: -EEXIST means "the bdev holds a listed store: loaded, still opening its logical volumes,
  or being unloaded or destroyed". -EBUSY means "a load of the bdev that has not listed a store
  yet, or the creation of a store on it". The taken-name -EEXIST is moved to the load's own
  errors.
- The changelog, the `vbdev_lvol.h` comment, the C comment in `vbdev_lvs_load_bdev()` and the
  14c message items 4/5 say the same.

### B4 (nit): schema -EIO for unload. Fixed in 14d.

- The schema now reads: "the next load recovers the store if it was modified since it was loaded
  (its metadata changed), and finds it clean otherwise".
- The 14d message is updated the same way.

### B5 (nit): F10 abandon_quiesced took clean=0 before the unload on trust. Fixed in 14d.

- `clean0=$(f10_clean)` is read right after `dnv_unexport` and before the unload.
- Verdict order:
  1. rc, answer or claim wrong: FAIL;
  2. iostat changed: FAIL;
  3. `clean0` neither 0 nor `?`: INCONCLUSIVE;
  4. `clean` after the unload neither 0 nor `?` (so `ERR` and 1 both FAIL): FAIL;
  5. reload or recovery: FAIL.
- The detail prints `clean(before->after)`, and the header comment says the same. `bash -n` is
  clean.

### B6 (nit): mutant M01 of review B survived. Fixed in 14b.

- `CU_ASSERT(!lvs_bdev->base_removed)` is added right after the hot-remove in
  `ut_lvol_hotremove_during_lvol_open`. It kills the mutant (my M11 below).
- Also done (optional part): `g_create_bs_dev_count`. The tests now assert that each -EBUSY, and
  each waiting create, comes before any open.

## Mutation runs (red/top/summary.txt (local only, not in the repo))

Each mutant was applied to the final module (on top of the fixup stack), built, and run with the
whole binary. The file was restored with `git checkout` afterwards. All 12 are killed:

| Mutant | Killed by |
|---|---|
| M1 a create during a load is refused with -EBUSY (707d89abe) | `ut_lvs_create_during_load` `rc == 0`; 14c window case |
| M2 a create during a load starts at once (stock) | open/init counts, `waiting` (then ASan) |
| M3 the resume runs inside the load's completion | `g_lvs_init_count == 0` before the message |
| M4 a hot-remove does not mark the waiting create | `remove_pending`, -ENODEV, no open |
| M5 a hot-remove stops at a waiting create | the listed store is not unloaded |
| M6 no shutdown check | -ESHUTDOWN |
| M7 the load's end does not resume | create never starts |
| M8 a waiting create is not counted in flight | `assert(g_lvs_inflight > 0)` |
| M9 `vbdev_lvs_load_bdev()` checks loads only | -EBUSY asserts in `ut_lvs_load_bdev_refused` |
| M10 examine checks loads only | `g_lvs_load_count == 1` (a load started during the window) |
| M11 the load branch of the hot-remove falls through (review B M01) | new `!base_removed` assert |
| M12 a waiting create with `remove_pending` starts anyway | no open, -ENODEV |

The `resume_posted` guard is defensive. A second resume cannot be posted while loads are refused
during the wait, so no unit test can reach it without another mutant. With M9/M10 in place, it
turns the earlier use after free into a plain assertion failure.

## Green

`unit_each.sh spdk-dnv-rv cb8696ecf..dnv/rebased` (each
commit built with `make -j24` and run under ASan/UBSan):

```
a54f21b65 14b :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 54/54 0;blob_bdev_ut 8/8 0;
52a46cfe4 14c :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 57/57 0;blob_bdev_ut 8/8 0;
bed4732ab 14d :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 58/58 0;blob_bdev_ut 8/8 0;
FAILS=0
```

The test counts are unchanged from 707d89abe: the create test was replaced, and the other new
checks went into existing tests.

`lint.txt` (local only, not in the repo): at each of the 3 commits, all pass:
- `genrpc.py --schema` and `genrpc.py -d` (the create description renders);
- `bash -n` on the F9/F10 scripts present;
- `rpc.py --help` for `bdev_lvol_create_lvstore` and, where present, the load and unload RPCs.

The `make -j16` builds used for the interactive runs were warning-free. No new line is longer
than 100 columns. astyle is not installed on the desktop, so `check_format.sh` was not run. The
working tree is clean on dnv/rebased at bed4732ab, built.

## VM (not run here; for the orchestrator)

Re-export SPDK_B from `spdk-dnv-rv` at bed4732ab, then run:
1. Stock regressions on the create path, with auto examine on (plan 8.1):
   - `test/lvol/lvol.sh`;
   - `test/nvmf/target/nvmf_lvs_grow.sh`;
   - `test/blobstore/blobstore_grow/blobstore_grow.sh` and the max-grow test of the last
     regression ("bsgrow", "maxgrow").
   All must pass. grep their logs for "waits for it": none expected, since SPDK's flows never
   overlap a load.
2. New ad hoc checks of review A1, on an `spdk_tgt` with auto examine on (the default):
   - (a) An empty bdev in a batch:
     `printf 'bdev_malloc_create -b m0 64 512\nbdev_lvol_create_lvstore m0 lvs0\n' | scripts/rpc.py --batch-mode`.
     Expected:
     - the second answer is a UUID (707d89abe answered code -16);
     - the target log has "the create of lvol store lvs0 waits for it";
     - `bdev_lvol_get_lvstores` lists lvs0 on m0.
   - (b) A bdev that holds a store, slow reads. Setup:
     ```
     bdev_malloc_create -b m1 64 512
     bdev_lvol_create_lvstore m1 lvsA
     bdev_lvol_create -l lvsA a 4
     bdev_lvol_unload_lvstore -l lvsA
     ```
     (m1 is released, its store intact.) Then:
     `printf 'bdev_delay_create -b m1 -d d1 -r 200000 -t 200000 -w 200000 -n 200000\nbdev_lvol_create_lvstore d1 lvsB\n' | scripts/rpc.py --batch-mode`.
     Expected:
     - the create answers an error (code -32602, "Operation not permitted");
     - the log has "the create of lvol store lvsB waits for it";
     - lvsA is listed on d1 with its lvol `lvsA/a`.

     Stock would race here: lvsB written over lvsA. 707d89abe answered -16.
3. F9 `test/lvol/dnv/hotremove_during_load.sh`: expect PASS with `load-rpc=-19(ok)`. The
   hot-remove path changed order: a waiting create is checked first.
4. F10 `test/lvol/dnv/load_unload_rpc.sh`:
   - expect all cases PASS, with `abandon_quiesced` showing `clean(before->after)=0->0`;
   - then once more with `F10_QUIESCED_ABANDON=0`: `abandon_quiesced` must FAIL (the iostat
     check).

F4 `failing_base_teardown.sh` and F8 `failed_load_clean_flag.sh` are cheap regressions of the
touched hot-remove and examine-end code. Run them if the slot allows.

## Known gaps (updated)

- New: lib/lvol's create failure after `spdk_bs_init()` can leave the base's descriptor open for
  ever (A2; stock; needs a new lib/lvol commit and the user's go-ahead).
- Closed: "a create during the examine of a new bdev gets -EBUSY" (it waits now).
- Still open, as before:
  - the `spdk_lvol_open()` request calloc failure dereferences a NULL lvol (stock);
  - module fini waits for loads, so a load whose unload retry cannot be allocated holds shutdown
    (a waiting create is then held too, as fini is);
  - `lvs_load()`'s early failures leak bs_dev (A4 of round 1, stock, ENOMEM only);
  - a rename in flight when a removal starts (stock);
  - -ENODEV from an unload cannot tell "no store" from "a removal or a load in progress";
  - an unload cannot fence a store whose load is still in its lib/lvol phase;
  - module fini does not wait for creates that are already running (stock). Waiting creates
    fail with -ESHUTDOWN.
- Plan Appendix C is not edited (it is the user's plan).
