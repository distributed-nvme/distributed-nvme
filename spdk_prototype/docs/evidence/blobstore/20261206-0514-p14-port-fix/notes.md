# Patch 14 port: fixes after reviews A and B

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

Tree: `spdk-dnv-rv`, branch `dnv/rebased`. I worked on the desktop only and started no SPDK
application. `spdk-dnv-wt` and `spdk-dnv` were not touched. Backup of the state before this pass:
branch `dnv/rebased-pre-p14fix` = 4c4775b77. `dnv/rebased-pre14` = f3976ebd8 is unchanged.

Method: fixup commits (`git commit --fixup`, plus `amend!` commits for the messages), then
`GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash cb8696ecf`. There were no conflicts. The tree
at the new top is identical to the tree of the fixup stack. cb8696ecf (14a) and everything below it,
f3976ebd8 (29523) included, keep their hashes.

| New | Was | Subject |
|---|---|---|
| cb8696ecf | cb8696ecf | lib/lvol: add force_recover to spdk_lvs_opts (14a, unchanged) |
| a455c722c | bdd5f71a6 | bdev/lvol: track loads in progress; a base removed during a load is unloaded (14b) |
| 8b153123a | aac83f904 | bdev/lvol: add bdev_lvol_load_lvstore (14c) |
| 707d89abe | 4c4775b77 | bdev/lvol: add bdev_lvol_unload_lvstore (14d) |

Files here:
- `patches/` (local only, not in the repo) (format-patch of the 3 new commits);
- `range-diff.txt` (local only, not in the repo) (`git range-diff cb8696ecf..4c4775b77 cb8696ecf..707d89abe`);
- `red/` (local only, not in the repo) (the mutation runs below);
- `unit_each/` (local only, not in the repo), `unit_each.out` (local only, not in the repo);
- `green-cli.log` (local only, not in the repo).

## Review issues: verdict and what was done

### A1 (minor): the hot-remove "other store" branch handles a state SPDK cannot reach. Confirmed. Fixed in 14b.

I checked the reviewer's evidence in the code:
- `spdk_bs_bdev_claim()` takes a READ_MANY_WRITE_ONE claim.
- `claim_verify_rwo()` returns -EPERM while another descriptor is open for writing.
- The load's `spdk_bdev_create_bs_dev_ext()` descriptor is a write descriptor. It stays open until the
  blobstore destroys bs_dev, which happens in `bs_dev_destroy` before lib/lvol and the module call
  back synchronously. `_vbdev_lvs_remove_done()` then frees the lvs_bdev at once, so there is no gap
  either.
- `bdev_open()` refuses a write open of a claimed bdev.

So while a load is in `g_lvs_loads`, no other store of the module can be on its bdev. The port's
claim (a create during the load's lib/lvol phase claims the base) was wrong. The unit-test stub
claim ignores descriptors, and that is why the test could build the state.

What changed:
- `vbdev_lvs_hotremove_cb()` is back to the plan's 14b item 2. A load in progress gets
  `remove_pending`, and the function returns. A comment now says why no other store can be on the
  bdev.
- `ut_lvol_hotremove_load_other_store` and its helper `ut_lvs_create_during_load` are removed.
- The 14b message no longer has the hot-remove deviation bullet, the test bullet or the red line.
- The port's notes have a correction section at the top (see `../20261206-0422-p14-port/notes.md`).

I also took the reviewer's optional fix: the real race behind A1 was a create during a load. The
create's `spdk_lvs_init()` wrote over the store being loaded before either claim failed. The fix is
the create tracking described under A2.

### A2 (minor, stock): a hot-remove during a create's `spdk_lvs_init()` is lost. Confirmed. Fixed in 14b.

New `struct vbdev_lvs_create` / `g_lvs_creates`, which wraps the `spdk_lvs_init()` request. An entry
lives from `vbdev_lvs_create_ext()` until the store is listed. If the create fails, it lives until
the store that `spdk_lvs_init()` made is unloaded (the claim-failure path, and the base is still
open until then).
- `vbdev_lvs_hotremove_cb()`: a create in progress gets `remove_pending`, and the function returns.
- `_vbdev_lvs_create_cb()`: with `remove_pending`, the new store is unloaded instead of claimed. The
  unload is a normal one through the claim-failure path, since this process created the store. The
  create then fails with -ENODEV once the base is released. A refused unload is retried by
  `vbdev_lvs_unload_retry_later()`.
- `vbdev_lvs_create_ext()` refuses with -EBUSY, before it opens the bdev, a bdev that has a load or
  another create in progress (`vbdev_lvs_base_busy()`). This is A1's optional fix, and two
  concurrent creates were the same kind of race.
- `vbdev_lvs_examine_disk()` skips a bdev that has a create in progress.
- 14c: `vbdev_lvs_load_bdev()` answers -EBUSY for a create in progress too.

Behaviour change to watch, with auto examine on: a create sent while the examine of a newly
registered bdev is still loading now gets -EBUSY. Stock usually let that create through, because
the empty bdev's load ended during `spdk_lvs_init()`. For sequential RPC clients the window is
normally closed by the next RPC poll (4 ms), unless the base is slow. The 14b message and the
`vbdev_lvol.h` comment document it. `test/lvol/lvol.sh` in the final regression (plan 8.1)
exercises it.

### A3 (minor): an unload during a load's lib/lvol phase answers -ENODEV and abandons nothing. Confirmed. Documented in 14c and 14d.

There is no code change. The documentation now covers this case (B4 lists the places).

Not done, optional: fencing by base bdev name (an `abandon_pending` flag on the load entry).

### A4 (nit, stock): `lvs_load`'s early failures leak bs_dev. Not fixed.

It is listed under known gaps below. It needs ENOMEM, or options that vbdev never passes.

### B1 (minor): F10 failing_base accepted `true`. Confirmed. Fixed in 14d.

lvol `a` is clean, so its close writes nothing. `spdk_bs_unload` then reads the super block,
`bs_unload_read_super_cpl` gets -EIO, and `_lvs_unload_cb` treats -EIO as final. The old-base VM
run (`../20261206-041230-B-suite-p14old.txt`) answered `error(-5)`.

The case now requires `error(-5)` and fails on `true`. It records the super block's clean flag but
does not check it: the clean load from EE_DN1n1 does not mark the store dirty by itself
(`bs_mark_dirty` is lazy), so the flag may still read 1. The reviewer's optional "clean=0 after the
move" check would therefore be wrong, and I left it out.

### B2 (minor): F10 abandon's iostat check cannot fail. Confirmed. Fixed in 14d.

New case `abandon_quiesced`, run after `abandon`:
- No host IO (unexported).
- DN1n1's write/unmap/copy counts are read before and after `bdev_lvol_unload_lvstore -l lvs10
  --abandon`, and must be equal.
- The answer must be true, DN1n1 must not be claimed, and bsinspect must not show clean=1.
- The next load must run recovery.

The previous case leaves the store loaded after a recovery, so the super block reads clean=0.
Recovery leaves the on-disk flag at 0, and a normal unload writes the masks and clean=1.

`F10_QUIESCED_ABANDON=0` sends `--no-abandon`, which must make the case FAIL. That is the red check
for the VM. The `abandon` case keeps its under-fio part, and its header comment says what its
readings can and cannot see.

### B3 (minor): F9 did not check the load RPC's answer. Confirmed. Fixed in 14c (F9 uses the RPC that 14c adds).

With `use_rpc=1` the verdict now requires all of:
- `bg_rc` is neither 0, ERR nor 124;
- no "Timeout while waiting for response";
- `"code": -19` in the RPC output.

I checked the regex against the old-base run's output line, and it does not match -190. The
optional switch to `dnv_stop_cn` is not done.

### B4 (minor): the docs presented -ENODEV and -EEXIST as stronger than they are. Confirmed. Fixed in 14c and 14d (with A3).

- 14d, unload: schema (which feeds the jsonrpc doc), `doc/lvol.md`, the changelog and the RPC C
  comment. -ENODEV means no store of that uuid or name is listed, and nothing is abandoned. It does
  not prove the bdev free or the store fenced:
  - a store whose removal is in progress still holds its bdev, and an earlier normal unload still
    writes its clean state;
  - a store that a load in progress has not read yet is not listed, and becomes live when the load
    ends.

  The text says to wait for the earlier unload's answer or the load's answer, and to use
  `bdev_lvol_load_lvstore` rather than `bdev_examine` so that there is an answer.
- 14c, load: -EEXIST now reads "loaded or still being unloaded or destroyed", and -EBUSY includes a
  create in progress. A new paragraph says that until the store has been read it is not listed, so
  an unload neither finds, stops nor fences the load (and during the opens an unload gets -EBUSY).
  The changelog is updated the same way.

Not done, optional: separate error codes for a store being removed.

### B5 (nit): untested lines.

- N08 (`cb_fn == NULL`): an assert was added to `ut_lvs_load_bdev_refused` (14c). The mutant
  crashes, so it is killed.
- N09 (12c's `vbdev_lvs_removal_refused()` on the req calloc failure): not done. It is 12c code,
  and `MOCK_SET(calloc, NULL)` also fails the retry poller's own allocation (ut_multithread uses
  calloc), so a test would need a one-shot calloc failure, which the harness does not have.

## Tests

vbdev_lvol_ut counts: 54 at 14b (was 53: -1 + 2), 57 at 14c, 58 at 14d. The spdk_lvs_init stub
now counts its calls (`g_lvs_init_count`).
- `ut_lvs_create_during_load_refused` (14b):
  - a create while lib/lvol loads (by name and by UUID) and while the lvols open gets -EBUSY and
    never reaches `spdk_lvs_init()`;
  - after the load a create goes ahead; a second create meanwhile gets -EBUSY, and an examine
    meanwhile is done at once without a load;
  - a create whose claim failed is still in progress until its refused unload is retried: a create
    meanwhile is refused and an examine skipped.
- `ut_lvol_hotremove_during_lvs_create` (14b): a hot-remove during `spdk_lvs_init()`:
  - the store is unloaded (not abandoned) and never claimed or listed, and the create gets -ENODEV
    after bs_dev is destroyed;
  - with the unload refused once: the create is still in progress until the 10 ms retry;
  - with `spdk_lvs_init()` failing: its own error, and no unload;
  - no poller is left.
- `ut_lvs_load_bdev_refused` (14c): NULL cb_fn; -EBUSY during a create, and during the unload of a
  failed create; then the load goes ahead.

Red (`red/` (local only, not in the repo)). Each mutant was applied to the final module, built, and run with the whole binary:

| Mutant | Effect |
|---|---|
| M1 `_vbdev_lvs_create_cb` ignores `remove_pending` | hotremove-during-create fails at `g_lvs_unload_count == 1`, and later tests cascade |
| M2 hot-remove ignores creates (the stock behaviour) | 1 test fails: the store is claimed and listed, and the create succeeds |
| M3 create not refused on a busy base | `rc == -EBUSY` fails, then ASan aborts |
| M4 examine skips loads only | `g_examine_done` fails, with a cascade (timeout 124) |
| M5 a failed create leaves the list before its unload | 2 tests fail |
| M6 `vbdev_lvs_load_bdev` checks loads only | `ut_lvs_load_bdev_refused` fails (-EBUSY asserts; a load started) |
| M7 `vbdev_lvs_load_bdev` accepts a NULL cb_fn | SEGV (killed) |

## Green

`unit_each.sh spdk-dnv-rv cb8696ecf..dnv/rebased`:

```
a455c722c 14b :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 54/54 0;blob_bdev_ut 8/8 0;
8b153123a 14c :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 57/57 0;blob_bdev_ut 8/8 0;
707d89abe 14d :: rc=0 :: blob_ut 805/805 0;lvol_ut 55/55 0;vbdev_lvol_ut 58/58 0;blob_bdev_ut 8/8 0;
FAILS=0
```

`green-cli.log` (local only, not in the repo) covers these checks; all pass:
- `genrpc.py --schema` at 14b, 14c and the top;
- `genrpc.py -d` at 14c and the top (the unload section renders the new text);
- `rpc.py bdev_lvol_load_lvstore --help` and `rpc.py bdev_lvol_unload_lvstore --help`;
- `bash -n` on both changed VM scripts.

My interactive builds used `make -j16`; unit_each.sh builds with its own `make -j24`. The working
tree is clean on dnv/rebased at 707d89abe, built.

## VM (not run here; for the orchestrator)

Re-export SPDK_B from `spdk-dnv-rv` and run:
- F9 `hotremove_during_load.sh`: expect PASS, with `load-rpc=-19(ok)` in the detail.
- F10 `load_unload_rpc.sh`:
  - expect `abandon_quiesced` PASS (equal counts, clean=0, recovery on the reload);
  - expect `failing_base` PASS with `answered=error(-5)`;
  - then once more with `F10_QUIESCED_ABANDON=0`: `abandon_quiesced` must FAIL ("the unload wrote
    to the base" and/or clean=1). This is the red check of B2.
- F13 `recovery_validation.sh` bad_chain_page, and F4 and F8 as regressions.
- `test/lvol/lvol.sh` (plan 8.1), for the new -EBUSY of a create during a load or create, with auto
  examine on.

## Known gaps (updated)

- Closed: "a create on a bdev whose load is in progress is a stock race" (now -EBUSY).
- Closed: "a hot-remove during a create is lost" (found by review A).
- Still open:
  - `spdk_lvol_open()`'s request-calloc failure leads to a NULL lvol dereference in
    `_vbdev_lvs_examine_finish()` (stock);
  - module fini waits for loads, so a load whose unload retry cannot be allocated holds shutdown;
    likewise a failed create whose unload retry cannot be allocated stays in `g_lvs_creates`, and
    its bdev then answers -EBUSY to creates and loads;
  - `lvs_load()`'s early failures (opts copy, req or lvs allocation) call back without destroying
    bs_dev. The base's write descriptor leaks, and a later hot-remove finds nothing to unload (A4,
    stock, ENOMEM only);
  - a rename in flight when a removal of the store starts (stock);
  - -ENODEV from an unload cannot tell "no store" from "a removal or a load in progress"
    (documented; no separate code);
  - an unload cannot fence a store whose load is still in its lib/lvol phase (documented; no fence
    by base name);
  - module fini does not wait for creates in progress (stock).
- Plan Appendix C is not edited (it is the user's plan). The orchestrator may add the create items
  there.
