<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a blobstore channel that goes with an esnap channel cached leaks the bdev esnap device

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `blob_esnap_destroy_bs_channel()` puts external-snapshot channels without the
device's `destroy_channel()`, so a bdev-backed esnap device is never freed

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (esnap clones), module/blob/bdev; reached through the lvol bdev

### What happens

Each blobstore channel keeps one channel per esnap clone to the clone's external snapshot, made
on first use by the device's `create_channel()` (`blob_esnap_get_io_channel()`,
`spdk-26.09/lib/blob/blobstore.c:10221-10268`, the call at `:10246`). There are two ways to give
such a channel back:

- the per-blob sweep of a close, a parent change or an esnap device change
  (`blob_esnap_destroy_one_channel()`, `:10305-10342`) calls the device's `destroy_channel()`
  (`:10336`);
- `blob_esnap_destroy_bs_channel()` (`:10385-10405`), which runs when the blobstore channel itself
  goes, calls `spdk_put_io_channel()` on it (`:10400`). It runs from `bs_channel_destroy()`
  (`:3742`, when the channel's last reference is put) and from `spdk_bs_free_io_channel()`
  (`:9324-9329`).

The bdev-backed device of module/blob/bdev counts its channels:

- `bdev_blob_create_channel()` takes a reference
  (`spdk-26.09/module/blob/bdev/blob_bdev.c:357-371`, `refs++` at `:366`);
- only `bdev_blob_destroy_channel()` drops one (`:382-410`);
- `bdev_blob_destroy()` drops the device's own reference (`:412-443`; set to 1 at `:561`) and
  frees the device only when `refs` reaches 0 (`bdev_blob_free()`, `:373-380`).

A channel given back by `blob_esnap_destroy_bs_channel()` never drops its reference. The bdev
channel is put and the descriptor is still closed by `bdev_blob_destroy()`, so the source bdev is
released. But the `struct blob_bdev` and its spinlock are never freed.

When it happens: an esnap clone is read at a hole (or written for the first time, which copies
from the external snapshot) on a thread other than the blobstore's metadata thread, and that
thread's blobstore channel goes before the clone is closed. The metadata thread's channel never
goes while the store is loaded (`bs->md_channel`, `:6227`). In tree, a thread's blobstore channel
is held by the lvol bdev's channels on that thread (`spdk_lvol_get_io_channel()`,
`spdk-26.09/lib/lvol/lvol.c:1640-1643`), so it goes when the last user of the lvol bdev on that
thread releases its channel. Examples:

- an NVMe-oF namespace removed from a subsystem: its poll groups put their channels;
- a bdev stacked on the lvol bdev that releases its base channels while it holds IO.

`spdk_bs_free_io_channel()` (`spdk-26.09/lib/lvol/lvol.c:1650`, `:2247`, `:2303`) does the same for
every esnap clone that has a channel on the calling thread.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (esnap suite). The suite's `ut_esnap_dev`
counts io_device references, which `spdk_put_io_channel()` balances, so wrap the device's
callbacks instead:

1. create and open an esnap clone E over a `ut_esnap_dev`;
2. replace `E->back_bs_dev->create_channel` and `->destroy_channel` with wrappers that count their
   calls and call the originals;
3. on thread 1, `ch1 = spdk_bs_alloc_io_channel(bs)`, then `spdk_blob_io_read(E, ch1, ...)` of an
   unallocated cluster; `poll_threads()`; creates = 1;
4. on thread 1, `spdk_put_io_channel(ch1)` (its last reference); `poll_threads()`;
5. `spdk_blob_close(E)`, or `spdk_bs_blob_detach_external_parent()` of E before it;
   `poll_threads()`.

Expected: destroys = 1, at step 4. Seen: destroys = 0 (creates 1). With `spdk_bs_free_io_channel()`
in step 4, also 0. With the detach before the put, 1, as expected.

With rpc.py and an ASan build (the order of a run that showed it, with another stack on top):

1. `spdk_tgt -m 0x1`;
2. a store on one bdev, and an esnap clone of another bdev (`bdev_lvol_clone_bdev`);
3. export the clone over NVMe-oF, connect a host, and read a block it never wrote;
4. `nvmf_subsystem_remove_ns`, then `bdev_lvol_delete` of the clone, then stop the target.

LeakSanitizer then reports 216 bytes from `spdk_bdev_create_bs_dev()` (`blob_bdev.c:544`) via
`vbdev_lvol_esnap_dev_create()` (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1956`) and
`blob_load_esnap()` (`spdk-26.09/lib/blob/blobstore.c:1510`), and 408 bytes of its spinlock.

### Impact

One `struct blob_bdev` (about 0.6 KiB with its spinlock) per esnap device whose channel went
this way, for as long as the process runs. No I/O error and no held descriptor. Sanitizer runs of
esnap clones under NVMe-oF fail.

### Fix (as tested in a fork)

Keep the device in `struct blob_esnap_channel` (`spdk-26.09/lib/blob/blobstore.c:56-60`), set it in
`blob_esnap_get_io_channel()`, and give the channel back through its `destroy_channel()` in
`blob_esnap_destroy_bs_channel()`. The unit test above then passes in all five blob_ut
configurations, and the other unit tests are unchanged.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14). `lib/blob/blobstore.c`,
`lib/lvol/lvol.c`, `module/bdev/lvol/vbdev_lvol.c` and `module/blob/bdev/blob_bdev.c` are
byte-identical to v26.09: `blob_esnap_destroy_bs_channel()` is at
`lib/blob/blobstore.c:10385-10405`, with the put at `:10400`. **Still present.**

---

## Notes (not for posting)

- **Found:** under LeakSanitizer, by the lab's cases `clone` and `live_migration` (the
  destination CN, debug stage).
- **Where in this stack:** the host's reads of holes go through `dnv_gate` on an nvmf poll group's
  thread. The gate's suspend before the detach drains and puts its base channel (gate
  [design/DESIGN.md](../../gate/design/DESIGN.md) 5.1). That is the last reference to the
  thread's blobstore channel.
- **What was shown:**
  - the leak report of those cases;
  - a counting probe in a copy of the fork's blob_ut: 1 create and 0 destroys in the lab's order
    and with a close, 1 and 1 in the control;
  - fork change 57 (`lib/blob: give an esnap channel back through its device when a channel
    goes`), whose test `blob_esnap_bs_channel_gives_back` fails 6 asserts in each configuration
    without the fix and passes with it.
- **Not run:** the rpc.py steps above, as written.
- **Fixed in the fork** (fork change 57): the leak fails the sanitizer check of the lab's debug
  stage.
- **Related:** draft 09 names the same `spdk_put_io_channel()` from reading only; its main point,
  that `spdk_bs_free_io_channel()` empties a shared channel's tree, is not fixed by fork change 57.
