<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a load uses the layout fields of a super block as read: a division by zero, a 32-bit mask buffer, asserts in place of checks

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `bs_super_validate()` checks no layout field of the super block; a load, a grow or
a dump of a super block with a valid CRC divides by zero, reads a mask past its buffer, or walks
metadata pages past the store

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol: every examine of a bdev that carries a super
block of bstype `LVOLSTORE`)

### What happens

`bs_super_validate()` checks the version, the signature, the CRC, the bstype and that `size` is
not above the device (`spdk-26.09/lib/blob/blobstore.c:1839-1878`). Every other field of the super
block is used as read:

- `bs_parse_super()` divides `size` by `cluster_size` (`spdk-26.09/lib/blob/blobstore.c:5028`) and
  gives the quotient to a bit array that counts in 32 bits (`:5032`);
  `bs_init_per_cluster_fields()` divides `cluster_size` by `md_page_size` and by `io_unit_size`
  (`:3976`, `:3980`), and a quotient of 0 is a later divisor. The offline grow divides the super
  block's size (`:9827`) and the device's size (`:9906`), and the live grow the device's size
  (`:10062`), by `cluster_size`.
- The three mask reads of a clean load size their buffers with a 32-bit product of the mask's
  length and `md_page_size` (`:4550`, `:4531`, `:4483`) and then read the whole mask, the length
  in pages, into that buffer. A `used_page_mask_len` of 0x100001 with 4 KiB pages makes a 4 KiB
  buffer for a read of 4 GiB.
- The masks' own `type` and `length` are checked only by asserts (`:4421-4429`, `:4456-4464`,
  `:4509-4518`), which a release build does not have; a used-page mask whose length is not
  `md_len` is logged and then used.
- A dirty load rebuilds the masks and writes them at its end (`bs_load_write_used_md()`, called
  at `:4842`), and every unload writes them again (`:5955`, `:5971`, `:5991`), into buffers of the
  super block's mask lengths (`:4116`, `:4149`, `:4182`, the same 32-bit products) with
  `total_clusters` or `md_len` bits: a mask length too small for what it tracks writes past the
  buffer, in the dirty load itself and at every unload.
- `md_start + md_len` is not bounded: the metadata pages are numbered in 32 bits
  (`bs_dump_read_md_page()`, `:5466`), and `total_data_clusters` underflows when they end past
  the store.
- `bs_dump_super_cpl()` checks only the signature before `bs_parse_super()` (`:5473-5526`).

### How to reproduce

An image whose page 0 is a super block of version 3, bstype `LVOLSTORE`, with a valid CRC, a size
inside the device, and `cluster_size` 0 (any other field as `spdk_bs_init()` writes it), loaded by
examine:

```
truncate -s 8G /tmp/s0.img
# write the crafted super block over the first 4 KiB of /tmp/s0.img
scripts/rpc.py bdev_aio_create /tmp/s0.img s0 4096      # the lvol module's examine loads it
```

The examine's load stops the process with SIGFPE in `bs_parse_super()`. With
`used_page_mask_len` 0x100001 and the used-cluster mask at page 2 the load reads 4 GiB into a
4 KiB buffer; with `md_start` 0xfffffff0 and `md_len` 0x20 the metadata pages wrap 32 bits.

As unit tests in `test/unit/lib/blob/blob.c/blob_ut.c`, with the file's helpers: make a store,
unload it, change a field of the super block in `g_dev_buffer`, set its CRC again with
`blob_md_page_calc_crc()`, and call `spdk_bs_load()`, `spdk_bs_grow()` or `spdk_bs_dump()`:
`cluster_size` 0 stops the program with SIGFPE in each; a used-page mask whose `type` or
`length` is damaged in a clean store fails an assert.

### Impact

A super block that passes the CRC and names a layout no `spdk_bs_init()` writes crashes the
process that examines the bdev, or overflows the heap, instead of being answered as no store.
Such a block is not written by SPDK itself; it is met on a device that carries an old or foreign
image, or a damaged one whose CRC still matches. Every bdev that carries it is examined at
start-up when auto examine is on.

### Upstream master

`lib/blob/` of master at `b46ac3316ae3373bf557a20ff31be2b720a61998` (27.01-pre) is byte-identical
to v26.09, so the lines above are master's too. **Still present.**

---

## Notes (not for posting)

- Fixed in the fork by fork change 67, `lib/blob: check the super block's layout before a load
  uses it` (`bs_super_check_layout()` in `blobstore/spdk/lib/blob/blobstore.c`), with the unit
  tests `bs_load_super_layout`, `bs_load_mask_header`, `bs_dump_super_layout` and
  `bs_grow_super_layout` and the F-suite script `super_fields`.
- What was shown and what was read: a build of `blob_ut` with the fork's checks turned off (the
  mask header checks back to stock's asserts) ran the four tests: `cluster_size` 0 stopped
  `bs_load_super_layout`, `bs_dump_super_layout` and `bs_grow_super_layout` with SIGFPE, and a
  damaged used-page mask stopped `bs_load_mask_header` at its assert. The rpc.py sequence above was not run on stock SPDK (the
  F-suite loads through the fork's `bdev_lvol_load_lvstore`, which stock SPDK does not have); the
  mask read past the buffer and the wrap of the metadata pages are from reading the code.
- dnv's flows meet it where a store is loaded from a device that may carry an old image: a
  slice's mirror, and a disk node's disk before it is formatted. There `-EILSEQ` is the answer
  that allows a create over the device.
