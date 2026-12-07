# Patch 4: metadata persist errors reach every waiter (plan 6.5)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Committed `86daac8a0 lib/blob: report metadata persist errors to every waiter` in `spdk-dnv-wt`
(branch `dnv/wip`), on top of af66ff063 (P3a). Patch file:
`0001-lib-blob-report-metadata-persist-errors-to-every-wai.patch` (local only, not in the repo) (this folder). The commit message
holds the full description and the caller audit.

## What changed (lib/blob/blobstore.c, blobstore.h)

1. `spdk_blob_persist_ctx.bserrno`: `blob_persist_complete()` sets it for every ctx in
   `persists_to_complete`; `blob_persist_complete_cb()` passes it on.
2. The next queued persist starts with `bs_mark_dirty(next_persist->seq, ...)`.
3. md page exhaustion in `blob_persist_generate_new_md()` returns -ENOSPC.
4. `blob_close_cpl()` frees the blob unless -ENOMEM; `blob_close_esnap_done()` maps any error other
   than -ENOMEM (only -ENODEV from `spdk_for_each_channel()`, unreachable while a blob is open) to
   -ENOMEM, logged.
5. `blob_persist_failed()`: a failed persist re-dirties the blob, and leaves the md pages consistent
   by how far it got (`ctx->md_step`): release the new pages if the root write was not submitted;
   keep old+new in `clean.pages` if it was; only the new ones once the old were released.
6. Create releases the clusters/extent pages of a thick blob on failure unless the root page write
   was submitted (`blob->md_root_may_be_new`); `bs_create_blob()`'s own error path too.
   `blob_free_cluster_msg_cb()` keeps a cluster whose freeing extent page write failed (restores the
   mapping, fails the unmap).

## Tests (blob_ut, 7 new x 5 configs = 35; blob_ut 570 -> 605)

`blob_persist_failure_redirties`, `blob_persist_error_reaches_all_waiters`,
`blob_persist_md_exhausted_fails_write` (extent configs), `blob_close_frees_on_io_error_keeps_on_enomem`,
`blob_persist_queued_uses_own_seq` (extent configs), `blob_unmap_free_fails_keeps_cluster` (extent
configs), `blob_create_failure_releases`. Tests limited to the extent configs return at once in the
others, as existing tests do. Every test resets the fake device right after the injected failure,
before any unload/reload.

## Red (before the fix, HEAD af66ff063; logs in `red/` (local only, not in the repo), `red/summary.txt` (local only, not in the repo))

| test | stock result |
|---|---|
| blob_persist_failure_redirties | 11 failed asserts per config: the retry wrote nothing (x0 still 'A' after reload) for root/chain/root-after-chain failures; md pages leaked (chain, root, zero-old); truncated clusters leaked (clear-clusters) |
| blob_persist_error_reaches_all_waiters | C got 0 instead of -EIO; the failed change never written ("w" still '1' after reload) |
| blob_persist_md_exhausted_fails_write | write returned 0 (not -ENOSPC), cluster and md page stayed claimed and mapped; after the dirty load the cluster was unmapped although the write was acknowledged |
| blob_persist_queued_uses_own_seq | ASAN SEGV at 0x000100000000: B's extent page completion ran on the request set the create had reused (the batch fields outstanding_ops=0/batch_closed=1 read as a callback pointer) |
| blob_unmap_free_fails_keeps_cluster | cluster unmapped and released in memory while the extent page on disk maps it; after reload the blob maps a cluster the used-cluster mask says is free |
| blob_create_failure_releases | failed create leaked root md page, blob id, 4 clusters (and the extent page) |
| blob_close_frees_on_io_error_keeps_on_enomem | passes on stock (guard of the unchanged close semantics; see mutations) |

## Mutation checks (logs in `mutations/` (local only, not in the repo))

Each part of the fix removed alone; the named test fails:

| mutation | caught by |
|---|---|
| no release of claimed pages before the root write | redirties: md pages leaked |
| no OLD_RELEASED handling (clean.pages keeps released old pages) | redirties: the retry claimed the old pages for its new md and then zeroed/released them: md count wrong and the cluster map broken after reload (corruption, worse than the double-release assert expected) |
| no keeping of old+new pages after a submitted root write | redirties: md pages leaked |
| no re-dirty | redirties: change lost after reload |
| close rule back to `bserrno == 0` (with item 1 in place) | close test: blob stays open, unload -EBUSY, test hangs (timeout) |
| `bs_mark_dirty(seq, ...)` (old sequence) | queued_uses_own_seq: same SEGV as stock |
| -ENOMEM instead of -ENOSPC | md_exhausted: write_rc == -ENOSPC fails |
| free path releases regardless | unmap_free: cluster released and unmapped |
| create keeps thick claims always / releases always | create test, first / second half |

## Green (after the fix; `green/` (local only, not in the repo))

`make -j28` OK (no warnings). unit4.sh: blob_ut 605/605, lvol_ut 37/37, vbdev_lvol_ut 23/23,
blob_bdev_ut 8/8 passed; exit 0.

## Deviations and findings (see the structured report too)

- Item 5's md page leak check: the plan said "release the pages that the failed attempt newly
  claimed". Releasing them is only safe before the root page write is submitted; afterwards the root
  on disk may point at them. The fix releases or keeps them by step, and also fixes a double release
  that re-dirtying would have made reachable (a failure after the old pages were released).
- Create: the plan asked to check what a failed create leaves claimed; the thick clusters and
  extent pages are now released, except when the root page write was submitted (new blob field
  `md_root_may_be_new`).
- Not fixed, reported: the insert path's undo (29556) and `blob_insert_cluster_revert()` release
  the cluster and extent page even when the failed sync had submitted its root write; lvol/lvs rename
  do not restore the "name" xattr on failure; lib/lvol close callback (patch 12a).
- No VM step run (the task said not to touch the VM); F7 is the functional twin of
  blob_persist_md_exhausted_fails_write.

---

# Review-fix round (2026-12-05, after the three reviews of 86daac8a0)

Patch 4 is now two commits on `dnv/wip` (spdk-dnv-wt):

- `846c17cca lib/blob: report metadata persist errors to every waiter` (86daac8a0 amended)
- `93d8e6a0f lib/lvol: put the old name back when a rename fails` (new, one commit per layer, plan 0.5)

Patch files: `fix-patches/` (local only, not in the repo). Each commit was built (`make -j28`, no warnings) and run with unit4.sh on
its own: `fix-green-846c17cca/` (local only, not in the repo), `fix-green-93d8e6a0f/` (local only, not in the repo) (blob_ut 635/635, lvol_ut 37/37,
vbdev_lvol_ut 23/23, blob_bdev_ut 8/8, exit 0 both).

## What changed, by review issue

| review issue | verdict | change |
|---|---|---|
| BLOCKER: item 5 re-dirty + snapshot error paths persist a half-reverted blob (shared clusters after reload) | real; reproduced with the reviewer's scratch tests (`rv/` in the scratchpad) and with new tests (red below) | `bs_snapshot_origblob_revert()`: origblob gets back parent id, BLOB_SNAPSHOT/esnap xattr (moved from the snapshot, no allocation), clone-list entry, back_bs_dev, thin flag; the snapshot is closed (its bs_dev held its open ref). `delete_snapshot_revert_clone()`: the copied clusters/extent pages come out of the clone; the clone's old back_bs_dev and BLOB_SNAPSHOT xattr are kept aside by the parent switch (not destroyed/freed) until its sync succeeds and are put back on failure; the esnap dev goes back to the snapshot. The reverted clone is synced before the snapshot loses SNAPSHOT_PENDING_REMOVAL (a failed write may have landed). |
| (found while fixing the blocker) delete-snapshot error paths never unfroze the clone | real, pre-existing: I/O to the clone hung after any failed delete | `clone_frozen` in the delete ctx; `delete_snapshot_cleanup_clone()` unfreezes |
| (found while fixing the blocker) recovery deleting an unfinished snapshot that has a parent snapshot | real, pre-existing: assert `*clone_entry != NULL` (release build: NULL deref in TAILQ_REMOVE) in bs_blob_list_remove; reached by a failed snapshot of a clone after the revert, and by crashes | `bs_delete_corrupted_blob()` detaches the snapshot from its parent before the delete |
| minor: next pending persist started synchronously after a failure, before the waiters' undo | real (red below) | after a failure the next persist starts from a message queued after the completions (`blob_persist_start_next()`) |
| minor: insert undo releases cluster/EP when the failed root may be on disk | real, pre-existing with 29556 | NOT changed in patch 4: it changes the release rule of failed allocations, which is patch 5's subject. Recorded for patch 5 (see below). `md_root_may_be_new` made sticky so patch 5 can rely on it |
| minor: lvol/lvs rename leaves the new name xattr, written later by item 5 | real (red below) | new commit 93d8e6a0f in lib/lvol: on a sync error the old name is set again before the close (lvs) / completion (lvol) |
| nit: "until the next recovery" wording | real | "until a dirty load rebuilds the masks" in logs, comments, commit text |
| tests minor: no test for keeping old+new pages after ROOT_SUBMITTED | real (mutation passed all tests) | new `blob_persist_failure_root_on_disk_keeps_pages` (catches the mutation: blob_parse assert `page->id == blob->id`) |
| tests minor / plan minor: thick resize racing an in-flight persist loses the resize | real, pre-existing, independent of patch 4 | NOT changed; recorded as a finding for the user (below) |
| tests nit: unchecked close in blob_persist_md_exhausted_fails_write | real | `CU_ASSERT(g_bserrno == 0)` added |
| plan nit: md_root_may_be_new overwritten on every failure | real (latent) | sticky until a successful persist |

## New tests (blob_ut: 6 new x 5 configs = 30, 605 -> 635; lvol_ut: 2 extended)

- `blob_snapshot_origblob_sync_fails` (thick blob; thin clone of a snapshot)
- `blob_delete_snapshot_clone_sync_fails` (snapshot without / with a parent snapshot)
- `blob_delete_snapshot_clone_sync_landed_fails` (new helper `ut_release_held_write_landed_fail()`: the
  held write reaches the device and completes with -EIO; a device image taken at the clone's next root
  write is loaded)
- `blob_esnap_snapshot_sync_fails` (esnap suite: both failures for an esnap clone)
- `blob_persist_failure_root_on_disk_keeps_pages`
- `blob_persist_failed_insert_not_written_by_next` (extent configs; write B from thread 1, because a
  failed allocation also fails the other allocations queued on its channel)
- lvol_ut `lvol_rename`, `lvs_rename`: a failing md sync (`g_blob_sync_md_rc` in the stub)

## Red evidence (`fix-red/` (local only, not in the repo))

- Against 86daac8a0 (before this round): `blob_snapshot_origblob_sync_fails` 22-25 failed asserts per
  config (parent/xattr/thin wrong in memory and after reload, snapshot kept by the load, every cluster
  and the extent page shared); `blob_delete_snapshot_clone_sync_fails` ASAN heap-use-after-free (the
  clone's back_bs_dev shared with the snapshot, destroyed twice) in all configs;
  `blob_esnap_snapshot_sync_fails` SEGV reading the clone after the failed delete, all configs.
- `mut-no-defer-*`: deferral removed -> after the dirty load the blob maps the failed insert's cluster
  and extent page (3 asserts, extent configs).
- `mut-old-order-*`: snapshot mark removed before the clone is rewritten -> the crash image loads with
  the snapshot kept without its mark and a cluster (and extent page) shared (all configs).
- `mut-root-submitted-released-*`: the reviewer's mutation (ROOT_SUBMITTED handled like CLAIMED) ->
  `blob_persist_failure_root_on_disk_keeps_pages` aborts in blob_parse (all configs).
- `mut-no-recovery-detach.log`: the recovery fix removed -> assert in blob_get_snapshot_and_clone_entries
  during the reload of `blob_snapshot_origblob_sync_fails` (with-parent case).
- `mut-no-unfreeze.log`: the unfreeze removed -> the reads through the clone after the failed delete
  never complete (6 asserts).
- `lvol-lvol_rename.log`, `lvol-lvs_rename.log`: lib/lvol without 93d8e6a0f -> the blob's name xattr
  keeps the new name.

## Findings for the user / later patches (not changed here)

1. **Patch 5 item**: when a failed md sync of an insert had submitted its root page write
   (`blob->md_root_may_be_new`), the insert's undo (`blob_insert_cluster_undo`) and the caller's
   `blob_insert_cluster_revert()` still release the new extent page and cluster, which the root page
   on disk may point at. Keeping (leaking) them needs a contract change between the cluster-op ctx and
   the copy ctx (the md thread has to tell the allocating thread not to release); that is the release
   rule patch 5 defines.
2. **Pre-existing, outside patch 4 (question for the user: add a patch?)**: a thick blob with an extent
   table resized up while a persist of it is in flight loses the resize. The in-flight persist's success
   runs `blob_mark_clean()`, which copies the resized active state into clean; the queued persist then
   sees no size change and skips the extent-page phase, so the new cluster's mapping never reaches disk
   (the reviewer's probe: num_clusters back to 1 and the data lost after a clean reload; same on
   af66ff063 and 86daac8a0; thin blobs unaffected). Relevant because bdev_lvol_create makes thick lvols
   by default and an lvol resize can race a rename/set_read_only. A fix changes the patch list.
3. Pre-existing, documented in the code: after a failed snapshot delete, an extent page that both the
   clone and the snapshot had, which `delete_snapshot_update_extent_pages()` rewrote in place before the
   clone's md sync, keeps the snapshot's clusters on disk (the same in-place write is a crash window of
   the successful path too).
4. Pre-existing, minor: delete-snapshot cleanup restores `clone->md_ro` from `clone_md_ro`, which is
   saved only once the snapshot's first sync succeeded; an earlier failure sets md_ro false on a clone
   that is itself a snapshot.
5. The implementer's other concerns stand (md_ro snapshot left DIRTY after a failed step would hit the
   debug assert in spdk_blob_sync_md if anyone synced it; blob_persist_complete ignores -ENOMEM from
   blob_mark_clean()). astyle is not installed; formatting checked by hand.
6. No VM step was run (task said not to touch the VM); PROGRESS.md / CORRECTIONS.md not edited (the
   orchestrator owns them).

---

# Second rework-fix round (2026-12-05 23:27, after the reviews of the split 3dc6599f2 / 0d4e98f67 / 88b854bda)

Tree `spdk-dnv-rv`, branch `dnv/p4fix`. Results: `results/20261205-2327-p4-rework-fix2/` (local only, not in the repo) (messages in
`msgs/`, patches in `patches/`, scratch tests and logs in `scratch/`, per-commit build and unit logs in
`make-<sha>.log`, `green-<sha>/`, `green-summary.txt`). The split itself is described in
`../20261205-2232-p4-rework/notes.md`; its commit ids are superseded:

| before | now | subject |
|---|---|---|
| 3dc6599f2 | **9f5c814de** | lib/blob: undo snapshot and delete-snapshot changes when their md sync fails |
| 0d4e98f67 | **859b06366** | lib/blob: report metadata persist errors to every waiter |
| 88b854bda | **9831c2171** | lib/lvol: put the old name back when a rename fails (patch and message unchanged) |

Only comments and commit messages changed: `git diff 88b854bda 9831c2171` is comments only (blobstore.c
+35/-22, blob_ut.c +25/-19, every changed line is a comment line; `diff-88b854bda-to-new-head.diff`). Done with two
`amend!` commits and `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash 87b21f300`; the tree before
and after the rebase is the same (a741ae86b).

## Review issues: verdicts and changes

Split/fixes lens (approve):

| issue | verdict | change |
|---|---|---|
| minor: free path "disk and memory agree whether or not the failed write landed" overstates | real; reviewer's `rvs_free_not_landed_retry_then_reload` re-run on the old head, 3 extent configs: retried unmap returns 0 with no I/O, clean reload maps the old cluster again, old bytes read back (blob_ut.c:5128); logs `scratch/rvs-free-retry-head-*.log` | (b): code comment in blob_free_cluster_msg_cb(), blob_unmap_free_fails_keeps_cluster header, and item 6 now say disk and memory agree once the extent page is next written from memory (an insert or free in its range); until then a retried unmap completes without I/O and a reload maps the cluster again. Also corrected "extent pages are rewritten only on a resize" (only a persist is limited to resizes). Gap not closed (user decision); recorded for patches 5 and 7 below |
| nit: -ENOSPC path leaves active.num_pages at the new count | as described, harmless | not changed: the suggested reorder (assign after the first claim pass) would leave active.num_pages larger than a shrunk active.pages array on -ENOSPC |
| nit: -ENOMEM can be an I/O completion (blob_bdev.c bdev_blob_queue_io calloc failure) | real (checked blob_bdev.c:78-83) | (b): blob_close_cpl() comment and item 4: "normally before the md pages were written ... a bs_dev may also complete an I/O with -ENOMEM ... a retry is safe at any step (blob_persist_failed())" |
| nit: "v26.09's code (87b21f300)" | real | (a) message: "the parent commit (87b21f300: v26.09 plus patches 1-3a)" |
| nit: no test for the queued insert behind a failed free, realloc ordering | as described | not added (optional; reviewer verified the queued insert by hand) |

Messages/scope lens (changes_needed):

| issue | verdict | change |
|---|---|---|
| MAJOR: (b) item 6 ":6848 ... This commit does not make it more likely" is wrong | real, confirmed by a scratch test (below) | (b) item 6: "This commit adds triggers": no free md page (-ENOSPC) and serialize/realloc -ENOMEM reached the callback as 0 on stock (data loss after reload); now they take the error branch and the use-after-free; multi-page snapshot md fails its first sync when md pages run out. :8293 bullet: same triggers, less likely |
| minor: bs_snapshot_origblob_revert() comment "It stays on disk as it is, and the next load removes it" | real | (a): "It stays on disk marked SNAPSHOT_IN_PROGRESS. A load normally removes it, but it still names origblob's extent pages: once origblob frees or rewrites them, a dirty load fails (not fixed here)" |
| minor: (a) texts assume (b)'s re-dirty ("at the latest its close", "stays dirty after a failed persist") | real: on 87b21f300 a failed md page write leaves the blob CLEAN. Checked that (a) is still correct on its own: origblob's revert sets DIRTY; the clone's revert marks it dirty through blob_xattr_internal_attach() / blob_remove_xattr() whenever the parent was switched | (a): message bullet 1; comments of bs_snapshot_origblob_revert() and delete_snapshot_revert_clone() (now name the real mechanism); headers of blob_snapshot_origblob_sync_fails, blob_delete_snapshot_clone_sync_fails and blob_delete_snapshot_clone_sync_landed_fails (the last one had the same flaw: on stock the clone is never rewritten, which is why that test stopped in the red run) |
| minor: (b) ":6713 the snapshot's first sync" | real (spdk-26.09:6713 is in bs_snapshot_origblob_sync_cpl) | "the snapshot's last sync :6713, removing SNAPSHOT_IN_PROGRESS after origblob's sync" |
| nit: "The previous commit fixes them" overclaims | real | "fixes what they leave in memory; what these paths still leave wrong on disk ... is listed under Not fixed there" |
| nit: recovery bullet's list of paths incomplete | real | (a): "Any load that finds such a snapshot on disk leads there, for example after:" + the :6848 path and the stock origblob-sync path |
| nit: "It is pending the user's approval." in (a) | kept: the decision is still pending; edit it when the user decides |
| nit: blob_close_esnap_done() "nothing was attempted either" | real | "In both cases nothing of the close was attempted yet." |
| nit: shared tree | tree was clean at 88b854bda when this round started |

## Evidence for the major issue (`scratch/scr_newblob_md_full.c`)

Snapshot of a clone C (C -> S1) with two 3000-byte snapshot xattrs, so the new snapshot's md has two
pages; exactly two md pages free before the snapshot (the create takes both, the first sync at :6848
needs one fresh chain page). No I/O fails. All 5 configs:

- old head (lib/blob = 0d4e98f67 = 859b06366 minus comments): snapshot rc=-28, then reading C is an ASAN
  heap-use-after-free; freed by blob_free(snapshot) -> blob_unref_back_bs_dev -> blob_bs_dev_destroy in
  the snapshot's cleanup close (`scratch/head-0d4e98f67-*.log`).
- 87b21f300 lib with (a)'s blob_ut.c: snapshot rc=0, C becomes a clone of the new snapshot, and after a
  reload both of C's units are lost (2 failed asserts at blob_ut.c:5128) (`scratch/stock-87b21f300-*.log`).
- the reviewer's 1-line fix as a scratch variant (`newblob->back_bs_dev = NULL` before the cleanup in the
  :6848 error branch, `scratch/variant-newblob-backdev-null.diff`): rc=-28, C reads and closes fine, but
  the reload then hits a second use-after-free in load recovery: bs_delete_corrupted_blob() closes the
  leftover snapshot, its 2-page md needs a fresh page, the close fails with -ENOSPC and frees the blob,
  and bs_delete_corrupted_close_cb() passes the freed blob to spdk_bs_iter_next()
  (`scratch/variant-*.log`). Pre-existing for an I/O error of that close (stock blob_close_cpl frees on
  the 0 it sees, the callback gets -EIO); (b) adds -ENOSPC. Only a leftover whose md stays multi-page after
  recovery clears its map (large xattrs) reaches it with -ENOSPC; lvol snapshots have small xattrs.
  Recorded in (a)'s "Not fixed" and (b)'s audit ("Close callers in lib/blob").

## Green

Each commit checked out and built (`make -j16`, rc 0, no warnings: `make-<sha>.log`), then unit4.sh
(`green-<sha>/`, `green-summary.txt`); no ASAN/UBSAN/LSan output:

| commit | blob_ut | lvol_ut | vbdev_lvol_ut | blob_bdev_ut | exit |
|---|---|---|---|---|---|
| 9f5c814de | 590/590 | 37/37 | 23/23 | 8/8 | 0 |
| 859b06366 | 640/640 | 37/37 | 23/23 | 8/8 | 0 |
| 9831c2171 | 640/640 | 37/37 | 23/23 | 8/8 | 0 |

`dnv/p4fix` is checked out at 9831c2171, built, with a clean tree. The scratch tests were added to
blob_ut.c only temporarily and removed (`git checkout HEAD --`) before the commits were made.

## Findings for the user / later patches

1. (b) makes the :6848 use-after-free reachable without an I/O error (md exhaustion, the D4/F7 condition).
   This favours fixing :6848 before patch 4: `newblob->back_bs_dev = NULL` before every
   bs_clone_snapshot_newblob_cleanup() after bs_snapshot_freeze_cpl() shared it (plus giving origblob back
   its back_bs_dev and dropping BLOB_SNAPSHOT in the bs_create_blob_bs_dev() == NULL branch). On its own it
   leaves the load-recovery close use-after-free (finding 2) for multi-page leftovers.
2. New pre-existing finding: bs_delete_corrupted_close_cb() uses the blob after a failed close freed it.
3. Patch 5 (release rule) and patch 7 (Write Zeroes shortcut): after a failed free whose extent page write
   did not land, the slot is unmapped in memory while the extent page on disk maps the old cluster, until
   the extent page is next written from memory. A retried unmap or a Write Zeroes shortcut on that slot
   completes without I/O; a reload maps the old cluster again with whatever the device's unmap left. Not a
   double use. Closing it (a per-blob "extent page needs rewrite" mark) is a user decision.
4. Plan 6.5 item 6 still says the free path restores active.clusters[n]; PROGRESS.md not edited (the
   orchestrator owns both). No VM step was run.
