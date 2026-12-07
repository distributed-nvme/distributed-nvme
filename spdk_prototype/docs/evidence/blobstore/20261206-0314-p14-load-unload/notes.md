# Patch 14: load and unload RPCs, force_recover, hot-remove-during-load fix (plan 6.15)

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-wt`, branch `dnv/wip`, on top of 994fb37a2 (Gerrit 29523, carried). Desktop only
(debug+ASAN+UBSAN). Each commit was built in full (`make -j28`) and passed all four unit binaries
before it was committed (`14?-unit4/summary.txt`). Patches: `patches/` (local only, not in the repo).

| Commit | Subject |
|---|---|
| 1ee42658c | lib/lvol: add force_recover to spdk_lvs_opts (14a, unchanged by the fix round) |
| fb84777f0 | bdev/lvol: track loads in progress; a base removed during a load is unloaded (14b) |
| ad9cbd9df | bdev/lvol: add bdev_lvol_load_lvstore (14c) |
| 783aebfdb | bdev/lvol: add bdev_lvol_unload_lvstore (14d; includes test/lvol/dnv/load_unload_rpc.sh = F10) |

Hashes after the review fix round (section "Fix round" at the end). Before it: eaf35e0f0,
d8211c2d1, 8b25983e4 (14a 1ee42658c unchanged).

`history.txt` (local only, not in the repo): the first round ended at 22d8ce186; a self-review then folded two fixes into 14b and
14c (no names logged from a store or bdev that may be freed; abandon before the end-of-load unload so
its retries write nothing) and the four commits were rebuilt and retested (hashes above are final).

## Red

- 14a (`14a-red-build.log` (local only, not in the repo)): `lvs_load_force_recover` does not build: `struct spdk_lvs_opts` has no
  member `force_recover` (new field; no behavioral red possible).
- 14b (`14b-red.log` (local only, not in the repo), each new test run alone, leak detection off), all 4 fail on the module before
  the fix:
  - `ut_lvol_hotremove_during_lvs_load`: the hot-remove during the lib/lvol load is dropped; the load
    then claims the base, opens the lvol, registers its bdev (no abandon, no unload, lvs_bdev listed).
  - `ut_lvol_hotremove_during_lvol_open`: fatal assert `g_lvs_unload_count == 0`: the hot-remove
    unloaded the store at once while an lvol open was in flight (use after free next).
  - `ut_lvol_examine_load_in_progress`: the second examine of the bdev started a second load
    (`g_lvs_load_count == 2`) and examine was not done at once.
  - `ut_lvs_remove_during_lvol_open`: fatal assert `g_lvserrno == -EBUSY`: an unload during the lvol
    opens went ahead.
- 14c (`14c-red-build.log` (local only, not in the repo)): the new tests do not link (no `vbdev_lvs_load_bdev`).
- 14d (`14d-red-cli.log` (local only, not in the repo)): `rpc.py bdev_lvol_unload_lvstore --help` -> invalid choice. The unit test
  `ut_lvs_unload_rpc_path` covers the module path the RPC uses (it passes on 14c; its -ENOMEM-with-
  abandon step would have failed before 14b). The RPC handler file has no unit harness; F10 is the
  functional red (stock: every case FAIL).

## Green (`14d-unit4/summary.txt` (local only, not in the repo), top of the branch)

```
blob_ut rc=0 tests: 785/785 ran, 785 passed, 0 failed
lvol_ut rc=0 tests: 51/51 ran, 51 passed, 0 failed
vbdev_lvol_ut rc=0 tests: 49/49 ran, 49 passed, 0 failed
blob_bdev_ut rc=0 tests: 8/8 ran, 8 passed, 0 failed
```
(lvol_ut 50 -> 51 with 14a; vbdev_lvol_ut 41 -> 45 (14b) -> 48 (14c) -> 49 (14d).)
`python3 scripts/genrpc.py --schema schema/schema.yaml` passes; `rpc.py bdev_lvol_load_lvstore --help`
and `rpc.py bdev_lvol_unload_lvstore --help` work (`14d-green-cli.log` (local only, not in the repo)); `bash -n` on F10 passes.

## VM (to be run by the orchestrator)

- F10 `load_unload_rpc.sh` (new, in 14d): cases unload, load, refusals, abandon (uses fio), force_recover,
  failing_base, auto_examine (a second CN with auto-examine on and no bdevs, started after the main CN
  is stopped). Expected PASS on 8b25983e4.
- F9 `hotremove_during_load.sh`: with 14b alone (examine path) and with 14c (load RPC in the
  background) expected PASS. With the RPC, the load answers code -19 "No such device", which F9's
  overlap check greps (`no such device|-19`).
- F13 `recovery_validation.sh` bad_chain_page: the load RPC answers the blobstore's -EILSEQ as code -84
  (message "Invalid or incomplete multibyte or wide character"), matching its grep.
- Everything green before should stay green (F4's hot-remove of a loaded store and F8's examine path
  are unchanged in behavior).

## Deviations from the plan text (code wins)

- 14b: the load entry (`struct vbdev_lvs_load`) is the context of the whole load and the load reports
  to its own completion `(cb_arg, lvs, lvols_found, lvols_opened, lvserrno)`; examine no longer passes a
  `struct spdk_lvs_req`. 14c therefore passes the RPC's callback straight through (no new fields in
  `struct spdk_lvs_req`).
- 14b addition: `_vbdev_lvs_remove()` refuses with -EBUSY (refusal contract, nothing touched) an unload
  or destroy of a store whose load is still opening its lvols (unload RPC, delete_lvstore,
  `vbdev_lvs_unload_ext`): the same use after free as the hot-remove during the opens. For that it takes
  the abandon flag and abandons only once the removal starts.
- 14b: at the end of the opens with a pending removal, the store is abandoned explicitly and unloaded
  with `vbdev_lvs_unload()` (same effect as `vbdev_lvs_unload_ext(abandon)`, but a refused unload's
  retries, which are normal hot-remove unloads, also write nothing). lvols whose open completes after
  the removal get no bdev.
- 14c: `lvols_opened` counts a degraded esnap clone (open, bdev deferred) as opened.
- 14c doc: the failure-timing note says a retry right after a failure typically gets -EPERM (claim
  fails while the old descriptor is open); with no early claim, -EBUSY does not come from that window.
- 14d: a completion of -EIO (unloaded and released, clean state not written) is answered as an error
  (code -5), not `true`.

## Known gaps (not fixed, pre-existing)

- Module fini (`vbdev_lvs_fini_start_iter`) and the shutdown unload in `_vbdev_lvol_unregister_cb` do not
  look at loads in progress: a shutdown during the lvol opens of a load can still unload under the opens
  (as in stock).
- If the last outstanding lvol open of a load fails with -ENOMEM, `_vbdev_lvs_examine_finish` parks it on
  `retry_open_lvols` and nothing re-opens it, so the load never ends (stock behavior; now the load entry
  also stays, and a hot-remove then waits).
- `vbdev_lvs_rename` during the lvol opens dereferences `lvol->bdev == NULL` in the alias update (stock).

## Fix round (three reviews, 2026-12-06 ~04:00)

Logs in `fix/` (local only, not in the repo). Method: new tests written first on the original 14b (eaf35e0f0) and run against
its code (`fix/14b-red.log` (local only, not in the repo)), then the module fixed; the series rebuilt commit by commit (amend
14b, cherry-pick + amend 14c and 14d), each built in full and passing all four binaries
(`fix/14b-unit4` (local only, not in the repo), `fix/14c-unit4` (local only, not in the repo), `fix/14d-unit4` (local only, not in the repo)), and re-verified from clean checkouts of each
commit (`fix/verify/summary.txt` (local only, not in the repo)).

### Applied (all in 14b unless noted)

- **Abandon first again (plan-compliance; plan 11c).** `_vbdev_lvs_remove()` abandons right
  after the lookup, before any refusal (-EBUSY while the lvols open, -ENOMEM for the request,
  lib/lvol's refusals). A refused `unload --abandon` now always leaves the store loaded but
  abandoned (fenced), the same for every refusal; -ENODEV still abandons nothing. The end of the
  opens with a pending removal uses `vbdev_lvs_unload_ext(lvs, true)` as the plan says (the
  earlier deviation "explicit abandon + vbdev_lvs_unload" is gone). Docs: vbdev_lvol.h (14b),
  schema description, doc/lvol.md, changelog, RPC comment (14d). Tests: ut_lvs_remove_during_lvol_open
  (abandoned on the -EBUSY refusal; new -ENOMEM-with-abandon step, moved into 14b as the tests
  review asked), 14d ut_lvs_unload_rpc_path (the -ENOMEM step now asserts abandoned).
- **Delete of an lvol during the opens (correctness 1).** `vbdev_lvol_destroy()` refuses with
  -EBUSY while the store's lvols are opening (bdev_lvol_delete found an lvol still opening by
  UUID or lvs/lvol name; 12c's "close failed, delete anyway" freed it under its open). Test
  ut_lvol_destroy_during_lvol_open (red: the delete of the opening lvol went through, log shows
  "close failed (-22) during destroy; deleting it anyway").
- **Shutdown during a load (correctness 2).** `vbdev_lvs_fini_start()` waits while g_lvs_loads is
  not empty; the last `_vbdev_lvs_examine_done()` continues fini from a message. The fini
  iteration and the shutdown unload in `_vbdev_lvol_unregister_cb()` skip stores whose lvols are
  opening (loads started after fini). Test ut_bdev_finish_during_load (red: fini did not wait,
  then unloaded a store whose lvols were opening).
- **Parked -ENOMEM open (correctness 3).** The load counts opens in flight (all counted before the
  first open starts); an -ENOMEM with none left in flight schedules a one-shot 10 ms poller that
  opens a parked lvol again; unregistered in `_vbdev_lvs_examine_done()`. Test
  ut_lvol_examine_open_enomem_retry (red: the load never ended).
- **Doc of -ENODEV after a hot-remove (correctness nit; 14c).** vbdev_lvol.h and the schema
  description now say that when the unload at the end of the opens is refused, the answer comes
  at once and the hot-remove retries unload the abandoned store after it. 14c test
  ut_lvs_load_bdev_hotremove got that case.
- **F10 availability (correctness nit; 14d).** After f10_setup (stock RPCs only), the script also
  checks `dnv_have_method` for both methods on the running CN; the FAIL detail names where they
  are missing. `bash -n` OK.
- **Tests review 1:** ut_lvol_hotremove_during_lvol_open has a third iteration with the abandon
  unload refused once at the end of the opens (store listed with base_removed, retried 10 ms
  later, abandoned once). Covered by mutation: with base_removed disabled the iteration fails
  (`fix/14b-mutation-no-base_removed.log` (local only, not in the repo)).
- **Tests review 2:** ut_lvol_examine_load_in_progress's last step now asserts the entry is gone,
  frees the base and checks a new examine loads (g_lvs_load_count 2).
- **Tests review 3:** see the abandon item (-ENOMEM-with-abandon step in 14b's own test).

Red (`fix/14b-red.log` (local only, not in the repo), on eaf35e0f0's module): ut_lvs_remove_during_lvol_open (not abandoned),
ut_lvol_destroy_during_lvol_open, ut_bdev_finish_during_load, ut_lvol_examine_open_enomem_retry
fail; ut_lvol_hotremove_during_lvol_open and ut_lvol_examine_load_in_progress pass (coverage
additions; the first is shown red by the mutation).

Green: vbdev_lvol_ut 48 (14b), 51 (14c), 52 (14d); blob_ut 785, lvol_ut 51, blob_bdev_ut 8 at every
commit. genrpc lint, both `rpc.py ... --help`, `bash -n` on F10 pass.

### Deviations now

- Removed: "14b explicit abandon + vbdev_lvs_unload at the end of the opens" (plan wording again).
- Removed: "_vbdev_lvs_remove abandons only once the removal starts" (plan 11c again).
- Still: load entry as the whole load's context; -EIO answered as an error; lvols_opened counts a
  degraded esnap clone; 14c test uses calloc failure for "opened, no bdev"; RPC handler not unit
  tested (F10).
- New additions beyond the plan text (same bug class, same list): delete refusal during the
  opens; fini waits for loads; timed retry of a parked -ENOMEM open.

### Known gaps now

- `vbdev_lvs_rename` during the lvol opens dereferences `lvol->bdev == NULL` in the alias update
  (stock).
- `spdk_lvol_open()` answers its own request-calloc failure with lvol == NULL, and
  `_vbdev_lvs_examine_finish()` then dereferences it (stock; a lib/lvol one-liner, outside this
  patch).
- Module fini now waits for loads in progress: a load that never ends (e.g. two allocation
  failures in a row when scheduling an unload retry, which already "waits" in 12c) would hold
  shutdown.
