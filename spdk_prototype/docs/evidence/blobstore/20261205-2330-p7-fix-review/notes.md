# Patch 7 review fixes (plan 6.8)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`. Desktop unit tests only; no SPDK app was started and the VM was not touched.

Commits after the fix (amended with `--fixup` plus autosquash on base 4f2834e59, then the 7a and 7c messages were reworded):

| Layer | Before | After | Subject |
|---|---|---|---|
| 7a | bdc042275 | e90ed9a09 | lib/blob: optionally zero a thin cluster before mapping it |
| 7b | a35a0a0ec | 47cd76f70 | lib/lvol: pass zero_on_alloc to the blobstore (content unchanged) |
| 7c | 855eff6df | ae2c60cbf | bdev/lvol: add bdev_lvol_set_options with zero_on_allocate |

## Issues and what was done

1. **json_config regression (major; correctness and plan-compliance lenses): fixed in 7c.** `bdev_lvol_set_options` was added to `global_rpcs` in `test/json_config/config_filter.py`, next to `bdev_raid_set_options`, as upstream f39350beb did for raid.
   - Before the change, a config with bdev_set_options, bdev_lvol_set_options and bdev_wait_for_examine, piped through `delete_global_parameters | check_empty`, printed "Config not empty" and exited 1.
   - After the change it exits 0.
   - `clear_config.py` does not crash on the entry: `get_bdev_name` returns None and there is no delete method.
2. **set_parent after the shortcut (minor): documented, not refused.**
   - The note is in `include/spdk/blob.h` (zero_on_alloc), `changelog.d/blob/zero_on_alloc.md`, `doc/lvol.md` (Zero on allocate section) and `changelog.d/lvol/bdev_lvol_set_options.md`.
   - It says: the range stays unallocated, as after an unmap. If a parent is attached or replaced later (`spdk_bs_blob_set_parent()`, `spdk_bs_blob_set_external_parent()`, i.e. RPCs `bdev_lvol_set_parent`, `bdev_lvol_set_parent_bdev`), the range reads the new parent's data.
   - Checked that stock unmap of a whole cluster of a thin blob backed by the zeroes device frees the cluster (`blob_request_submit_op_single`, `SPDK_BLOB_UNMAP`), so "as after an unmap" is accurate.
   - Refusing set_parent on a zero_on_alloc store would change lib/blob's set_parent paths, which is outside the plan's patch 7 scope. The user can still ask for it.
3. **Guard only covered the allocation at the head (nit): fixed in 7a.**
   - Condition 4 of the shortcut is now `TAILQ_EMPTY(&ch->need_cluster_alloc)`, which includes 29556's `alloc_blob/alloc_cluster_num` case.
   - Queued Write Zeroes ops are re-executed through `spdk_blob_io_write_zeroes()` (`bs_user_op_execute`) and decided again, so they still never allocate when the shortcut applies.
   - New case in `blob_write_zeroes_unallocated_noop`, on the clone: a write to cluster 1 (allocating), then a write to cluster 3 (queued), then a Write Zeroes to the same unit of cluster 3. The unit must read 0.
   - `red-guard.log` (local only, not in the repo): with the old guard the case fails in all 5 configs. The Write Zeroes completes inline (`wz3.calls == 0` fails) and the unit reads 0x5F.
   - `mutations.log` (local only, not in the repo) M-a: with no guard at all, both ordering cases fail.
4. **Weak clone assertion (nit): fixed.**
   - Before the snapshot, unit `2*cluster_io+1` gets 0x5B. The clone reads 0x5B there before its Write Zeroes and 0 after it, and the neighbouring copied unit keeps 0x5D.
   - `mutations.log` (local only, not in the repo) M-b: if a Write Zeroes to an allocated cluster of a clone is dropped, the clone read-back fails (and so does the new wz3 case).
5. **Device left full of 0xA5 (nit): fixed.** `ut_zoa_bs_unload` now runs `memset(g_dev_buffer, 0, DEV_BUFFER_SIZE)` after the unload. Every new test, including `bs_opts_zero_on_alloc`, ends through it.
6. **Red logs from earlier test sources (nit): re-recorded.**
   - `red-7a-final.log` (local only, not in the repo): the final tests, run with the zeroing branch and the shortcut disabled (option field and `bs_alloc` plumbing kept). In all 5 configs `bs_opts_zero_on_alloc` passes and the other 5 tests fail.
   - `red-7b-final.log` (local only, not in the repo): the final lvol_ut, run with the two plumbing lines removed. `lvs_init_zero_on_alloc` and `lvs_load_zero_on_alloc` fail.

## Green

- `unit-head/` (local only, not in the repo): the working tree with all fixes, before committing. 685/40/24/8.
- After the rebase, each commit was checked out, built (`make-7a.log` (local only, not in the repo), `make-7b.log` (local only, not in the repo), `make-7c.log` (local only, not in the repo); all rc 0) and run with unit4.sh:
  - `unit-7a/` (local only, not in the repo): blob_ut 685/685, lvol_ut 38/38, vbdev_lvol_ut 23/23, blob_bdev_ut 8/8.
  - `unit-7b/` (local only, not in the repo): 685/685, 40/40, 23/23, 8/8.
  - `unit-7c/` (local only, not in the repo) (branch tip ae2c60cbf): 685/685, 40/40, 24/24, 8/8.
  - No ASAN or UBSAN output in any of them.
- `genrpc.py --schema schema/schema.yaml` passes, `rpc.py bdev_lvol_set_options --help` works, and `bash -n test/lvol/dnv/options_config.sh` passes.
- F1 and F11 have not been run (they need the VM).
