<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: the metadata thread's channel sizes its extent-page buffers before the load reads the md page size

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: after a load, extent-page writes from the metadata thread's channel overflow two
heap buffers when the store's md page is larger than 4 KiB and than the device's physical block

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol and bdev_lvol)

### What happens

Every blobstore channel holds two buffers of one md page each, `new_cluster_page` and
`release_cluster_page`, allocated with the store's md page size when the channel is created
(`bs_channel_create()`, `spdk-26.09/lib/blob/blobstore.c:3696-3712`).

A load creates the metadata thread's channel before it knows the store's md page size:

1. `bs_alloc()` takes the md page size from the load options, as the largest of 4 KiB, the
   device's physical block and `opts->md_page_size` (`spdk-26.09/lib/blob/blobstore.c:4004-4005`,
   `:4039`), registers the io_device and calls `bs_register_md_thread()` (`:4074-4076`), which
   gets `bs->md_channel` (`:6225-6234`). That channel's two buffers have the options' size.
2. `bs_parse_super()` then sets `bs->md_page_size` from the super block
   (`spdk-26.09/lib/blob/blobstore.c:5030`). The md channel keeps its buffers.

Channels created on other threads after the load get buffers of the right size. A channel taken
on the metadata thread after the load (`spdk_bs_alloc_io_channel()` returns the thread's
existing channel) is the md channel, with the small buffers.

When IO on that channel allocates a cluster of a blob with an extent table, the copy context
takes `ch->new_cluster_page` (`spdk-26.09/lib/blob/blobstore.c:2921`, `:2990`) and
`blob_insert_cluster_msg()` passes it to `blob_write_extent_page()` (`:9128`, `:9143`), which
clears `bs->md_page_size` bytes of it (`:9075`) and writes that many bytes from it to the device
(`:9054-9056`). A whole-cluster unmap of a thin blob does the same with `release_cluster_page`
(`:3316`, `:9208`). With a 16 KiB md page over 4 KiB physical blocks, each such write clears
12 KiB past the end of a 4 KiB heap buffer, and the device write reads past it.

lib/lvol loads with default options (`md_page_size` 0), so the md channel's buffers are
`max(4 KiB, physical block)`. bdev_lvol creates a store with an md page of 4 KiB to 64 KiB
(`bdev_lvol_create_lvstore -s`, `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:255-264`) and only
warns when it is larger than the physical block (`:280-282`). Every such store is reached at its
first load. The stock unit tests set the md page size equal to the physical block
(`g_phys_blocklen`), so a load with default options reads the same size.

IO that reaches the md channel: everything lib/lvol does with `spdk_bs_alloc_io_channel()` on
the metadata thread, including `bdev_lvol_inflate` and `bdev_lvol_decouple_parent`
(`spdk-26.09/lib/lvol/lvol.c:1683-1692`, `:1719-1728`), and lvol bdev IO submitted on the thread
that loaded the store (the app thread, for a store loaded by examine; for example an nbd disk
started by RPC, whose channel is taken on the RPC thread).

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (an ASan build reports it), in a suite
whose physical block is 4 KiB:

1. `spdk_bs_init()` with `opts.md_page_size = 4 * BLOCKLEN` (16 KiB);
2. unload, then `spdk_bs_load()` with `spdk_bs_opts_init()` defaults (on thread 0, the metadata
   thread);
3. on thread 0, `spdk_bs_alloc_io_channel()`; create a thin blob with an extent table and write
   one io unit to its first cluster.

Expected: the write completes. Observed by reading the code: `blob_write_extent_page()` clears
16 KiB of the md channel's 4 KiB `new_cluster_page` (a heap-buffer-overflow under ASan).
`bs->md_page_size` is 16 KiB after step 2 while the channel's buffers were allocated with 4 KiB.

With rpc.py (by reading the code; not run), on an aio bdev of 4 KiB blocks (bdev_aio sets no
physical block size, so the bdev layer makes it the block size):

```
truncate -s 256M /tmp/aio0.img
scripts/rpc.py bdev_aio_create /tmp/aio0.img aio0 4096
scripts/rpc.py bdev_lvol_create_lvstore -s 16384 aio0 lvs0
scripts/rpc.py bdev_lvol_create -l lvs0 -t lv0 16
scripts/rpc.py bdev_aio_delete aio0                       # unloads the store
scripts/rpc.py bdev_aio_create /tmp/aio0.img aio0 4096    # examine loads it on the app thread
scripts/rpc.py nbd_start_disk lvs0/lv0 /dev/nbd0
dd if=/dev/urandom of=/dev/nbd0 bs=4096 count=1 oflag=direct
```

The write allocates the lvol's first cluster through the md channel. A build with ASan reports a
heap-buffer-overflow in `blob_write_extent_page()`; without it the heap is silently corrupted.
`bdev_lvol_inflate` of a clone in such a store reaches the same code.

### Impact

Heap corruption (12 KiB past a 4 KiB buffer for a 16 KiB md page; up to 60 KiB for 64 KiB), and
an extent page written to the device with bytes read past the buffer, on every cluster
allocation or whole-cluster unmap through the metadata thread's channel of a loaded store whose
md page is larger than 4 KiB and than the device's physical block.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/lvol/lvol.c` and `module/bdev/lvol/vbdev_lvol.c` are byte-identical to v26.09; the buffers
are allocated at `lib/blob/blobstore.c:3696` and `:3705`, the md channel is taken at `:6227`
from `bs_alloc()` (`:4076`), and `bs_parse_super()` changes `md_page_size` at `:5030`.
**Still present.**

---

## Notes (not for posting)

- Found while writing the fork's `md_size` (fork change 32). The fork keeps the stock code, and the
  defect is reported as this draft (decision rows 77 and 78 of
  [docs/DECISIONS.md](../DECISIONS.md)); a known limit:
  [open_questions.md](../../open_questions.md) B3.
- The fork's `md_size` tests avoid it by passing the md page size to their loads; no test in the
  fork reproduces it. The unit-test steps and the rpc.py sequence above were not run: they follow
  from the code.
- dnv's flows do not reach it while the prototype uses 4 KiB md pages; with a larger md page the
  hydrate of a clone (`bdev_lvol_hydrate`, fork changes 41, 52 and 53, on the metadata thread)
  would.
