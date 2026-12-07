# Patch 13: Gerrit 29523 PS2, strict checks during unclean recovery (plan 6.14)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`. Commit `994fb37a2` "blob: validate metadata during dirty recovery"
(author David Cheng, Signed-off-by and Change-Id kept). It sits on top of `46b409cb9` (P12c).

## Apply

`git am -3 blobstore/docs/upstream/29523-ps2.patch`:
- `lib/blob/blobstore.c`: the 3-way merge was clean. The diff it made has the same +/- lines as the upstream
  patch (checked line by line). The dnv patches touch nothing in the `bs_load_*` replay functions that 29523
  changes. P9a's `ctx->mask = NULL` in `bs_load_grow_used_clusters_write_cpl` already fits the new
  `bs_load_ctx_fail()`, which frees `page`, `extent_pages` and `extent_page_num` as well.
- `test/unit/lib/blob/blob.c/blob_ut.c`: there were 2 conflicts, both caused by misplacement only. git lined up the
  new test block with P11's `bs_abandon_zero_on_alloc()`, and the `clean == 0` hunk of `bs_version` with
  `bs_cluster_sz`. Fix: take HEAD's file and apply the upstream test hunks with `patch -p5`. All 6 hunks
  went to the right places: the new tests come just before `blob_flags()`, the `clean == 0` assert goes in
  `bs_version`, the two cluster-count asserts go in the snapshot power-failure tests, and the registrations go
  next to `bs_load_error` and `blob_batch_read_error` (hunk 5 needed fuzz 1 because P11's tests were
  registered after `bs_unload`). The committed diff has the same added lines as upstream.
- The message ends with "Conflicts resolved against the dnv patch series: test/unit/lib/blob/blob.c/blob_ut.c",
  added as the last line of the trailer block, so `git interpret-trailers --parse` still finds
  Signed-off-by and Change-Id.
- `git merge-tree` simulating a cherry-pick of the commit onto `dnv/p4fix` gives no conflicts.

## Red

Not applicable: this is a carried upstream patch (plan 6.14).

## Green

Full `make -j28` passed with no warnings. Output of `unit4.sh` after the commit (`final/summary.txt` (local only, not in the repo)):

    blob_ut rc=0 tests: 785/785 ran, 785 passed, 0 failed
    lvol_ut rc=0 tests: 50/50 ran, 50 passed, 0 failed
    vbdev_lvol_ut rc=0 tests: 41/41 ran, 41 passed, 0 failed
    blob_bdev_ut rc=0 tests: 8/8 ran, 8 passed, 0 failed

The 8 new tests pass in all 5 device configurations (40 runs): bs_load_blobid_mask_read_failure,
bs_load_pool_nomem, blob_dirty_recovery_pool_nomem, blob_dirty_recovery_multiple_extent_pages,
blob_dirty_recovery_invalid_extents, blob_dirty_recovery_force_write_failure,
blob_dirty_recovery_reserved_cluster and blob_dirty_recovery_corrupt_chain. The logs contain no ASAN or UBSAN reports.

## Finding: 29523 makes a crash during a blob delete fatal to the whole store

`spdk_bs_delete_blob` → `blob_persist` with `active.num_pages == 0` → `blob_persist_zero_pages()` zeroes
the chain pages and the root page **in one batch**, so the writes run concurrently. A crash can leave the root
intact and a chain page already zeroed. Stock recovery stops the chain at the zeroed page, and the store
loads: the half-deleted blob fails its CRC on open and the iterator skips it. With 29523 that page is "an
invalid page referenced by a live chain", so **the whole store load fails with -EILSEQ**. force_recover does not
help, because it uses the same replay.

A throwaway experiment, not committed (`exp_delete_crash_test.c` (local only, not in the repo), inserted with `exp_insert.py` (local only, not in the repo) before
`blob_flags`, suite `blob_bs_nocopy_extent`), does the following. It builds a blob with a 2-page chain (one
large xattr, as in `blob_dirty_recovery_corrupt_chain`). It deletes the blob with
`write_zero_threshold = 2`, so the chain page's Write Zeroes lands and the root's does not. Then it runs a dirty load.

With 29523 (`994fb37a2`):

    delete rc=-5
    root page: id=0x100000000 seq=0 next=2 crc_ok=1
    chain page 2: id=0x0 seq=0 crc_ok=0
    dirty load rc=-84 bs=(nil)

Without it (`46b409cb9`, the same test on HEAD~1's blobstore.c and blob_ut.c):

    delete rc=-5
    root page: id=0x100000000 seq=0 next=2 crc_ok=1
    chain page 2: id=0x0 seq=0 crc_ok=0
    blob_load_cpl: *ERROR*: Metadata page 2 crc mismatch for blobid 0x100000000
    dirty load rc=0 bs=0x...
    open deleted blob rc=-22

This affects lvols in practice. An extent-table entry is 8 bytes, so a chain page holds about 500 of them.
Every allocated extent page (512 clusters) is one entry. An lvol therefore needs a second chain page once
about 500 ranges are allocated: roughly 1 TiB written at 4 MiB clusters, or 256 GiB at 1 MiB clusters.
Fragmented thin lvols and many xattrs reach that sooner. Deleting such an lvol, then a kill -9 or reset
that lands between the two zeroes, gives a store that cannot be taken over.

A possible fix, not done here because it would add a patch: on delete, zero the root page first, and zero
the chain pages only after that write completes. A crash then leaves only unreferenced chain pages
(sequence_num != 0), which recovery already ignores. Normal persists are already safe: they write the chain,
then the root, then zero the old pages.

The rest of 29523 was checked against the crash states the series can produce: create (chain, then root),
resize/rewrite (old chain pages zeroed after the new root), extent page insert (29556: extent page written
before the chain refers to it), and snapshot create/delete (a cluster shared by two blobs is now counted
once; a shared extent page has no "already claimed" check). None of these leaves a state that 29523
rejects. Extent pages of a deleted blob are zeroed only after the root and chain zeroes finish.

## Fixer pass (after the three reviews)

Commit `994fb37a2` is **unchanged**: it stays identical to upstream 29523 PS2. Nothing was committed. The worktree
is clean. After `make -j28` (no-op), `unit4.sh` exits 0 (`fixer-unit4/summary.txt` (local only, not in the repo)): blob_ut 785/785, lvol_ut 50/50,
vbdev_lvol_ut 41/41, blob_bdev_ut 8/8.

### Major (all three reviews): an interrupted delete makes the dirty load fail. Confirmed; needs the user

Confirmed by reading the code and with a new unit test. `blob_persist_zero_pages()` puts the chain-page Write Zeroes
and the root-page Write Zeroes in one batch, and the UT device applies them in submission order: chain pages
first, root last. The instrumented run (`fixer/red-parent/thresholds_nocopy_noextent.txt` (local only, not in the repo), a blob with 3 md pages)
shows the half-deleted states: general_threshold 5 and 6 leave the root valid with chain page 1 (or pages 1 and 2)
zeroed. 29523 rejects that state with -EILSEQ, and `force_recover` only forces the same replay
(`blobstore.c` `ctx->force_recover` in the "replay?" test). Fixing it needs a new patch, so the patch list changes
(plan 0.3). That is the user's call: **needs_user**.

To make the decision concrete, a draft fix was prepared. It is not committed anywhere:
- `fixer/draft_13a.diff`: the patch against HEAD (`git apply --check` passes on the worktree). It also applies with
  `patch -p1` (offsets only) on HEAD~1 (`46b409cb9`, so it could go before 29523) and on `dnv/p4fix`.
- `fixer/draft_13a_msg.txt`: the commit message (subject `lib/blob: zero a deleted blob's root md page before its
  other md pages`).
- Code: new `blob_persist_zero_root_page()` zeroes the root page alone (`bs_sequence_write_zeroes_dev`), and its
  completion runs `blob_persist_zero_pages()`, which now zeroes only `clean.pages[1..]`. Both delete entry points
  (`blob_persist_start()` and the `active.num_pages == 0` branch of `blob_persist_write_page_root()`) call it.
  `blob_persist_zero_pages_cpl()` and the P4 `md_step` lines are not touched. A delete never sets `md_step`.
- Test `blob_delete_md_chain_power_failure` (`fixer/draft_13a_test.c`, registered in `suite` after
  `blob_delete_snapshot_power_failure`): a blob whose large xattr pushes its clusters to further md pages. It is
  deleted with general_threshold 1, 2, ... until the delete succeeds, with a dirty load each time. Each load must
  succeed, and the blob must be either whole (4 clusters and the xattr, only when the delete failed) or gone
  (-ENOENT, 0 md pages claimed, all clusters free).
  - Red on HEAD `994fb37a2` (`fixer/red-head/` (local only, not in the repo)): all 5 configs fail in `ut_bs_dirty_load` (load fails, bs NULL).
  - Red on HEAD~1 `46b409cb9`, without 29523 (`fixer/red-parent/` (local only, not in the repo)): all 5 configs fail. The half-deleted blob opens
    with -EINVAL, and its root md page stays claimed: stock leaks the page and blob id for good. So the test is red
    without 29523 too, and 13a can go before 29523.
  - Green with the fix on HEAD and on HEAD~1, in all 5 configs (`fixer/green-fix-on-*` (local only, not in the repo)). The full overlay blob_ut
    passes: 790/790 on HEAD (785 + 5) and 750/750 on HEAD~1, with no ASAN or UBSAN reports.
  - The overlay builds compile blob_ut against scratch copies of lib/blob (`fixer/build_dir.sh` (local only, not in the repo), linking the
    worktree's other libs). The worktree was not modified.

### Minor (tests review): blob_dirty_recovery_multiple_extent_pages is coverage only. Confirmed; no change

HEAD~1 reads each extent page into `&ctx->extent_pages[i]`, a 4 KiB stride, with md_page_size-long reads. 29523's
`bs_load_md_page_at()` uses the md_page_size stride. With 16 KiB md pages the parent's reads overlap. Page i's
header is clobbered only if read i-1 completes after read i, and the UT device completes in order, so the
test passes on the parent (the reviewer's `parent_red_run2.txt`). The carried commit stays as upstream wrote it.
A guard would need a reordering dev->read wrapper in a later dnv test.

### Minor (plan review): the implementer's "P4 does not touch blob_persist_zero_pages" was wrong. Corrected

P4 (both `dnv/p4-old` in this tree and `dnv/p4fix`) sets `md_step = BLOB_PERSIST_MD_ROOT_SUBMITTED` in
`blob_persist_write_page_root()` and moves it to `OLD_RELEASED` in `blob_persist_zero_pages_cpl()`. This does not
affect `994fb37a2`. The draft 13a stays clear of both lines. The text of the three functions it changes is
identical in `dnv/p4fix` (diffed), and the draft applies there.

### Nit (tests review): the other new -EILSEQ branches are untested. Verified by experiment; not committed

`fixer/exp_chain_checks.c` (local only, not in the repo) (not committed; output in `fixer/exp-chain-checks/` (local only, not in the repo)) corrupts a 2+-page chain in 5 ways,
recomputing the CRC each time: chain page id from another blob, wrong sequence_num, root `next` >= md_len, root
`next` pointing at an already-claimed page (itself), and extent-table page_idx >= md_len (extent configs only).
Every case gives a dirty load with rc=-84, bs NULL and no writes, in all 5 configs. These tests were not added to
the carried commit, which stays identical to upstream. If wanted, they can go with 13a's tests or into a later
dnv test commit.
