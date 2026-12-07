# Patch 12: tolerant close and consistent unload error paths (plan 6.13)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`, on top of c149afb21 (patch 11c). Desktop only (debug+ASAN+UBSAN).

| Commit | Subject |
|---|---|
| c1bac3e1b (was 14a215435) | lib/lvol: a failed blob close still closes the lvol (except on -ENOMEM) |
| 9c02d93f4 (was 111a5bd38) | lib/lvol: spdk_lvs_unload always calls back, and never orphans the blobstore |
| 46b409cb9 (was 65b57c519) | bdev/lvol: tolerate failed lvol closes and refused unloads |

The hashes changed in the review-fix round (section at the end).

Each commit was built in full (`make -j28`) and passed all four unit binaries before it was committed.

## Red (new tests against the code before each fix)

- 12a (`12a-red.log` (local only, not in the repo)): `lvol_close` fails (ref_count stays 1, lvol->blob kept, retry gets 0 instead of -EINVAL);
  `lvol_close_error_then_unload` fails (lvol still open, `spdk_lvs_unload` -> -EBUSY "Lvols still open").
  `lvol_close_enomem` passes on stock (stock keeps the lvol open on every error; it guards the -ENOMEM exception).
- 12b (`12b-red.log` (local only, not in the repo)): `lvs_unload_lvs_is_null_fail` (no callback), `lvs_unload_enomem` (no callback, lvols already
  freed), `lvs_unload_bs_error_abandons` (cb gets -EINVAL, no abandon, one unload), `lvs_unload_bs_busy_retry`
  (cb gets -EBUSY at once, no retry) fail. `lvs_unload_bs_result` (0/-EIO pass-through) passes on stock, as expected.
- 12c (`12c-red.log` (local only, not in the repo), each test run alone with leak detection off; `12c-red-full.log` (local only, not in the repo) is the whole binary, which
  cascades after the first crash): 9 of 10 new tests fail on the stock module:
  - `ut_lvs_unload_refused`: lvs_bdev freed on -EBUSY (fatal assert);
  - `ut_lvs_create_claim_fails`: no `spdk_lvs_unload`, bs_dev destroyed directly, lvs passed to the callback;
  - `ut_lvs_unload_close_enomem_retry`: stale `lvol->bdev`, no close retry, never calls back;
  - `ut_lvs_removal_hidden`: iteration and lookups return the store being removed;
  - `ut_lvol_hotremove_refused_retry`: lvs_bdev freed on refusal (fatal assert);
  - `ut_lvol_destroy_close_fails` and `ut_lvs_remove_skips_closed_lvol`: ASAN heap-use-after-free in
    `spdk_bdev_unregister` on the stale `lvol->bdev`;
  - `ut_bdev_finish_unload_refused`: fini_start_done called at once, store dropped;
  - `ut_lvol_examine_failure_unload_refused`: examine done at once, no retry.
  `ut_lvol_hotremove_close_fails` passes on the stock module (lib/lvol is stubbed; with 12a's close rule the module
  already reaches the unload) - kept as the plan's regression test.

## Green (`12c-unit4/summary.txt` (local only, not in the repo), top of the branch)

```
blob_ut rc=0 tests: 745/745 ran, 745 passed, 0 failed
lvol_ut rc=0 tests: 50/50 ran, 50 passed, 0 failed
vbdev_lvol_ut rc=0 tests: 38/38 ran, 38 passed, 0 failed
blob_bdev_ut rc=0 tests: 8/8 ran, 8 passed, 0 failed
```
(after 12a: lvol_ut 46; after 12b: lvol_ut 50; vbdev_lvol_ut 28 -> 38 with 12c)

## VM (to be run by the orchestrator)

F4 `failing_base_teardown.sh` should turn green in both cases (resize_dirty, takeover_dirty). Its opt-in
`F4_UAF_PROBE=1` runs only after a stuck teardown, which should no longer happen. The CN log line
"Could not close blob on lvol" no longer exists (now "lvol ...: blob close failed (-5); the lvol is closed anyway");
F4 only counts it on the failing path, so the script needs no change. Everything green before must stay green.

## Deviations from the plan text (code wins)

- 12b: the request is a private `struct lvs_unload_req` (bs, name, retry state) rather than `struct spdk_lvs_req`;
  the lvs is freed before `spdk_bs_unload()` is called (name free again when cb_fn runs). After the fallback abandon,
  any further failure (only -EBUSY is possible) is retried by the poller, never abandoned twice (no recursion).
- 12c item 5: the retry after a hot-remove is driven by a `base_removed` flag on the lvs_bdev, set by the hot-remove
  even when a removal is in progress already; every refusal of such a store schedules the retry (one poller per
  store). The hot-remove still passes a completion (it logs). This also covers a refused removal started by
  someone else after the base went away.
- 12c item 7: implemented by making `vbdev_lvol_store_first()/next()` skip stores being removed (documented in
  spdk_internal/lvolstore.h), which also covers bdev_lvol_get_lvols and module fini, and makes the RPC listing
  testable in vbdev_lvol_ut (which does not include vbdev_lvol_rpc.c). `vbdev_get_lvs_bdev_by_bdev()` lost its only
  user (hot-remove walks the list itself) and was removed.
- 12c additions needed for the plan's items to be safe: a `closing_lvols` guard so that closes completing inside the
  removal loop cannot unload the store under it; `_vbdev_lvol_destroy()` closes an lvol without a bdev instead of
  unregistering a NULL bdev; the shutdown and fini unloads mark the store as being removed (and the shutdown path
  leaves a store already being removed to that removal); the create-failure unload decrements `g_lvs_inflight`
  before the unload, as the examine-failure path does.

## Concerns / notes

- Retry contexts and pollers allocate; if both allocations fail (memory exhausted twice) the error is logged and
  the store stays loaded with the caller waiting.
- 12b's -EBUSY wait prevents the orphan, but a lib/lvol operation in flight that holds a blob open (snapshot/clone
  create) still completes into freed lvol state after the lvs is freed (R2 2.5): lib/lvol's pre-check only blocks
  on close/destroy (`action_in_progress`). Pre-existing, not addressed here.
- `spdk_lvs_destroy()` still returns -ENOMEM without calling back after freeing its lvol structs (stock); 12b covers
  unload only.
- The blobstore logs "Blobstore still has open blobs" on every refused unload, i.e. every 10 ms during a -EBUSY
  wait (lib/lvol itself logs once per second).

## Review-fix round (2026-12-06, fixer)

Three reviews (correctness, tests, plan compliance). Outputs in `fix/` (local only, not in the repo).

### Fixed in 12c (46b409cb9)

1. **Second delete of an lvol whose delete is in flight** (correctness, major). Verified: after the first
   `bdev_lvol_delete` the bdev is gone and the lvol is closed, with `spdk_lvol_destroy()` in flight
   (`action_in_progress`). A retried delete finds the lvol by uuid. Its close fails with -EINVAL, and 12c's
   `ref_count == 0 -> continue` rule started a second `spdk_lvol_destroy()` of the same blob. Stock answered -EINVAL.
   Fix:
   - `_vbdev_lvol_destroy()` refuses an lvol with `action_in_progress` with -EBUSY. That also stops a second close
     of an lvol whose close is in flight.
   - `_vbdev_lvol_destroy_cb()` goes on only if `ref_count == 0 && !action_in_progress`.
   - Because of the -EBUSY, the store-destroy loop (`_vbdev_lvs_remove_lvol_cb`) now skips lvols with an
     operation in progress. When only those are left, it refuses with -EBUSY and keeps the store. Without the skip
     it would pick the same lvol again forever, and stock did the same with -EINVAL.
2. **Destroy refusals** (all three reviews, major). Verified: `_vbdev_lvs_remove_cb` also completed
   `spdk_lvs_destroy()`. Past its pre-check, `spdk_lvs_destroy()` frees the lvols. It frees the lvs right after
   `spdk_bs_destroy()`, which can answer -EBUSY or -ENOMEM synchronously. 12c then kept an lvs_bdev whose lvs was
   freed, listed it again, and might schedule a hot-remove unload on it. Fix:
   - A destroy now completes in `_vbdev_lvs_destroy_cb()`, where every result is final: the lvs_bdev is freed, as
     in stock.
   - The module makes the pre-check's refusal itself (`_vbdev_lvs_destroy_store()`). While an lvol is open or has
     an operation in progress, it answers -EBUSY and keeps the store, through `_vbdev_lvs_remove_refused()`.
   - The wrong sentence is gone from the commit message and vbdev_lvol.h.
   - **Deviation from plan item 4:** the refusal handling applies to unloads only. The plan did not see that the
     callback is shared with destroy.
3. **Double close in the removal's first pass** (correctness, minor). Verified. Fix: both passes of
   `_vbdev_lvs_close_lvols()` skip a bdev-less lvol with `action_in_progress`. So that the removal still looks again
   once that close ends, the 10 ms poller is now scheduled for any open lvol without a bdev, not only the idle ones.
   It retries the closes that failed with -ENOMEM and re-checks the ones in flight.
4. **Nits:**
   - vbdev_lvol.h documents that a retry that cannot be allocated leaves cb_fn waiting.
   - The `spdk_bdev_destruct_done` stub asserts `bdeverrno == 0 || g_lvol_close_rc != 0` again.
   - New fragment `changelog.d/lvol/teardown_errors.md`.
5. **Tests** (vbdev_lvol_ut 38 -> 41). The `spdk_lvs_destroy` stub gained lib/lvol's pre-check, a call counter and
   an injectable error reported after it freed the store (with the callback before the lvs free, as lib/lvol does).
   It also skips the alias of a bdev-less lvol.
   - New: `ut_lvol_destroy_in_progress`, `ut_lvs_destroy_refused_or_final`, `ut_lvs_unload_close_in_flight`.
   - `ut_lvs_unload_close_enomem_retry` adds two lvols, where one pending retry closes both.
   - `ut_lvol_hotremove_refused_retry` adds two cases:
     - an explicit unload while the hot-remove retry is pending, which cancels the poller (ASAN would catch a use
       after free);
     - a hot-remove with calloc failing.
   - `ut_bdev_finish_unload_refused` now asserts `removal_in_progress` during the shutdown retry, and adds a case
     where the shutdown close of the last lvol leaves the unload to a removal in progress (one unload).

### Fixed in 12b (9c02d93f4) and 12a (c1bac3e1b), via `amend!` + autosquash from c149afb21

- 12b: include/spdk/lvol.h documents the one exception to "exactly once". If the 10 ms retry poller cannot be
  allocated, cb_fn is never called. The lvol_ut 12b tests count op_complete calls and assert exactly one. The fragment
  `changelog.d/lvol/lvs_unload_contract.md` is new, and the commit message is updated.
- 12a: the fragment `changelog.d/lvol/tolerant_close.md` is new, and the commit message is updated.
  (`changelog.d` matches `.gitignore`'s `*.d`, so the files were added with `git add -f`, like the earlier fragments.)

### Red (`fix/12c-fix-red.log` (local only, not in the repo); new tests built against the committed 65b57c519 module, each run alone)

- `ut_lvol_destroy_in_progress`: fails. The log shows "close failed (-22) during destroy; deleting it anyway", then
  `g_lvolerrno == -EBUSY` fails and the lvol was deleted (fatal assert).
- `ut_lvs_destroy_refused_or_final`: ASAN heap-use-after-free. After the destroy's -EBUSY, the kept lvs_bdev
  pointed at the lvs that lib/lvol had freed. The next destroy read it in `_vbdev_lvs_are_lvols_closed`.
- `ut_lvs_unload_close_in_flight`: fails. The removal closed the lvol whose close was in flight
  (`g_lvol_close_count == 1`) and unloaded at once.
- The extended `ut_lvs_unload_close_enomem_retry`, `ut_lvol_hotremove_refused_retry` and
  `ut_bdev_finish_unload_refused` pass on the committed code. They add coverage of behaviour 12c already had.

### Green

- Top (46b409cb9), `fix/unit4-12c/summary.txt` (local only, not in the repo): blob_ut 745/745, lvol_ut 50/50, vbdev_lvol_ut 41/41,
  blob_bdev_ut 8/8.
- Each commit alone (git checkout, `make -j28`, unit4):
  - c1bac3e1b: 745 / 46 / 28 / 8, all passed (`fix/unit4-12a` (local only, not in the repo));
  - 9c02d93f4: 745 / 50 / 28 / 8, all passed (`fix/unit4-12b` (local only, not in the repo)).
- Builds: `fix/build-12a.log` (local only, not in the repo), `fix/build-12b.log` (local only, not in the repo), `fix/build-12c.log` (local only, not in the repo) (rc 0).

### Not changed (see the fixer report)

- The reviewer wanted a test where only the req calloc of a hot-remove fails and the retry still happens. That is
  not possible with this harness: `MOCK_SET(calloc, NULL)` also fails the poller's calloc (lib/thread links with
  the wrapper), and the calloc wrapper has no queue. The test covers the documented limit instead: both
  allocations fail, the store stays loaded and listed with `base_removed` set and no poller, and a later unload
  works.
- `close_retry_poller` is cancelled in `vbdev_lvs_bdev_free()`. The store can be freed while that poller is pending
  only when one of the removal's own bdev unregisters completes after the poller was scheduled, and its callback
  finds every lvol closed and unloads. The synchronous unregister and close stubs of vbdev_lvol_ut cannot produce
  that order, so it has no test. The same cancel for `unload_retry_poller` is tested.
