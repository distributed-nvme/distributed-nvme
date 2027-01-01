<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# Upstream report drafts: stock SPDK defects found by dnv's data plane

Ready-to-post drafts for SPDK's issue tracker, the data-integrity defects first. None is posted,
and no patch is offered (decision rows 78 and 116 of [docs/DECISIONS.md](../DECISIONS.md)).
Whether and when to post them is a decision for the owner
([open_questions.md](../../open_questions.md) A15).

**How each draft reads.** The text to post sits between two horizontal rules: a title, SPDK's
version and commit (v26.09, `0bbb7fe4dccfb31e8d446da8822360704949d1e9`, the tree that
`scripts/bootstrap.sh` clones as `spdk-26.09/`), the code with its lines in `spdk-26.09/`, what
happens, how to reproduce it, the impact, and upstream master. After the second rule, "Notes (not
for posting)" says where the defect stands in this folder (the fork change that fixes it, or the
decision row and the entry of [open_questions.md](../../open_questions.md) that keep it) and what
was shown by a test or a lab case and what by reading the code only. The posted text names no
person, machine, path or project.

**How master was read.** A shallow clone of `https://github.com/spdk/spdk.git` (`git clone
--depth 1`, branch master), made on 2026-12-16 outside this folder: master at
`b46ac3316ae3373bf557a20ff31be2b720a61998`, committed 2026-12-14 (version 27.01-pre). In it,
`lib/blob/`, `lib/lvol/`, `module/bdev/lvol/`, `module/bdev/error/`, `lib/thread/`,
`include/spdk/blob.h` and `include/spdk/lvol.h` are byte-identical to v26.09; `lib/bdev/bdev.c`
and `module/bdev/nvme/` differ. Open reviews on SPDK's Gerrit and existing GitHub issues were not
searched: check both for duplicates before posting.

## The drafts

Data or memory corruption first (the six of decision row 78), then the others. Where each stands
in this folder: the fork fixes draft 1 (fork change 50), draft 18 (fork change 57), draft 20
(fork change 56), items 1 to 7 of draft 17 (fork changes 6 and 59), the first case of draft 21
(fork change 60), draft 22 (fork change 67), draft 23 (fork change 68) and all but two of draft
14's paths in the lvol bdev (fork changes 47 to 49);
what it leaves is in [open_questions.md](../../open_questions.md): B1 (17, items 8 to 11; 21), B2
(10), B3 (2), B4 (3, 4, 7, 8, 9), B5 (5, 11, 12, 13, 19), B6 (14), B7 (6), B8 (16), B33 (24)
and B34 (26: a defect of lib/nvme, which the fork does not carry; the CN agent keeps it from its
own process, and a clone source that is no dnv transfer still meets it), with A13 for the
second case of draft 21 and A17 for draft 15. Draft 25 is a defect of an RPC that dnv's agents do
not call, and leaves nothing there (its notes). Drafts 15 and 16 say at their top why they are not
to be posted as they stand.

| # | Draft | In one line | Still in master on 2026-12-16 |
|---|---|---|---|
| 1 | [01-blob-stale-cluster-shift.md](01-blob-stale-cluster-shift.md) | A load keeps the options' cluster shift when the store's cluster is not a power-of-two number of io units: IO past a blob's first cluster lands in another cluster, silently (any lvol store with such a cluster size, from its first load). | yes (identical code) |
| 2 | [02-blob-md-channel-page-buffers.md](02-blob-md-channel-page-buffers.md) | The metadata thread's channel sizes its two extent-page buffers before the load reads the md page size: a store with an md page above 4 KiB and the physical block overflows them on the heap at every cluster allocation through that channel. | yes (identical code) |
| 3 | [03-blob-inflate-decouple-skip-cluster.md](03-blob-inflate-decouple-skip-cluster.md) | Inflate and decouple advance past a cluster before its step; a step queued behind another allocation on the channel is re-run as a no-op: a thick blob with a hole, or a decoupled clone reading its grandparent's data. | yes (identical code) |
| 4 | [04-blob-snapshot-array-lengths.md](04-blob-snapshot-array-lengths.md) | A snapshot swaps the cluster and extent page arrays but not their lengths: after a shrink without a sync, the persist sorts, clears and releases past the end of the array. | yes (identical code) |
| 5 | [05-blob-thick-resize-during-persist.md](05-blob-thick-resize-during-persist.md) | A thick blob grown while a persist of it is in flight: the persist's success marks the grown state clean and the queued persist skips the extent pages, so the growth and its data are gone after a load. | yes (identical code) |
| 6 | [06-bdev-error-corrupt-data-write-offset.md](06-bdev-error-corrupt-data-write-offset.md) | The error bdev's `corrupt_data` on a write writes the corrupted copy at byte 0 of the base bdev, not at the write's offset (and completes a failed copy with status 0). | yes (identical code) |
| 7 | [07-blob-split-op-esnap-channel-before-frozen-check.md](07-blob-split-op-esnap-channel-before-frozen-check.md) | An op split at a cluster boundary takes the thread's esnap channel before the frozen check: a parent change or a snapshot of an esnap clone can leave a channel on the old device, and the source bdev's unregister never completes. | yes (identical code) |
| 8 | [08-blob-freeze-ignores-esnap-reads-in-flight.md](08-blob-freeze-ignores-esnap-reads-in-flight.md) | `blob_freeze_io()` waits for no IO in flight: set parent, set external parent and a snapshot of an esnap clone release the esnap channel and device under a read still in flight. | yes (identical code) |
| 9 | [09-blob-free-io-channel-drops-esnap-channels.md](09-blob-free-io-channel-drops-esnap-channels.md) | `spdk_bs_free_io_channel()` destroys every esnap channel of the thread's shared blobstore channel, also those other users of that thread still read through. | yes (identical code) |
| 10 | [10-lvol-create-failure-orphans-blobstore.md](10-lvol-create-failure-orphans-blobstore.md) | A `spdk_lvs_init()` that fails after the blobstore was created calls back first and ignores a failed `spdk_bs_destroy()`: the blobstore is orphaned and the base bdev's descriptor stays open. | yes (identical code) |
| 11 | [11-bdev-lvol-open-calloc-failure.md](11-bdev-lvol-open-calloc-failure.md) | `spdk_lvol_open()` answers its own allocation failure with a NULL lvol, and the examine's `_vbdev_lvs_examine_finish()` dereferences it. | yes (identical code) |
| 12 | [12-lvol-load-enomem-leaks-bs-dev.md](12-lvol-load-enomem-leaks-bs-dev.md) | `lvs_load()`'s early failures and `spdk_lvs_grow()`'s -ENOMEM returns call back without destroying the `bs_dev`: the base bdev's descriptor leaks. | yes (identical code) |
| 13 | [13-bdev-lvol-rename-during-removal.md](13-bdev-lvol-rename-during-removal.md) | An unload (hot-remove of the base) does not see a store rename in flight: the rename then uses the freed store, or the unload leaves the blobstore loaded. | yes (identical code) |
| 14 | [14-bdev-lvol-shutdown-unregister.md](14-bdev-lvol-shutdown-unregister.md) | At shutdown, a failed store unload frees the lvols that the lvol bdev's destruct and a late `bdev_lvol_delete` still use, and `spdk_bdev_finish()` logs a freed name and removes the bdev from its list twice. | yes (lib/bdev changed elsewhere; these lines unchanged) |
| 15 | [15-bdev-nvme-detach-then-stop-assert.md](15-bdev-nvme-detach-then-stop-assert.md) | A host process stopped 250 ms after a controller detach aborts in `spdk_for_each_channel()` ("could not find io_device"). Not ready to post: no backtrace was kept. | not established (lib/thread identical; bdev_nvme changed) |
| 16 | [16-bdev-nvme-enabled-during-reconnect.md](16-bdev-nvme-enabled-during-reconnect.md) | After a failed reset, `bdev_nvme_get_controllers` reads `enabled` until the delayed reconnect is set. Not to post as a bug: master reports this window as `reconnect_is_delayed`. | changed: fixed in master |
| 17 | [17-blob-snapshot-clone-failure-paths.md](17-blob-snapshot-clone-failure-paths.md) | Eleven failure paths of snapshot create, clone create and snapshot delete (a failed metadata write): shared clusters on disk, a use after free, a clone left frozen, an assert, and dirty loads that fail or miscount. | yes (identical code) |
| 18 | [18-blob-bs-channel-destroy-leaks-esnap-bdev.md](18-blob-bs-channel-destroy-leaks-esnap-bdev.md) | A blobstore channel that goes gives its cached esnap channels back with a bare put, not through the device: a bdev esnap device's reference count never reaches 0 and the device is never freed (found by the lab's clone cases; fork change 57 fixes it). | yes (identical code) |
| 19 | [19-blob-inflate-decouple-hold-back-writes.md](19-blob-inflate-decouple-hold-back-writes.md) | Inflate and decouple take their channel's next allocation before the ops queued behind the previous one run: a host write that needs an allocation on that channel waits for the whole operation (fork change 55 makes the fork's hydrate take turns with the writes). | yes (identical code) |
| 20 | [20-blob-esnap-channel-failure-asserts.md](20-blob-esnap-channel-failure-asserts.md) | `bs_sequence_start_blob()` asserts when an esnap device cannot give a channel (a bdev_nvme source whose controller resets, with `bdev_retry_count` 0), where its sibling `bs_batch_open()` fails the op; the -ENOMEM that a release build returns is retried by the bdev layer every 10 ms (fork change 56 drops the assert). | yes (identical code) |
| 21 | [21-blob-delete-recovery-leaks-snapshot-clusters.md](21-blob-delete-recovery-leaks-snapshot-clusters.md) | A load that ends a snapshot delete interrupted after the clone's sync clears the snapshot's whole cluster map before deleting it: the snapshot's clusters under the clone's own stay in use, mapped by no blob (found by the consistency campaign's `merge_kill`; fork change 60 fixes it). Also, from a unit test only: a crash after the delete's in-place extent page rewrite keeps the snapshot while the clone maps its clusters too. | yes (identical code) |
| 22 | [22-blob-super-block-layout-unchecked.md](22-blob-super-block-layout-unchecked.md) | A load, a grow or a dump uses the layout fields of a super block with a valid CRC as read: a cluster size of 0 divides by zero, a mask length times the page size is taken in 32 bits for a buffer the whole mask is read into, the masks' headers are checked by asserts only, and the metadata pages may end past the store or past 32-bit page numbers (fork change 67 checks the layout first). | yes (identical code) |
| 23 | [23-blob-load-iteration-error-leaks-blobstore.md](23-blob-load-iteration-error-leaks-blobstore.md) | A load whose blob iteration fails (-ENOMEM, or an error of the open that follows a snapshot the load deleted) answers the error without freeing the blobstore: its open blobs and its device, with its write descriptor on the bdev, stay for the life of the process (fork change 68 frees it). | yes (identical code) |
| 24 | [24-thread-for-each-channel-iterator-alloc.md](24-thread-for-each-channel-iterator-alloc.md) | `spdk_for_each_channel()` that cannot allocate its iterator logs, asserts and returns without calling its completion, and returns nothing the caller could read: in a release build the caller waits for good (a bdev reset never completes; a module's operation run through channel walks never ends). | yes (identical code in lib/thread) |
| 25 | [25-bdev-nvme-disable-during-reconnect-disconnect.md](25-bdev-nvme-disable-during-reconnect-disconnect.md) | `bdev_nvme_disable_controller` sent while a failed reset's disconnect is in progress (the path reads `enabled`) has its own disconnect refused as busy and completes as a failed reset, whose next disconnect is refused the same way, over and over in one call, each dropping a reference: an assert in a debug build, a controller freed while in use in a release build. | not established (bdev_nvme changed) |
| 26 | [26-nvme-ns-attr-aer-blocks-reactor.md](26-nvme-ns-attr-aer-blocks-reactor.md) | A host answers a Namespace Attribute Changed notice with a Get Log Page (or an Identify) that it waits for by polling its admin queue until `admin_timeout_ms` (30 s), on the thread that polls it: a host attached to a subsystem of its own process stops that process for 30 s at every namespace change of it (found by the lab's `clone_force_delete`). | not established (lib/nvme not compared) |

## Known, not drafted

- The stock defects that the fork's own changes among 1 to 30 fix (changes 2, 3, 4 and 25 are
  carried upstream reviews); each row of the change table in
  [blobstore/README.md](../../blobstore/README.md) says what stock does. Not drafted, and whether
  master still has each is not checked ([open_questions.md](../../open_questions.md) C14).
- Stock SPDK releases the cluster and the extent md page of a failed cluster insert even when the
  failed metadata write may have reached the disk: when another blob takes the cluster, a crash
  before this blob's next successful metadata write leaves two blobs mapping it. A design choice
  of stock SPDK, not drafted. The fork keeps the claim instead (fork change 58); the cluster that
  an unmap frees in a blob without an extent table is left out of that rule
  ([open_questions.md](../../open_questions.md) B9).
- Three stock defects the fork keeps, read from the code and not run: a load of a store marked
  clean takes its three masks as read, with no checksum
  ([open_questions.md](../../open_questions.md) B35); a discard of a whole cluster frees it
  without waiting for a write to it in flight (B36); and, when the metadata write after a set
  external parent fails, `lvol_set_external_parent_cb()` destroys the device the blob then reads
  through (B4). Master's `lib/blob/` and `lib/lvol/` are those of v26.09 (How master was read).
  Not drafted (C14).
