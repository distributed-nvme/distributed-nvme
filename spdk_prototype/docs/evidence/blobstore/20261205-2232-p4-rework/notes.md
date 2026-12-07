# Patch 4 rework: split 1eef2e2df, fix the two core-persist findings, correct the caller audit

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-rv`, branch `dnv/p4fix`. Input: the second review
(`../20261205-p4-second-review.md`) and the orchestrator's decisions.

## Result

| old | new | subject |
|---|---|---|
| 87b21f300 | 87b21f300 (unchanged) | lib/blob: freeze also waits for cluster frees in flight (patch 3a) |
| (part of 1eef2e2df) | **3dc6599f2** | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails |
| 1eef2e2df | **0d4e98f67** | lib/blob: report metadata persist errors to every waiter |
| f0fa99b57 | **88b854bda** | lib/lvol: put the old name back when a rename fails (cherry-pick, same patch) |

`dnv/p4fix` now points at 88b854bda, is checked out and built, and the tree is clean. The old
commits (1eef2e2df, f0fa99b57) are reachable only through the reflog. Patch files: `patches/` (local only, not in the repo).
`git diff f0fa99b57 88b854bda` (in `diff-old-head-f0fa99b57-to-new-head.diff` (local only, not in the repo)) holds only the two
fixes: lib/blob/blobstore.c +26/-20, blob_ut.c +195/-78.

## 1. The split (what moved where)

Done on a temporary branch from 87b21f300 (since deleted):

- **3dc6599f2 (a), lib:** the hunks of 1eef2e2df's blobstore.c diff numbered 1, 11 and 15-23
  (`filterdiff --hunks=1,11,15-23`, then `git apply --index`):
  - xattr_free, blob_xattr_internal_detach/attach;
  - bs_delete_corrupted_blob's detach from the parent;
  - bs_snapshot_origblob_revert and its call in bs_snapshot_origblob_sync_cpl;
  - delete_snapshot_ctx clone_frozen / clone_back_bs_dev / clone_snapshot_xattr;
  - delete_blob_cleanup_finish, delete_snapshot_cleanup_clone(_unfrozen), the clone_frozen
    clear in delete_snapshot_sync_snapshot_cpl;
  - delete_snapshot_revert_clone, delete_snapshot_clone_reverted, delete_snapshot_clone_failed;
  - delete_snapshot_sync_clone_cpl, delete_snapshot_update_extent_pages_cpl,
    delete_snapshot_freeze_io_cb (clone_frozen = true).
- **3dc6599f2 (a), tests:** ut_md_pages_used, ut_write_unit, ut_check_parent,
  ut_check_no_shared_clusters, blob_snapshot_origblob_sync_fails,
  blob_delete_snapshot_clone_sync_fails, g_landed_fail_cb_args / held_io_landed_fail_cb /
  ut_release_held_write_landed_fail, blob_delete_snapshot_clone_sync_landed_fails,
  ut_read_unit_is_esnap, blob_esnap_snapshot_sync_fails (the esnap delete test) and their
  CU_ADD_TEST lines. They are inserted at the same place as in 1eef2e2df, so that (b)'s insertion
  rebuilds 1eef2e2df's layout exactly.
- **(b), first as the exact remainder (d3370b1f3, temporary):** `git checkout 1eef2e2df --` the three
  files. Verified: tree of d3370b1f3 == tree of 1eef2e2df (empty `git diff`). So (a) + (b) is
  1eef2e2df; the split changes nothing in the final tree. That is: everything else of 1eef2e2df,
  i.e. plan 6.5 items 1-6, the create-failure releases, md_root_may_be_new, blob_persist_start_next,
  the unmap free path, -ENOSPC, the close rule, the esnap close mapping, blobstore.h, and their tests.
- The lvol commit was cherry-picked; its patch is byte-identical to f0fa99b57's (checked with diff).

**(a) stands alone:** no test needed a piece of the persist changes. Only `ut_md_pages_used` is
shared with (b)'s tests, and it moved into (a). At 3dc6599f2: blob_ut 590/590, i.e. 570 + 4 tests x 5
configs.

Red for (a)'s tests against stock code: 87b21f300's blobstore.c with (a)'s blob_ut.c. Logs are in
`red-a-tests-on-87b21f300/` (local only, not in the repo) (summary.txt):

- origblob_sync_fails: 13 failed asserts in the no-extent configs (parent, xattr, clone list, thin
  flag, snapshot kept after reload, clusters shared); in the extent configs the recovery assert
  `*clone_entry != NULL` during the reload;
- clone_sync_fails: ASAN heap-use-after-free (with-parent case: the shared back_bs_dev destroyed twice);
- landed_fails: the clone is never rewritten (fatal assert), then the binary hangs on the held I/O;
- esnap_snapshot_sync_fails: ASAN SEGV reading the esnap clone after the failed snapshot.

So these are pre-existing bugs on stock, not regressions of patch 4.

## 2. The two fixes in (b) (0d4e98f67)

1. **blob_free_cluster_msg_cb() error branch.** The cluster stays claimed (never released), and the
   slot stays unmapped: active.clusters[n] and num_allocated_clusters are no longer restored. The
   unmap still fails with the error, and blob_op_cluster_rm_and_trigger() still runs. A
   SPDK_NOTICELOG names the leaked cluster. The comment explains why: a failed write may have landed,
   and the next write allocates a new cluster whose insert rewrites the extent page from memory.
2. **blob_persist_generate_new_md().** It serializes into a local `num_pages`. active.num_pages is set
   only after blob_serialize() and the realloc of active.pages both succeed. A failed first allocation
   no longer leaves active.num_pages == 0, the "being deleted" signal.
   - Also: the blob_close_cpl() comment and commit item 4 no longer say "-ENOMEM means nothing was
     attempted" (the reviewer showed it is wrong). They now say that an allocation failed before the
     blob's md pages were written (the super block or extent pages may have been), and that the blob
     stays open and dirty and may be retried.
   - I checked every -ENOMEM in the persist path. All of them come before the chain and root writes;
     the reallocs in clear_extents/clear_clusters do not fail the persist.

Tests:

- **blob_unmap_free_fails_keeps_cluster** (rewritten; extent configs). Two cases: the failed extent
  page write does not reach the disk, or it does (ut_release_held_write_landed_fail). Asserts:
  - the unmap returns -EIO, the slot is 0, the old cluster is still allocated, the free count is
    unchanged, and the disk maps the old cluster exactly when the write did not land;
  - a write to the slot gets a new cluster, mapped on disk;
  - after a clean reload the blob maps the new cluster and reads the acknowledged 0xB2, with the old
    cluster still leaked;
  - after an md write and a dirty load, the old cluster is free again.

  The test moved to the end of the patch-4 test block (after blob_esnap_snapshot_sync_fails), because
  it now uses ut_write_unit and ut_release_held_write_landed_fail, which are defined after its old
  place. Its CU_ADD_TEST line stays where it was. The new helper ut_cluster_lba_mapped_on_disk()
  checks the disk for an lba the blob may no longer map in memory.
- **blob_persist_serialize_enomem_keeps_blob** (new; all configs). Two cases: a close, and a sync,
  under MOCK_SET(spdk_malloc, NULL). Each returns -ENOMEM and leaves the blob open, dirty, with
  active.num_pages unchanged. A close then writes the blob with the md page count unchanged, and the
  blob and its xattr are there after a reload.

Red: the lib is exactly 1eef2e2df's, with the final blob_ut.c. Logs are in `red-new-tests/` (local only, not in the repo)
(summary.txt):

- unmap_free: 13 failed asserts per extent config.
  - Not landed: the slot is mapped again and the next write reuses the old cluster.
  - Landed: the same, and after the clean reload the blob does not map the cluster the write went to,
    and unit 0 is not the acknowledged 0xB2 (blob_ut.c:5128: the write is lost, the reviewer's rv1
    scenario).
- serialize: in every config, `active.num_pages == num_pages` fails right after the failed close (it
  is 0). The fatal assert stops the test, the teardown unload finds the open blob, and the binary
  hangs (timeout).

A first run of the unmap test failed only its dirty-load free count: no md had been written since
the clean reload, so the super block still said clean and the "dirty" load used the saved mask. The
test now writes an xattr before the dirty load. The red evidence was taken again with the final test.

## 3. Commit message corrections

- (a)'s message:
  - says these are pre-existing failure-path bugs: stock writes the half-reverted state at
    origblob's or the clone's next md write; a failed delete never unfroze the clone; recovery of an
    unfinished snapshot with a parent asserts;
  - says they become immediate with patch 4's re-dirty;
  - says the commit is an addition beyond the dnv plan, pending the user's approval;
  - gives the red results on stock;
  - lists under "Not fixed (pre-existing, recorded as findings for the user)": the :6848
    use-after-free, the :8293 clone-list corruption, the leftover IN_PROGRESS snapshot naming
    origblob's extent pages, the in-place extent-page rewrite not undone in delete, the swallowed
    extent-page write error in delete, the clone-create NULL dereference, and the dirty-load
    free-count error;
  - notes that the recovery fix's crash cases have no test of their own.
- (b)'s message:
  - The snapshot bullets now point to the previous commit.
  - :6848 and :8293 are described as NOT fine: pre-existing, not fixed by this series, and an I/O
    error there reached the callback on stock too.
  - The unmap free bullet describes the new rule and why restoring the mapping loses acknowledged
    writes.
  - Item 4 carries the corrected -ENOMEM meaning and the serialize fix.
  - The tests list drops the four snapshot tests (now in (a)) and adds the serialize test and the
    reworked unmap test.
  - "Not changed" also lists the core-persist lens's finding 3: an insert into an existing extent
    page whose write lands but reports an error releases a cluster the disk maps. Its sibling is the
    free path, and it belongs to patch 5's release rule.
- 88b854bda's message is unchanged, because it is still accurate.

## 4. Green

Each commit was checked out, built (`make -j16`, 0 warnings: `make-<sha>.log`), and run with
unit4.sh. Results are in `green-<sha>/`:

| commit | blob_ut | lvol_ut | vbdev_lvol_ut | blob_bdev_ut | exit |
|---|---|---|---|---|---|
| 3dc6599f2 | 590/590 | 37/37 | 23/23 | 8/8 | 0 |
| 0d4e98f67 | 640/640 | 37/37 | 23/23 | 8/8 | 0 |
| 88b854bda | 640/640 | 37/37 | 23/23 | 8/8 | 0 |

blob_ut went from 635 at f0fa99b57 to 640: the new serialize test x 5 configs.

## Deviations / notes

- Plan 6.5 item 6 still says "restore active.clusters[cluster_num] and num_allocated_clusters". The
  code now does the opposite, as the orchestrator decided. I did not edit the plan; the
  orchestrator owns it.
- The close comment no longer matches plan 6.5 item 4's verbatim text ("-ENOMEM means nothing was
  attempted"). That text is wrong, as the review found.
- No VM step was run. PROGRESS.md and CORRECTIONS.md were not edited.
- A short-lived tag (p4rework-split-b-pure) and branch (dnv/p4rework-tmp) were created in the
  shared repo during the work and deleted again.

## Superseded commit ids (2026-12-05 23:27 round)

After the reviews of this split, comments and messages were corrected (no code change):
3dc6599f2 -> 9f5c814de, 0d4e98f67 -> 859b06366, 88b854bda -> 9831c2171. See
`../20261205-2039-p4-persist-errors/notes.md` ("Second rework-fix round") and
`results/20261205-2327-p4-rework-fix2/` (local only, not in the repo).
