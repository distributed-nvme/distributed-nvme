<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev/lvol and bdev: the shutdown unload frees lvols that the destruct and a delete still use; spdk_bdev_finish() removes a bdev twice

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** bdev/lvol: at shutdown, the unload of a store frees lvols that the lvol bdev's destruct
and an lvol delete still use; lib/bdev's spdk_bdev_finish() then reads a freed bdev name and
removes the bdev from its list a second time

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** module/bdev/lvol, lib/bdev

Three defects share one cause: during shutdown, the close of a store's last open lvol bdev unloads
the store (`_vbdev_lvol_unregister_cb()`, `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:599-612`),
and `spdk_lvs_unload()` frees every lvol of the store before it calls back
(`spdk-26.09/lib/lvol/lvol.c:893-897`, then `spdk_bs_unload()` at `:909`). Whoever holds an lvol
across that unregister then uses freed memory. They can be fixed separately; they are kept apart
below.

### 1. A failed unload at shutdown: the destruct reports the error, and lib/bdev reads the freed name

`_vbdev_lvol_unregister_unload_lvs()` passes the unload's result to `spdk_bdev_destruct_done()`
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:582-597`, the call at `:595`). The unload reports the
blobstore unload's result (`spdk-26.09/lib/lvol/lvol.c:858-867`), which is -EIO when the unload's
writes to the base fail: `bs_unload_finish()` keeps -EIO for that case
(`spdk-26.09/lib/blob/blobstore.c:5886-5914`). An lvol bdev's name is its lvol's `unique_id`
(`bdev->name = lvol->unique_id`, `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1187`), an array inside
`struct spdk_lvol` (`spdk-26.09/include/spdk_internal/lvolstore.h:109-113`), which the unload has
just freed. With the error, `bdev_finish_unregister_bdevs_iter()`
(`spdk-26.09/lib/bdev/bdev.c:2551-2566`) logs "Unable to unregister bdev '%s' during
spdk_bdev_finish()" with `bdev->name`: a heap use after free. It then removes the bdev from
`g_bdev_mgr.bdevs` (part 2).

The bdev's destruct did not fail: the bdev is unregistered and its lvol closed; only the store's
clean state was not written.

### 2. lib/bdev: a destruct error during spdk_bdev_finish() removes the bdev from its list again

`bdev_unregister_unsafe()` removes the bdev from `g_bdev_mgr.bdevs`
(`spdk-26.09/lib/bdev/bdev.c:8721`) before the module's destruct runs from `bdev_destroy_cb()`
(`:8660`). When the destruct reports an error (synchronously, `:8660-8666`, or through
`spdk_bdev_destruct_done()`, `:8669-8675`), `bdev_finish_unregister_bdevs_iter()` takes it for an
unregister that failed and does `TAILQ_REMOVE(&g_bdev_mgr.bdevs, bdev, internal.link)` again
(`:2565`). The comment there assumes the bdev is still listed, which holds for the -EBUSY that
`spdk_bdev_unregister()` returns before it starts (`:8804-8811`), not for a destruct error. The
second removal goes through the bdev's stale links: when the destruct was asynchronous, bdevs
registered or unregistered meanwhile make it write into a freed neighbour or drop a bdev from the
list.

lvol reaches it through part 1, and also through a failed close: at shutdown,
`_vbdev_lvol_unregister_cb()` passes the close's error to `spdk_bdev_destruct_done()`
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:610`) when the store still has other open lvols. Any
other module whose destruct reports an error during `spdk_bdev_finish()` reaches it too.

### 3. An lvol delete served during shutdown uses the lvol the shutdown unload freed

The RPC server answers until the subsystems' fini is over (`spdk_rpc_finish()` runs in
`subsystem_fini_done()`, `spdk-26.09/lib/event/app.c:1082-1087`), so a `bdev_lvol_delete` can
arrive after `vbdev_lvs_fini_start()` has set `g_shutdown_started`
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1550-1555`). `vbdev_lvol_destroy()` (`:689-707`) does
not look at that flag. `_vbdev_lvol_destroy()` unregisters the lvol's bdev with
`_vbdev_lvol_destroy_cb()` as its callback (`:686`); the destruct closes the lvol, and when it was
the store's last open lvol, part 1's unload frees it. `_vbdev_lvol_destroy_cb()`
(`:631-647`) then calls `spdk_lvol_destroy()` on the freed lvol (`:645`), or, after an unload
error, logs its freed `unique_id` (`:637-639`).

The same shape, read in the code and not tested: `_create_lvol_disk()` unregisters the bdev when
its alias cannot be added (`:1220-1233`) with `_create_lvol_disk_destroy_cb()` or
`_create_lvol_disk_unload_cb()` (`:1125-1152`), which use the lvol afterwards; and a delete that
started before the fini and whose unregister completes after it.

### How to reproduce

Part 1 with rpc.py, on a build with AddressSanitizer (`--enable-asan`), by reading the code:

```
build/bin/spdk_tgt &
scripts/rpc.py bdev_malloc_create -b Malloc0 64 4096
scripts/rpc.py bdev_error_create Malloc0                  # EE_Malloc0
scripts/rpc.py bdev_lvol_create_lvstore EE_Malloc0 lvs0
scripts/rpc.py bdev_lvol_create -l lvs0 lv0 4
scripts/rpc.py bdev_error_inject_error EE_Malloc0 write failure -n 1000
kill -INT %1
```

The shutdown unregisters `lvs0/lv0` first (the only unclaimed bdev); its close unloads `lvs0`,
whose mask and super block writes fail; ASan should report a heap-use-after-free in the
"Unable to unregister bdev" message of `bdev_finish_unregister_bdevs_iter()`, on memory freed by
`lvol_free()` under `spdk_lvs_unload()`.

As unit tests in `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c` (written from the stock stubs;
not run on stock):

- Part 3, with the file's stubs as they are: create a store with one lvol (as `ut_bdev_finish()`
  does, `spdk-26.09/test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c:1394`), call
  `vbdev_lvs_fini_start()` (the store is skipped: its lvol is open), then
  `vbdev_lvol_destroy(lvol, ...)`. The `spdk_lvs_unload()` stub frees the lvol (`:500-520`), and
  the `spdk_lvol_destroy()` stub reads its `ref_count` (`:652-666`): ASan should report a
  heap-use-after-free.
- Part 1: the same store, `vbdev_lvs_fini_start()`, then `spdk_bdev_unregister(lvol->bdev, ...)`,
  with the `spdk_lvs_unload()` stub reporting -EIO after it freed the store, and the
  `spdk_bdev_destruct_done()` stub (`:146-152`, which today asserts `bdeverrno == 0`) reading
  `bdev->name` on an error, as lib/bdev does: ASan should report a heap-use-after-free on the
  name.

### Impact

A heap use after free, and a corrupted bdev list, in a process that is shutting down: part 1
whenever a store's base fails writes at shutdown (a lost NVMe-oF path, a failing drive), part 3 for
a delete that races the shutdown. A crash at shutdown can lose what the shutdown was still to do
(other stores' clean unloads, so their next load is a dirty one).

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14):
`module/bdev/lvol/vbdev_lvol.c`, `lib/lvol/lvol.c`, `include/spdk_internal/lvolstore.h` and
`test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c` are byte-identical to v26.09, with the lines
above. `lib/bdev/bdev.c` changed elsewhere; `bdev_finish_unregister_bdevs_iter()` is unchanged at
`lib/bdev/bdev.c:2551-2566` (the second removal at `:2565`), `bdev_destroy_cb()` calls the
destruct at `:8729`, `spdk_bdev_destruct_done()` is at `:8738-8744`, and
`bdev_unregister_unsafe()` removes the bdev at `:8790`. `subsystem_fini_done()` still calls
`spdk_rpc_finish()` (`lib/event/app.c:1107-1112`). **Still present** (all three).

---

## Notes (not for posting)

- Part 1 was found by the lab case `lab.takeover` part (d): a CN cut from its DNs, its mirrors
  frozen, was stopped, and AddressSanitizer aborted `dnv_tgt` in that log line. There the -EIO
  came from the fork's lib/lvol, which abandons a blobstore whose unload fails (fork changes 19 to
  24), not from the stock `bs_unload_finish()` path the rpc.py sequence above uses; that sequence
  was not run. Parts 2 and 3 were found by a review of the fix of part 1, not by a lab case.
- Fixed in the fork by fork changes 47 (`bdev/lvol: no destruct error for a failed unload at
  shutdown`), 48 (`bdev/lvol: no destruct error for a failed close at shutdown`) and 49
  (`bdev/lvol: refuse an lvol delete at shutdown`), each with a `vbdev_lvol_ut` test that fails
  without it (`ut_bdev_finish_unload_error`, `ut_bdev_finish_close_error`,
  `ut_lvol_destroy_at_shutdown`). lib/bdev is not changed. The fork's tests use stubs of its own
  (an unload result, a deferred unload), so the unit-test steps above are written against the
  stock stubs, by reading them.
- Left open in the fork: the paths of the last paragraph of part 3
  ([docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md) section 5, "The lvol bdev at
  shutdown"; a known limit: [open_questions.md](../../open_questions.md) B6). They stay unfixed
  and are reported as this draft (decision rows 83 and 116 of
  [docs/DECISIONS.md](../DECISIONS.md)); the agent avoids these paths by unloading its stores
  before it stops the process.
- The -ENOMEM return of stock `spdk_lvs_unload()` after it freed the lvols
  (`spdk-26.09/lib/lvol/lvol.c:899-903`, no callback) is a further defect of the same function,
  fixed in the fork by fork change 23 (`lib/lvol: spdk_lvs_unload always calls back, and never
  orphans the blobstore`; changelog entry `lvs_unload_contract`); it is not in this draft.
