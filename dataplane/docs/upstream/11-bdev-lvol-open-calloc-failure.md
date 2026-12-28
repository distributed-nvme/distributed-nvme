<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# bdev/lvol: an lvol open that fails for lack of memory crashes the store's examine

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** bdev/lvol: `spdk_lvol_open()` answers its own -ENOMEM with a NULL lvol, and
`_vbdev_lvs_examine_finish()` dereferences it

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/lvol and the lvol bdev module (examine of an lvol store)

### What happens

When the examine of a base bdev has loaded an lvol store, it opens every lvol with
`spdk_lvol_open(lvol, _vbdev_lvs_examine_finish, req)`
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1718-1721`).

`spdk_lvol_open()` reports two of its errors with a NULL lvol: a NULL argument (-ENODEV) and the
failure of its own request allocation (-ENOMEM, `spdk-26.09/lib/lvol/lvol.c:171-176`). Its other
errors pass the lvol (-EBUSY at `:159-163`; a failed blob open through `lvol_open_cb()`,
`:127-143`).

`_vbdev_lvs_examine_finish()` handles every error by removing the lvol from the store's list
first, and for -ENOMEM moves it to a retry list (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1583-1588`):

```
if (lvolerrno != 0) {
        TAILQ_REMOVE(&lvs->lvols, lvol, link);
        if (lvolerrno == -ENOMEM) {
                TAILQ_INSERT_TAIL(&lvs->retry_open_lvols, lvol, link);
```

The retry is meant for a blob open that failed with -ENOMEM, where `lvol` is set. When the
request allocation itself fails, `lvol` is NULL and `TAILQ_REMOVE()` dereferences it: the
application crashes during examine. `spdk_lvol_open()` is also called from the retry path
(`:1605-1610`), with the same result.

### How to reproduce

By reading; not run. The unit tests can show both halves:

1. lib/lvol (`test/unit/lib/lvol/lvol.c/lvol_ut.c`, which includes `lvol.c` and links the
   `calloc` wrapper of `include/spdk_internal/mock.h`): load a store with one lvol, then
   `MOCK_SET(calloc, NULL)`, `spdk_lvol_open(lvol, cb, NULL)`, `MOCK_CLEAR(calloc)`: the callback
   gets `lvol == NULL` with -ENOMEM.
2. The lvol bdev module (`test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`, where lib/lvol is a
   stub): the stub already injects -ENOMEM once (`g_lvol_open_enomem`,
   `spdk-26.09/test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c:254-267`), but with the lvol set,
   as for a failed blob open. Make it answer `(NULL, -ENOMEM)`, as the real function does when
   its request allocation fails, and run the examine of a store with an lvol: the test crashes in
   `_vbdev_lvs_examine_finish()`.

### Impact

A crash (NULL dereference) of the application when a small allocation fails while lvol stores
are examined at start-up or on a bdev's arrival. Low likelihood, but the -ENOMEM retry path
exists precisely for memory pressure and crashes on this branch of it.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/lvol/lvol.c` and
`module/bdev/lvol/vbdev_lvol.c` are byte-identical to v26.09 (`spdk_lvol_open()` at
`lib/lvol/lvol.c:145-186`, `_vbdev_lvs_examine_finish()` at
`module/bdev/lvol/vbdev_lvol.c:1577-1616`). **Still present.**

---

## Notes (not for posting)

- Named, in one line and with no test, among the known gaps of the fork's load tracking (fork
  changes 26 to 29). Not fixed in the fork (a known limit:
  [open_questions.md](../../open_questions.md) B5); reported as this draft (decision rows 78 and
  116 of [docs/DECISIONS.md](../DECISIONS.md)).
- The fork changes the retry around this code (fork change 27: "An lvol open that fails for lack
  of memory is retried even when no other open is in flight",
  `blobstore/spdk/changelog.d/lvol/hotremove_during_load.md`) but not this NULL case: the fork's
  `_vbdev_lvs_examine_finish()` still removes the lvol from the list before it looks at the
  error.
- What is shown and what is read: nothing was run. Both halves are from reading v26.09; the two
  unit-test steps were not written.
