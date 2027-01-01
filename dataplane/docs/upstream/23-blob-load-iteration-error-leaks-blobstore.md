<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a load whose blob iteration fails leaks the blobstore, its open blobs and its device

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `bs_load_iter()` ends a failed load without freeing the blobstore; the caller
gets no handle, so the blobstore and its open descriptor on the device stay for the life of the
process

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol and the lvol bdev module's examine)

### What happens

A load ends by iterating the blobs (`bs_load_complete()`, `spdk-26.09/lib/blob/blobstore.c:4391-4399`).
When the iteration fails with anything but -ENOENT, `bs_load_iter()` logs "Error in iterating
blobs", finishes the load's sequence with the error and frees its own context, not the blobstore
(`spdk-26.09/lib/blob/blobstore.c:4369-4386`). Every other failure of a load goes through
`bs_load_ctx_fail()`, which frees the blobstore after the callback (`:4402-4412`).

A load's callback gets no handle when the status is not 0 (`bs_call_cpl()`,
`spdk-26.09/lib/blob/request.c:27-30`), and lib/lvol's `lvs_load_cb()` frees only its own
structure on an error (`spdk-26.09/lib/lvol/lvol.c:395-405`). Nothing can free the blobstore
then: its I/O device stays registered, the blobs the iteration held open stay allocated, and its
`bs_dev` is never destroyed, so the base bdev's write descriptor stays open (the examine opens it,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1743`, and claims the bdev only after a load succeeds,
`:1686`). A later load of the same bdev succeeds, then cannot take its read-write-once claim
(`claim_verify_rwo()` answers -EPERM while another descriptor is open for writing,
`spdk-26.09/lib/bdev/bdev.c:9672-9678`) and unloads the store again; a hot-remove of the base
finds no lvol store to unload, so the bdev's unregister never completes.

The iteration fails in two ways. `spdk_bs_iter_first()` or `spdk_bs_iter_next()` cannot allocate
its context (`spdk-26.09/lib/blob/blobstore.c:9434-9451`, `:9462-9482`): it answers -ENOMEM, and
`spdk_bs_iter_next()` leaves the blob it was given open; a blob that fails to open there is
skipped, not reported (`bs_iter_cpl()`, `:9408-9431`). Or the load has just deleted a snapshot
that an interrupted snapshot create or delete left: it then opens the next blob itself, with
`bs_load_iter()` as the open's callback (`bs_delete_corrupted_blob_cpl()`, `:4220-4239`, the open
at `:4238`), so an error of that open (-ENOMEM, a failed metadata read, a metadata page whose CRC
does not match, a snapshot of that blob that does not open) ends the load with that error; only
-ENOENT is taken for the end of the blobs (`:4369-4370`).

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c`, with the file's helpers: make a store
with two blobs and unload it; give the next load's device a `destroy` callback that counts, and
`opts.iter_cb_fn` a callback that does `MOCK_SET(calloc, NULL)` at the first blob; load, and clear
the mock in the load's completion. The load answers -ENOMEM, and after `poll_threads()` the
device's `destroy` was not called (expected: once, as for every other failed load).

### Impact

A leaked blobstore, with its open blobs and its write descriptor on the device, for the life of
the process, after a load whose blob iteration failed: for lack of memory, or because the blob
after a snapshot the load deleted did not open. The bdev cannot be loaded again, nor deleted to
completion. Low likelihood (an allocation failure during the load, or a blob that does not open
right after the load repaired an interrupted snapshot create or delete), but the leak is
permanent.

### Upstream master

`lib/blob/` and `lib/lvol/` of master at `b46ac3316ae3373bf557a20ff31be2b720a61998` (27.01-pre)
are byte-identical to v26.09, so the lines above are master's too. **Still present.**

---

## Notes (not for posting)

- Fixed in the fork by fork change 68, `lib/blob: free the blobstore when the blob iteration of a
  load fails` (`bs_load_iter()` in `blobstore/spdk/lib/blob/blobstore.c` calls `bs_free()` after
  the callback, the order of `bs_load_ctx_fail()`), with the unit test
  `bs_load_iter_error_frees_bs`.
- A `bs_free()` alone is not the fix. When the held blob is a thin clone, its snapshot is open
  too, through the clone's `blob_bs_dev`, and `bs_dev_destroy()` frees both with `blob_free()`.
  That device's `destroy` closes the snapshot (`spdk-26.09/lib/blob/blob_bs_dev.c:165-170`): the
  close starts a sequence on `bs->md_channel`, which `bs_free()` has released by then, or reads
  the snapshot that the loop freed first. The fork's `bs_dev_destroy()` frees a `blob_bs_dev`
  without the close (`blob_bs_dev_free_unclosed()` in `blob_bs_dev.c`) before it frees the blob;
  the snapshot is freed with the other open blobs. Stock reaches `bs_dev_destroy()` with no blob
  open, as an unload and a destroy refuse then (-EBUSY).
- What was shown: a build of `blob_ut` without the `bs_free()` ran `bs_load_iter_error_frees_bs`:
  the load answered -ENOMEM and the device's `destroy` was not called, and the program did not
  exit at its end (the leaked blobstore's I/O device). With the `bs_free()` but without the
  free of the `blob_bs_dev`, the same test failed under AddressSanitizer: a heap use after free in
  `bs_sequence_start()` (the released md channel) when the iteration fails at the thin clone, and
  in `blob_verify_md_op()` (the freed older snapshot) when it fails at a snapshot held for its
  repair that is itself a clone. The examine's path through lib/lvol and the bdev's descriptor
  and claim are from reading the code.
