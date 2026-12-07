# Snapshot family: the :6848 use-after-free and the :8293 delete-snapshot fixes

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

2026-12-05/06. Tree `spdk-dnv-rv`, branch `dnv/p4fix`, debug + ASAN + UBSAN build, unit tests on the desktop only.
Background: `../20261205-p4-second-review.md` (the issues on `bs_snapshot_newblob_sync_cpl` and
`delete_snapshot_sync_snapshot_cpl`), `results/20261205-2327-p4-rework-fix2/scratch/scr_newblob_md_full.c` (local only, not in the repo).

## Result

| new | was | commit | change in this round |
|---|---|---|---|
| `b7bebc796` | `9f5c814de` | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails | :6848 fix, :8293 fix, 2 tests, message (fix items 5 and 6; :6848 and :8293 removed from "Not fixed") |
| `88c63d1ed` | `859b06366` | lib/blob: report metadata persist errors to every waiter | test `blob_snapshot_newblob_md_exhausted`; the message's :6848 and :8293 bullets now say "fixed in the previous commit". No lib change |
| `cdeec49a4` | `9831c2171` | lib/lvol: put the old name back when a rename fails | none (its diff is byte-identical) |

- Done with two `amend!` commits on the old HEAD, then `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash 87b21f300`. The rebase had no conflicts.
- The final tree is identical to the pre-rebase HEAD plus the two amend commits (`0afe3bc6f`).
- Backup branch `dnv/p4fix-pre-uaf` points at the old head `9831c2171`. Old and new messages are in `msgs/` (local only, not in the repo).
- `dnv/p4fix` is checked out at `cdeec49a4`, built, and clean.

## The fixes

### :6848 (`bs_snapshot_newblob_sync_cpl` and the branches after `bs_snapshot_freeze_cpl()` shares the device)

- New `bs_snapshot_newblob_failed()`. It handles the new snapshot's failed sync, the failed BLOB_SNAPSHOT set on origblob and a NULL from `bs_create_blob_bs_dev()`. It:
  - swaps the cluster maps back;
  - sets the new snapshot thin;
  - asserts that origblob and the new snapshot share `back_bs_dev`, then sets `newblob->back_bs_dev = NULL`;
  - calls `bs_clone_snapshot_newblob_cleanup()`.
- `bs_create_blob_bs_dev() == NULL` (read in the code; it does what the task described):
  - origblob gets its `back_bs_dev` back from newblob (it had been overwritten with NULL);
  - origblob's `BLOB_SNAPSHOT` is removed;
  - if origblob has a parent snapshot, the new snapshot's `BLOB_SNAPSHOT` (value: origblob's parent, set in freeze_cpl) moves back to origblob with `blob_xattr_internal_detach/attach`, and `newblob->parent_id` is set to INVALID. Nothing allocates. Plain removal would have been wrong for a clone: the set had overwritten its parent id, not added a new xattr.
- The two xattr error branches in `bs_snapshot_freeze_cpl()` (esnap xattr copy, BLOB_SNAPSHOT set) set `newblob->back_bs_dev = NULL` before the cleanup. The maps are not swapped yet there, and newblob is not dirty.
- Not changed: the branch for a failed removal of origblob's esnap xattr. It is unreachable: `blob_remove_xattr()` fails there only with -ENOENT, which is asserted, or with -EPERM for an md_ro origblob, which the snapshot refuses at open. Its bug would be a different one (origblob already holds the new snapshot's bs_dev). The commit message says so.

### :8293 (`delete_snapshot_sync_snapshot_cpl`): the delete goes on. Please confirm this choice

The second review offered two options:
- (a) switch the lists as the success path does, and still fail;
- (b) complete the delete.

I implemented (b). On an error the callback logs it and continues on the success path:
- the clone lists are switched;
- md_ro is restored and the clone unfrozen;
- `bs_delete_blob_finish()` deletes the snapshot and its result is returned.

That is 12 lines, mostly comment. Why not (a):
- **The step is redundant for crash safety.** At this point the clone is on disk with its new parent, and the snapshot's SNAPSHOT_PENDING_REMOVAL is on disk. A load deletes the snapshot with its map cleared (`bs_examine_clone()` -> `bs_delete_corrupted_blob()`), whether or not the failed sync landed.
- **(a) needs extra list handling.** The snapshot has to stay in its parent's clone list, because it still has that parent on disk. The review's "drop the snapshot's entry" would make a later delete of the snapshot assert in `bs_blob_list_remove()`.
- **(a) opens a double use of clusters.** It leaves the snapshot reachable, and when it is opened again from disk its map can still name the clusters the clone now maps:
  - on `b7bebc796`, before patch 4, this happens after a single failure: the failed write leaves the blob CLEAN, so the cleanup close does not rewrite it;
  - after patch 4 it takes a second failure, at the cleanup close.

  With the lists switched, a retried delete of the snapshot then goes the no-clone path and frees those clusters. Stock was accidentally safe there, because the stale list sent the retry through the update-clone path. (a) would have needed a further guard in the regular delete path.
- **(b) adds no new state.** If the snapshot's delete persist fails too, the delete returns the error, and the snapshot is gone from memory with its id released, as after any failed delete; the next dirty load removes it. Test case 2 covers this.

If you want (a) instead, the guard above has to come with it.

## Tests (committed)

- `blob_snapshot_newblob_sync_fails`
  - In `suite_esnap_bs` (5 configs) and in `b7bebc796`.
  - Two cases: a thin clone of a snapshot, and an esnap clone.
  - The new snapshot's root page is written twice (create, then sync); the second write is held and failed.
  - Checks, before and after a reload:
    - origblob keeps its parent, xattr and thin flag;
    - its cluster map and the free count are unchanged;
    - it reads its own data and data through its back_bs_dev, and copy-on-write writes to a new cluster;
    - its close returns 0;
    - the unfinished snapshot is gone after the reload (ENOENT), and the md page count is back to the value before the snapshot.
- `blob_delete_snapshot_last_sync_fails`
  - In `suite_bs` and in `b7bebc796`.
  - Three cases: no parent snapshot; with a parent snapshot; with a parent and the snapshot's delete also failing (`write_zero_threshold = 1`, then a dirty load).
  - The snapshot's root page is written twice (PENDING_REMOVAL, then the last sync); the second write is failed.
  - Checks:
    - the delete returns 0 (-EIO in case 2) and the snapshot is ENOENT;
    - the clone has the snapshot's parent and clusters, and the lists agree: `spdk_blob_get_clones(parent) == {clone}`, the snapshot has no clones;
    - a snapshot of the clone works (a list operation);
    - after the reload (a dirty load in case 2): parents, data and md page counts are right, and the deleted snapshot is gone.
  - After a dirty load the free count is not checked: the known dirty-load miscount, "Not fixed" item 7.
- `blob_snapshot_newblob_md_exhausted`
  - In `suite_bs` and in `88c63d1ed` (patch 4). This deviates from the task text, which put it in the snapshot-family commit. It needs patch 4: on `b7bebc796` alone it fails with 13 asserts in all 5 configs (the snapshot returns 0, and the clone's data is lost after the reload: stock D4). Evidence in `red/md-test-on-b7bebc796/` (local only, not in the repo).
  - Based on `scr_newblob_md_full.c`, with asserts added: the snapshot returns -ENOSPC, and the clone keeps its parent, clusters and data, also after a reload; md pages and the free count are as before.
  - The filler blobs are deleted before the reload. Otherwise the load's recovery close of the leftover snapshot also needs a fresh md page, and hits the known "Not fixed" `bs_delete_corrupted_close_cb()` use-after-free.

## Red evidence (each test fails before the fix)

`run_cases.sh` runs each case on its own: the scratch variant `variant.py per_case` selects the case with `UT_CASE`. Logs and a `summary.txt` are in each directory.

| lib code | newblob_sync_fails (thin / esnap) | delete_last_sync_fails case 0 / 1 / 2 | md_exhausted |
|---|---|---|---|
| old HEAD `9831c2171` (`red/head-9831c2171-cases/` (local only, not in the repo)) | ASAN heap-use-after-free / ASAN heap-use-after-free (esnap device freed by `ut_esnap_dev_free`) | 5 failed asserts / assert `*clone_entry != NULL` / same assert | ASAN heap-use-after-free |
| `87b21f300`, with the `9f5c814de` test file (`red/lib-87b21f300/` (local only, not in the repo)) | UAF / UAF | hangs, killed by `timeout 120`: the clone stays frozen, a bug that `9f5c814de` already fixes / assert / assert | 13 failed asserts (rc 0, data lost after reload) |
| `9f5c814de` lib, before this fix (`red/lib-9f5c814de/` (local only, not in the repo)) | UAF / UAF | 6 failed asserts / assert / assert | 13 failed asserts |

- Every row holds in all 5 configs.
- `red/head-9831c2171/` (local only, not in the repo) is the plain run on the old HEAD, all cases in one process.
- The ASAN stack for the thin clone, on old HEAD:
  - read in `bs_io_unit_to_back_dev_lba` <- `spdk_blob_io_read`;
  - freed in `blob_bs_dev_destroy_cpl` <- `blob_close_cpl` (the snapshot's cleanup close);
  - allocated in `bs_create_blob_bs_dev` <- `bs_snapshot_newblob_sync_cpl` (the clone's earlier snapshot).

## Allocation-failure branches (scratch only, not committed)

The calloc mock cannot fail just one allocation in the middle of the snapshot: the cleanup's own callocs would fail too. So the committed tests have no case for these branches.

To check them, I made a scratch build with hooks: `scratch/scr_hooks.py` (local only, not in the repo) makes `bs_create_blob_bs_dev()` return NULL and `blob_set_xattr()` return -ENOMEM on the Nth call. The scratch test is `scratch/scr_alloc_test.c` (local only, not in the repo). It covers, for a thin clone, an esnap clone and a thick blob:
- `bs_create_blob_bs_dev()` returning NULL;
- the failed BLOB_SNAPSHOT set on origblob;
- the freeze_cpl xattr failure (clones only).

The log line "SCR failing ..." shows which call failed.

| code | result |
|---|---|
| fixed code (`scratch/alloc-fail-fixed/` (local only, not in the repo)) | passes in all 5 configs, no ASAN; origblob is intact before and after a reload, the snapshot is gone, md pages are as before |
| old HEAD (`scratch/alloc-fail-9831c2171/` (local only, not in the repo)) | clones: assert `blob->back_bs_dev != NULL` (NULL branch) or ASAN UAF (both xattr branches); thick blob, NULL branch: 2 failed asserts (BLOB_SNAPSHOT left at the new id); thick blob, xattr branch: passed |

The hooks were removed afterwards, and the tree is clean.

## Green evidence

`unit4.sh` at each commit (`green/<sha>/summary.txt` (local only, not in the repo), build logs `green/make-<sha>.log` (local only, not in the repo)):

| commit | blob_ut | lvol_ut | vbdev_lvol_ut | blob_bdev_ut |
|---|---|---|---|---|
| `b7bebc796` | 600/600 (was 590) | 37/37 | 23/23 | 8/8 |
| `88c63d1ed` | 655/655 (was 640) | 37/37 | 23/23 | 8/8 |
| `cdeec49a4` | 655/655 | 37/37 | 23/23 | 8/8 |

- The new tests pass in all 5 configs at each commit where they exist.
- After the scratch runs I rebuilt HEAD and ran `unit4.sh` again: same result.

## Files

- `patches/` (local only, not in the repo): `git format-patch 87b21f300..HEAD`.
- `diff-9831c2171-to-cdeec49a4.diff` (local only, not in the repo): the whole change.
- `diff-9f5c814de-to-b7bebc796.diff` (local only, not in the repo) and `diff-859b06366-to-88c63d1ed.diff` (local only, not in the repo): the change per commit.
- `msgs/` (local only, not in the repo): the commit messages before (`*.orig`) and after (`*.new`).
- `scratch/` (local only, not in the repo):
  - `run_cases.sh`, `variant.py`, `summarize.sh`: per-case runs and summaries;
  - `mk_old_test.py`: inserts the new tests into an older `blob_ut.c`;
  - `md_test.c` and `md_test_insert.py`: the md test source and how it was split out;
  - the allocation-failure scratch sources and logs.

## Still not fixed (unchanged "Not fixed" list in `b7bebc796`)

- leftover IN_PROGRESS snapshot naming origblob's extent pages;
- in-place extent page rewrite not undone;
- ignored in-place extent page write error;
- clone create ignoring bserrno;
- dirty-load free-count error;
- `bs_delete_corrupted_close_cb()` use-after-free.

## Update (2026-12-06): review fixes

After the review in `results/20261206-0035-p4-uaf-fix-review/` (local only, not in the repo), the commits are now `750ae8e42` (was `b7bebc796`), `bcad4b429` (was `88c63d1ed`) and `65c71f28f` (was `cdeec49a4`). Only `750ae8e42` changed: two comments and its message. The changes: the double-failure claim of fix 6 is corrected, two "Not fixed" items are added, and so is the sentence on which tests guard fix 4. There is no code change. Details in `../20261206-0040-p4-uaf-fix-review-fix/notes.md`.
