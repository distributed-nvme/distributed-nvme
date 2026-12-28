<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a change of an esnap clone's back device does not wait for reads in flight to the old one

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `blob_freeze_io()` waits for no IO in flight, so `set_parent`,
`set_external_parent` and a snapshot of an esnap clone destroy the external snapshot's channels
(and the device) under reads still in flight to it

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (esnap clones; reached through lib/lvol and the lvol bdev)

### What happens

`blob_freeze_io()` raises `frozen_refcnt` and sends one empty message to every thread that has a
blobstore channel (`blob_io_sync()`, `spdk-26.09/lib/blob/blobstore.c:487-491`, `:526-548`). After
it completes, new IO of the blob on every thread is queued (`blob_request_submit_op_single()`,
`:3198-3211`), but IO submitted before the freeze is not waited for: there is no count of IO in
flight per blob.

A read of an unallocated cluster of an esnap clone goes to the external snapshot's device on the
thread's esnap channel (`bs_batch_read_bs_dev()` with the channel taken by `bs_batch_open()` or
`bs_sequence_start_blob()`, `spdk-26.09/lib/blob/request.c:336-347`, `:118-141`). The paths that
change an esnap clone's back device run right after the freeze:

- `blob_set_back_bs_dev()` (used by `spdk_bs_blob_set_parent()`,
  `spdk_bs_blob_set_external_parent()`, `spdk_blob_set_esnap_bs_dev()`): once frozen, it calls
  the device's `destroy_channel()` for the blob's esnap channel on every thread
  (`blob_esnap_destroy_bs_dev_channels()` with `abort_io` true, which aborts only the ops queued
  by the freeze, `spdk-26.09/lib/blob/blobstore.c:10305-10341`, `:10455-10474`), then destroys
  the old device (`blob_frozen_set_back_bs_dev()` -> `blob_unref_back_bs_dev()`, `:10421-10437`,
  `:349-353`).
- A snapshot of an esnap clone, once the original blob is frozen, starts the same channel sweep
  on it (`bs_snapshot_freeze_cpl()`, `:6805-6810`); the device moves to the snapshot and stays.

A read submitted just before the freeze can still be outstanding on such a channel when the
sweep releases it, and, in the first case, when the device is destroyed. For a bdev-backed
external snapshot (`module/blob/bdev/blob_bdev.c`), `destroy_channel()` puts the bdev channel
(`spdk-26.09/module/blob/bdev/blob_bdev.c:382-410`) and `destroy()` closes the descriptor
(`:412-443`); the bdev layer frees a channel without waiting for its outstanding IO
(`bdev_channel_destroy()`, `spdk-26.09/lib/bdev/bdev.c:5074-5096`), so the read's completion
would touch freed state.

### How to reproduce

The blob unit test's esnap device (`test/unit/lib/blob/blob.c/esnap_dev.c`) completes reads
inline (`spdk-26.09/test/unit/lib/blob/blob.c/esnap_dev.c:159-183`), so a unit test cannot hold
a read in flight without a device that defers completions. With rpc.py and a delay bdev as the
external snapshot (not run):

```
scripts/rpc.py bdev_malloc_create -b src 16 4096
scripts/rpc.py bdev_delay_create -b src -d slow_src -r 2000000 -t 2000000 -w 0 -n 0
scripts/rpc.py bdev_malloc_create -b src2 16 4096
scripts/rpc.py bdev_malloc_create -b base 64 4096
scripts/rpc.py bdev_lvol_create_lvstore base lvs0
scripts/rpc.py bdev_lvol_clone_bdev slow_src lvs0 eclone      # an esnap clone of slow_src
scripts/rpc.py nbd_start_disk lvs0/eclone /dev/nbd0
dd if=/dev/nbd0 of=/dev/null bs=4096 count=1 iflag=direct &  # a read that waits 2 s in slow_src
sleep 0.5
scripts/rpc.py bdev_lvol_set_parent_bdev lvs0/eclone src2      # changes the back device meanwhile
wait
```

Expected: the parent change waits for the read (or the read is completed or failed cleanly).
By reading the code, the esnap channel of the nbd thread is released and `slow_src`'s descriptor
closed while the read is still held in the delay bdev; an AddressSanitizer build should report
the read's completion. `bdev_lvol_snapshot lvs0/eclone snap` in place of the parent change opens
the same window for the channel (not for the device).

### Impact

A use of freed memory when a read to the external snapshot completes after the channel or the
device was released, on any change of an esnap clone's back device made while host reads are in
flight (the lvol RPCs `bdev_lvol_set_parent`, `bdev_lvol_set_parent_bdev`, `bdev_lvol_snapshot`
on an esnap clone). The caller cannot avoid it from inside lib/blob's API: the freeze is the
function's own.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/blob/request.c`, `module/blob/bdev/blob_bdev.c` and the unit test's `esnap_dev.c` are
byte-identical to v26.09 (`blob_freeze_io()` at `lib/blob/blobstore.c:526-548`). `lib/bdev/bdev.c`
differs from v26.09, but `bdev_channel_destroy()` (now `lib/bdev/bdev.c:5124-5146`) is the same
and still does not wait for outstanding IO. **Still present.**

---

## Notes (not for posting)

- Named while writing the fork's detach of an esnap clone (fork change 42, `lib/blob: detach an
  esnap clone from its external snapshot`): the fork's freeze waits for cluster allocations and
  frees in flight only, and the fork's detach has the same window, which dnv's CN agent closes
  outside the fork: the agent detaches only while every gate that can read the lvol is suspended
  (decision row 71 of [docs/DECISIONS.md](../DECISIONS.md)). A known limit:
  [open_questions.md](../../open_questions.md) B4.
- Not fixed in the fork (decision row 77); reported as this draft (decision rows 78 and 116).
- What is shown and what is read: nothing was run. The window is from reading the v26.09 code;
  the consequence in the bdev layer (`bdev_channel_destroy()` frees the channel with IO
  outstanding) is from reading `lib/bdev/bdev.c` and was not followed into every module. The
  rpc.py sequence was not run; the read's delay and the timing are a guess at a window wide
  enough. The fork's own unit test of the detach notes that its esnap device completes reads
  inline and so cannot show this.
