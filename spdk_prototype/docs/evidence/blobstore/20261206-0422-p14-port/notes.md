# Patch 14 ported onto dnv/rebased (final patch 12) - plan 6.15

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

> **Correction after reviews A and B** (fixer pass:
> `../20261206-0514-p14-port-fix/notes.md`). The commit hashes below are superseded:
> 14b = a455c722c, 14c = 8b153123a, 14d = 707d89abe. 14a cb8696ecf is unchanged. Backup of
> this port's state: branch `dnv/rebased-pre-p14fix` = 4c4775b77.
>
> - The hot-remove "fix" (semantic change 1 below) handled a state SPDK cannot reach. The load's
>   descriptor of the base is open for writing during the whole load. A create's
>   read-many-write-one claim fails while it is open, and a load cannot open a claimed bdev for
>   writing. So no other store of the module is ever on the bdev of a load in progress. The claim
>   below that "`bdev_lvol_create_lvstore` can claim a base whose load is already in its lib/lvol
>   phase" is false; only the unit-test stub claim, which ignores descriptors, allowed it.
>   `vbdev_lvs_hotremove_cb()` is back to plan 14b item 2 (set `remove_pending` and return), and
>   `ut_lvol_hotremove_load_other_store` is removed. The "Red" section's first two items no longer
>   apply.
> - The real races were creates. A hot-remove during a create's `spdk_lvs_init()` was lost (stock),
>   and a create during a load wrote over the store being loaded (stock, listed under known gaps
>   below). 14b now tracks creates in progress:
>   - a hot-remove during a create unloads the new store and fails the create with -ENODEV;
>   - a create on a bdev with a load or another create in progress gets -EBUSY;
>   - examine skips such a bdev;
>   - 14c: the load RPC gets -EBUSY on such a bdev.
> - Docs (14c, 14d): unload's -ENODEV does not prove the bdev free (a removal still in progress, or
>   a load that has not read the store yet). Load's -EEXIST includes stores being removed.
> - VM tests: F10 failing_base now requires -5. The new F10 case `abandon_quiesced` checks that the
>   abandon unload itself writes nothing. F9 requires the load RPC's -19 answer.

Tree: `spdk-dnv-rv`, branch `dnv/rebased`. Before the port it ended at f3976ebd8 (29523, on top of the
final patch 12: ca0e70652, b63f23418, a77fba51d). Backup branch `dnv/rebased-pre14` = f3976ebd8.
Source: `dnv/wip` 994fb37a2..783aebfdb (old base: patch 12 c1bac3e1b, 9c02d93f4, 46b409cb9). Old notes:
`../20261206-0314-p14-load-unload/notes.md`. I worked on the desktop only, ran no SPDK application, and
did not touch `spdk-dnv-wt` or `spdk-dnv`.

| New | Old (dnv/wip) | Subject | Port |
|---|---|---|---|
| cb8696ecf | 1ee42658c | lib/lvol: add force_recover to spdk_lvs_opts (14a) | clean, identical (range-diff `=`) |
| bdd5f71a6 | fb84777f0 | bdev/lvol: track loads in progress; a base removed during a load is unloaded (14b) | test conflict; module auto-merged plus one fix; tests and message updated |
| aac83f904 | ad9cbd9df | bdev/lvol: add bdev_lvol_load_lvstore (14c) | test-file conflict, only with the tests the port added to 14b; content identical |
| 4c4775b77 | 783aebfdb | bdev/lvol: add bdev_lvol_unload_lvstore (14d, includes F10) | clean, identical (range-diff `=`) |

Files: `patches/` (local only, not in the repo) (git format-patch), `range-diff.txt` (local only, not in the repo) (`git range-diff 994fb37a2..783aebfdb
f3976ebd8..4c4775b77`), `14b-red.log` (local only, not in the repo), `unit_each/` (local only, not in the repo) and `unit_each.out` (local only, not in the repo) (green per commit),
`green-cli.log` (local only, not in the repo).

## Conflicts

- 14a: none (lvol_ut.c auto-merged).
- 14b: `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`, in the CU_ADD_TEST list only. The final 12c's
  `ut_lvs_unload_close_retry_cancelled`, `ut_lvs_unload_lvol_delete_in_flight` and
  `ut_lvs_destroy_lvol_delete_in_flight` conflicted with 14b's seven tests; I kept both. Everything else
  auto-merged, including `module/bdev/lvol/vbdev_lvol.c` and `vbdev_lvol.h`. The range-diff shows that the
  auto-merged module hunks are the old 14b's hunks unchanged. The only module difference is the
  hot-remove fix below.
- 14c: `vbdev_lvol_ut.c`. 14c's new tests and registrations are inserted next to the two tests the port
  added at the end of 14b. diff3 aligned the shared tail lines of the test functions wrongly, so I
  resolved it with a script: ours, then theirs, each region kept whole. Check: the +/- lines of the
  resolved test-file diff are identical to those of the original ad9cbd9df.
- 14d: none.

## Semantic check of the auto-merged vbdev_lvol.c (14b over the final 12c)

Function by function, against the review-2 shape of 12c (`_vbdev_lvs_remove_store`, the 10 ms re-check,
`destroy_blob_id`, the `spdk_lvs_destroy` contract, the rename skip):

- **`_vbdev_lvs_remove`**. Order after the merge:
  1. lookup: -ENODEV, nothing abandoned;
  2. abandon (plan 11c, abandon first);
  3. -EBUSY while the store's lvols are opening. Nothing is touched: no req, `removal_in_progress` is not
     set, cb_fn is called once;
  4. req calloc: on -ENOMEM, `vbdev_lvs_removal_refused()`, then cb_fn once;
  5. `removal_in_progress` and `req` are set;
  6. then one of: 12c's `_vbdev_lvs_remove_store()` (cancels `close_retry_poller`, then calls
     `spdk_lvs_unload` or `spdk_lvs_destroy`); the destroy loop with `destroy_blob_id = INVALID`; or the
     lvol closes.

  The -EBUSY of step 3 is still needed for destroy as well as unload. Since 12b, `spdk_lvs_destroy` has
  unload's refusal contract, but both lib/lvol pre-checks treat an lvol that is still opening as closed
  and idle (ref_count 0, no action_in_progress). The step-3 -EBUSY does not call
  `vbdev_lvs_removal_refused()`, and that is right: `base_removed` cannot be set while the opens run. The
  lvs_bdev is new, and a hot-remove of the load's bdev only sets `remove_pending`.
- **`vbdev_lvol_destroy`**. Order: lookup (-ENODEV), then -EBUSY during the opens, then
  `_vbdev_lvol_destroy`. 12c's `action_in_progress` refusal does not cover an lvol that is still opening,
  and neither does its "close failed, delete anyway" rule (ref_count 0 && !action_in_progress). So 14b's
  refusal is still what prevents freeing that lvol while its open is in flight.
- **Destroy loop (`_vbdev_lvs_remove_lvol_cb`, `destroy_blob_id`)**. It is reached only through
  `_vbdev_lvs_remove`, which refuses during the opens.
- **10 ms re-check (`close_retry_poller`, whenever not every lvol is closed)**. It exists only during a
  removal, and a removal cannot start during the opens. After the opens, it serves the end-of-opens
  abandon unload like any other removal. The new held-bdev test iteration covers this.
- **End of the opens with a pending removal (`_vbdev_lvs_examine_opened`)**. `opening` is cleared first,
  and then `vbdev_lvs_unload_ext(lvs, true, ...)` runs. The lvs_bdev exists and is not being removed:
  removals are refused during the opens, and the shutdown and fini paths skip stores whose lvols are
  opening. `base_removed` is set before the unload. If lib/lvol refuses, `_vbdev_lvs_remove_refused()`
  (12c) cancels the close retry, clears `removal_in_progress` and `req`, schedules the hot-remove retry,
  and calls back. The load then ends with -ENODEV, exactly once.
- **Examine path**. The claim-failure, calloc-failure and remove-pending-before-claim unloads use 12c's
  `vbdev_lvs_unload_retry_later()`. The load stays in `g_lvs_loads` until the unload calls back, so fini
  waits for it.
- **Fini (`vbdev_lvs_fini_start`, the fini iteration, the shutdown unload in
  `_vbdev_lvol_unregister_cb`)**. The final 12 does not change these. The merge keeps the old 14b
  behaviour: fini waits for loads, and both shutdown unloads skip a store whose lvols are opening.
- **Exactly once**. The only place a load ends and is freed is `_vbdev_lvs_examine_done()`. Since 12b,
  lib/lvol's unload calls back once, except when its retry poller cannot be allocated (documented).
- **Pollers**. `open_retry_poller` (load) is cancelled in `_vbdev_lvs_examine_done`. `close_retry_poller`
  is cancelled in `_vbdev_lvs_remove_store`, `_vbdev_lvs_remove_refused` and `vbdev_lvs_bdev_free`.
  `unload_retry_poller` is cancelled in `vbdev_lvs_bdev_free`.
- **No use after free while opens are in flight**. Every entry point that can free lvols or the store
  refuses or skips while the lvols are opening:
  - `_vbdev_lvs_remove` (unload, destroy, hot-remove retry);
  - `vbdev_lvol_destroy`;
  - the fini iteration;
  - the shutdown unload;
  - the close-retry poller (removal only).
- **Dangling `load->lvs`**. During the end-of-opens unload, lib/lvol frees the lvs before the blobstore
  unload completes, and 12b's retry can make that window seconds long. In that window `load->lvs` is
  only compared as a pointer (`vbdev_lvs_lvols_opening` with `opening == false`, and the new hot-remove
  check) and is never dereferenced. `_vbdev_lvs_examine_removed_cb` logs no names, and
  `_vbdev_lvs_examine_done` reads `load->lvs` only on success.
- **Hot-remove**. This is where the merge was wrong. Review-2 12c sets `base_removed` on a store even
  when its removal is already in progress, so that a refused removal is retried until the base is
  released. 14b's early `return` for a bdev with a load in progress skipped that, and also skipped the
  normal unload, for **every** store on the bdev, not only the load's own. Fixed (next section).
- **Rename**. 12c's skip of lvols without a bdev in `_vbdev_lvs_rename_cb` closes an old 14b known gap: a
  rename during the opens used to dereference `lvol->bdev == NULL`. Test added.

## Semantic changes vs the old-base version (all in 14b)

1. **`vbdev_lvs_hotremove_cb`**. With a load in progress for the bdev, it sets `remove_pending` and no
   longer returns. It then walks `g_spdk_lvol_pairs` for a store on the bdev that is not the load's own
   (`load == NULL || lvs_bdev->lvs != load->lvs`) and handles it as without a load: it sets
   `base_removed` and either unloads the store or, if its removal is in progress, leaves it to that
   removal and its retry.
   - How such a store exists: a write open of a bdev with a v1 claim fails, so an examine cannot load a
     claimed base. But `bdev_lvol_create_lvstore` can claim a base whose load is already in its lib/lvol
     phase (the load opened the bdev first). The load then fails on the claim, and its
     `remove_pending` would be lost.
   - Without the fix, that store missed the REMOVE event (each descriptor's callback found the load
     first). Its base would be held for ever, and a refused removal of it was not retried.
   - Plan wording: 14b item 2 says "only sets remove_pending and returns, even when an lvs_bdev
     exists". That still holds for the load's own lvs_bdev. Deviation: other stores on the bdev are
     handled as without a load.
2. **Tests** (vbdev_lvol_ut 51 -> 53 at 14b, 56 at 14c, 57 at 14d; the old base had 48/51/52):
   - new `ut_lvol_hotremove_load_other_store`: a store is created during examine's lib/lvol load, then
     the bdev is hot-removed. The store is unloaded at once (not abandoned), and the load ends with its
     own store unloaded with abandon. Second variant: the other store's unload is in progress (its lvol
     bdev is held open) and is refused after the removal. It is marked `base_removed`, and the retry
     10 ms later unloads it. Neither variant leaves a poller pending. Red on the merged module (below).
   - new `ut_lvs_rename_during_lvol_open`: a rename while one of 2 lvols is still opening. The opened
     lvol's bdev gets the new alias, and the other gets it when its open completes. Passes on the merged
     module because 12c's rename skip already handles it.
   - `ut_lvol_hotremove_during_lvol_open` gets a 4th iteration. The bdev of the lvol opened before the
     removal is held open at the end-of-opens abandon unload (`g_bdev_unregister_defer`):
     - the lvol without a bdev is closed;
     - the store waits with `close_retry_poller` re-armed every 10 ms;
     - the load does not end, and a module fini started meanwhile waits;
     - after `ut_bdev_unregister_resume()` the store is unloaded, the load ends, and fini goes on (from a
       message).

     Every iteration also checks that nothing fires 100 ms later. Passes on the merged module; it covers
     12c's re-check under a load.
   - The old 14b tests are unchanged and pass on the final base.
3. **14b commit message**:
   - the hot-remove bullet now describes the fix;
   - the end-of-opens bullet says that the unload is a normal 12c removal, which looks again every 10 ms
     while an lvol bdev is held open and ends the load (and a waiting fini) once the store is unloaded;
   - the unload/destroy refusal bullet notes that lib/lvol's own refusal (unload and destroy alike) does
     not see an lvol that is still opening;
   - a paragraph on rename during the opens;
   - the new tests and the new iteration;
   - a line on what the new test shows red.
4. **14a, 14c, 14d: no changes**. Their messages and docs still hold on the final base:
   - 14c's -ENODEV text (refused end-of-opens unload, then hot-remove retries), and -EEXIST covering
     stores being removed;
   - 14d's error list (-ENODEV / -EBUSY / -ENOMEM / -EIO; a load still opening gives -EBUSY);
   - the final 12's extra wait for lvol bdev unregisters that others started only delays the answer;
     it does not change the answer's meaning.

## Red (`14b-red.log` (local only, not in the repo))

The port's new tests, run against the merged module (staged auto-merge, without the hot-remove fix),
each run alone:

- `ut_lvol_hotremove_load_other_store` FAILED at :4716, `SPDK_CU_ASSERT_FATAL(g_lvs_unload_count == 1)`:
  the hot-remove left the other store loaded.
- The second variant alone (scratch edit: the loop starts at 1) FAILED at :4728,
  `SPDK_CU_ASSERT_FATAL(lvs_bdev->base_removed)`.
  - After that fatal assert, the binary spun in `free_threads()` on the abandoned test's close-retry
    poller, and I killed it.
  - This is an artifact of the red run only.
- `ut_lvs_rename_during_lvol_open` and the held-bdev iteration pass on the merged module (coverage, as
  described above).

## Green per commit (`unit_each/summary.txt` (local only, not in the repo); checkout, full make, unit4)

```
cb8696ecf 14a :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 44/44 0;blob_bdev_ut 8/8 0;
bdd5f71a6 14b :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 53/53 0;blob_bdev_ut 8/8 0;
aac83f904 14c :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 56/56 0;blob_bdev_ut 8/8 0;
4c4775b77 14d :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 57/57 0;blob_bdev_ut 8/8 0;
FAILS=0
```

- Counts: lvol_ut is 54 -> 55 with 14a. vbdev_lvol_ut is 44 -> 53 (14b: the old 7 tests plus 2 new),
  56 (14c) and 57 (14d).
- At the top: `python3 scripts/genrpc.py --schema schema/schema.yaml` passes; `rpc.py
  bdev_lvol_load_lvstore --help` and `rpc.py bdev_lvol_unload_lvstore --help` work; `bash -n
  test/lvol/dnv/load_unload_rpc.sh` passes (`green-cli.log` (local only, not in the repo)).
- unit_each.sh builds with its own `make -j24`. My interactive builds used `make -j16`.

## Known gaps (unchanged, not port-related)

- `spdk_lvol_open()` answers its own request-calloc failure with lvol == NULL, and
  `_vbdev_lvs_examine_finish()` then dereferences it. This is stock lib/lvol.
- Module fini waits for loads in progress. A load that never ends would hold shutdown, for example when
  an unload retry cannot be allocated twice in a row.
- A create on a bdev whose load is in progress is a stock race: the create writes a new store over the
  one being loaded. The port handles only its hot-remove consequence.
- A rename in flight when a removal of the store starts (stock).
- Removed from the old list: "vbdev_lvs_rename during the lvol opens dereferences lvol->bdev == NULL",
  which the final 12c fixed (now tested).

## VM (for the orchestrator)

Re-export SPDK_B from this tree and re-run the following. The expectations are those of the old notes,
since the hot-remove fix only affects a store created during a load:

- F9 `hotremove_during_load.sh`;
- F10 `load_unload_rpc.sh`;
- F13 `recovery_validation.sh` bad_chain_page;
- F4 and F8 should stay green.
