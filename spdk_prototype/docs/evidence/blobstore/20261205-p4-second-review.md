# Patch 4 second review (wf_40a0f7fc-ef9), reviewing 846c17cca + 93d8e6a0f (now 1eef2e2df + f0fa99b57)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

## Lens: Core persist changes in 846c17cca: blob_persist_complete / blob_persist_failed / md_step cases (a)(b)(c); the next persist on its own sequence and, after a failure, started from a message; -ENOSPC for md exhaustion; the blob_close_cpl rule; the blob_close_esnap_done mapping; what a failed create releases; the unmap free fix in blob_free_cluster_msg_cb. Checked for each failure point: md page and cluster accounting, md-thread correctness, and that each waiter gets exactly one completion with the right status.
verdict: changes_needed

### [major] lib/blob/blobstore.c blob_free_cluster_msg_cb(), error branch (846c17cca: the code that restores active.clusters[cluster_num] and num_allocated_clusters)
**Problem:** When the free's extent page write fails, the cluster is mapped again in memory. But a failed write may still have reached the disk (a mirror where some legs took it, or a network timeout after the target wrote it). The code's own comment says the disk only 'may still map' it. If the write did land, the extent page on disk no longer maps the cluster while memory does. Later writes to that range go straight to the restored cluster and are acknowledged, and nothing ever rewrites the extent page: the blob is not DIRTY, and extent pages are only rewritten on a resize. The acknowledged data is lost after any reload, clean ones included, and the cluster leaks. The same happens if a write on another channel allocates a new cluster while the free is in flight: its insert is queued behind the free, gets -EEXIST once the old cluster is restored, and the op is re-run on the restored cluster. This trades the parent's double use (cluster released while the disk maps it) for losing acknowledged writes, which is the class of bug patch 3 fixes.

**Evidence:** Scratch test rv_free_landed_fail_loses_write (saved at results/20261205-2205-p4-review-core-persist/scratch/rv1.c (local only, not in the repo), output in rv1.log). Thin extent blob: write 0xA1 to cluster 0; unmap the whole cluster while holding the free's extent page write; release it with ut_release_held_write_landed_fail(). Output: 'after failed free: mem maps=1 disk maps=0'. Write 0xB2 to unit 0: 'write acked rc=0 ... disk maps=0'. Close, ut_bs_reload (clean), reopen: 'mem maps=0 free=62 (before 62)', then FAILED at blob_ut.c:5128 (unit 0 is not 0xB2). Mutation (keep the cluster claimed, do not restore the mapping): the same test passes, the write lands in a new cluster, and the old cluster leaks (free 61 vs 62).

**Suggested fix:** On error, keep the cluster claimed (a leak until a dirty load, which is safe) but leave the slot unmapped: active.clusters[n] = 0 and num_allocated_clusters stays decremented, as blob_free_cluster_msg() left them. Still trigger the next op on the extent page and fail the unmap. A later write then allocates a new cluster, and its insert rewrites the extent page from memory, so disk and memory agree whether or not the failed write landed. Change blob_unmap_free_fails_keeps_cluster to assert that the slot is unmapped and the cluster still in use, and add a landed-failure case like rv1.c. Update commit item 6 ('restores active.clusters[n]') and plan 6.5 item 6 to match.

### [major] lib/blob/blobstore.c blob_persist_generate_new_md(): blob_serialize(blob, &ctx->pages, &blob->active.num_pages); the -ENOMEM rule in blob_close_cpl() and the commit message, item 4
**Problem:** blob_serialize() sets *page_count = 0 before its first page allocation. Because it is passed &blob->active.num_pages, a failed first spdk_malloc leaves active.num_pages == 0, which is the 'this blob is being deleted' signal. The persist fails with -ENOMEM and the blob stays open and DIRTY. The next persist of the blob, whether the retry that item 4 invites ('-ENOMEM ... the blob stays open and the caller may retry') or any later sync or close, takes the delete branch of blob_persist_start(). That branch zeroes and releases the root page and the chain pages, so the blob is deleted on disk, and the persist returns 0. blob_close_cpl() then skips RB_REMOVE and the open_blobids clear because active.num_pages == 0, and frees the blob while it is still in bs->open_blobs. The root cause is in stock: stock reported 0 and deleted the blob silently at the next persist. Patch 4 now explicitly promises that retrying after -ENOMEM is safe, and blob_close_frees_on_io_error_keeps_on_enomem only covers the calloc failure in blob_persist(). Also, the claim that -ENOMEM means 'nothing was attempted' is wrong: the super block and extent pages may already have been written before serialize or realloc fail (the retry is still fine once this bug is fixed).

**Evidence:** Scratch tests in results/20261205-2205-p4-review-core-persist/scratch/rv2.c (local only, not in the repo), logs rv2a.log and rv2b.log, run in blob_bs_nocopy_noextent. (1) rv_close_enomem_serialize_retry: MOCK_SET(spdk_malloc, NULL) around a close of a dirty blob gives 'close 1: rc=-12 open_ref=1 active.num_pages=0'. The documented retry gives 'close 2: rc=0'. spdk_bs_open_blob(id) then hits an ASAN heap-use-after-free in blob_id_cmp <- RB_FIND <- blob_lookup <- bs_open_blob; the memory was freed by blob_free <- blob_close_cpl <- blob_persist_complete_cb. (2) rv_sync_enomem_serialize_then_close: 'sync: rc=-12 active.num_pages=0', then 'close: rc=0'. spdk_bs_unload fails with 'Blobstore still has open blobs', and after the load the blob is gone: 'open after reload: rc=-2'.

**Suggested fix:** In blob_persist_generate_new_md(), serialize into a local count. Only after blob_serialize() and the realloc of active.pages both succeed, set blob->active.num_pages. This also stops a failed realloc from leaving active.num_pages larger than the active.pages array. Add a blob_ut case that fails the first spdk_malloc of a close and of a sync, then retries and checks that the blob is still on disk after a reload. Correct the wording in item 4 and in the blob_close_cpl() comment: -ENOMEM means the md was not written and a retry is safe, not that nothing was attempted.

### [minor] lib/blob/blobstore.c blob_insert_existing_ep_cb() -> blob_insert_cluster_persisted() -> undo, then blob_insert_cluster_cpl -> blob_insert_cluster_revert() (29556 code, unchanged by 846c17cca; also in af66ff063)
**Problem:** Pre-existing, but in this lens because it is a double use at a failure point, and the commit's 'Not changed' note does not cover it. That note lists only the md_root_may_be_new case (a failed md sync whose root page may be on disk). In this separate case, the first write into a new cluster of an existing extent page writes that page with the new cluster in it. If the write lands and then reports -EIO, the insert fails and the allocating thread releases the cluster, while the extent page on disk maps it. Another blob can take the cluster, and after a clean reload both blobs map it.

**Evidence:** Scratch test rv_insert_existing_ep_landed_fail (results/20261205-2205-p4-review-core-persist/scratch/rv3.c (local only, not in the repo), log rv3.log), run in blob_bs_nocopy_extent. Thin extent blob: write cluster 0 (new extent page). Write cluster 1, holding that extent page's write, then ut_release_held_write_landed_fail(). Output: 'write rc=-5 mem maps c1=0 free=62 before=62' (the cluster is released). Create a thick 1-cluster blob, close both, ut_bs_reload: 'after reload: blob c1 lba=512 blob2 c0 lba=512'. FAILED: both blobs map LBA 512.

**Suggested fix:** Do not fix it in patch 4. Add it to the commit's 'Not changed' paragraph, next to the md_root_may_be_new case. Record it for patch 5's release rule: after a failed write to an existing extent page, the new cluster must stay claimed (leaked), because the page on disk may map it. Its sibling, the free path in finding 1, has the same landed-write ambiguity.

### Recommendation
I don't approve 846c17cca as it stands; I found nothing to fix in 93d8e6a0f. Fix these two in 846c17cca:
(1) In blob_free_cluster_msg_cb, when the free's extent page write fails, keep the cluster claimed but leave the slot unmapped. Restoring the mapping loses acknowledged writes, even across a clean reload, when the failed write actually reached the disk.
(2) In blob_persist_generate_new_md, serialize into a local count. Today a failed first allocation in blob_serialize sets active.num_pages to 0, and the retry after -ENOMEM that item 4 invites then deletes the blob on disk and leaves a freed blob in open_blobs (ASAN heap-use-after-free).
Each needs a one-line fix and a test; scratch tests that reproduce them are in results/20261205-2205-p4-review-core-persist/scratch/ (local only, not in the repo).
Finding 3 (the insert path releases a cluster after a failed write that landed in an existing extent page, so two blobs map it) predates this commit. Add it to the commit's 'Not changed' list and to patch 5's scope.

The rest of the lens checked out:
- blob_persist_failed handles the four md_step cases correctly: pages released before the root write, old and new kept once it was submitted, only new ones once the old were released. No double release; with a delete, the blob is freed and not retried.
- The next persist runs on its own sequence. After a failure it starts from a message queued behind the completions, on the md thread, and new persists arriving meanwhile queue behind it.
- Every waiter gets exactly one completion with the persist's status.
- The -ENOSPC and the blob_close_esnap_done mapping are right.
- A failed create's releases and the md_root_may_be_new rule are consistent: leaks, never a double use.
- The remaining leaks (pages kept after a submitted root write when close frees the blob on an error) match stock.

Baseline at 93d8e6a0f with unit4.sh: blob_ut 635/635, lvol_ut 37/37, vbdev_lvol_ut 23/23, blob_bdev_ut 8/8, exit 0. Logs are in the unit4/ folder next to scratch/.

Tree state: I restored the tree to 93d8e6a0f with no tracked changes and rebuilt it. Another session is working in the same tree. The 'git clean -fd test/' step the task asked for also deleted that session's untracked test/unit/lib/blob/rvx.c/. It recreated the files at 22:01; rvx.c/ and rvs.c/ are still there, and they are not mine. Don't give parallel reviewers that git clean step when they share a tree.

## Lens: Scope and alternatives: is patch 4 (846c17cca + 93d8e6a0f) doing more than plan 6.5 asks, is each addition needed, and would dropping item 5 (leave the blob DIRTY after a failed persist) remove the need for the snapshot/delete-snapshot revert? Also checked: the commit message's caller audit and the two pre-existing bugs fixed along the way.
verdict: changes_needed

### [major] lib/blob/blobstore.c bs_snapshot_newblob_sync_cpl() error branch (v26.09 :6848 step); commit 846c17cca message item 6, "the other steps (snapshot: the snapshot's syncs :6713, :6848 ...) leave either the state before the operation or a consistent new state"
**Problem:** The audit says the :6848 step is fine. It is not, and the bug is older than this patch. bs_snapshot_freeze_cpl() makes the new snapshot share origblob's back_bs_dev (newblob->back_bs_dev = origblob->back_bs_dev). If the new snapshot's md sync fails, bs_clone_snapshot_newblob_cleanup() closes the snapshot, and blob_free() destroys that shared device. This hits any snapshot of a clone: the second and every later snapshot of an lvol, and esnap clones too. Origblob is left reading through freed memory, and its own close destroys the device a second time. Separately, once the use-after-free is fixed, the reload needs the recovery-detach fix in bs_delete_corrupted_blob() even with item 5 removed, because blob_set_thin_provision(newblob) already marks the snapshot dirty. So the commit message is wrong to say that only the revert and crashes lead to that recovery code.

**Evidence:** Scratch test scr_snapshot_of_clone_newblob_sync_fails (results/20261205-p4rv-scope-alt/scr.c (local only, not in the repo), EXP4). C is a clone of S1; snapshot C; hold the second root write of the new snapshot and fail it. ASAN heap-use-after-free in all 5 configs, both on af66ff063 and on 93d8e6a0f. Freed in blob_free(newblob) -> blob_unref_back_bs_dev -> blob_bs_dev_destroy; used in spdk_blob_io_read(C) -> bs_io_unit_to_back_dev_lba (logs scr-base/, scr-A/). With `newblob->back_bs_dev = NULL;` before the cleanup (variant-Afix.diff), EXP4 passes and the full blob_ut stays at 635/635 (Afix_full-blob_ut.log). Removing the recovery detach on top of that fix (variant-Afix_nog.diff) aborts the reload with `*clone_entry != NULL`. It still aborts with item 5's re-dirty removed as well (variant-Afix_nog_no5.diff).

**Suggested fix:** Clear newblob->back_bs_dev before every bs_clone_snapshot_newblob_cleanup() call made after bs_snapshot_freeze_cpl() shared it: the 1-line fix above, plus the -ENOMEM branches in freeze_cpl and newblob_sync_cpl. Add EXP4 as a test, for a clone and for an esnap clone. Correct the :6848 sentence of the audit, and the list of paths that reach the recovery detach.

### [major] lib/blob/blobstore.c delete_snapshot_sync_snapshot_cpl() error branch (v26.09 :8293); commit message item 6 lists :8293 among the steps that leave a consistent state
**Problem:** This bug is older than this patch, and the audit says the path is fine. When a snapshot S2 has a parent S1, the clone C is synced with parent S1 before S2's last sync. If S2's last sync fails, the error branch skips the blob-list switch, which only the success branch does. So C has parent_id S1 in memory and on disk, but C is still in S2's clone list and not in S1's. Any later list operation on C hits an assert in blob_get_snapshot_and_clone_entries(). Deleting C is one example. In a release build that becomes TAILQ_REMOVE on NULL, which crashes the process.

**Evidence:** Scratch test scr_delete_snapshot_last_sync_fails (EXP5). C -> S2 -> S1; delete S2; let S2's first root write through, then fail its second. The log shows `blob 0x100000000 in clone list of 0x100000001: 0 (want 1)`. Then ut_blob_close_and_delete(C) aborts with `blobstore.c:3998 blob_get_snapshot_and_clone_entries: Assertion *clone_entry != NULL` (bs_delete_open_cpl -> bs_blob_list_remove). This happens in all 5 configs on af66ff063 and on 93d8e6a0f (scr-base/, scr-A/).

**Suggested fix:** C is already on disk with its new parent at this point, so move the blob-list switch so it also runs when S2's sync fails (about 10 lines). Otherwise, record the bug and remove :8293 from the 'consistent' list in the commit message.

### [minor] lib/blob/blobstore.c bs_snapshot_origblob_revert(), comment "It stays on disk as it is, and the next load removes it" (repeated in the commit message)
**Problem:** After the revert, the failed snapshot stays on disk marked SNAPSHOT_IN_PROGRESS. In extent-table stores its extent table still points at origblob's extent pages, which origblob owns again and keeps rewriting. If origblob is resized up before the next load, those pages get rewritten with more clusters than the snapshot's extent table records. The next load then aborts in blob_parse_page with `remaining_clusters_in_et >= cluster_count` (debug builds; release would underflow the counter, which I inferred and did not run). A second case is older than this patch, and af66ff063 behaves the same: if origblob is deleted before the next load, bs_examine_clone() cannot open the clone and skips the snapshot. The snapshot then stays forever as a leaked blob id and md page that fails to open with -EINVAL. This is not a regression: without the revert the same scenario is worse.

**Evidence:** Scratch test scr_snap_fail_then_resize (EXP1): thick blob, its root write fails during the snapshot, then a healthy resize 4->5 + sync, close, reload. On 93d8e6a0f the 2 no-extent configs pass, and the 3 extent configs abort in blob_load_cpl_extents_cpl -> blob_parse_extent_page during the load (scr-A.summary; gdb stack in the session). On af66ff063 the same steps leave the snapshot kept with 4 clusters shared (no-extent configs), or origblob fails to open with 'Snapshot fail' (extent configs). Scratch test scr_snap_fail_then_delete (EXP8): after the load, opening the snapshot gives rc -22 and its blob id is still used, on both base and A.

**Suggested fix:** Rewrite the snapshot with an empty map only after origblob's reverted md is on disk. Writing it any earlier is unsafe: if origblob's failed root write had landed, a crash would leave an empty snapshot that the load keeps as origblob's parent. The other option is to make the load tolerate an in-progress snapshot whose extent page does not match. At minimum, correct the comment and the commit text.

### [minor] Commit 846c17cca as a whole (plan 0.5: one commit per patch; plan 6.5 item 6 expected the snapshot and delete-snapshot callers to need no change)
**Problem:** Scope: about 285 of the 519 lib/blob lines and about 540 of the 1409 test lines fix older snapshot and delete-snapshot failure-path bugs that plan 6.5 does not list. That covers the origblob revert, the clone revert with the back_bs_dev and xattr kept aside, the xattr detach/attach helpers, the unfreeze, and the recovery detach. Item 5 does not cause these bugs: they exist on af66ff063 and reach disk at the blob's next md write. They also do not depend on item 5: every revert test passes with item 5's re-dirty removed. Mixing them into patch 4 hides from the user that item 5 itself is only about 95 lib lines, and makes item 5 look more expensive than it is. Each addition holds up on its own; none is gratuitous. The deferred start of the next persist is also needed without item 5.

**Evidence:** B0clean (93d8e6a0f with only `blob->state = SPDK_BLOB_STATE_DIRTY` removed from blob_persist_failed): 620/635 pass. The 15 failures are only blob_persist_failure_redirties, blob_persist_error_reaches_all_waiters and blob_persist_failure_root_on_disk_keeps_pages, x5 configs. All snapshot, delete-snapshot and esnap revert tests pass (B0clean-blob_ut.log). B1clean (also without the origblob revert): blob_snapshot_origblob_sync_fails fails with 13 / 6 failed asserts (B1clean-origblob_sync_fails.txt). B0nd (B0 without the deferral): blob_persist_failed_insert_not_written_by_next fails 3 asserts, while it passes on B0.

**Suggested fix:** Ask the user, and split into commits that each build and pass: (a) plan patch 4 proper: items 1-4, the deferral, the create and unmap-free audit fixes, and the md_step / md_root_may_be_new bookkeeping that create uses; (b) 'lib/blob: put the blobs back when creating or deleting a snapshot fails', covering the revert, the unfreeze, the recovery detach, plus the :6848 and :8293 fixes above; (c) item 5's re-dirty and its page accounting (about 95 lib and 180 test lines); (d) the lib/lvol rename fix. Item 5 then becomes a decision the user can take on its own.

### [nit] Commit message item 6, recovery paragraph; tests
**Problem:** I verified that both older bugs are described correctly, but the crash cases the message names have no test. 'Recovery ... With a parent snapshot (a snapshot of a clone, or a deleted snapshot that had a parent) ... assert' is right, yet the only committed test of the recovery detach goes through the revert path (blob_snapshot_origblob_sync_fails, with-parent case). Neither crash case is tested. The unfreeze description is also right, and it is tested through the clone-sync failure path only. That is enough, because the fix sits in one place.

**Evidence:** Scratch test scr_crash_snapshot_of_clone (EXP2a): device image taken while C's root write is held during the snapshot of C (C -> S1). Scratch test scr_crash_delete_snapshot_with_parent (EXP2b): image taken while S2's last sync is held during the delete of S2 (C -> S2 -> S1). No persist error is injected in either. On af66ff063 the load aborts with `*clone_entry != NULL` in all 4 configs run (the 16k_phys runs on base were skipped by a script bug); on 93d8e6a0f both pass in all 5. Scratch test scr_delete_snapshot_first_sync_fails_unfreezes (EXP3), where the PENDING_REMOVAL sync fails: on base the clone read never completes (frozen_refcnt 1); on A it completes.

**Suggested fix:** Add EXP2a and EXP2b as tests, about 110 lines, so the recovery fix is pinned without depending on the revert.

### Recommendation
Keep item 5. Dropping it would not remove the need for the snapshot/delete-snapshot revert code, and it would lose properties the user asked for under Q22. Do add three things: the 1-line :6848 fix, the :8293 blob-list fix (or a recorded note), and a corrected audit text. And put the scope split below to the user.

Evidence. All scratch tests are in results/20261205-p4rv-scope-alt/scr.c (local only, not in the repo), with variant diffs and logs alongside.

1. Dropping item 5 does not remove the revert. In B1 (93d8e6a0f with the re-dirty and the origblob revert both removed) and in af66ff063, the snapshot's origblob sync fails, then origblob changes its md for an unrelated reason (a resize). After reload:
   - no-extent configs: the snapshot is kept and all 4 clusters are mapped by both blobs;
   - extent configs: origblob can no longer be opened.
   That is the corruption the revert fixes, only reached later. The commit's sentence "Stock wrote the same at origblob's next md write" is accurate. The committed snapshot test also fails on B1. The other parts of the snapshot fix are older bugs that do not involve item 5: the clone frozen forever after a failed delete, the recovery assert after a crash, the use-after-free at :6848 and the stale blob list at :8293.

2. What dropping item 5 loses, shown on B0 (re-dirty removed), B1 and base; A passes both:
   - After a failed sync, a retried sync returns 0 and writes nothing, so the resize is gone after reload. A caller is told the md is on disk when it is not, which is what Q22 is about.
   - A failed md write whose root page reached the disk (one mirror leg took it) leaves the blob CLEAN while the undo releases the cluster. After a clean reload the blob fails to open with -EINVAL, so the whole lvol is lost. On A the close rewrites the md and the store stays consistent.

3. Code size of each option:
   - **A (as committed):** lib/blob +519/−43, lib/lvol +17, tests +1409/+24. Of the lib lines, about 95 are item 5, about 285 are the snapshot family, about 140 are the rest.
   - **B' (drop item 5 only):** saves about 95 lib and 180 test lines, and loses both points in 2.
   - **B (drop item 5 and the revert):** saves about 380 lib and 720 test lines, and brings back the older latent corruption, the hang, the use-after-free and the recovery assert.
   - **A plus fixes (recommended):** adds 1 line at :6848, about 10 lines at :8293, and about 170 test lines (EXP2a, EXP2b, EXP4, EXP5). Ask the user to approve the snapshot family as a plan addition, and split it into its own commit placed before item 5. All revert tests pass without item 5, so that commit can stand alone, and item 5 becomes a small decision of its own.

The deferred start of the next persist after a failure is needed with or without item 5. The two older bugs fixed along the way (the clone frozen after a failed delete; recovery deleting an unfinished snapshot that has a parent) are described correctly. Both reproduce on af66ff063 with no item 5 involved, and A fixes them. The recovery fix's crash cases have no committed test yet.

Note on the tree: I did not modify spdk-dnv-rv. I built private copies in my scratchpad against its built libs, because other agents were editing that shared tree at the same time (a modified blob_ut.c, then untracked rvs.c/ and rvx.c/). For the same reason I did not run `git checkout -- . ; git clean -fd test/`: it would have deleted their work.

## Lens: Correctness of the new revert code in 846c17cca (bs_snapshot_origblob_revert, delete_snapshot_revert_clone, clone_frozen unfreeze, bs_delete_corrupted_blob detach, blob_persist_start_next, md_root_may_be_new) and of every error path in snapshot create, clone create and snapshot delete (esnap included): what is in memory and on disk at the failure, what the revert restores, what the cleanup close writes, and what a clean or dirty reload sees.
verdict: changes_needed

### [major] lib/blob/blobstore.c: bs_snapshot_origblob_revert() (the claim that the leftover snapshot 'stays on disk as it is, and the next load removes it'), together with bs_load_replay_extent_page_cpl() and bs_load_iter()
**Problem:** Pre-existing, but the revert depends on it. After origblob's sync fails, the snapshot stays on disk with SNAPSHOT_IN_PROGRESS and origblob's extent-page numbers. The revert hands origblob back its extent pages, so the next ordinary operation can zero or reuse those pages: deleting origblob, or taking a snapshot, writing to origblob in the same 512-cluster range and deleting that snapshot. From then on a dirty load fails as a whole with -EILSEQ, because replay requires every extent page named by any root page to be valid. A clean load does not remove the leftover either: opening it fails (-EINVAL), bs_iter skips it silently, and the next crash again leaves the store unloadable. The revert makes origblob look healthy, which invites exactly these follow-up operations. The esnap variant of this path is only reachable with the new code (the parent commit SEGVs earlier).

**Evidence:** Scratch tests (sources: docs/evidence/blobstore/20261205-2200-p4-revert-review/scratch-src/rvx_tests5.c; logs under head/ and parent-af66ff063/):
- rvx_leftover_snapshot_ep_delete_dirty and rvx_leftover_snapshot_ep_snapdel_dirty: 'load rc=-84' in the nocopy_extent and copy_extent configs, on HEAD and on af66ff063.
- rvx_leftover_snapshot_ep_delete_clean_then_crash: clean load rc=0, leftover open rc=-22; after one md write and a crash, dirty load rc=-84.
- rvx_esnap_bisect1 (failed esnap snapshot, then snapshot, write, delete, dirty load): rc=-84 on HEAD; the parent SEGVs before reaching the load.
- gdb: bs_load_ctx_fail(-84) is called from bs_load_replay_extent_page_cpl (blobstore.c:5221). ctx->page is the leftover's root page, which carries the SNAPTMP and EXTSNAP xattrs, and the extent page it names is no longer valid.

**Suggested fix:** Do not leave the leftover pointing at pages origblob owns. Once origblob's reverted md is on disk (the cleanup close's write succeeded, or an explicit sync before unfreeze), clear the snapshot's cluster map and extent table (thin, no extent pages) and sync it, or delete it through the normal delete path. Keep it as it is only if origblob's resync fails. Alternatively, let recovery skip or repair the extent pages of SNAPSHOT_IN_PROGRESS / SNAPSHOT_PENDING_REMOVAL blobs instead of failing the load. Add tests for both the dirty load and the clean-load-then-crash case.

### [major] lib/blob/blobstore.c: delete_snapshot_revert_clone() ('Not undone: an extent page that both blobs had ... keeps the snapshot's clusters on disk'), delete_snapshot_update_extent_pages()
**Problem:** Pre-existing (the fixer records it as harmless), but the consequence is data corruption. When the clone and the snapshot both have an extent page in a range, the delete rewrites the clone's extent page in place with both blobs' clusters before the clone's md sync. After a failed clone sync the revert fixes only memory. After any reload the clone maps the snapshot's cluster as its own, while the snapshot (kept, its mark removed) maps it too. A write to the clone then changes the snapshot's data. Deleting the clone frees a cluster the snapshot still maps, so it can be handed out again. A later delete of the snapshot fails. The fixer's tests never give both blobs the same extent-page range (the clone has num_allocated_clusters == 0).

**Evidence:** rvx_delete_snapshot_shared_ep_clone_sync_fails (rvx_tests6.c), extent configs.
HEAD output: 'after reload: clone parent=0x100000002 clone maps cluster 1=1 (lba 256), snapshot maps it at lba 256', then 'after deleting the clone: snapshot's cluster in use=0', with 4 failed asserts:
- ut_check_no_shared_clusters
- snapshot unit no longer 0xCD after a write to the clone
- the snapshot's cluster is free
- the snapshot delete fails
af66ff063 reaches the same on-disk state after reload (plus in-memory failures).

**Suggested fix:** Record in the delete ctx which extent-page indices delete_snapshot_update_extent_pages() rewrote in place. In delete_snapshot_clone_failed(), after delete_snapshot_revert_clone(), rewrite those pages from the reverted clone map (blob_write_extent_page(clone, ep, i * SPDK_EXTENTS_PER_EP, ctx->page, ...)) before the reverted clone's md sync. Keep SNAPSHOT_PENDING_REMOVAL if any of those writes fails. Extend blob_delete_snapshot_clone_sync_fails with a clone cluster in the snapshot's extent-page range.

### [major] lib/blob/blobstore.c: delete_snapshot_update_extent_pages() ignores bserrno
**Problem:** Pre-existing. The callback of the in-place write of a shared extent page drops the error: the delete goes on, syncs the clone, deletes the snapshot and returns 0. In memory the clone maps the snapshot's cluster. On disk its extent page does not, the snapshot is gone and the clone has no parent. After a reload the snapshot data the clone read is lost, and the cluster leaks.

**Evidence:** rvx_delete_snapshot_inplace_ep_write_fails (extent configs), on both HEAD and af66ff063: 'delete with failed in-place extent page write returned 0', 'clone maps cluster 1 in memory=1, on disk=0', and after reload 'snapshot open rc=-2, clone parent=0xffffffffffffffff maps cluster 1=0'. Reading the snapshot's 0xCD through the clone fails.

**Suggested fix:** Check bserrno in delete_snapshot_update_extent_pages() and fail the delete through delete_snapshot_clone_failed(). Stash ctx->clone_back_bs_dev first, or relax the assert in the revert. Restore the extent pages already rewritten, as in the previous issue.

### [major] lib/blob/blobstore.c: bs_snapshot_newblob_sync_cpl() error branches and bs_snapshot_freeze_cpl() xattr error branches (snapshot create, new snapshot's sync fails)
**Problem:** Pre-existing, in the snapshot-create path next to the new revert. bs_snapshot_freeze_cpl() sets newblob->back_bs_dev = origblob->back_bs_dev, so both point at one bs_dev. On the error paths the snapshot is closed with that pointer still set, so blob_free(snapshot) destroys origblob's back_bs_dev. For a thin clone (blob_bs_dev of its parent) or an esnap clone, origblob then reads through freed memory and destroys it again at its close. In the bs_create_blob_bs_dev()==NULL branch origblob->back_bs_dev is already overwritten with NULL, and origblob keeps BLOB_SNAPSHOT=new id. This is the same shared-bs_dev pattern the fixer repaired in snapshot delete.

**Evidence:** rvx_snapshot_newblob_sync_fails_clone (snapshot of a thin clone; the snapshot's second root-page write fails): AddressSanitizer heap-use-after-free in all 5 configs, on HEAD and af66ff063.
- Read in bs_io_unit_to_back_dev_lba <- spdk_blob_io_read.
- Freed in blob_bs_dev_destroy_cpl <- spdk_blob_close <- blob_unref_back_bs_dev <- blob_free <- blob_close_cpl (the snapshot's close in bs_clone_snapshot_newblob_cleanup).

**Suggested fix:** In every error branch after bs_snapshot_freeze_cpl() shares the pointer, set newblob->back_bs_dev = NULL before bs_clone_snapshot_newblob_cleanup(). In the bs_create_blob_bs_dev()==NULL branch, also give origblob back its back_bs_dev and remove the BLOB_SNAPSHOT xattr just set. Add a test with a thin clone and an esnap clone as origblob.

### [major] lib/blob/blobstore.c: bs_clone_newblob_create_cpl(), bs_clone_newblob_open_cpl()
**Problem:** Pre-existing, in the clone-create error path. Both callbacks ignore bserrno. When the clone's create fails (I/O error on its root page), bs_create_blob_cpl() has already released the id. The clone path still opens that id, which returns -ENOENT and a NULL blob, then calls bs_blob_list_add(NULL): an assert in debug builds, a NULL dereference in release builds.

**Evidence:** rvx_clone_create_fails (the clone's root-page write fails): "bs_blob_list_add: Assertion `blob != NULL' failed" in all 5 configs, on HEAD and af66ff063.

**Suggested fix:** In bs_clone_newblob_create_cpl(), on bserrno != 0 call bs_clone_snapshot_origblob_cleanup(ctx, bserrno) instead of opening. Do the same in bs_clone_newblob_open_cpl() for a failed open.

### [major] lib/blob/blobstore.c: delete_snapshot_sync_snapshot_cpl() error path
**Problem:** Pre-existing. Here the clone's sync succeeded: on disk and in memory its parent is now the snapshot's parent P. Then the snapshot's last sync fails and the delete fails, but the clone lists are left as before: the snapshot's entry still lists the clone, and P's lists the snapshot. Any operation that looks the clone up in its parent's list then crashes, e.g. deleting the clone (assert in debug, NULL TAILQ_REMOVE in release). The new clone_frozen code does unfreeze the clone on this path.

**Evidence:** rvx_delete_snapshot_last_sync_fails (snapshot with a parent; its second root-page write fails), on HEAD and af66ff063.
- Output: 'clone parent_id=0x100000001 (parent 0x100000001, snap 0x100000002); clones of parent: 1 first=0x100000002; clones of snap: 1'.
- Then deleting the clone: "blob_get_snapshot_and_clone_entries: Assertion `*clone_entry != NULL' failed" in all configs.

**Suggested fix:** On this failure the snapshot keeps SNAPSHOT_PENDING_REMOVAL and the next load deletes it, since the clone's parent on disk is no longer the snapshot. So update the lists as the success path does (move the clone entry to the parent's list, drop the snapshot's entry), or complete the delete instead of failing it.

### [minor] lib/blob/blobstore.c: bs_load_replay_md_parse_page() (dirty-load cluster accounting)
**Problem:** Pre-existing. Replay decrements bs->num_free_clusters for every mapping, even when the cluster's bit is already set. A failed snapshot always leaves the leftover sharing origblob's clusters on disk, so after a dirty load spdk_bs_free_cluster_count() is lower than the used-cluster bitmap by the number of shared clusters. It stays wrong until a clean load; the error is on the safe side (more ENOSPC, wrong free-space reports).

**Evidence:** rvx_retry_debug2 (failed snapshot, snapshot again, dirty load): bitmap used = {0,1,2} of 64, but free=59 instead of 61. rvx_retry_after_revert: free 57 vs 60. The parse code at blobstore.c:~4950/4987 does spdk_bit_array_set(...) and then bs->num_free_clusters-- unconditionally.

**Suggested fix:** Decrement only when spdk_bit_array_get(ctx->used_clusters, idx) was clear, or recompute num_free_clusters from the bitmap after replay.

### Recommendation
The new revert code held up wherever I tested it directly, with ASAN, UBSAN and LeakSanitizer on HEAD 93d8e6a0f; I found no problem it introduces. These scratch tests pass:
- A failed delete (clone sync) and a failed snapshot (origblob sync) each retried without a reload, with and without a parent snapshot, then a dirty load. Parents, clone lists, data and cluster maps are all right. The only failed assert is the pre-existing free-count error.
- The clone closed before the delete, so the delete loads a second instance of the snapshot: no collision in open_blobs, and a retry plus reload works.
- Double failure (the clone's sync and the reverted clone's resync both fail): reload keeps the snapshot without its mark and with no shared cluster.
- After a failed delete, the snapshot has open_ref 1 and is md_ro and CLEAN; the clone has frozen_refcnt 0, locked false, open_ref 1. A failed snapshot leaves the clone unfrozen and unlocked.
- Esnap: a failed snapshot and a failed delete each retried without a reload. Every assert passes before the final dirty load; that load fails only in the extent configs, which is issue 1.
- bs_delete_corrupted_blob's detach and the clone_frozen unfreeze are right on every path I traced. blob_persist_start_next adds no hazard that the success path does not already have. md_root_may_be_new is read only by bs_create_blob_cpl, so its stickiness matters only to patch 5.

Changes are needed for two reasons tied to the revert's own contract, issues 1 and 2:
- The leftover IN_PROGRESS snapshot is not 'removed by the next load' once origblob's extent pages are freed or reused. One failed snapshot plus a volume delete, or a snapshot-write-delete cycle, makes every later dirty load fail with -EILSEQ, and clean loads do not clear it.
- The in-place extent-page rewrite the fixer left undone ('Not undone') makes the clone and the snapshot share clusters after reload, which corrupts the snapshot and frees its cluster when the clone is deleted.

Issues 3 to 7 are pre-existing bugs in nearby snapshot, clone and delete error paths, all reproduced the same way on af66ff063:
- a swallowed extent-page write error in delete snapshot, which loses data;
- a use-after-free of the shared back_bs_dev when the new snapshot's sync fails;
- a NULL dereference when a clone create fails;
- clone-list corruption when the snapshot's last sync fails;
- a dirty-load free-count error.

Fix them in this series or record them as findings for later patches.

Evidence is in docs/evidence/blobstore/20261205-2200-p4-revert-review/: logs under head/ and parent-af66ff063/, scratch sources plus inject.py and run.sh under scratch-src/, and stale logs from a first aborted run under first-run-aborted/. The scratch tests were built as separate binaries in untracked directories, and I have removed them. spdk-dnv-rv is clean at 93d8e6a0f (git status empty).

Note for the orchestrator: another agent was working in spdk-dnv-rv at the same time. It had an uncommitted scratch test (rv_free_landed_fail_loses_write) in blob_ut.c and ran 'git clean -fd test/', which deleted my scratch sources once; I recreated them. It has since restored blob_ut.c and rebuilt blob_ut (the binary no longer contains its test). Do not give two agents the same review tree at once.

