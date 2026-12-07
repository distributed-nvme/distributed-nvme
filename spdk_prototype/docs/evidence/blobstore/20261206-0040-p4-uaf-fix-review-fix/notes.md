# Review fixes for the :6848/:8293 round (comments and commit message only)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

2026-12-06. Tree `spdk-dnv-rv`, branch `dnv/p4fix`, debug + ASAN + UBSAN build, unit tests on the desktop only.
Input: the review in `results/20261206-0035-p4-uaf-fix-review/` (local only, not in the repo) of the round in `../20261205-2348-p4-uaf-fix/`.

## Result

| new | was | commit | change in this round |
|---|---|---|---|
| `750ae8e42` | `b7bebc796` | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails | comment in `delete_snapshot_sync_snapshot_cpl()`, comment of `blob_delete_snapshot_last_sync_fails`, commit message (fix item 6, two new "Not fixed" items, the fix-4 test sentence). No code change |
| `bcad4b429` | `88c63d1ed` | lib/blob: report metadata persist errors to every waiter | none (diff identical apart from line offsets; message byte-identical) |
| `65c71f28f` | `cdeec49a4` | lib/lvol: put the old name back when a rename fails | none (diff and message byte-identical) |

- Done with an `amend!` commit, then `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash 87b21f300`. No conflicts.
- The first amend left one extra trailing newline in the message (`--cleanup=verbatim`), so I squashed in a second, empty `amend!` with the same text and `--cleanup=whitespace`. All three commit objects now end in a single `\n`, like the others.
- The final tree is identical to the tree of `cdeec49a4` plus the comment changes (`58fbb4386`). It was the same after both rebases.
- Backup branch `dnv/p4fix-pre-review-fix` points at `cdeec49a4`. The older backup `dnv/p4fix-pre-uaf` (at `9831c2171`) is still there.
- `dnv/p4fix` is checked out at `65c71f28f`, built with `make -j16`, `unit4.sh` passes, and `git status` is empty.

## Review issues

### 1 (minor): "the next dirty load removes it" is wrong when the clone is deleted first. Verified, wording fixed

The review's scratch test `rv_delete_snapshot_double_failure_then_clone_deleted` (from `rv-scratch.diff`, applied to `cdeec49a4`; copy in `verify/double-failure/rv-scratch.diff.used` (local only, not in the repo)). I ran it in **all 5 configs** (the review ran 3) and 3 variants (`verify/double-failure/` (local only, not in the repo)):

| config | X reuses the clone's id | clone id stays free | clean reload first |
|---|---|---|---|
| nocopy_noextent, copy_noextent | snapshot removed | snapshot kept: 1 cluster shared with X, SNAPSHOT_PENDING_REMOVAL still set | same as "stays free"; the clean load does not see the snapshot (-ENOENT) |
| nocopy_extent, nocopy_extent_16k_phys, copy_extent | dirty load -84 (EILSEQ) | dirty load -84 | dirty load -84 |

The claim of the "before this commit one was enough" text was also checked with my own scratch test `verify/single-failure/rvf_test.c` (local only, not in the repo), inserted with `rvf_apply.py`. It runs the same sequence with env-var variants: `RVF_DOUBLE` (also fail the delete's zeroing), `RVF_PARENT`, `RVF_KEEP_ID_FREE`, `RVF_CLEAN_FIRST`. It does not compare when X takes the snapshot's own id (then nothing is left).
- On `87b21f300`'s lib and test file (`verify/single-failure/lib-87b21f300/` (local only, not in the repo)), with **one** failure (only the last sync): the delete returns -EIO. Then in the extent configs the dirty load gives -84 in every variant. In the no-extent configs the snapshot is kept, sharing 1 cluster with X, and a clean load sees it too. With a parent snapshot, deleting the clone aborts with `*clone_entry != NULL`.
- On `65c71f28f` (`verify/single-failure/head-65c71f28f/` (local only, not in the repo)): one failure leaves nothing behind in any variant (the delete returns 0). Two failures give the review's results: -84 in the extent configs, and a kept snapshot in the no-extent configs unless X reuses the clone's id.

Text changes (all in `750ae8e42`):
- Fix item 6 now says that the snapshot's root page may stay on disk with its old map, which names clusters and extent pages the clone now owns, and that the next dirty load removes it only while the clone still exists (see "Not fixed").
- New "Not fixed" item, placed after the leftover-snapshot -EILSEQ item. It covers: the clean load does not see the page; the dirty load removes it only while the clone exists; if the clone is deleted first, -EILSEQ with an extent table, otherwise the snapshot is kept unless a new blob took the clone's id; it takes two failures in a row, and before this commit one was enough.
- The code comment in `delete_snapshot_sync_snapshot_cpl()` and the test comment say the same, in short.
- The patch-4 message's :8293 bullet makes no such claim and is unchanged, as the review said.

### 2 (nit): fix 4 is not guarded by the last case of `blob_delete_snapshot_last_sync_fails`. Verified, wording fixed

- Scratch: I removed the 5 detach lines from `bs_delete_corrupted_blob()` and ran the three tests in all 5 configs (`verify/nofix4/` (local only, not in the repo), script `remove_fix4.py`).
- `blob_delete_snapshot_last_sync_fails` passes (491 or 553 asserts). `blob_snapshot_origblob_sync_fails` and `blob_snapshot_newblob_sync_fails` abort with `*clone_entry != NULL`.
- Why: when the parent has no snapshot entry yet, `blob_get_snapshot_and_clone_entries()` returns before the assert and `bs_blob_list_remove()` returns early. In that case the load recovers the snapshot before it lists any clone of the snapshot's parent.
- The message now says that fix 4 is guarded by the with-parent case of `blob_snapshot_origblob_sync_fails` and the thin clone case of `blob_snapshot_newblob_sync_fails`, and that the last case of `blob_delete_snapshot_last_sync_fails` runs it without depending on it.

### 3 (nit): stale BLOB_SNAPSHOT on the clone after deleting a snapshot whose parent is an esnap. Verified, recorded

- In the code: the esnap branch of `delete_snapshot_update_extent_pages_cpl()` neither removes nor detaches the clone's BLOB_SNAPSHOT. The same branch in `spdk-26.09/lib/blob/blobstore.c` has no `blob_remove_xattr(clone, BLOB_SNAPSHOT)` either. Fix 6 continues as the success path, so it leaves the same.
- Harmless as far as I found. `blob_load_cpl()` handles an esnap clone before it looks at BLOB_SNAPSHOT, and BLOB_SNAPSHOT is read only for thin, non-esnap blobs (the only reader in blobstore.c, line ~1674). Inflate/decouple of an esnap clone always allocates all clusters and makes it thick, and `bs_set_parent_refs()` and a snapshot of it (`bs_snapshot_newblob_sync_cpl()`) overwrite the xattr.
- Not fixed, as the review suggested. It is a new "Not fixed" item in `750ae8e42`'s message. A later fix would detach BLOB_SNAPSHOT into `ctx->clone_snapshot_xattr` in the esnap branch too, so that `delete_snapshot_revert_clone()` puts it back.

### 4: the review's record of what it checked. No action

## Green evidence

`green/run_green.sh` (local only, not in the repo) checks out each commit, runs `make -j16`, then `unit4.sh`. Logs are in `green/<sha>/` (local only, not in the repo), build logs in `green/make-<sha>.log` (local only, not in the repo), and the summary in `green/summary.txt` (local only, not in the repo).

| commit | blob_ut | lvol_ut | vbdev_lvol_ut | blob_bdev_ut | sanitizer reports |
|---|---|---|---|---|---|
| `750ae8e42` | 600/600 | 37/37 | 23/23 | 8/8 | 0 |
| `bcad4b429` | 655/655 | 37/37 | 23/23 | 8/8 | 0 |
| `65c71f28f` | 655/655 | 37/37 | 23/23 | 8/8 | 0 |

After the scratch runs I rebuilt `65c71f28f` and ran `unit4.sh` again (`green/final-65c71f28f/` (local only, not in the repo), `green/make-final.log` (local only, not in the repo)): same result.

## Files

- `patches/` (local only, not in the repo): `git format-patch 87b21f300..HEAD`.
- `diff-b7bebc796-to-750ae8e42.diff` (local only, not in the repo): the code change of this round (comments only).
- `diff-cdeec49a4-to-65c71f28f.diff` (local only, not in the repo): the whole tree change (the same).
- `msgs/` (local only, not in the repo):
  - `msg_b7b.orig`, `msg_750.actual`, `msg_b7b.diff`: the message before, after, and the diff;
  - `amend_b7b.txt`: the final amend commit's message.
- `verify/` (local only, not in the repo): the scratch runs above, each with logs and a `summary.txt`. Scratch code was reverted after each run.

No SPDK application was run. `spdk-dnv`, `spdk-dnv-wt`, PROGRESS.md and STATUS.md were not touched.
