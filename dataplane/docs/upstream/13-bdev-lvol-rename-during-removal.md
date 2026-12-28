<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev/lvol: an lvol store rename in flight when the store is unloaded uses the freed store

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** lvol: `spdk_lvs_unload()` does not see an `spdk_lvs_rename()` in flight; the rename's
callbacks then use the freed lvol store, or the unload leaves the blobstore loaded

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/lvol and the lvol bdev module

### What happens

`spdk_lvs_rename()` opens the store's super blob, sets its "name" xattr, syncs and closes it,
and only then updates `lvs->name` and calls back (`spdk-26.09/lib/lvol/lvol.c:755-856`). Its
request keeps a pointer to the store (`req->lvol_store`, `:851`), and the lvol bdev module's
callback walks the store's lvols to change the bdev aliases
(`_vbdev_lvs_rename_cb()`, `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:311-328`).

`spdk_lvs_unload()` refuses only when an lvol has an action in progress or is open
(`spdk-26.09/lib/lvol/lvol.c:881-891`); a rename of the store is neither. It then frees the
lvols, calls `spdk_bs_unload()`, and frees the store right after that call, whatever it answers
(`:893-912`). The lvol bdev module unloads a store this way on a hot-remove of its base bdev
(`vbdev_lvs_hotremove_cb()` -> `vbdev_lvs_unload()` -> `_vbdev_lvs_remove()`,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:143-154`, `:436-493`); `_vbdev_lvs_remove()` does not
look for a rename either.

Two outcomes, depending on where the rename is:

- **The super blob's open still in flight** (it enters `bs->open_blobs` only when the open
  completes, `spdk-26.09/lib/blob/blobstore.c:8707`): `spdk_bs_unload()` finds no open blob and
  goes ahead; the store is freed at once. When the open completes, `lvs_rename_open_cb()` reads
  `req->lvol_store->new_name` and writes `req->lvol_store->super_blob`
  (`spdk-26.09/lib/lvol/lvol.c:794-816`) in the freed store, and syncs a blob of a blobstore that
  is being unloaded.
- **The super blob open** (between the open and the close): `spdk_bs_unload()` answers -EBUSY
  ("Blobstore still has open blobs", `spdk-26.09/lib/blob/blobstore.c:6026-6030`), but the store
  and its lvols are freed anyway, so the blobstore stays loaded with nobody to unload it, and the
  base bdev's descriptor stays open. The rename's later callbacks (`lvs_rename_sync_cb()`,
  `lvs_rename_cb()`, `spdk-26.09/lib/lvol/lvol.c:755-792`, then `_vbdev_lvs_rename_cb()`) read
  and write the freed store and walk its freed lvol list.

`spdk_lvs_destroy()` (`bdev_lvol_delete_lvstore`) has the same pre-check and frees the store
after `spdk_bs_destroy()` without looking at its result (`spdk-26.09/lib/lvol/lvol.c:926-981`),
so a delete of the store during a rename meets the same window; that variant was not followed in
detail.

### How to reproduce

By reading; not run. With rpc.py, a delay bdev under the store widens the window of the super
blob's open (its read):

```
scripts/rpc.py bdev_malloc_create -b m0 64 4096
scripts/rpc.py bdev_delay_create -b m0 -d slow0 -r 1 -t 1 -w 1 -n 1
scripts/rpc.py bdev_lvol_create_lvstore slow0 lvs0
scripts/rpc.py bdev_delay_update_latency slow0 avg_read 2000000
scripts/rpc.py bdev_delay_update_latency slow0 p99_read 2000000
scripts/rpc.py bdev_lvol_rename_lvstore lvs0 lvs1 &     # its super blob read waits 2 s
sleep 0.5
scripts/rpc.py bdev_delay_delete slow0                  # hot-remove of the base: unloads lvs0
wait
```

Expected: the unload waits for the rename, or one of them is refused. By reading the code, the
rename's open completes after the store was freed, and an AddressSanitizer build should report a
heap use after free in `lvs_rename_open_cb()` (or in `lvs_rename_cb()` if the delay bdev fails
the read on its removal). In `test/unit/lib/lvol/lvol.c/lvol_ut.c` the blobstore stub completes
`spdk_bs_open_blob()` inline, so a unit test needs a stub that defers the open's callback.

### Impact

A use of freed memory (the store, its lvols) and, in the second case, a blobstore and base
descriptor that stay open for good, when a store rename overlaps the removal of the store's base
bdev. Both are operator actions that a management plane can issue at the same time.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/lvol/lvol.c`,
`lib/blob/blobstore.c` and `module/bdev/lvol/vbdev_lvol.c` are byte-identical to v26.09
(`spdk_lvs_rename()` at `lib/lvol/lvol.c:818-856`, `spdk_lvs_unload()` at `:869-913`).
`module/bdev/delay/vbdev_delay.c` differs from v26.09; the commands above were checked against
both trees' `python/spdk/cli/bdev.py` for `bdev_delay_create` only. **Still present.**

---

## Notes (not for posting)

- Named, in one line ("a rename in flight when a removal of the store starts (stock)") and with no
  analysis, among the known gaps of the fork's load tracking (fork changes 26 to 29). Not fixed in
  the fork (a known limit: [open_questions.md](../../open_questions.md) B5); reported as this
  draft (decision rows 78 and 116 of [docs/DECISIONS.md](../DECISIONS.md)).
- What is shown and what is read: the two outcomes above are this draft's own reading of
  v26.09; that one line does not say which path it meant. Nothing was run. The fork's
  `spdk_lvs_unload()` retries a blobstore -EBUSY (fork change 23,
  `blobstore/spdk/changelog.d/lvol/lvs_unload_contract.md`), which changes the second outcome in
  the fork but not the first.
