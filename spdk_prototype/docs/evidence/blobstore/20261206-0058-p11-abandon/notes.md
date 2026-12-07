# Patch 11: abandon mode (plan 6.12)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`, on top of P10 `81c56c510` (old patch-4 base, `dnv/p4-old`).
Desktop only, debug+ASAN+UBSAN build.

| Commit | Subject |
|---|---|
| `94a7f3e67` | lib/blob: add spdk_bs_set_abandoned() (11a) |
| `55e98b4fe` | lib/lvol: abandon on failed loads, and spdk_lvs_set_abandoned() (11b) |
| `c149afb21` | bdev/lvol: vbdev_lvs_unload_ext() with abandon (11c) |

(After the review fixes below. The first version was `c6dc966cf` / `5c7065bfd` / `212b40aae`.)

Commit messages as committed: `commit-11a.txt` (local only, not in the repo), `commit-11b.txt` (local only, not in the repo), `commit-11c.txt` (local only, not in the repo). The three
commits as one mbox: `p11.patch` (local only, not in the repo).

## 11a lib/blob

- `bool abandoned` in `struct spdk_blob_store`; `bs_is_abandoned()` (relaxed `__atomic_load_n`)
  in blobstore.h. `spdk_bs_set_abandoned()` (asserts the md thread, NOTICELOG once, one-way) and
  `spdk_bs_is_abandoned()`, declared in blob.h (header comment on the benign race), exported in
  spdk_blob.map.
- Write guard: `bs_request_set_abandoned()` in request.c, called by the seven write helpers after
  their bookkeeping (batch helpers after `outstanding_ops++`); it calls
  `set->cb_args.cb_fn(channel, cb_arg, -EIO)` synchronously and returns true.
  Audit: the seven are unchanged on this branch (patches 1-3 only changed `bs_batch_completion`);
  `grep` of every `dev->...(` call in lib/blob: the only device write outside request.c is the
  shallow copy's `ext_dev->write` (different device), left alone; blob_bs_dev.c / zeroes.c writes
  are back devices the blobstore never writes.
- Close: new `blob_close_persist()` used by `spdk_blob_close()` and `blob_close_esnap_done()`:
  abandoned and `TAILQ_EMPTY(&blob->persists_to_complete)` -> `blob_close_cpl(seq, blob, 0)`;
  otherwise `blob_persist()` as before (queued persist fails at the guard, patch 4's close rule
  frees the blob, close reports -EIO).
- Unload: in `spdk_bs_unload()` after the esnap deferral and the -EBUSY open-blobs check:
  BS_BASIC `unload_cpl`, `unload_err = 0`, `bs_free()`.
- Changelog fragment `changelog.d/blob/abandoned.md`.
- Hunks checked against `dnv/p4fix`'s blobstore.c: all 5 apply with `patch -F0` (offsets only).

Tests (blob_ut): `bs_abandon_no_writes` (suite `blob_*`, all 5 configs), `bs_abandon_unload_busy`
(`blob_bs_*`), `bs_abandon_zero_on_alloc` (`blob_*`), `blob_esnap_abandon_close`
(`blob_esnap_bs_*`), `blob_esnap_abandon_deferred_unload` (`blob_esnap_bs_*`, added in the
review fixes). 745 tests = 720 + 25 (740 before the review fixes). Together they exercise all seven guarded helpers
(sequence write: md + CoW read/write; writev; sequence Write Zeroes: zero-on-allocate; copy: CoW in
the copy configs; batch write; batch unmap: thick unmap + thin cluster free; batch Write Zeroes).

Red (`red-11a-blob_ut.log` (local only, not in the repo)): API declared, setter sets the flag, nothing reads it.
bs_abandon_no_writes failed 24 (nocopy_noextent, nocopy_extent_16k_phys) / 25 (copy_extent)
asserts: close behind the in-flight sync returned 0 instead of -EIO, every write/writev/Write
Zeroes/unmap/allocating write/CoW returned 0, the free cluster count changed, the unload read and
wrote (device buffer differs, clean=1), the abandoned unload after the dirty load wrote clean=1,
the reload saw the dirty blob's resize and the CoW data. bs_abandon_unload_busy failed 2 (the
unload's read/write bytes), blob_esnap_abandon_close 3, in each config run.
`bs_abandon_zero_on_alloc` was added afterwards (first version of the commit lacked it); its red
(`red-11a-zero_on_alloc-guard-off.log` (local only, not in the repo)) was taken with the guard disabled
(`if (true || ...)` in bs_request_set_abandoned(), blob_ut rebuilt, request.c restored after):
5 failed asserts in each of 3 configs (write succeeded, cluster allocated, zeros + md written).

Green: `green-11a/summary.txt` (local only, not in the repo) (blob_ut 740/740, lvol_ut 42/42, vbdev_lvol_ut 26/26,
blob_bdev_ut 8/8), on the committed 11a tree after `make -j28`.

## 11b lib/lvol

- `lvs_load_failed_unload(bs, req)` = `spdk_bs_set_abandoned(bs)` + `spdk_bs_unload(bs,
  bs_unload_with_error_cb, req)`; used by all five load-failure unloads (load_next_lvol,
  close_super_cb, close_super_blob_with_error_cb, lvs_read_uuid, lvs_open_super; same lines as the
  plan's v26.09 221/300/317/334/387). spdk_lvs_grow() shares lvs_load_cb(), so it is covered.
- `spdk_lvs_set_abandoned(lvs)` (lvol.h, spdk_lvol.map), placed after spdk_lvs_unload().
- Changelog fragment `changelog.d/lvol/abandoned.md`.

Tests (lvol_ut): fake `spdk_bs_set_abandoned`, `spdk_bs_unload` counts calls / abandoned calls.
`lvs_load_failure_abandons` (9 failure paths incl. -EEXIST name collision, plus "bs load fails ->
no unload" and "success -> not abandoned"), `lvs_set_abandoned`. 44 tests.

Red (`red-11b-lvol_ut.log` (local only, not in the repo)): the red tree already had the new `spdk_lvs_set_abandoned()` (lvol.c
and lvol.h; a new API, which cannot be red: `lvs_set_abandoned` passed there) and the five
load-failure unloads unchanged (the ERRLOG line numbers in the log match the parent's lvol.c).
lvs_load_failure_abandons failed 18 asserts = the 2 abandon checks in each of the 9 failure
paths; errnos and "unloaded once" held, so each path is reached.

Green: `green-11b/summary.txt` (local only, not in the repo) (blob_ut 740/740, lvol_ut 44/44, vbdev_lvol_ut 26/26,
blob_bdev_ut 8/8), on the committed 11b tree.

## 11c bdev/lvol

- `vbdev_lvs_unload_ext(lvs, abandon, cb_fn, cb_arg)` (vbdev_lvol.h): with abandon and the store
  in `g_spdk_lvol_pairs`, `spdk_lvs_set_abandoned(lvs)`, then `_vbdev_lvs_remove(.., false)`.
  `vbdev_lvs_unload()` delegates with `false`.
- `_vbdev_lvs_examine_cb()`: claim failure and lvs_bdev calloc failure call
  `spdk_lvs_set_abandoned()` before `spdk_lvs_unload()`; the calloc failure now reports -ENOMEM
  (was the claim's 0; examine ignores it, 14c's RPC will not).
- Hot-remove unchanged (normal unload).
- Changelog fragment `changelog.d/lvol/examine_abandon.md`.

Tests (vbdev_lvol_ut): fake `spdk_lvs_set_abandoned`; fake `spdk_lvs_unload` records whether it
unloads the last abandoned store. `ut_lvs_unload_abandon`, `ut_lvol_examine_failure_abandons`
(claim failure via the deferred-load trick; calloc failure via MOCK_SET(calloc, NULL) around the
deferred completion; lib/lvol failure and success abandon nothing). 28 tests.

Red (`red-11c-vbdev_lvol_ut.log` (local only, not in the repo)): vbdev_lvs_unload_ext() mutated to ignore abandon, examine
unchanged: ut_lvs_unload_abandon 2 failed asserts, ut_lvol_examine_failure_abandons 4 (abandon
checks of both failure paths).

Green: `green-11c/summary.txt` (local only, not in the repo) (blob_ut 740/740, lvol_ut 44/44, vbdev_lvol_ut 28/28,
blob_bdev_ut 8/8), on the committed 11c tree (HEAD of dnv/wip).

## VM (not run here)

- F8 `failed_load_clean_flag.sh` should turn green from 11b (the -EEXIST path goes through
  close_super_blob_with_error_cb -> lvs_load_failed_unload). Nothing in test/lvol/dnv/ changed.
- No other functional test asserts behaviour that patch 11 changes; F10 (written with 14d) is where
  the abandon unload RPC is tested.

## Notes / concerns

- The abandoned unload calls back as soon as the channels are released, with no IO of its own. An
  md IO submitted before the abandon by an operation that holds no open blob (e.g. a blob delete,
  which takes the blob out of open_blobs at its start) could still be outstanding when bs_free()
  puts the md channel. Stock has the same exposure (bs_unload_finish() also ends in bs_free()), only
  with a longer window (the unload's own 5 IOs). lib/lvol refuses to unload while an lvol action is
  in progress, so lvol stores are not exposed. Not changed.
- Writes that complete synchronously with -EIO run their completion inside the submit call. All
  27 call sites of the seven helpers in blobstore.c were read (nothing touches freed state after
  the submit); the paths are exercised in every blob_ut config under ASAN.

## Review fixes (fixer pass, 2026-12-06)

Three reviews (correctness, tests, plan compliance) approved. Changes, folded into the three
commits with `amend!` commits and `git rebase -i --autosquash 81c56c510` (nothing below 11a
rewritten; the tree of the result is identical to the fixup chain's):

- 11a (tests, minor): new `blob_esnap_abandon_deferred_unload` (blob_esnap_bs_*, 5 configs). An
  abandoned esnap clone with an esnap channel open and dirty md; close, `spdk_bs_unload()` and
  the channel release back to back with no poll in between (as lvol store unload does it). The
  unload is deferred (`esnap_unload_cb_fn` set, no callback yet), then both return 0, with no
  device read, write or copy, and super->clean still 0. This pins the plan's order (abandoned
  shortcut after the esnap deferral). Red by mutation (`fix-red-11a-esnap-deferred-unload-mutation.log` (local only, not in the repo)):
  shortcut moved above the deferral -> ASAN heap-use-after-free in bs_request_set_complete (the
  close's request set, freed with the md channel by the early bs_free()), in both configs run.
  blobstore.c restored afterwards. Commit message: test listed, red added.
- 11b (nit): commit message only. The 88-column line rewrapped; the red paragraph now says that
  the red tree had `spdk_lvs_set_abandoned()` already and the five unloads unchanged.
- 11c (nits): comment in `vbdev_lvs_unload_ext()` and the header comment in vbdev_lvol.h now say
  that a store already being removed (`removal_in_progress`, for which
  `vbdev_get_lvs_bdev_by_lvs()` returns NULL) is also skipped: -ENODEV, not abandoned, and the
  running normal unload still writes its clean state. Commit message reworded the same way.
  `ut_lvs_unload_abandon`: the fake `spdk_lvol_close()` records whether the lvol's store was
  already abandoned; the test asserts the abandon came before the lvol close (abandon=true) and
  not at all otherwise; new case: a store with `removal_in_progress` gets -ENODEV and is not
  abandoned. Red by mutation (`fix-red-11c-abandon-order-mutation.log` (local only, not in the repo)): abandon moved to just
  before `spdk_lvs_unload()` in `_vbdev_lvs_remove_bdev_unregistered_cb()` -> exactly the new
  assert fails (1 of 1182); every old assert passes (the old test could not see the order).
  vbdev_lvol.c restored afterwards.
- Kept as is: the -ENOMEM for the lvs_bdev calloc failure in examine (documented deviation).

Not changed (correctness, minor): the abandoned unload's immediate `bs_free()` can free the md
channel under an md sequence that holds no open blob (blob create, a delete after it left
open_blobs, grow_live, set_super) and was submitted before the abandon. Verified: real, but
pre-existing (stock `bs_unload_finish()` -> `bs_free()` has the same race, only with the
unload's own IO as a window; and lib/lvol's `spdk_lvs_unload()` frees the lvs at once and never
checks `pending_lvols`, so an lvol create racing an unload is a use after free in stock whatever
the blobstore does). The plan's 11a item 3 prescribes the immediate `bs_free()`. Carry forward:
12b could answer -EBUSY while `lvs->pending_lvols` is non-empty (its -EBUSY retry then covers
it), or the abandoned shortcut could wait for the md channel's request sets to drain; 12c/14d
should also document that an abandon during a running normal unload is refused with -ENODEV.

Green after the fixes, each commit built with `make -j28` and run with unit4.sh on its own tree:
- 11a `94a7f3e67`: `fix-green-11a/` (local only, not in the repo) blob_ut 745/745, lvol_ut 42/42, vbdev_lvol_ut 26/26,
  blob_bdev_ut 8/8;
- 11b `55e98b4fe`: `fix-green-11b/` (local only, not in the repo) 745, 44, 26, 8;
- 11c `c149afb21` (HEAD of dnv/wip): `fix-green-11c/` (local only, not in the repo) 745, 44, 28, 8.
`p11.patch` (local only, not in the repo) and `commit-11{a,b,c}.txt` regenerated from the new commits. The tree is left built at
HEAD. VM step (F8 green) still for the orchestrator.
