# Patch 5: release the cluster and md page of a failed allocation (plan 6.6)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Committed `f9816f1ad lib/blob: release the cluster and md page of a failed allocation` in
`spdk-dnv-wt` (branch `dnv/wip`), on top of 93d8e6a0f (P4). (First version b83ebd478, amended after
review: see "Review fixes" at the end.) Patch file:
`0001-lib-blob-release-the-cluster-and-md-page-of-a-failed.patch` (local only, not in the repo) (this folder). The full
description is in the commit message (`commit-msg.txt` (local only, not in the repo)).

## What changed (lib/blob/blobstore.c)

1. `blob_write_copy_cpl()`, error branch (a failed CoW write, or a failed device copy):
   `blob_insert_cluster_clear(ctx)` (clear with the blob's clear method, then
   `blob_insert_cluster_revert()`), finishing with the copy's error (`ctx->copy_bserrno`). The
   first version called `blob_insert_cluster_revert(ctx)` + `bs_sequence_finish()` directly; see
   "Review fixes".
2. `blob_write_copy()`, error branch (a failed CoW read): the same.
3. `bs_allocate_and_copy_cluster()`, `bs_sequence_start_blob()` failure:
   `blob_insert_cluster_revert(ctx)` instead of `bs_release_cluster()`, so the md page is released
   too.
4. Not in the plan: the spare md page. When two threads allocate into one new range, both claim an
   md page. The second insert finds the extent page already written, and used to release its own
   page at once on the md thread. If its extent page write then failed, the caller's revert released
   the page again. The insert now keeps that page (`spdk_blob_cluster_op_ctx.spare_extent_page`)
   until it succeeds (`blob_insert_cluster_persisted()` releases it) and leaves it to the revert on
   failure.

No new exit between the claim and the insert hand-off came from patches 2-4. The only one 29555
added (the md-thread claim in `blob_insert_cluster_msg`) is released by `blob_insert_cluster_undo`.

## Tests (blob_ut, 4 new x 5 configs = 20; blob_ut 635 -> 655)

- `blob_alloc_cow_write_fails_releases`: runs in all 5 configs. Nocopy: `write_threshold = 1`.
  Copy configs: the device copy is held with `ut_hold_io()` and failed.
- `blob_alloc_cow_read_fails_releases`: nocopy configs only (`read_threshold = 1`).
- `blob_alloc_no_reqs_releases_md_page`: runs in all configs (`suite`, its own bs with
  `max_channel_ops = 1`). It only goes red in the extent configs. It reloads with default options,
  because a blob delete needs more than one request set.
- `blob_alloc_spare_md_page_released_once`: extent configs, two threads. It holds the extent page
  write twice. While the second insert's write is held, a blob create claims an md page. Then the
  held write fails.

## Red (before the fix, HEAD 93d8e6a0f + tests; logs in `red/` (local only, not in the repo), `red/summary.txt` (local only, not in the repo))

| test | stock result |
|---|---|
| cow_write_fails_releases | all 5 configs fail: the cluster leaked (free count -1), plus one md page in the extent configs, both still leaked after a clean reload (`blob_ut.c:7195/7196`, `7208/7209`), and the retry's count is off by one (`7222`) |
| cow_read_fails_releases | the same in the 3 nocopy configs (no md page in nocopy_noextent). The copy configs return at once |
| no_reqs_releases_md_page | extent configs: md page count +1, also after a reload (`7296`, `7307`). Noextent configs pass, because stock already released the cluster |
| spare_md_page_released_once | extent configs: the created blob's root page bit was cleared by the second release (`7397`). `red/spare_without_create_assert.nocopy_extent.log` (local only, not in the repo) is a temporary variant without the create: it aborts with `bs_release_md_page: Assertion ... == true' failed` |

The first red attempt used `SPDK_CU_ASSERT_FATAL` for the spare check. On stock the test then
returned with its channels allocated, and blob_ut spun forever in the final thread teardown, so I
killed it. The test now repairs the mask after a failed check and runs to the end.

## Green (`green-final/summary.txt` (local only, not in the repo), after the final comment edit, `make -j28` OK)

```
blob_ut rc=0 tests: 655/655 ran, 655 passed, 0 failed
lvol_ut rc=0 tests: 37/37 ran, 37 passed, 0 failed
vbdev_lvol_ut rc=0 tests: 23/23 ran, 23 passed, 0 failed
blob_bdev_ut rc=0 tests: 8/8 ran, 8 passed, 0 failed
```

No sanitizer output in any log.

## Deviations from plan 6.6

- Added the spare md page double-release fix and its test (item 4). It is a stock bug in the same
  release accounting. In release builds it can hand out one md page twice.
- `blob_alloc_cow_write_fails_releases` also runs in the copy configs: it fails the device copy
  through 29555's `ut_hold_io()` (the plan said nocopy only, assuming there was no failure hook).
- `blob_alloc_no_reqs_releases_md_page` reloads with default bs options, not with
  `max_channel_ops = 1`, because delete needs two request sets.

## Open (also in the commit message)

P4 left "the release rule of failed allocations" to this patch for the case where a failed md
write may have reached the disk: `md_root_may_be_new` after a failed md sync of a new extent page.
The same applies to a failed write of an existing extent page, which may have landed and then maps
the cluster on disk. P5 still releases the cluster and page in both cases. The risk: a double
mapping after a crash, if another blob took them before this blob's next successful write of that
page. Keeping them in use instead, as create and the unmap free path do, needs a signal from the md
thread to the allocating thread, and leaks across clean restarts. Not decided here: this is for the
user.

VM: patch 5 has no functional test of its own in the plan. Not run in the VM (this step is desktop
only).

## Review fixes (fixer pass, amended into f9816f1ad)

Three reviews (correctness, tests, plan compliance) approved b83ebd478, with two minor issues.

1. **The released cluster after a failed CoW write or device copy was not cleared** (correctness
   review). Verified: `bs_batch_clear_dev()` follows `blob->clear_method` (unmap by default, write
   zeroes for `BLOB_CLEAR_WITH_WRITE_ZEROES`, nothing for `BLOB_CLEAR_WITH_NONE`), and the delete /
   shrink path (`blob_persist_clear_clusters`) and the -EEXIST path (`blob_insert_cluster_clear`)
   both use it. The new release after a failed write/copy issued no clear, so the first version's
   commit message ("no worse than other freed clusters") was wrong: stock leaked that cluster, so a
   partial copy of the parent's data never reached another blob; b83ebd478 released it unzeroed even
   on blobs with clear method write_zeroes. Fixed in code, not only in the message:
   - `blob_write_copy_cpl()` error branch now sets `ctx->copy_bserrno = bserrno` and calls
     `blob_insert_cluster_clear(ctx)`;
   - `blob_insert_cluster_clear_cpl()` finishes with `copy_bserrno` when it is set (the copy's error,
     whatever the clear returned), otherwise with the clear's status (the -EEXIST behaviour is
     unchanged). A failed clear, or no request set for the clear's batch, still releases the claim
     (logged), as on the -EEXIST path;
   - the failed read (`blob_write_copy()`) and the no-request-set exit still revert directly: nothing
     was written to the cluster;
   - a failed insert (non -EEXIST) still reverts without a clear, as stock does: its md write may have
     landed (open question below), and a clear would then zero a cluster the disk maps.
   - Test: `blob_alloc_cow_write_fails_releases` / `_read_` now fill the cluster the write will claim
     (the lowest free one, found with `spdk_bit_pool_is_allocated`) with 0xA5 first, and check it
     afterwards: zeros after a failed write/copy (the default clear is an unmap, which zeroes in the
     test device), still 0xA5 after a failed read. In the nocopy write case the test device's sticky
     `g_power_failure_rc` makes the clear's unmap complete with -EIO too, so the "clear failed, release
     anyway, report the copy's error" branch runs there; in the copy configs the clear succeeds.
   - Red (`red-review-clear/` (local only, not in the repo), code of b83ebd478 + the extended test): the write test fails in all 5
     configs at `blob_ut.c:7219 - i == bs->cluster_sz` (the cluster kept its 0xA5); the read test
     passes (expected). Green (`green-review-clear/` (local only, not in the repo)): the 10 targeted runs pass, and unit4.sh:
     ```
     blob_ut rc=0 tests: 655/655 ran, 655 passed, 0 failed
     lvol_ut rc=0 tests: 37/37 ran, 37 passed, 0 failed
     vbdev_lvol_ut rc=0 tests: 23/23 ran, 23 passed, 0 failed
     blob_bdev_ut rc=0 tests: 8/8 ran, 8 passed, 0 failed
     ```
     `make -j28` rc 0, no sanitizer output. The committed tree is the tested tree (`git diff HEAD`
     empty); patch 5 is one commit, so that is the per-commit check.
   - Commit message: the "no worse" paragraph is replaced by a description of the clear, and the two
     test descriptions mention the 0xA5 check.
   - Note for patch 7: plan 7a reuses `blob_write_copy_cpl()` as the completion of the zeroing write.
     With this change, a failed zeroing write also goes through `blob_insert_cluster_clear()` (an
     unmap / write zeroes of the cluster before the release). That is harmless, but patch 7 may prefer
     to revert directly there (it wrote only zeros); `copy_bserrno` keeps the zeroing error either
     way.

2. **The open release-rule question was not routed to the user** (correctness and plan-compliance
   reviews). Verified: `blob_insert_cluster_cpl()` -> `blob_insert_cluster_revert()` still runs after
   `blob_insert_cluster_persisted(bserrno != 0)` / `blob_insert_cluster_undo()` whatever
   `blob->md_root_may_be_new` says, and after a failed write of an existing extent page. This is
   stock behaviour (also 29555/29556), outside plan 6.6's rule (exits *before* the insert takes
   ownership), and not made worse by patch 5, so no code change. Added to `PROGRESS.md` under "Open
   questions for the user" (plan 7.1) and returned to the orchestrator.

