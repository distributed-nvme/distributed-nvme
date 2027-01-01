<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: `bs_sequence_start_blob()` asserts when an esnap device cannot give a channel

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: a debug build aborts in `bs_sequence_start_blob()` when an esnap clone's
external snapshot cannot create an I/O channel (for example, an NVMe-oF bdev during a reset)

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (esnap clones); seen with a bdev_nvme external snapshot

### What happens

An op of an esnap clone that may read the external snapshot takes the thread's channel to it,
made on first use by the device's `create_channel()` (`blob_esnap_get_io_channel()`,
`spdk-26.09/lib/blob/blobstore.c:10221-10268`). When the device cannot make one, that function
logs "back channel allocation failed" and returns NULL (`:10246-10250`). The two places that take
the channel treat NULL differently:

- `bs_batch_open()` (`spdk-26.09/lib/blob/request.c:335-375`) returns NULL, and its callers fail
  the op with -ENOMEM: a read of a hole in one cluster.
- `bs_sequence_start_blob()` (`request.c:119-141`) runs `assert(false)` first (`:136`). Its comment
  calls a NULL a logic error or out of memory. A release build returns NULL, and every caller
  fails the op with -ENOMEM:
  - the copy of a cluster's first write (`blobstore.c:2963-2970`);
  - a split op (`:3150-3155`);
  - a readv or writev (`:3554-3558`, `:3572-3576`).

A device that cannot give a channel for now is neither a logic error nor out of memory. A
bdev_nvme bdev makes its channel's qpair in `nvme_qpair_create()`
(`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3676-3738`). While the controller is resetting, the
qpair cannot be created, and the failure is ignored only when both `reconnect_delay_sec` and
`bdev_retry_count` are non-zero (`:3718-3732`, the comment at `:3721`). With `bdev_retry_count` 0:

1. `spdk_get_io_channel()` fails;
2. the first read of a hole of an esnap clone on a thread without a channel yet (a readv, as the
   lvol bdev submits) aborts a debug build.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (esnap suite; run in a fork against this
code):

1. an esnap clone E of 4 clusters over a `ut_esnap_dev`, with
   `E->back_bs_dev->create_channel` replaced by a function that returns NULL;
2. `spdk_blob_io_read()` of a hole: -ENOMEM;
3. `spdk_blob_io_readv()` of a hole: aborts at
   `request.c:136: bs_sequence_start_blob: Assertion 'false' failed`.

Steps 2 and 3 were run in all five configurations. With the assert removed, these also fail
with -ENOMEM and nothing is allocated: a read and a readv across two clusters, a write and a
writev to an unallocated cluster, and a cluster-by-cluster copy. With `create_channel` restored,
they all succeed.

With rpc.py (not run as written):

1. a target with `bdev_set_options --bdev-retry-count 0`;
2. an esnap clone whose external snapshot is an NVMe-oF bdev (`ctrlr_loss_timeout_sec -1`,
   `reconnect_delay_sec 1`), exported, read by a host on a thread that has not read it yet;
3. remove the source target's listener, so that the controller resets;
4. read a hole of the clone.

### Impact

A debug build of a target with esnap clones over NVMe-oF bdevs aborts when the source is
unreachable. A release build fails the op with -ENOMEM.

Note: the lvol bdev completes -ENOMEM as `SPDK_BDEV_IO_STATUS_NOMEM` (`lvol_op_comp()`,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:862-877`). lib/bdev then retries it every 10 ms with
no deadline (`spdk-26.09/lib/bdev/bdev.c:1773-1774`), logging each time, until the source is
back. An error other than -ENOMEM would let the I/O fail up the stack instead.

### Fix (as tested in a fork)

Remove the assert. Every caller already handles NULL.

A second point in stock, on the same path: the first write's copy gives back its new cluster but
not the metadata page that `bs_allocate_cluster()` may have claimed for a new extent page
(`blobstore.c:205`, `:2963-2970`). That page stays marked used.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14).

- `lib/blob/request.c`, `lib/blob/blobstore.c` and `module/bdev/lvol/vbdev_lvol.c` are
  byte-identical to v26.09.
- `module/bdev/nvme/bdev_nvme.c` and `lib/bdev/bdev.c` differ, with the same rule in
  `nvme_qpair_create()` (`module/bdev/nvme/bdev_nvme.c:3737`, the check at `:3787`) and the same
  10 ms retry (`lib/bdev/bdev.c:1773-1774`).

**Still present.**

---

## Notes (not for posting)

- **Found:** by the lab case `clone_source`, debug stage. With the source pool's export cut, the
  destination CN (`bdev_retry_count` 0 by mirror/design/CONTRACTS.md section 4) aborted at the
  assert (`request.c:156` in the fork without fork change 56).
- **Fixed in the fork:** fork change 56 (`lib/blob: a failed channel to an external snapshot fails
  the op, not the process`). Its test `blob_esnap_channel_fails` aborts at the assert in all five
  configurations without the fix and passes with it.
- **The extent page:** the fork's version of the first write's copy gives the page back (blob_ut's
  test of a failed copy-on-write allocation says "Stock released neither").
- **In this stack:** with the -ENOMEM of the fix and the retry of the note above, a host read of a
  clone whose channel to the source cannot be made waits inside the lvol bdev, retried every
  10 ms, and does not fail up to the destination's gate, which holds a failed read for the pool's
  `hold_ms` ([lab/README.md](../../lab/README.md), `lab.clone_source`).
- **One dead path of several:** a clone's source is one multipath bdev with a path per cntlr of
  the source pool, and a new channel is refused while one path cannot make its qpair, a disabled
  path aside. The CN agent does not disable such a path: a `bdev_nvme_disable_controller` that
  meets a failed reconnect's disconnect runs the controller's references down to 0 (draft 25). So
  a thread that opens its first channel to the source while one path is down retries as above
  until that path is back or the worker's request drops it (the repository's
  `doc/llm/cnagent.md`, Known limits).
