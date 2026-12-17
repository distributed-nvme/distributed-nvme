<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# lvol: a store creation that fails after the blobstore was made leaves the blobstore and the base open

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** lvol: a failed `spdk_lvs_init()` after `spdk_bs_init()` calls back, then ignores a
failed `spdk_bs_destroy()`; the blobstore is orphaned and the base bdev's descriptor stays open

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/lvol (reached through `bdev_lvol_create_lvstore`)

### What happens

After `spdk_bs_init()` succeeds, `spdk_lvs_init()` creates the super blob, opens it, makes it the
blobstore's super blob, sets its xattrs, syncs and closes it (`lvs_init_cb()` ->
`super_blob_create_cb()` -> `super_blob_create_open_cb()` -> `super_blob_init_cb()` ->
`super_blob_set_cb()` -> `super_create_close_cb()`, `spdk-26.09/lib/lvol/lvol.c:502-613`). Every
failure on that path goes to `exit_error_lvs_req()` (`:493-500`), which:

1. calls the caller back with the error first;
2. then calls `spdk_bs_destroy()` with an empty callback (`remove_bs_on_error_cb()`, `:488-491`),
   so its result is ignored;
3. then frees the lvol store.

`spdk_bs_destroy()` can fail, and then frees nothing:

- with any blob open it returns -EBUSY at once (`spdk-26.09/lib/blob/blobstore.c:5850-5854`).
  The super blob is opened in `super_blob_create_open_cb()` and closed only on the success path
  of `super_blob_set_cb()` (`spdk-26.09/lib/lvol/lvol.c:531`), so a failure of
  `spdk_bs_set_super()` (`super_blob_init_cb()`, `:542-546`) or of the xattr sync
  (`super_blob_set_cb()`, `:525-529`) always leaves the blobstore loaded;
- when the Write Zeroes of the super block fails (a failing or removed base), the destroy
  finishes its sequence with the error and returns before `bs_free()`
  (`bs_destroy_trim_cpl()`, `spdk-26.09/lib/blob/blobstore.c:5815-5838`).

In both cases the blobstore stays registered with its metadata channel, and its `bs_dev` keeps
the base bdev's descriptor open. The lvol bdev module has already answered the create with the
error and kept no handle (`_vbdev_lvs_create_cb()`,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:171-210`; on error it does not destroy the `bs_dev`,
which belongs to the blobstore). A later hot-remove of the base reaches
`vbdev_lvs_hotremove_cb()`, which finds no store for the bdev and does nothing (`:143-154`), so
the base's unregister never completes.

The order of step 1 and 2 also means the caller is told "failed" while the store's blobstore is
still being torn down (or not torn down at all), so a retry of the create on the same bdev can
meet the old descriptor.

### How to reproduce

By reading; not run. In `test/unit/lib/lvol/lvol.c/lvol_ut.c` the blobstore is a stub whose
`spdk_bs_destroy()` always succeeds and frees
(`spdk-26.09/test/unit/lib/lvol/lvol.c/lvol_ut.c:376-382`) and whose `spdk_bs_set_super()` always
succeeds (`:159-165`), so a unit test needs those two stubs to behave as the real functions can:

1. a `spdk_bs_set_super()` stub that fails on request, and a `spdk_bs_destroy()` stub that, as
   the real one, returns -EBUSY while a blob is open (a stub blob counts its opens in `ref`,
   `spdk-26.09/test/unit/lib/lvol/lvol.c/lvol_ut.c:45-58`);
2. `spdk_lvs_init()` with the failure set: the callback gets the error, and the blobstore is
   neither destroyed nor unloaded (the test device's blobstore is still allocated, the super blob
   still open).

With rpc.py, a base that starts failing writes after `spdk_bs_init()` and before the create
answers (an error bdev over the base, `bdev_error_inject_error <EE_bdev> write failure -n 1000`
sent while `bdev_lvol_create_lvstore --clear-method none` is in progress) reaches the second
case; `bdev_error_delete` (or the deletion of the base) then does not complete. The timing makes
this a race, not a reliable reproducer.

### Impact

A failed lvol store creation can leave the base bdev open for good: the base cannot be deleted
or hot-removed to completion, and the orphaned blobstore and its channel leak. The likeliest
trigger is a base that fails IO during the create (for example a lost NVMe-oF path under
`bdev_lvol_create_lvstore`).

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/lvol/lvol.c`,
`lib/blob/blobstore.c`, `module/bdev/lvol/vbdev_lvol.c` and
`test/unit/lib/lvol/lvol.c/lvol_ut.c` are byte-identical to v26.09 (`exit_error_lvs_req()` at
`lib/lvol/lvol.c:493-500`). **Still present.**

---

## Notes (not for posting)

- Found by a review of the fork's load and create tracking (fork changes 26 to 30) and checked by
  reading. A fix, not built: close the super blob first, call back only after the destroy
  completes, and abandon and unload the blobstore if the destroy fails. The fork keeps the stock
  code (decision row 18 of [docs/DECISIONS.md](../DECISIONS.md); a known limit:
  [open_questions.md](../../open_questions.md) B2), and the defect is reported as this draft
  (decision rows 78 and 116).
- What is shown and what is read: nothing was run. The lvol_ut steps and the rpc.py race were not
  written or run.
- dnv's flows: the agent creates stores with auto examine off; a create on a base that fails IO
  ends here, and the fork leaves it as stock.
