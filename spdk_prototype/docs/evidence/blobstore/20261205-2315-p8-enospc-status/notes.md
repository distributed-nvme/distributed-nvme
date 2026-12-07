# Patch 8: a full store answers NVMe Capacity Exceeded (plan 6.9)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`. Commit `4397df469 bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded`
(amended after review from `dc187dbdc`, see "Review fixes" at the end)
(on top of P7 `ae2c60cbf`). Desktop only, debug+ASAN+UBSAN build.

## Change

- `module/bdev/lvol/vbdev_lvol.c` `lvol_op_comp()`: `-ENOSPC` ->
  `spdk_bdev_io_complete_nvme_status(bdev_io, 0, SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED)`.
  Applies to every IO type, as the plan wrote it (no type check); -ENOMEM stays NOMEM and other errors stay FAILED.
- `doc/lvol.md`: new section "A full lvolstore {#lvol_full}" (status, Linux retries, SCSI side effect
  MEDIUM ERROR instead of ABORTED COMMAND, the grow caveat, Write Zeroes with zero on allocate).
- `changelog.d/lvol/enospc_capacity_exceeded.md` (needs `git add -f`: `.gitignore` has `*.d`).

## Audit: does every -ENOSPC source reach lvol_op_comp as -ENOSPC?

| Source | Path to the user callback | Result |
|---|---|---|
| no free cluster (`bs_allocate_cluster`) | `bs_allocate_and_copy_cluster` -> `bs_user_op_abort(op, rc)` (sync, triggering op only) | -ENOSPC; covered by new blob_ut `blob_thin_write_enospc` |
| no md page for a new extent page (`bs_allocate_cluster`) | same | -ENOSPC; covered (extent configs) |
| no md page for md chain growth (patch 4, `blob_persist_generate_new_md`) | `blob_persist_complete` gives every waiter `ctx->bserrno` -> `blob_sync_md_cpl` -> `bs_sequence_finish(seq, -ENOSPC)` -> `blob_insert_cluster_persisted` (undo) -> `blob_op_cluster_msg_cb` -> IO thread `blob_insert_cluster_cpl` (revert) -> `bs_sequence_finish(seq, -ENOSPC)` (non-zero stored in seq->bserrno) -> `blob_allocate_and_copy_cluster_cpl` -> `bs_user_op_abort(op, -ENOSPC)` for every queued op | -ENOSPC; covered by `blob_persist_md_exhausted_fails_write` (patch 4) |
| no md page for an extent page claimed on the md thread (29555, `blob_insert_cluster_msg`) | `blob_op_cluster_msg_cb(ctx, -ENOSPC)` -> same IO-thread path | -ENOSPC; insert level covered by `blob_insert_cluster_after_snapshot_enospc` |
| blobstore split (Write Zeroes across a cluster; writev) | `blob_request_submit_op_split_next` -> `bs_sequence_finish(seq, err)`; `rw_iov_split_next` -> `cb_fn(err)` | unchanged errno; split Write Zeroes covered |
| base device | `blob_bdev` maps failed IO to -EIO; no synchronous bdev submit error is -ENOSPC (grep of lib/bdev, blob_bdev) | never -ENOSPC |

Reads: never allocate; errors -EIO/-ENOMEM/-EINVAL. Unmaps: with an extent table (every blob lib/lvol
creates; snapshots/clones inherit it) the free rewrites an existing extent page, no new md page. Only a
blob WITHOUT an extent table (legacy) can fail an unmap with -ENOSPC (RLE list grows on the md sync, since
patch 4); it then also answers Capacity Exceeded. Not restricted by IO type (see concerns).

Above the bdev: `bdev_io_split_done` copies status + error union (bdev.c:3615-3617); NVMe-oF
`nvmf_bdev_ctrlr_complete_cmd` returns stored sct/sc (ctrlr_bdev.c:95-100); raw SPDK NVMe driver no-retry
list includes CAPACITY_EXCEEDED (nvme_qpair.c), but bdev_nvme retries it 3 times (review fix 1); SCSI: NVME_ERROR -> `spdk_scsi_nvme_translate` ->
MEDIUM ERROR, FAILED -> default ABORTED COMMAND (bdev.c:8227-8255).

## Red

`red-vbdev_lvol_ut.log` (local only, not in the repo): new `ut_lvol_io_enospc` against the unfixed `lvol_op_comp` (mock and knob in
place): 8 failed asserts, all the -ENOSPC write / Write Zeroes ones (status FAILED instead of NVME_ERROR,
sct/sc/cdw0 not set). The -EIO/-EINVAL/-ENOMEM/0 and read/unmap asserts passed (unchanged behaviour).

`blob_thin_write_enospc` is a guard of the existing blobstore propagation and passes before the fix;
`mutation-blob_thin_write_enospc.log` (local only, not in the repo) shows it fails (3 asserts nocopy_noextent, 5 nocopy_extent) when the
synchronous `bs_user_op_abort(op, rc)` is mutated to give -EIO for -ENOSPC (mutation reverted; the
committed blobstore.c is unchanged).

## Green

`make -j28` OK. `green-final/summary.txt` (local only, not in the repo) (after the final build, committed tree):
blob_ut 690/690 (685 + 5: new test x 5 configs), lvol_ut 40/40, vbdev_lvol_ut 25/25 (24 + 1),
blob_bdev_ut 8/8; no ASAN/UBSAN reports.

## VM (orchestrator)

F6 `no_space_status.sh` should turn green (dd "No space left on device", nvme-cli Capacity Exceeded).
F7 `md_exhaustion.sh` trigger dd should now fail with ENOSPC (verdict accepts any failure). No script changes.

## Review fixes (amended commit `4397df469`, was `dc187dbdc`)

Three reviews (correctness, tests, plan compliance) approved; each finding was checked against the code:

1. **minor, real** (correctness): doc and commit message said the SPDK NVMe initiator does not retry
   Capacity Exceeded. `module/bdev/nvme/bdev_nvme.c` `bdev_nvme_io_complete_nvme_status()` stops only on
   DNR, aborted-by-request, an accel sequence, or `retry_count >= bdev_retry_count` (default 3, line 285);
   otherwise `bdev_nvme_check_retry_io()` retries (delay 0 when CRD is 0). Only the raw lib/nvme driver
   (`nvme_completion_is_retry()` lists CAPACITY_EXCEEDED as no-retry) does not retry. Unchanged by the
   patch (Internal Device Error was retried the same way). Fixed in doc/lvol.md and the commit message.
   For dnv layout B, a CN mirror reading DN exports through bdev_nvme sees Capacity Exceeded after 3
   retries. **The plan's 6.9 claim ("SPDK's own NVMe initiator does not retry it") is wrong for
   bdev_nvme: to record in `$INV/CORRECTIONS.md`** (left to the orchestrator, like the p3a note in
   PROGRESS.md).
2. **nit, real** (correctness): the zero-on-allocate bullet overstated the Write Zeroes shortcut.
   `blob_write_zeroes_unallocated_is_noop()` needs the back device to read zeros for the cluster and an
   empty `need_cluster_alloc`; queued behind an allocation that fails, the Write Zeroes is aborted with its
   error in `blob_allocate_and_copy_cluster_cpl()`. Bullet narrowed.
3. **nit, real** (plan compliance): doc said unmaps are never affected. A thin blob without an extent
   table (SPDK < v20.01) syncs its RLE md in `blob_free_cluster_msg()`, which can need a new md page and
   fail with -ENOSPC (patch 4); the mapping has no IO type check, so the unmap answers Capacity Exceeded.
   Doc paragraph and the `lvol_op_comp()` comment now say so. Mapping kept unconditional, as the plan has it.
4. **nit, real** (tests): `ut_lvol_io_enospc` now pins that unconditional mapping: an UNMAP with -ENOSPC
   gives NVME_ERROR, cdw0 0, sct 0, sc 0x81. Test comment reworded to match.

Red re-check of the updated test (mapping disabled by `if (0 && ...)` in the working tree, then restored):
`review-fix/red-vbdev_lvol_ut-unmap.log` (local only, not in the repo): 12 failed asserts (the 8 write/Write Zeroes ones plus the 4 new
unmap ones), 973/985 passed.

Green after the amend: `make -j28` OK; `review-fix/green/summary.txt` (local only, not in the repo) on the committed tree: blob_ut
690/690, lvol_ut 40/40, vbdev_lvol_ut 25/25 (985 asserts), blob_bdev_ut 8/8; no ASAN/UBSAN/LSAN reports.
Patch 8 is one commit at HEAD, so the tested tree is that commit.

Pre-existing, not changed by patch 8 (seen while checking finding 3): for a thin blob WITHOUT an extent
table, `blob_free_cluster_msg()` releases the cluster in memory and clears the mapping before
`blob_sync_md()`; if that sync fails (-ENOSPC since patch 4, -ENOMEM in stock), nothing restores the
mapping or re-claims the cluster, while the md on disk still maps it. Another blob can then get the
cluster; a crash before a later successful sync of the legacy blob leaves both mapping it. The extent
table path (`blob_free_cluster_msg_cb()`) does restore. Legacy blobs only (lib/lvol never creates them).
