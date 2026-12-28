<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a load keeps the options' cluster shift, and IO past a blob's first cluster goes to the wrong cluster

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: a store whose cluster is not a power-of-two number of io units keeps the load
options' cluster shift; IO past a blob's first cluster lands in another cluster

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol)

### What happens

`bs_init_per_cluster_fields()` sets `pages_per_cluster_shift` and `io_units_per_cluster_shift`
only when the count is a power of two, and never clears them
(`spdk-26.09/lib/blob/blobstore.c:3973-3984`).

A load calls it twice on the same `struct spdk_blob_store`:

1. `bs_alloc()`, from the load options (`spdk-26.09/lib/blob/blobstore.c:4059`). With the default
   options (1 MiB cluster) over 4 KiB io units the count is 256 and the shift becomes 8.
2. `bs_parse_super()`, from the super block (`spdk-26.09/lib/blob/blobstore.c:5031`), and the same
   in `bs_load_grow_continue()` (`:9830`).

When the store's own cluster is not a power-of-two number of io units (for example a 12 KiB
cluster over 4 KiB blocks: 3 io units), the second call leaves the shift of the first one in
place. `bs_blob_io_unit_to_lba()` and `bs_io_unit_to_cluster_number()`
(`spdk-26.09/lib/blob/blobstore.h:587-606`, `:631-642`) use the shift whenever it is not zero, so
io unit `n` of a blob goes to `clusters[n >> 8]` plus `n % 3` instead of `clusters[n / 3]` plus
`n % 3`. The blob's whole first cluster maps right; every io unit past it maps into a lower
cluster. The division-based helpers next to them (`bs_io_unit_to_cluster_start()`,
`bs_num_io_units_to_cluster_boundary()`) stay right, so nothing fails:

- a read returns another cluster's bytes;
- a write to an unallocated cluster of a thin blob can find the wrong cluster allocated and write
  into it instead of allocating its own.

A store just created is not affected (`spdk_bs_init()` computes the fields once, from the
options that made it). Only a load with options whose cluster differs from the store's reaches
it. lib/lvol always loads with the default options (`lvs_bs_opts_init()`,
`spdk-26.09/lib/lvol/lvol.c:413-418`) and creates a store with any cluster size that is a
multiple of the block size (`spdk-26.09/lib/lvol/lvol.c:704-708`; `bs_opts_verify()` asks for a
multiple of 4 KiB, `spdk-26.09/lib/blob/blobstore.c:3930-3934`), so every lvol store whose
cluster is not a power-of-two number of blocks is reached at its first load. The stock test
`bs_load_custom_cluster_size` (`spdk-26.09/test/unit/lib/blob/blob.c/blob_ut.c:2670`) uses
4 MiB, a power of two, and does not see it.

### How to reproduce

With rpc.py and an nbd device (4 KiB blocks, 12 KiB clusters):

```
truncate -s 64M /tmp/aio0.img
scripts/rpc.py bdev_aio_create /tmp/aio0.img aio0 4096
scripts/rpc.py bdev_lvol_create_lvstore -c 12288 aio0 lvs0
scripts/rpc.py bdev_lvol_create -l lvs0 -t lv0 1          # thin, 1 MiB
scripts/rpc.py nbd_start_disk lvs0/lv0 /dev/nbd0
# io unit 0 (cluster 0) gets 0xA1, io unit 3 (the first of cluster 1) gets 0xB2
printf '\xa1%.0s' $(seq 4096) | dd of=/dev/nbd0 bs=4096 seek=0 oflag=direct
printf '\xb2%.0s' $(seq 4096) | dd of=/dev/nbd0 bs=4096 seek=3 oflag=direct
scripts/rpc.py nbd_stop_disk /dev/nbd0
scripts/rpc.py bdev_aio_delete aio0                       # unloads the store
scripts/rpc.py bdev_aio_create /tmp/aio0.img aio0 4096    # examine loads it again
scripts/rpc.py nbd_start_disk lvs0/lv0 /dev/nbd0
dd if=/dev/nbd0 bs=4096 skip=3 count=1 iflag=direct | od -An -v -tx1 | head -1
```

Expected `b2 b2 ...`; the code above returns `a1 a1 ...` (io unit 3 maps to `clusters[0] + 0`).

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c`, with the file's own helpers:

1. `spdk_bs_init()` with `opts.cluster_sz = 12 * BLOCKLEN` (12 io units);
2. a thin blob of 3 clusters; write one io unit of 0xA1 at io unit 0 and one of 0xB2 at io unit
   12; close it;
3. `ut_bs_reload()` with `spdk_bs_opts_init()` defaults (cluster 1 MiB, 256 io units);
4. `bs->io_units_per_cluster_shift` is 8 after the load (expected 0); reading io unit 12 returns
   0xA1 (expected 0xB2); a write to io unit 24 succeeds without allocating a third cluster and
   overwrites part of cluster 0.

### Impact

Silent data corruption: reads return other clusters' data and writes land in clusters of the
same blob that hold other data, with no error. Any lvol store created with a cluster size that is
not a power of two times the block size (`bdev_lvol_create_lvstore -c`, for example 3 MiB or
12 KiB over 4 KiB blocks) is affected from its first load (application restart or examine).

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/blob/blobstore.h` and `lib/lvol/lvol.c` are byte-identical to v26.09;
`bs_init_per_cluster_fields()` is at `lib/blob/blobstore.c:3973-3984`, its callers at `:4059`,
`:5031` and `:9830`. **Still present.**

---

## Notes (not for posting)

- Found while writing the fork's `md_size` (fork change 32).
- Fixed in the fork by fork change 50, `lib/blob: clear a stale cluster shift at load` (decision
  row 77 of [docs/DECISIONS.md](../DECISIONS.md); fork change 51 is its changelog entry), with the
  unit test `bs_load_cluster_not_pow2_io_units` in
  `blobstore/spdk/test/unit/lib/blob/blob.c/blob_ut.c`, which fails without the change as step 4
  says. The rpc.py sequence above was not run: it is the unit test's case carried to lib/lvol by
  reading the code.
- dnv's flows do not reach it: the cluster size is 1 MiB and the block size 4 KiB or 512 bytes.
