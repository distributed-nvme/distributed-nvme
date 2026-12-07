# Patch 7: zero-on-allocate and the Write Zeroes shortcut (plan 6.8)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`. Desktop unit tests only (debug+ASAN+UBSAN); no SPDK app was started.

## Commits

| Layer | Commit | Subject |
|---|---|---|
| 7a | bdc042275 | lib/blob: optionally zero a thin cluster before mapping it |
| 7b | a35a0a0ec | lib/lvol: pass zero_on_alloc to the blobstore |
| 7c | 855eff6df | bdev/lvol: add bdev_lvol_set_options with zero_on_allocate |

F11 `test/lvol/dnv/options_config.sh` is part of 7c (checked with `bash -n`; not run, since the VM is the orchestrator's).

## Red evidence

- `red-7a.log` (local only, not in the repo): the 6 new blob_ut tests in all 5 configs, run with only the option field and `bs_alloc` plumbing in place (no behavior). `bs_opts_zero_on_alloc` passes, as expected: it tests only the plumbing. The other 5 fail in every config, for the reasons the patch fixes:
  - `blob_zero_on_alloc_thin`: 0xA5 is visible in the rest of the new cluster, and there are no zeroing bytes (6 failures, all in the `zero_on_alloc=true` half; the `false` half passes);
  - `blob_zero_on_alloc_clone_empty_parent`: the cluster with an empty parent is not zeroed;
  - `blob_zero_on_alloc_write_zeroes_fails_releases`: no zeroing IO, so the write succeeds and nothing fails;
  - `blob_zero_on_alloc_two_threads`: old bytes visible, and the byte count lacks 2 zeroings;
  - `blob_write_zeroes_unallocated_noop`: the Write Zeroes allocates clusters and writes.
- `red-7b.log` (local only, not in the repo): the lvol_ut tests run with the `spdk_lvs_opts` field but without the plumbing. `lvs_init_zero_on_alloc` and `lvs_load_zero_on_alloc` fail: the blobstore always got false.
- `red-7c-mutations.log` (local only, not in the repo): `ut_lvol_set_opts` needs the new API, so it cannot run before 7c. Instead it ran against two mutations:
  - without the two lines that apply the option, the init/load flag asserts fail;
  - without the `g_lvs_inflight` counting, the in-flight asserts and refusals fail.
- `guard-removed.log` (local only, not in the repo): with the `ch->alloc_blob/alloc_cluster_num` check removed from the shortcut, `blob_write_zeroes_unallocated_noop` fails. The Write Zeroes completes inline, ahead of the write it should follow, and the unit reads 0x5E instead of zeros. This shows the test exercises the 4th condition.
- `green-7a-new-first-try.log` (local only, not in the repo): the first green attempt. `blob_write_zeroes_unallocated_noop` failed in 4 configs because of a bug in the test: `2*cluster_io+5` fell into cluster 3 when a cluster is only 4 units. The offset was fixed to `+1`.

## Green

- `unit-7a/summary.txt` (local only, not in the repo), `unit-7b/summary.txt` (local only, not in the repo), `unit-7c/summary.txt` (local only, not in the repo): `unit4.sh` was run at each commit's tree, before committing. Final (7c):
  - blob_ut 685/685 (655 before, plus 6 tests x 5 configs);
  - lvol_ut 40/40;
  - vbdev_lvol_ut 24/24;
  - blob_bdev_ut 8/8.

  No ASAN or UBSAN output.
- `green-new-tests.log` (local only, not in the repo): every new test at HEAD (blob_ut x 5 configs, lvol_ut, vbdev_lvol_ut). All pass.
- The `scripts/genrpc.py --schema schema/schema.yaml` lints pass. `--doc` renders the new section. `scripts/rpc.py bdev_lvol_set_options --help` works.

## Decisions and notes

- **A failed zeroing write reverts directly; no clear.** It calls `blob_insert_cluster_revert()` and then finishes the sequence with the error (`blob_zero_cluster_cpl`). Since patch 5, the copy path's error branch clears the cluster first (`blob_insert_cluster_clear`, `copy_bserrno`), because a failed copy may have put a parent's data in the cluster. A failed zeroing put only zeros there, maybe partly, so no blob's data is in the cluster. A clear would be one more IO to a device that just failed one, and the next thin allocation zeroes the cluster again. The test checks that the cluster's 0xA5 is untouched after the failure, which pins "no clear". This matches the read-failure branch of `blob_write_copy`.
- **The zeroing completion** is `blob_zero_cluster_cpl`, a thin wrapper. On error it reverts as above; on success it calls `blob_write_copy_cpl(seq, ctx, 0)`, the copy path's completion, which recomputes the cluster and starts the insert.
- **Write Zeroes shortcut.** It is in `blob_request_submit_op_single`, in the unallocated branch, with all four conditions:
  1. zero_on_alloc is on;
  2. the blob is thin;
  3. the back device reads the whole cluster as zeros, and the range is valid (the same calls, in the same order, as `bs_allocate_and_copy_cluster`);
  4. this channel is not allocating this very cluster (`ch->alloc_blob == blob && ch->alloc_cluster_num == cluster`).
- **Other submit paths.** `blob_request_submit_rw_iov` (readv/writev) handles reads and writes only. Frozen or queued Write Zeroes ops are re-executed through `spdk_blob_io_write_zeroes()` and come back to `_single`. So no other path can carry WRITE_ZEROES.
- **The degraded esnap back device** (`bs_dev_degraded_*`) asserts in `is_range_valid`/`is_zeroes`. The allocation path already calls these for any write to such a blob, so the shortcut adds no new exposure. Degraded lvols have no bdev.
- **Inflate** of a thin blob allocates through the same no-copy branch, so those clusters are zeroed too. This is documented and tested in `blob_zero_on_alloc_thin`.
- **ut_hold_io** was not extended: no test needed to hold the zeroing IO.
- **g_lvs_inflight** is decremented at the single exit of `_vbdev_lvs_create_cb()` and of `_vbdev_lvs_examine_cb()`, and also when `spdk_lvs_init()` fails synchronously. The examine increment is placed just before `action()`, so the earlier exits never start a load. If a store loaded but could not be claimed or calloc'ed, that callback starts its unload. The count is not held until that unload completes: the store serves no IO, and a stock `spdk_lvs_unload()` that fails with -ENOMEM never calls back, so holding the count would leak it.
- **F1 (`zero_on_alloc.sh`)** sets `DNV_LVOL_OPTS="--zero-on-allocate"`, which `dnv_start_cn` applies before `framework_start_init` when `bdev_lvol_set_options` exists. The method and flag names match, so F1 needs no change.

## Deviations from the plan

- **changelog.d.** v26.09 has no `changelog.d/` (upstream master introduced it later), and its `.gitignore` entry `*.d` matches that directory. The fragments are `changelog.d/blob/zero_on_alloc.md` (7a), `changelog.d/lvol/zero_on_alloc.md` (7b) and `changelog.d/lvol/bdev_lvol_set_options.md` (7c), added with `git add -f`. The plan named one fragment, in 7c; 7a and 7b also change public structs, so each carries its own.
- **Extra tests** not in the plan's list:
  - `bs_opts_zero_on_alloc`: the 88-byte `opts_size` ABI, and that the option is not on disk;
  - an inflate check in `blob_zero_on_alloc_thin`;
  - the "same channel is allocating" ordering case in `blob_write_zeroes_unallocated_noop`;
  - an `opts_size` boundary at `zero_on_alloc` added to `lvs_init_short_opts`;
  - load-in-flight and failure-path checks in `ut_lvol_set_opts`.
- **F11** has one case more than plan 5 F11: `examine_load`. The CN is restarted from the saved config and the store is loaded by examine; a new thin lvol's first write must then leave zeros, which exercises the load path with the replayed option. In the plan's step 5 the store has been "loaded"; here it is first created (`old_bytes`), then loaded by examine (`examine_load`) before the refusal case.
- **RPC decode errors.** A decode failure answers -EINVAL / "Invalid argument", following the rule for new RPCs (negative errno code). It does not use stock's -32602 or -32603 text.
- **CLI output.** `bdev_lvol_set_options` prints nothing on success, like `bdev_set_options` and `bdev_raid_set_options`; rpc.py exits non-zero on an error.

## Concerns

- The functional tests (F1 with the option on, F11) have not run; the orchestrator runs them in the VM.
- `spdk_lvs_grow()` (offline grow) loads with the option off, as the plan says. No module calls it.
- Thick lvols are still not zeroed (Q24.3, documented).

## Review fixes (2026-12-05, after three review lenses)

The commits were amended. The new hashes are 7a `e90ed9a09`, 7b `47cd76f70` and 7c `ae2c60cbf`; the old hashes above are superseded. Logs are in `../20261205-2330-p7-fix-review/` (see its notes.md).

- **7c: `bdev_lvol_set_options` is added to `global_rpcs` in `test/json_config/config_filter.py`** (major, from the correctness and plan-compliance lenses). `vbdev_lvol_config_json` writes the entry in every save_config, and the lvol module is linked into every spdk_tgt. Without this, `json_config.sh`'s `json_config_clear` always found the entry left over and failed. This is what upstream did for `bdev_raid_set_options`. Checked: a config holding the entry fails `delete_global_parameters | check_empty` before the change and passes after it.
- **7a: shortcut guard strengthened (nit).** Condition 4 is now "this channel has no allocation in flight" (`need_cluster_alloc` empty) instead of `ch->alloc_blob == blob && ch->alloc_cluster_num == cluster`. The new check includes the old case and also covers this one: a write to the cluster that waits behind the allocation of another cluster on the same channel. With the old check, a Write Zeroes sent after that write completed inline and was then overwritten by it. Stock queues every op for an unallocated cluster behind an allocation in flight on its channel, so the Write Zeroes waits no longer than before. It is decided again when re-executed and still never allocates. This deviates from the plan's literal condition (it is stronger). New test case in `blob_write_zeroes_unallocated_noop`. It is red with the old guard in all 5 configs (`red-guard.log`: `wz3.calls == 0`, and the unit reads 0x5F).
- **7a/7c: documented that a range the shortcut leaves unallocated shows a parent attached later** (minor). This covers `spdk_bs_blob_set_parent()`/`spdk_bs_blob_set_external_parent()`, i.e. `bdev_lvol_set_parent`/`bdev_lvol_set_parent_bdev`. It is the same as after an unmap, which frees a whole cluster of a parentless thin blob. The note is in blob.h, changelog.d/blob, doc/lvol.md and changelog.d/lvol. set_parent is not refused, which would be a design change outside the plan; see the fix-review notes.
- **Test nits.** The clone part of `blob_write_zeroes_unallocated_noop` now zeroes a unit that holds 0x5B in the snapshot, so "zeros" is really shown (mutation M-b in `mutations.log`). `ut_zoa_bs_unload` clears `g_dev_buffer`, so later tests of the suite kind see a clean device.
- **Red logs re-recorded against the final test sources** (`red-7a-final.log`, `red-7b-final.log`). The red logs above (`red-7a.log` (local only, not in the repo), `red-7b.log` (local only, not in the repo), `guard-removed.log` (local only, not in the repo)) were recorded against an earlier version of the tests. Results are the same: in 7a, `bs_opts_zero_on_alloc` passes and the other 5 tests fail in all 5 configs; in 7b, `lvs_init_zero_on_alloc` and `lvs_load_zero_on_alloc` fail.
- **Green.** Each commit was checked out, built with `make -j28` and run with unit4.sh. 7a: 685/38/23/8. 7b: 685/40/23/8. 7c: 685/40/24/8. All passed, with no ASAN or UBSAN output. genrpc lints pass, `rpc.py bdev_lvol_set_options --help` works, and options_config.sh passes `bash -n`.
