# Patch 13 (29523 PS2) review, TESTS lens. Reviewer only; no code changes.

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Commit reviewed: 994fb37a2 (parent 46b409cb9).

- The committed diff has exactly the same +/- line multiset as blobstore/docs/upstream/29523-ps2.patch for both files.
  With line numbers stripped, the blobstore.c and blob_ut.c hunks differ only in context lines. Registrations
  use the same suites as upstream.
- HEAD after a full make -j28 rebuild: unit4.sh exit 0 (summary.txt (local only, not in the repo)): blob_ut 785/785, lvol_ut 50/50,
  vbdev_lvol_ut 41/41, blob_bdev_ut 8/8, 0 sanitizer reports.
- Isolated runs (isolated.txt (local only, not in the repo)): 11 new/changed tests x 5 configs x 3 runs = 165 runs, all rc=0 with no sanitizer output.
- Red on parent: HEAD's blob_ut.c built against 46b409cb9:lib/blob in the scratchpad (parent_red_run*.txt (local only, not in the repo);
  rc=124 = hang killed by timeout, rc=134 = assert abort):
  - bs_load_blobid_mask_read_failure: abort, assert ctx->mask->type == USED_BLOBIDS (the read error is unchecked);
  - bs_load_pool_nomem, blob_dirty_recovery_pool_nomem: the dev is never destroyed, then a hang;
  - blob_dirty_recovery_invalid_extents: 6 failed asserts (parse_page accepts truncated or out-of-range extents);
  - blob_dirty_recovery_force_write_failure: super->clean stays 1, and the next load trusts the stale masks;
  - blob_dirty_recovery_reserved_cluster, _corrupt_chain: the load succeeds instead of failing with -EILSEQ;
  - bs_version clean==0, and the cluster-count asserts in both snapshot power-failure tests: fail as expected;
  - blob_dirty_recovery_multiple_extent_pages: PASSES on the parent in all 5 configs (coverage only, not a guard).
- The implementer's delete-crash experiment, reproduced: the dirty load gives -84 on HEAD, while the parent gives rc=0
  and the open fails with -22. Same result in both the nocopy_noextent and nocopy_extent_16k_phys configs.
