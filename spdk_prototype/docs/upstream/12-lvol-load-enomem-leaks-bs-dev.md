<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# lvol: an early failure of an lvol store load does not destroy the `bs_dev` it was given

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** lvol: `lvs_load()` (and `spdk_lvs_grow()`) call back on their early errors without
destroying the `bs_dev`; the base bdev's descriptor leaks

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/lvol (reached through the lvol bdev module's examine)

### What happens

`spdk_bs_load()` takes ownership of the `bs_dev` it is given: on every early failure it calls
`dev->destroy(dev)` before the callback (`spdk-26.09/lib/blob/blobstore.c:5139-5164`), and a
later failure frees the blobstore with its device. Callers rely on that: the lvol bdev module's
examine does not destroy the `bs_dev` it created when the load fails ("On error blobstore destroys
bs_dev itself", `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1676`, `:1681`).

`lvs_load()`, behind `spdk_lvs_load()` and `spdk_lvs_load_ext()`, has three failures before it
calls `spdk_bs_load()`, and none of them destroys the `bs_dev`
(`spdk-26.09/lib/lvol/lvol.c:436-458`):

- invalid options (`lvs_opts_copy()` fails): -EINVAL;
- the request allocation fails: -ENOMEM;
- the lvol store allocation (`lvs_alloc()`) fails: -ENOMEM.

The offline grow, `spdk_lvs_grow()`, has the same two -ENOMEM returns before `spdk_bs_grow()`
(`spdk-26.09/lib/lvol/lvol.c:1779-1791`).

For a bdev, the `bs_dev` holds an open descriptor of the base bdev
(`spdk_bdev_create_bs_dev_ext()`, `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1743-1744`). After
such a failure nobody holds that `bs_dev`: the descriptor stays open, and a later hot-remove of
the base finds no lvol store for it (`vbdev_lvs_hotremove_cb()`, `:143-154`) and closes nothing,
so the base's unregister does not complete.

### How to reproduce

By reading; not run. In `test/unit/lib/lvol/lvol.c/lvol_ut.c`, which includes `lvol.c` and links
the `calloc` wrapper: give the test device a `destroy` callback that counts, then
`MOCK_SET(calloc, NULL)`, `spdk_lvs_load(&dev.bs_dev, cb, NULL)`, `MOCK_CLEAR(calloc)`: the
callback gets -ENOMEM and the device's `destroy` was not called (expected: called once, as
`spdk_bs_load()` does on its own early failures).

### Impact

A leaked base descriptor (and `bs_dev`) after an lvol store load that failed for lack of memory;
the base bdev then cannot be deleted to completion. Only -ENOMEM reaches it through the lvol bdev
module, whose options always pass `lvs_opts_copy()`; a direct caller of `spdk_lvs_load_ext()`
with bad options reaches the -EINVAL case too. Low likelihood, but the leak is permanent.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/lvol/lvol.c`,
`lib/blob/blobstore.c` and `module/bdev/lvol/vbdev_lvol.c` are byte-identical to v26.09
(`lvs_load()` at `lib/lvol/lvol.c:420-473`, `spdk_lvs_grow()` at `:1765-1801`). **Still present.**

---

## Notes (not for posting)

- Found by a review of the fork's load tracking (fork changes 26 to 29), as a minor stock defect.
  Not fixed in the fork (a known limit: [open_questions.md](../../open_questions.md) B5); reported
  as this draft (decision rows 78 and 116 of [docs/DECISIONS.md](../DECISIONS.md)).
- What is shown and what is read: nothing was run. The `lvs_load()` cases and the `spdk_lvs_grow()`
  case are from reading the code. The unit-test steps
  were not written.
