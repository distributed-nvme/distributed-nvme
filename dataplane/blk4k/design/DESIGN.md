<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_blk4k: design

`dnv_blk4k` presents 4096-byte blocks over a bdev that has 512-byte blocks. It sits on each data
node (DN) directly above the drive and under the DN's lvol store, so that the store, its sides and
therefore the mirror's legs have 4096-byte blocks while the drive stays on SPDK's userspace NVMe
driver. SPDK v26.09 has no module that does this. It follows decision rows 50 to 52 of
[docs/DECISIONS.md](../../docs/DECISIONS.md): a module of its own, on each DN directly above the
drive and under the DN's lvol store (row 50); the raw-drive rows of the performance report on the
bare drive, with one short set through the adapter (row 51); and, on drives of 512-byte blocks,
the promise that a 4 KiB write is all-or-nothing resting on the drive, on AWS on its torn write
prevention (row 52). This file states the contract, the geometry, the IO path, the failure cases
and the SPDK facts.

References: `spdk-26.09/<path>:<line>` is SPDK v26.09 (`0bbb7fe4`); [CITATIONS.md](CITATIONS.md)
quotes each one and `make check-citations` checks them. The fork (`blobstore/spdk/`), the mirror,
the concat and `app/dnv_tgt/` are named by file and function. "Row N" is a decision row of
docs/DECISIONS.md. Section 14 lists the working choices.

## 0. In short

A pass-through with a block-size map, built from SPDK's passthru
(`spdk-26.09/module/bdev/passthru/vbdev_passthru.c`) on the IO side and from `dnv_concat` on the
control side. One IO in gives exactly one IO out: offset and length times 8, the same buffers, the
base's status passed up unchanged. The bdev layer does all splitting, above the adapter, because the
adapter declares every limit of the base divided by 8; a base whose limits cannot be divided so is
refused. Types the base does not have natively are not advertised, so the layer emulates them above
the adapter exactly as it would on the bare drive. Nothing on disk, no examine, nothing in the saved
configuration. No promise of atomic writes; the 4 KiB promise rests on the drive (row 52; 9).

## 1. Contract

Ten requirements, made concrete.

1. **RPCs.** `dnv_blk4k_create` makes an adapter over a named base bdev, `dnv_blk4k_delete` deletes
   it, `dnv_blk4k_get` lists it with its base, the base's block size and the factor (8). The style,
   the error codes and the status object follow `dnv_concat` (8).
2. **Geometry.** Block size 4096. Block count = the base's size in bytes / 4096, rounded down; the
   rest of the base (at most 3584 bytes) is never addressed. A base whose blocks are not 512 bytes,
   that carries metadata or DIF, or that is zoned, is refused with a message that says why (3).
3. **One IO in, one IO out.** Read, write, Unmap, Write Zeroes and flush go to the base with offset
   and length times 8; reset goes to the base as a reset (4). These are every type the DN's store
   and the tests use: the store reads, writes, unmaps and zeroes through SPDK's blob bdev
   (`spdk-26.09/module/blob/bdev/blob_bdev.c:240-264` for Unmap), and the lvol above it neither
   flushes nor resets (fork, `vbdev_lvol.c`, `vbdev_lvol_io_type_supported()` and `lvol_reset()`).
4. **The adapter never splits, merges or reorders IO.** One 4096-byte block written above is one
   write of eight 512-byte blocks below, starting on a multiple of eight. The declared limits of 3.2
   make the bdev layer split above the adapter, so the 1:1 rule holds at the base's bdev layer too
   (3.3). Row 52's promise rests on this.
5. **Types the base lacks.** A type the base does not have natively is not advertised (4.1), so the
   layers above behave as on the bare drive: the bdev layer emulates Write Zeroes with writes of a
   zero buffer above the adapter, a store skips Unmap, a flush is refused with -ENOTSUP. The AWS
   drives have no Write Zeroes command.
6. **Geometry hints pass through, scaled** (optimal boundary, write unit, transfer limits, buffer
   alignment, preferred sizes), as passthru copies its base's
   (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:673-676`), but divided by 8 (3.2).
7. **Errors and NVMe status codes from the base reach the caller unchanged**: the base IO's status
   and detail are copied with `spdk_bdev_io_set_base_io_status`
   (`spdk-26.09/include/spdk/bdev_module.h:1459`), the base IO is freed, then the IO is completed
   with that status (4.2). Passthru does the same in one call,
   `spdk_bdev_io_complete_base_io_status` (`spdk-26.09/include/spdk/bdev_module.h:1468`, at
   `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163`), and frees after.
8. **Claim, removal, reset.** The adapter claims its base READ_MANY_WRITE_ONE. When the base goes
   away the adapter unregisters itself, as passthru does
   (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:575-585`). A reset is passed to the base, as
   passthru does (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:316-319`).
9. **No on-disk format.** The adapter writes nothing of its own and keeps no state across a
   restart, so it has no model checker. Block 0 of the adapter is bytes 0 to 4095 of the base.
10. **No promise of atomic writes.** Its status names the base's block size and the factor, so a
    reader can tell that a 4096-byte leg rests on a translated drive. Row 52's promise and its
    limits are in 9.

## 2. Objects and states

- **Adapter** (`struct dnv_blk4k`): its bdev, the base's descriptor and bdev, the base's block
  size and block count, the factor, counters (`errors`, `refused`). State `online` from
  registration; `deleting` once a delete or a base REMOVE called `spdk_bdev_unregister`, or the
  bdev layer called destruct (6). A flag `base_removed` records a REMOVE. Freed at the end of
  destruct. A list of the adapters, in create order, on the app thread.
- **Channel** (one per thread): the base's channel on that thread. Nothing else: no queue, no
  in-flight count.
- **Per IO** (`driver_ctx`): the io_wait entry and the channel, used only after -ENOMEM (4.5). It is
  the smallest per-IO context of dnv's modules.
- **Threads.** Create, delete, the base's events (the base is opened on the app thread, so they
  come there, `spdk-26.09/include/spdk/bdev.h:494-497`), destruct and the status JSON run on the app
  thread. The IO path runs on the channel's thread and reads only fields that do not change while
  the adapter is registered; the counters are relaxed atomics, touched only on a failure.

## 3. Geometry

### 3.1 Block size, block count, the tail

- Factor F = 4096 / 512 = 8. Only a base of 512-byte blocks is taken (14, point 1).
- `blocklen` 4096; `blockcnt` = floor(base blocks / 8). Adapter block b is base blocks 8b to
  8b + 7. The base's last `base blocks mod 8` blocks (the tail) are never addressed: the bdev layer
  refuses every IO that ends past `blockcnt` (`spdk-26.09/lib/bdev/bdev.c:5854`), and the module
  checks again before it sends (4.2). A base of fewer than 8 blocks is refused.
- `phys_blocklen` 4096, whatever the base reports (14, point 4). bdev_nvme reports the smaller of
  the physical and the atomic block (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4782`), which is 512
  on the AWS drives; the blobstore needs a physical block that is a multiple of its 4096-byte block
  (fork, `blobstore.c`, `spdk_bs_init()` and `spdk_bs_load()`) and makes its metadata page the
  larger of the two (fork, `blobstore.c`, `bs_alloc()`). The NVMe-oF target turns the value into the
  namespace's atomic write unit (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:178-182`): one 4096-byte block.
  That is row 52's assumption made visible (9).
- `write_cache` copied from the base (passthru,
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:673-676`); FLUSH is passed down when the base
  has it (4.3). `numa` copied. `acwu` left 0 (no native compare-and-write). `reset_io_drain_timeout`
  0, as passthru leaves it: a reset goes to the base at once (4.4).
- UUID: the one given, else one derived from the base's UUID and a fixed namespace UUID of the
  module (`spdk_uuid_generate_sha1`, as passthru at
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:657-671`), so an adapter re-created over the
  same base after a restart has the same UUID when the base's own UUID is the same. Over bdev_nvme
  that holds when the namespace reports an NGUID or a UUID, or when bdev_nvme's `generate_uuids` is
  on (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4705-4716`); it is off by default
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:291`), and then a namespace with neither gets a random
  UUID at every registration (`spdk-26.09/lib/bdev/bdev.c:8523-8525`), and so does the adapter.
  Nothing keys on the adapter's UUID: the DN agent finds the adapter by name (14, point 5).

### 3.2 Declared limits: every base limit divided by 8

The bdev layer decides for every IO it receives whether to split it, from the limits of **the bdev
the IO is sent to** (`bdev_io_init`, `spdk-26.09/lib/bdev/bdev.c:4091`). The children go to the
same bdev and are not split again. So an IO the adapter sends to the base is split by the base's
layer whenever it exceeds one of the base's limits, and the drive would then see commands cut at
any multiple of 512 bytes. Passthru copies its base's block size, count, write cache, alignment,
boundary, metadata and NUMA node, and none of the `max_*` fields
(`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:673-687`): at equal block sizes that is
harmless, under a translation it is not. The adapter therefore declares each limit L of the base as
floor(L / 8):

| Field | Unit | The adapter declares | Refused when |
|---|---|---|---|
| `max_rw_size` (`spdk-26.09/include/spdk/bdev_module.h:577-581`) | blocks | floor(R / 8); 0 if R is 0 | R in 1..7 |
| `optimal_io_boundary`, `split_on_optimal_io_boundary` (`spdk-26.09/include/spdk/bdev_module.h:531-534`, `spdk-26.09/include/spdk/bdev_module.h:470-479`) | blocks | B / 8, the flag copied | B not a multiple of 8 (flagged or not) |
| `write_unit_size`, `split_on_write_unit` (`spdk-26.09/include/spdk/bdev_module.h:514-515`, `spdk-26.09/include/spdk/bdev_module.h:456-468`) | blocks | W / 8 with the flag if W is a multiple of 8; else 1 without the flag | the flag set and W not a multiple of 8 |
| `max_unmap`, `max_unmap_segments` (`spdk-26.09/include/spdk/bdev_module.h:562-566`) | blocks, ranges | floor(M / 8), S copied, if the base has native Unmap; else 0 and 0 | native, and M in 1..7 while S is not 0 |
| `max_write_zeroes` (`spdk-26.09/include/spdk/bdev_module.h:568-569`) | blocks | floor(Z / 8) if the base has native Write Zeroes, else 0 | native, and Z in 1..7 |
| `max_copy` (`spdk-26.09/include/spdk/bdev_module.h:571-575`) | blocks | 0: COPY is not advertised (4.1) | - |
| `max_segment_size`, `max_num_segments` (`spdk-26.09/include/spdk/bdev_module.h:551-560`) | bytes, iovecs | copied | segments in 1..7, or segment size x min(segments, 32) below 4096 |
| `required_alignment` (`spdk-26.09/include/spdk/bdev_module.h:520-527`) | log2 bytes | copied | - |
| preferred write and unmap alignment and granularity, optimal write size (`spdk-26.09/include/spdk/bdev_module.h:536-549`) | blocks | v / 8 if v is a multiple of 8; 1 if v divides 8; else 0 | - |

Notes on the rows:

- **Max read/write size.** For a base that needs aligned buffers the layer sets `max_rw_size` itself
  at registration, to what one large iobuf buffer holds (`spdk-26.09/lib/bdev/bdev.c:8566`,
  `spdk-26.09/lib/bdev/bdev.c:5476`). The lane's AIO base of 512-byte blocks on an image file has a
  required alignment of 512 (`spdk-26.09/module/bdev/aio/bdev_aio.c:1088-1093`): (135168 - 511) /
  512 = 263 blocks. Copied as it is, a 1 MiB write through the adapter would reach the base as 2048
  blocks and be cut into pieces of 263, every piece after the first off a 4 KiB boundary. Declared
  as floor(263 / 8) = 32, the adapter never sends more than 256 base blocks; the adapter's own
  registration computes the same 32 from its alignment ((135168 - 511) / 4096).
- **Boundaries.** A boundary that is not a multiple of 8 is refused even when it is only advisory,
  because bdev_nvme reports the namespace's NOIOB as its advisory boundary and the NVMe driver below
  splits at it on its own (`spdk-26.09/lib/nvme/nvme_ns.c:75-76`): a NOIOB that is not a multiple of
  8 would cut a 4 KiB block in two (4.7). The write unit without its flag is only advisory; any
  4096-byte write is a whole number of base blocks, so the adapter reports 1 then.
- **Write Zeroes.** For a base without native Write Zeroes the layer sets the adapter's
  `max_write_zeroes` itself from its zero buffer (`spdk-26.09/lib/bdev/bdev.c:8587`).
- **Unmap.** Its limits are read only when the base has native Unmap, as Write Zeroes': bdev_nvme
  reports the drive's DMRSL and DMRL as `max_unmap` and `max_unmap_segments` whether or not the
  drive has Dataset Management (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4643-4644`), and a limit of
  a type that is never sent must not refuse the base. Without native Unmap the adapter does not
  advertise it and declares 0 for both.
- **Segments.** The layer builds each child of a split from at most 32 iovecs
  (`spdk-26.09/lib/bdev/bdev.c:3368`) and fails an IO whose first child would hold less than a
  block (`spdk-26.09/lib/bdev/bdev.c:3464`). A base whose segment limits cannot carry 4096 bytes is
  refused, and so is one that takes fewer than 8 iovecs per IO: the bare base takes an IO made of
  512-byte iovecs one block per child, while the adapter needs 8 of them for one block, so the
  layer would fail IO that the bare drive serves (the real layer does so over a base of 3 iovecs
  per IO). The refusal's message names the
  count that applies (the base's, or the layer's 32 when the base sets none or more), the segment
  size and the bytes they carry; unit test 10 checks the numbers.

### 3.3 Why the 1:1 rule then holds at the base

Let the layer pass the adapter an IO of n blocks at block o. It does so only after splitting the
IO by the adapter's limits (`spdk-26.09/lib/bdev/bdev.c:3083-3085` for the boundaries,
`spdk-26.09/lib/bdev/bdev.c:3143` for `max_rw_size`, `spdk-26.09/lib/bdev/bdev.c:3160` and
`spdk-26.09/lib/bdev/bdev.c:3174` for Unmap and Write Zeroes). The adapter sends one IO of 8n base
blocks at 8o with the same iovecs. For each limit:

- `max_rw_size`: n <= floor(R / 8) gives 8n <= R.
- A boundary B (a multiple of 8): the IO lies within [k B/8, (k+1) B/8) adapter blocks, so the base
  IO lies within [k B, (k+1) B).
- `max_unmap` and segments: the layer passes at most floor(M / 8) x S blocks, so 8n <= M x S and the
  base needs at most S ranges.
- `max_write_zeroes`: as `max_rw_size`.
- Segment size and count: the iovecs are the same, so the base's check sees what the adapter's saw.

So the base's layer never splits an IO of the adapter: the base's module receives exactly one IO,
8n blocks at 8o, a multiple of 8 on both counts. Write Zeroes on a base without it never reaches
the base as such: the layer emulates it above the adapter with zero-buffer writes
(`spdk-26.09/lib/bdev/bdev.c:6937`), which the adapter passes on one for one. Unit test program
`blk4k_layer_ut` checks all of this against the real `lib/bdev/bdev.c` (10); the lane checks that
the base's operation count equals the adapter's (11).

## 4. The IO path

### 4.1 IO types

`io_type_supported` answers with the base's own registered bitmap
(`spdk-26.09/include/spdk/bdev_module.h:450`), as `dnv_concat` reads its members'
(`concat/module/dnv_concat.c`, `dnv_concat_native()`); the layer samples the answer once, at
registration (`spdk-26.09/lib/bdev/bdev.c:8540`).

| Type | Advertised | How |
|---|---|---|
| READ, WRITE | yes (create refuses a base without them natively) | one base IO, offset and length x 8, the same iovecs (4.2) |
| UNMAP, WRITE_ZEROES, FLUSH | if the base has it natively | one base IO, offset and length x 8 (4.3) |
| RESET | if the base has it natively | a reset of the base, whatever is advertised (4.4) |
| COPY, COMPARE, COMPARE_AND_WRITE, ZCOPY, ABORT | no | the layer emulates the first three above the adapter with reads and writes (for COPY, `spdk-26.09/lib/bdev/bdev.c:11567`); ZCOPY and ABORT are refused there |
| NVMe passthrough, SEEK, zone types, NSSR, WRITE_UNCORRECTABLE | no | their LBAs or results would be in the wrong unit |

Passthru instead asks `spdk_bdev_io_type_supported` of its base
(`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:364-370`), which answers yes to Write Zeroes for
any base that writes (`spdk-26.09/lib/bdev/bdev.c:4139`); the adapter would then receive Write
Zeroes, pass them to a base without them, and the base's layer would emulate them below the adapter
with writes cut by the base's limits. Reading the native bit keeps the emulation above (3.3). A type
that is not advertised but reaches the module anyway (the layer does not check every type) is
completed FAILED without a base IO, except RESET (4.4).

### 4.2 Read and write

- A read without a buffer gets one of n x 4096 bytes first (as `dnv_concat` does). A read or write
  is checked against the block count (8o + 8n <= 8 x `blockcnt`; it cannot fail behind the layer's
  own check), then sent with `spdk_bdev_readv_blocks` or `spdk_bdev_writev_blocks`
  (`spdk-26.09/include/spdk/bdev.h:1375`, `spdk-26.09/include/spdk/bdev.h:1576`) on this channel's
  base channel, with the IO's own iovecs, at 8o for 8n blocks.
- On completion, in this order (1.7): `spdk_bdev_io_set_base_io_status(parent, child)` copies the
  child's status and its NVMe, SCSI or AIO detail into the parent and returns the status
  (`spdk-26.09/lib/bdev/bdev.c:8416-8418`); `spdk_bdev_free_io(child)`; then
  `spdk_bdev_io_complete(parent, status)`. Freeing the child before the parent completes (as
  `dnv_concat` does) puts its `spdk_bdev_io` back on the thread before the parent's caller runs, so
  an IO that caller sends from its completion finds it there instead of getting -ENOMEM. The
  adapter declares no memory domains, accel sequences or metadata, so the layer never hands it any
  (as `dnv_concat`).

### 4.3 Unmap, Write Zeroes, flush

The same as 4.2 with `spdk_bdev_unmap_blocks`, `spdk_bdev_write_zeroes_blocks` and
`spdk_bdev_flush_blocks` (`spdk-26.09/include/spdk/bdev.h:1963`, `spdk-26.09/include/spdk/bdev.h:1889`,
`spdk-26.09/include/spdk/bdev.h:2013`), offset and length times 8, sent only when the base has the
type natively:

- **Write Zeroes** without native support at the base cannot reach the adapter (the layer emulates
  it above, 3.3); if it did, it is failed rather than sent, because the base's layer would emulate
  it below the adapter (`spdk-26.09/lib/bdev/bdev.c:6937`) with writes cut by the base's limits.
- **Unmap** without native support: a store does not send it
  (`spdk-26.09/module/blob/bdev/blob_bdev.c:240-264`), as on the bare drive.
- **Flush** without native support is refused by the layer with -ENOTSUP
  (`spdk-26.09/lib/bdev/bdev.c:7079`), as on the bare drive. bdev_nvme completes a flush at once when
  the drive reports no volatile write cache (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3440-3446`).

### 4.4 Reset

Passed to the base with `spdk_bdev_reset` (`spdk-26.09/include/spdk/bdev.h:2032`) on this channel's
base channel, as passthru does (1.8); its status passed up. The layer never checks whether a bdev
supports reset (`spdk-26.09/lib/bdev/bdev.c:7280`), so the adapter passes every reset it gets and
lets the base answer. With `reset_io_drain_timeout` 0 the layer sends the reset to the adapter at
once (`spdk-26.09/include/spdk/bdev_module.h:662-679`). Over bdev_nvme a reset resets the
controller; in the DN stack nothing above the adapter sends one (the lvol fails resets itself,
1.3), so resets reach the adapter only from a user of the adapter itself. A reset is never
completed with NOMEM (`spdk-26.09/include/spdk/bdev_module.h:384-389`): a submit that returns -ENOMEM
waits as in 4.5.

### 4.5 Out of memory

A submit that returns -ENOMEM (no `spdk_bdev_io` left on the thread) queues the IO with
`spdk_bdev_queue_io_wait` on the base's bdev and the base channel, at once
(`spdk-26.09/include/spdk/bdev.h:2280-2284`, `spdk-26.09/include/spdk/bdev.h:2297`; passthru passes
its own bdev there, which works only because the queue is per thread). The entry's `dep_unblock`
(`spdk-26.09/include/spdk/bdev.h:2266`) is set false each time, so the entry goes to the queue's
tail (`spdk-26.09/lib/bdev/bdev.c:7876-7880`): the entry lives in `driver_ctx`, which the layer does
not clear between uses of a pooled `spdk_bdev_io` (it clears only its own entry,
`spdk-26.09/lib/bdev/bdev.c:4085`), and a left-over true would put it at the head, before older
waiters of the thread. The entry runs from a later
`spdk_bdev_free_io` on that thread (`spdk-26.09/lib/bdev/bdev.c:2732`) and sends the same IO, once.
A base completion with NOMEM never reaches the adapter: the base's layer retries that IO itself
(`spdk-26.09/lib/bdev/bdev.c:8182`). Any other submit error completes the IO FAILED (counted as
`refused`).

### 4.6 Order

The adapter keeps no queue: an IO goes to the base inside its own `submit_request` call, or after
-ENOMEM in the order of the thread's io_wait queue. It merges nothing. SPDK itself promises no order
between IOs in flight, on the bare drive either.

### 4.7 What the declared limits do not cover

The 1:1 rule holds at the base's bdev layer and at the base module's input. Below that it is the
base module's:

- **AIO** (the lane): one request per IO.
- **bdev_nvme and the NVMe driver** (AWS): bdev_nvme sends a read or a write as an iovec payload
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:8626` for a write). The driver splits a command by
  itself at the transfer limit (MDTS), counted from the IO's start
  (`spdk-26.09/lib/nvme/nvme_ns_cmd.c:162`, `spdk-26.09/lib/nvme/nvme_ns_cmd.c:778-781`), at the
  namespace's NOIOB, counted from block 0 (`spdk-26.09/lib/nvme/nvme_ns.c:75-76`), and, on a
  controller without SGL support (`spdk-26.09/lib/nvme/nvme_ctrlr.c:2164`), by the buffer layout
  of an iovec payload (`spdk-26.09/lib/nvme/nvme_ns_cmd.c:790-798`,
  `spdk-26.09/lib/nvme/nvme_ns_cmd.c:471`); each piece of a split goes through the same checks
  again (`spdk-26.09/lib/nvme/nvme_ns_cmd.c:165-167`). The first two cut at multiples of 8 when the
  IO starts on a multiple of 8 and the transfer limit and NOIOB are multiples of 4096 bytes (a
  NOIOB that is not is refused, 3.2). The third cuts only between two iovecs, where the first ends
  or the next starts off a memory page of the controller
  (`spdk-26.09/lib/nvme/nvme_ns_cmd.c:501-510`); a piece need only be a whole number of 512-byte
  blocks, and an IO of one iovec is never cut so.

**The AWS drive.** The facts of an AWS instance-store drive (the drives of
[docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md) section 1.1; `perf/aws/facts.sh` reads
them on a box): the controller reports no SGL support (`sgls` 0: PRP lists only), so the third
split is the one that applies; the namespace reports NOIOB 0, so the driver never splits at a
stripe; MDTS is 5, 128 KiB, so the transfer-limit split cuts pieces of 256 base blocks counted from
the IO's start; the namespace has one format, 512-byte blocks without metadata. The page that the
third split checks against is the controller's minimum memory page
(`spdk-26.09/lib/nvme/nvme_ctrlr.c:4896-4899`), which also counts MDTS
(`spdk-26.09/lib/nvme/nvme_ctrlr.c:2143-2144`). The CAP register is not read (row 106), but the
kernel's transfer limit for the drive, 128 KiB at MDTS 5 (256 KiB for the boot volume at MDTS 6),
is 2^MDTS pages of 4 KiB: the page is 4 KiB.

**Why none of the three cuts a 4 KiB block on the DN's paths.** On the DN path (a side's lvol,
its store, the adapter, bdev_nvme) and on the raw case's adapter rows (a split bdev over the
adapter, exported), every write that reaches the adapter has iovecs that each start on a 4 KiB
page of memory and are a whole number of 4096 bytes long:

- The data crosses NVMe/TCP into the target's own buffers, so no host's buffers reach the drive.
  The target fills a request with buffers from SPDK's iobuf pools, each whole but the last
  (`spdk-26.09/lib/nvmf/transport.c:899-944`); the pools' buffer sizes, which the transport takes
  from iobuf (`spdk-26.09/lib/nvmf/transport.c:207-210`), are rounded up to 4096 bytes
  (`spdk-26.09/lib/thread/iobuf.c:220-221`), and each buffer is carved at a multiple of its size
  from a base aligned to 4096 (`spdk-26.09/lib/thread/iobuf.c:16`,
  `spdk-26.09/lib/thread/iobuf.c:152`, `spdk-26.09/lib/thread/iobuf.c:161-168`). The last buffer
  holds the rest of a length that is a whole number of the namespace's 4096-byte blocks. Data that
  comes in the command capsule is one iovec (`spdk-26.09/lib/nvmf/tcp.c:2847-2854`).
- The store cuts a blob IO only at its cluster boundaries, at a multiple of its 4096-byte IO unit
  (fork, `blobstore.c`, `rw_iov_split_next()`); the bdev layer, at the lvol, the split bdev and
  the adapter, cuts an IO at a multiple of the 4096-byte block and an iovec at the segment size
  (`spdk-26.09/lib/bdev/bdev.c:3417`), which over bdev_nvme is the controller's transfer limit,
  128 KiB (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4734`). A cut at a multiple of 4096 bytes
  inside an iovec that starts on a page lands on a page. The adapter passes the iovecs on unchanged
  and the base's layer does not split (3.3).
- A write from one buffer is one iovec (`spdk-26.09/lib/bdev/bdev.c:6215-6218`): the store's
  metadata writes (`spdk-26.09/module/blob/bdev/blob_bdev.c:131`), and the layer's zero-buffer
  writes that stand in for Write Zeroes (`spdk-26.09/lib/bdev/bdev.c:6937`).

So every boundary between two iovecs of such a write lies on a 4 KiB page of memory and at a
multiple of 4096 bytes of the IO, which starts on a multiple of 8 base blocks. The transfer-limit
split keeps each 4 KiB block whole (pieces of 256 base blocks from that start) and keeps the
iovec boundaries of each piece on pages; the buffer-layout split then finds no boundary to cut at,
so no write on these paths is split by its buffer layout, and were one split, the cut would fall
between two iovecs, at a multiple of 4096 bytes. With NOIOB 0, every 4 KiB block written above the
adapter reaches the drive inside one command, at a multiple of 8. None of this depends on the
drive beyond the 4 KiB page and a NOIOB that is 0 or a multiple of 8 (refused otherwise, 3.2). It
does not cover a user of the adapter that sends iovecs off pages or not whole 4096 bytes long, of
which the DN's stack and the raw case have none (14, point 9).

## 5. Removal of the base

`SPDK_BDEV_EVENT_REMOVE` (`spdk-26.09/include/spdk/bdev.h:42`) comes on the app thread. The adapter
sets `base_removed` and, unless it is already `deleting`, calls `spdk_bdev_unregister` on itself, as
passthru does (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:575-585`). The layer then aborts
the IO it queued for the adapter (`spdk-26.09/lib/bdev/bdev.c:8746`) and sends REMOVE to every
descriptor of the adapter (`spdk-26.09/lib/bdev/bdev.c:8706`): a store on it is hot-removed by the
lvol module, a dnvtest handle closes. IO already in the adapter goes on to the base, which completes
it (an IO in flight completes with the base's status); new IO is still passed down until the
adapter's openers have closed, as in passthru, and the base answers it. When the last opener has
closed and every channel is gone, destruct runs (6) and closes the base's descriptor, which lets
the base's own unregister finish (`spdk-26.09/include/spdk/bdev.h:494-497`). RESIZE
(`spdk-26.09/include/spdk/bdev.h:43`) and other events are logged and ignored: the size is fixed at
create, and the base cannot shrink while the adapter holds it open.

## 6. Create, delete, destruct, module

- **Create** (synchronous, on the app thread). Check the name (not empty, no bdev of that name);
  open the base for write (`spdk-26.09/include/spdk/bdev.h:502`) with the adapter as event context;
  claim it READ_MANY_WRITE_ONE (`spdk-26.09/include/spdk/bdev_module.h:189`,
  `spdk-26.09/include/spdk/bdev_module.h:254`), as the concat and the mirror claim their members and
  legs, so a base open for writing elsewhere or claimed fails with -EPERM
  (`spdk-26.09/lib/bdev/bdev.c:8950`, `spdk-26.09/lib/bdev/bdev.c:9664`); check the base (3.1, 3.2,
  native READ and WRITE); fill the bdev; register the io_device, then the bdev (examine of the new
  bdev could send IO during the registration). On any refusal the descriptor is closed, which drops
  the claim (`spdk-26.09/include/spdk/bdev_module.h:240-241`), and nothing stays.
- **Delete** (`dnv_blk4k_delete`), on the app thread:
  1. Refused with -EBUSY while the adapter is claimed (an lvol store, a split or a mirror on it),
     checked by a write open of the adapter itself, closed at once: a write open of a claimed bdev
     fails with -EPERM (`spdk-26.09/lib/bdev/bdev.c:8950`), as `dnv_concat` checks (14, point 2).
     The agent unloads the store first.
  2. Else `deleting` and `spdk_bdev_unregister`: unclaimed openers (a dnvtest handle, a load) get
     REMOVE (`spdk-26.09/lib/bdev/bdev.c:8706`) and their IO goes on until they close.
  3. The answer (`true`) comes once destruct has finished. A delete of an adapter that is already
     `deleting` (a second delete, or after a REMOVE of the base) waits for the same end and answers
     `true`.
- **Destruct** (the layer calls it on the app thread once the last descriptor is closed,
  `spdk-26.09/lib/bdev/bdev.c:8660`) returns 1 and unregisters the io_device, which waits for every
  channel. Its callback closes the base's descriptor on the app thread
  (`spdk-26.09/include/spdk/bdev.h:574-579`; the layer asserts it,
  `spdk-26.09/lib/bdev/bdev.c:9419`), answers the waiting deletes, calls `spdk_bdev_destruct_done`
  (`spdk-26.09/include/spdk/bdev_module.h:300-306`) and frees. Passthru closes its base before its
  channels are gone (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:115-140`); the adapter closes
  last, as `dnv_concat`. At shutdown the layer unregisters the adapter on its own once nothing claims
  it; destruct runs the same way with no delete waiting.
- **Module** `dnv_blk4k`: no `examine_config` or `examine_disk`
  (`spdk-26.09/include/spdk/bdev_module.h:114`, `spdk-26.09/include/spdk/bdev_module.h:122`):
  auto-examine is off in every role's start-up config, and an adapter never assembles itself.
  `write_config_json` writes nothing: the agent creates adapters (as `dnv_concat`). Nothing is
  allocated in `module_init`.

## 7. Failure cases

| Case | Result |
|---|---|
| Base IO fails, any status | The IO gets that status and its detail; `errors` counts it; the adapter stays `online` |
| Base REMOVE | The adapter unregisters itself; IO in flight ends with the base's status; destruct closes the base (5) |
| No base channel at channel create | The create fails (-ENOMEM), and with it the layer's channel on that thread |
| Submit -ENOMEM | io_wait on the base, then the same IO once (4.5) |
| Other submit error | FAILED; `refused` counts it |
| A type not advertised reaches the module | FAILED, no base IO; `refused` counts it (RESET excepted, 4.4) |
| An IO past the end reaches the module | FAILED, no base IO; `refused` counts it (the layer refuses it first, 3.1) |
| Create: no name, empty name | -EINVAL |
| Create: a bdev of that name exists | -EEXIST |
| Create: no base of that name | -ENODEV |
| Create: base claimed, or open for writing elsewhere | -EPERM (SPDK's own code, from the open or the claim) |
| Create: base blocks not 512 bytes (a 4096-byte base, an adapter, 520, 1024 ...) | -EINVAL |
| Create: metadata or DIF; zoned | -EINVAL |
| Create: fewer than 8 base blocks | -EINVAL |
| Create: a limit of 3.2 that cannot be divided by 8 | -EINVAL, the message names the limit |
| Create: no native READ or WRITE | -ENOTSUP |
| Create: the bdev layer refuses the registration | its code; nothing stays open |
| Delete: no adapter of that name | -ENODEV |
| Delete: the adapter is claimed | -EBUSY; nothing changes |
| Delete with unclaimed openers or IO | They get REMOVE; IO goes on until they close; then destruct and the answer |
| Get: no adapter of that name | -ENODEV |

## 8. RPC interface

Runtime calls (`spdk-26.09/include/spdk/rpc.h:118-121`) on the app thread, decoded with
`spdk_json_decode_object`. A parameter that does not decode gets
`SPDK_JSONRPC_ERROR_INVALID_PARAMS`; a module error is answered with its negative errno as the code
and a message (7). The base key is `base`, as in `dnv_gate_create` and `dnv_gate_attach`.

```
dnv_blk4k_create  {"name": "dk4k", "base": "dk", "uuid": "..." (optional)}  -> status object
dnv_blk4k_delete  {"name": "dk4k"}                                         -> true, after destruct
dnv_blk4k_get     {"name": "dk4k"} (name optional)                         -> [status object, ...]

{"name": "dk4k", "uuid": "...", "state": "online", "base": "dk", "base_removed": false,
 "base_block_size": 512, "base_num_blocks": 8388613, "factor": 8, "block_size": 4096,
 "num_blocks": 1048576, "unused_bytes": 2560, "errors": 0, "refused": 0}
```

`state` is `online` or `deleting`. `base_num_blocks` and `num_blocks` count blocks of their own size;
`unused_bytes` is the base's tail that no IO reaches (base bytes - num_blocks x 4096). `errors`:
base IO that ended in error. `refused`: IO the adapter failed itself, without a base IO (7).
`bdev_get_bdevs` shows the same object under `driver_specific.dnv_blk4k`. `dnv_blk4k_get` without a
name lists every adapter in create order; with an unknown name it answers -ENODEV.

## 9. The 4 KiB promise and the limits of the adapter

- **What the adapter promises:** the 1:1 rule of 1.4 and 3.3, at the base's bdev layer and at the
  base module's input. One 4096-byte block written above is one write of eight base blocks at a
  multiple of eight, never cut, never merged with another, never moved.
- **What it does not promise:** that a 4096-byte write is atomic. A drive of 512-byte blocks whose
  standard fields promise one block (AWUPF and NAWUPF 0) does not promise more. The adapter adds no
  journal and no checksum. The side's NVMe-oF namespace, which is what the mirror's leg sees,
  nevertheless announces one 4096-byte block as its atomic write unit (NAWUPF 0 with the atomic
  fields marked valid), because the target derives it from the physical block size, the adapter's
  4096 passed up through the store and the lvol (3.1). That announcement is row 52's assumption,
  not the drive's.
- **Row 52.** On drives of 512-byte blocks the promise that a 4 KiB write is all-or-nothing rests
  on the drive; on AWS it rests on AWS's torn write prevention. AWS documents it for a write of 4,
  8 or 16 KiB that starts on its own boundary and is not split, merged or moved on its way to the
  drive; the 1:1 rule is what the adapter contributes to that condition. No power-loss or
  crash-consistency result is claimed on such drives (row 52; no power cut is made:
  [open_questions.md](../../open_questions.md) C5).
- **The drive's own torn write prevention fields** (bytes 640 to 647 of the namespace's Identify
  data, 256 into its vendor-specific part; [docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md)
  section 1.1): NTWPU 256 blocks (128 KiB), NTWPG 8 blocks (4 KiB), NTWPB 2097152 blocks (1 GiB).
  The 4 KiB granularity is the one row 52 rests on. The 1 GiB boundary never cuts a 4 KiB block:
  the adapter's block b is the drive's bytes 4096 b to 4096 b + 4095, and a multiple of 1 GiB is a
  multiple of 4096. The adapter declares no boundary for it (the base reports none: NOIOB is 0,
  4.7); a write of more than 4 KiB may cross it, which the 4 KiB promise does not cover.
- **Where the condition could break below the adapter:** the NVMe driver's own splits (4.7). With
  the AWS drive's facts (no SGL support, NOIOB 0, MDTS 128 KiB), none of them cuts a 4 KiB block
  on the DN path or on the raw case's adapter rows: the transfer-limit split cuts at multiples of
  256 base blocks from a start on a multiple of 8, there is no stripe split, and the buffer-layout
  split finds no boundary to cut at in the buffers the target hands down (4.7). So, as far as
  SPDK's code goes, each 4 KiB block of these paths reaches the drive whole, inside one command,
  at a multiple of 8, and its being all-or-nothing there is AWS's promise (row 52). The adapter
  itself neither checks, counts nor bounces a write whose buffers could be cut (14, point 9).
- **How a reader tells:** `dnv_blk4k_get` and `driver_specific.dnv_blk4k` give `base_block_size` 512
  and `factor` 8. The mirror's legs above report 4096; the record of what a 4096-byte leg on a
  translated drive rests on is issue 4 of [mirror/docs/DESIGN_ISSUES.md](../../mirror/docs/DESIGN_ISSUES.md).

## 10. Unit tests

Three CUnit programs in `test/unit/` of this module, built by `mk/unit.mk` with ASan and UBSan, no
hugepages, run by `make unit-run` with a recorded count each. All run on SPDK's simulated threads
(`spdk-26.09/test/common/lib/ut_multithread.c:50`; thread 0 is the app thread).

- `blk4k_io_ut` and `blk4k_ctl_ut` include the module sources and a fake bdev layer
  (`blk4k_ut_fakes.h`), as the concat's tests do: the base is a fake bdev with an io_device of its
  own; every base IO is recorded with its type, offset, count, iovecs and thread, and the test
  completes it with a chosen status; -ENOMEM and io_wait as SPDK runs them (a free runs the
  thread's entries; an entry must not ask for the queue's head); claims as `claim_verify_rwo`;
  REMOVE by message to the opening thread. A host IO's `driver_ctx` starts filled with bytes of 1,
  as a reused pooled `spdk_bdev_io` may hold anything.
- `blk4k_layer_ut` includes SPDK's real bdev layer (`lib/bdev/bdev.c`) with the module, as SPDK's
  own `test/unit/lib/bdev/part.c/part_ut.c` does, over a base module that is a RAM disk of 512-byte
  blocks with configurable limits and types; the base leaves bytes of 1 in its `driver_ctx`, which
  covers the adapter's. It is the only test of 3.3 against the real splitter and the real
  emulation, and of 4.5 against the real io_wait queue.

| # | Program | Test | Checks |
|---|---|---|---|
| 1 | io | mapping | block 0, block 1 and the last block, over a base with a tail of 5 blocks, for READ, WRITE, UNMAP, WRITE_ZEROES, FLUSH: one base IO at 8o for 8n blocks, the same iovec pointer and count, on the submitting thread; nothing touches the tail |
| 2 | io | one in one out | 3000 IOs of random type, offset and length (fixed seed) on three threads: exactly one base IO each, at 8o for 8n blocks, the same iovecs, completed exactly once |
| 3 | io | end guard | an IO that ends past the block count, and one past the end: FAILED, no base IO, `refused` counted |
| 4 | io | status | SUCCESS, FAILED, ABORTED, MISCOMPARE, NVMe errors (Capacity Exceeded, media error, cdw0 kept), SCSI, AIO errno: passed unchanged; `errors` counted |
| 5 | io | nomem | -ENOMEM: io_wait on the base's bdev and channel, at the queue's tail although `driver_ctx` held bytes of 1, then exactly one base IO; a free runs it; another submit error: FAILED, `refused`; a read without a buffer gets n x 4096 bytes, then one base read |
| 6 | io | reset | passed to the base, its status passed up; after -ENOMEM through io_wait; never NOMEM; passed even when the base does not advertise reset |
| 7 | io | types | `io_type_supported` equals the base's native bit for each of the six types, named one by one (Write Zeroes is 9 in the enum, not between READ and RESET), and is false for every other value of the enum; a type not advertised, and Write Zeroes or Unmap or flush the base lacks: FAILED, no base IO |
| 8 | io | channel | a channel takes the base's channel on its thread; none: the create fails with -ENOMEM and leaks nothing; destroy puts it |
| 9 | ctl | geometry | the bdev of 3.1 and 3.2 over several bases (tails 0 and 7, every limit scaled, hints, alignment, write cache, numa, UUID given and derived); claim READ_MANY_WRITE_ONE, opened and claimed on thread 0 |
| 10 | ctl | refusals | every create refusal of 7 (a 4096-, 520- and 1024-byte base, an adapter, metadata, DIF, zoned, 7 blocks, each limit that cannot be divided, 7 iovecs per IO, no native read or write, claimed, open for writing elsewhere, missing, name taken, registration refused); nothing left open or claimed; the Unmap or Write Zeroes limit of a type the base lacks natively refuses nothing and is declared 0 |
| 11 | ctl | remove | REMOVE with IO in flight on threads 1 and 2: one unregister; the IO in flight ends with the base's status; destruct called while the adapter channel of thread 2 is still there (a deferred put allows it): nothing is closed or freed until that channel goes, then the base is closed on thread 0 with no base channel left |
| 12 | ctl | delete | -EBUSY while claimed, nothing changed; answered after destruct, which, called while an adapter channel is still there, answers and closes only once it goes; a second delete and a delete after REMOVE wait for the same end; destruct at shutdown with no delete; unknown name -ENODEV |
| 13 | ctl | status | the status object of 8 in `dnv_blk4k_get` and under `driver_specific`; `write_config_json` writes nothing |
| 14 | ctl | rpc | three runtime RPCs; parameters that do not decode; module errors as negative errno codes with a message; a UUID that does not parse |
| 15 | layer | rw split | over a base with `max_rw_size` 263 (alignment 512): the adapter declares 32; reads and writes of 1 to 600 blocks at random offsets, with one and with several iovecs: every base IO starts on a multiple of 8 and is a multiple of 8 long and at most 263; base IOs equal module IOs, one for one; the data read back through the base's RAM equals what was written through the adapter |
| 16 | layer | boundaries | a flagged boundary of 64 base blocks (the adapter splits at 8), segment limits (6000 bytes, 8 iovecs), IOs of up to 40 iovecs of 512-byte multiples: no base IO crosses a base boundary or exceeds a segment limit, every one a multiple of 8; the data reads back |
| 17 | layer | write zeroes | a base without native Write Zeroes: the base receives only writes, each a multiple of 8 at a multiple of 8, and zeros; with native Write Zeroes (limit 2047): the adapter declares 255 and the base receives Write Zeroes of at most 2047 blocks, multiples of 8 |
| 18 | layer | unmap | `max_unmap` 100 with 2 segments: the adapter declares 12 and 2; every base Unmap a multiple of 8 at a multiple of 8, at most 200 blocks |
| 19 | layer | end | the last block reads and writes; an IO past the end is refused by the bdev layer (-EINVAL) and never reaches the module; the base's tail is never written |
| 20 | layer | remove | the base unregistered under the real layer: the adapter unregisters, destructs, closes the base, and the base's unregister completes |
| 21 | layer | nomem | no `spdk_bdev_io` left on the thread (the pool cut off, the cache used up by reads held at the base); the test's own two io_wait entries T1 and T2; T1's read reaches the adapter on an `spdk_bdev_io` that last served the base (bytes of 1 in `driver_ctx`) and the adapter's base read gets -ENOMEM: the adapter's entry runs after T2, then sends that read once, at 8o for 8 blocks; the data reads back; every `spdk_bdev_io` returns to the cache |

**Which test fails for a wrong factor and for a wrong offset.** Shown by changing
`dnv_blk4k_send` by hand, running `blk4k_io_ut` and `blk4k_layer_ut`, and restoring it:

- A wrong factor in the length (4n, or n, base blocks instead of 8n): test 1 (`test_mapping`) fails
  first, at block 0 (`f->num == num * 8`).
- An offset of o instead of 8o: test 1 passes block 0 (0 either way) and fails first at block 1
  (`f->off == off * 8`), then at the last block.
- An offset of 8o + 1: test 1 fails first at block 0 (`f->off` is 1, not 0); the fake's check that
  no base IO reaches the tail fails too, at the last block and on the whole device.
- In all four, tests 2, 3, 5 and 7 fail too (they check the mapping of the IOs they send), and so do
  tests 15 to 19 and 21 under the real layer (base IOs not a multiple of 8 or off a multiple of 8,
  data that does not read back, the tail written).

In each of the four changes, 5 of the 8 tests of `blk4k_io_ut` and 6 of the 7 of `blk4k_layer_ut`
fail; test 20 (a reset and a removal) carries no offset.

## 11. Lane tests (suite `blk4k`)

`test/lane/test_blk4k.py` of this module, run by `scripts/vm-run.sh blk4k` through
`python/dnv_lane.py`, on `dnv_tgt` with auto-examine off. The base is an AIO bdev with 512-byte
blocks on an image file in the case's folder (the file's size is not a multiple of 4096, so the
adapter has a tail). The base side is read and written through its image file with O_DIRECT (AIO
keeps no cache; dnvtest handles only 4096-byte bdevs). Each case prints
`DNV-RESULT blk4k.<case> PASS|FAIL`. The recorded cases, in order:

1. `pattern_io`: patterns written through the adapter at blocks 0, 1, the middle and the last block
   are found in the image file byte for byte at 4096 x block; sectors written into the file at
   512-byte offsets are read back through the adapter at the expected bytes; a write and a read of
   300 blocks (above the adapter's 32-block limit, so the layer splits them above it) and a load of
   32-block IOs at any block verify clean; the base's `bdev_get_iostat` operation and byte counts
   equal the adapter's (one IO out per IO in); the status and `bdev_get_bdevs` show the fields of
   8.
2. `unmap_end`: Unmap and Write Zeroes through the adapter reach the base natively (AIO with
   fallocate) at 8 x the range and read back zeros; the last block reads and writes; an IO at the
   block count is refused by dnvtest itself, against the adapter's block count as an opener sees it
   (`app/dnv_tgt/dnvtest.c`, `dnvtest_bdev_check_rpc()`), before it reaches the bdev layer, so this
   checks the block count, not a refusal of the layer or the module (those are unit tests 19 and 3);
   the tail's bytes in the file, set before the adapter existed, are unchanged after IO over the
   whole device.
3. `lacking_types`: a base without fallocate has no native Unmap or Write Zeroes: the adapter
   advertises neither; Write Zeroes through it is emulated above it, so the base receives writes
   only, as many as the adapter, and zeros land; Unmap is refused as on the bare base.
4. `error_status`: an error bdev between the AIO base and the adapter: injected NVMe statuses
   (Capacity Exceeded, Unrecovered Read Error) and a plain failure reach dnvtest on the adapter with
   the same status type and code; `errors` counts them; IO works again afterwards.
5. `mirror_on_adapter`: the DN's shape on a second process: AIO base, adapter, lvol store, two thick
   lvols, each exported over NVMe/TCP; the first process attaches both and starts a `dnv_mirror` on
   them: the mirror accepts the 4096-byte legs, a load through it verifies clean and both legs hold
   the data; a mirror on a raw 512-byte AIO leg is refused; on the DN the base's counts equal the
   adapter's.
6. `delete_under_io`: `dnv_blk4k_delete` while a load runs on the adapter: the delete answers
   `true`, the load's IO completes or fails cleanly, the process lives, the base is unclaimed and a
   new adapter over it reads the data written before; delete is refused (-EBUSY) while a store is on
   the adapter.
7. `base_removed`: `bdev_aio_delete` of the base under a store, an lvol and a load: the adapter, the
   store and the lvol go, the base's delete completes, nothing is left registered.
8. `refusals`: the create refusals of 7 that can be made on real bdevs (missing base, a 4096-byte
   base, a base claimed by another adapter, a name taken, a base of 7 blocks), delete and get of an
   unknown name; nothing left claimed.

9. `lab_dn_role`: the lab's DN role end to end with the adapter under each DN's store
   (`lab/dnvlab/flows.py`, `dn_role`), in a lab World of two CNs, three DNs and the host process
   whose DNs' disks are 4 GiB images of 512-byte blocks under the disk option `blk4k` (12): the
   lab's refusal probe (a 512-byte disk without the option, and the option over a disk of 4096-byte
   blocks: nothing made), the pool, the pool's last DN killed and started again with its node files
   and then with them lost (the same sides, from a dirty load through the adapter made again), a
   higher term before the primary's fence, the sweep, the end (everything deleted, every store all
   free). Then on every DN: the record's disk, the store on the adapter with 4096-byte blocks, the
   adapter's bdev and `dnv_blk4k_get` (online, over the disk, no errors), the disk an AIO bdev of
   512-byte blocks on its image, the adapter's block count the disk's over 8; every store load and
   format in the DN's RPC log on the adapter, after a `dnv_blk4k_create` of it in that process;
   and the blobstore's recovery line in the restarted DN's log. The suite runs in the preflight
   class `fullstack` so that this lab world has its hugepages.
10. `kit_stale_store`: the performance kit's clear of a store an earlier run left on a DN's drive
   (`perf/dnvperf/stacks/common.py`, `clear_store_on`: the kit's stock and dnv stacks run it on
   each drive before the DNs' first converge, since a drive, unlike an image, keeps what a case
   made on it), against SPDK, with an image of 512-byte blocks in the place of the drive's
   namespace, in a lab World whose `dn1` has the disk option `blk4k`: the store that
   `perf/unclean_load.py --nvme-blk4k` leaves (its own adapter over the disk, a split at the
   adapter's block 0, the store with written lvols on the split) made on `dn1`'s disk, the process
   killed and started again; the disk made as the DN makes it, then the clear: the DN's adapter
   made over it, the store loaded through it (the blobstore's recovery line in the log) and deleted
   by its uuid, its lvols gone, the disk and the adapter left with the adapter unclaimed; the DN's
   converge then finds both present, its load finds nothing and it formats its own store on the
   adapter, every row ok, with every load and format since the restart on the adapter after its
   create; a second clear finds the DN's own store and leaves it; a base of 4096-byte blocks under
   the option is left alone (skipped with the DN's words, no write sent, its store still there).

## 12. How the DN agent uses it

On a DN whose agent runs with `--blk4k` (the lab's disk option `blk4k`), the DN agent creates the
disk bdev, then the adapter over it, then loads or creates the store on the adapter, by name; after
a restart it does the same again (the adapter keeps nothing). It reads `driver_specific.dnv_blk4k`
of `bdev_get_bdevs` to check an existing adapter: its `base`, `block_size` 4096 and `num_blocks`
(`agent/dnagent/disk.go`; the repository's `doc/llm/dnagent.md` DN28). The store must never be
loaded from the raw base: block 0 of the adapter is block 0 of the base, so the fork would find the
store's super block there too, with no adapter claiming the base before it exists. The agent
creates the adapter before any load and loads by the adapter's name; once the adapter holds its
claim a write open of the base fails (-EPERM).

## 13. Build and files

As the other modules, through `DNV_NEW_MODULES` of the top `Makefile` and `mk/unit.mk`.
`module/dnv_blk4k.c` (the bdev module, the registry, create, the base's events, delete, destruct),
`module/dnv_blk4k_io.c` (channels, the IO path), `module/dnv_blk4k_rpc.c` (the RPCs and the status
JSON), `module/dnv_blk4k_internal.h`; no public header, since no other C code calls it. The top
`Makefile` lists `blk4k` in `DNV_NEW_MODULES` and sets `CHECK_APP_RPCS_blk4k := 3`,
`CHECK_APP_BDEV_MODULES_blk4k := dnv_blk4k` and one `UNIT_EXPECT_blk4k_*` per program;
`python/dnv_rpc.py` has the three calls. The cases of 11 are `LANE_CASES[blk4k]` of
`scripts/vm-run.sh` (preflight class `fullstack`, for the lab worlds of `lab_dn_role`, the lab's
wiring of 12, and `kit_stale_store`, the kit's stale-store clear), and a line of
`scripts/stage-files.txt` puts `test/lane/` into the dnv stage.

## 14. Working choices

Where the requirements leave a point open, the adapter takes the conservative option. Points 1 to
8 are kept as built (decision row 108); point 9 is decision row 62, and its limit is
[open_questions.md](../../open_questions.md) B21.

1. **Only a base of 512-byte blocks is taken.** The code carries the factor as a value, so 1024 and
   2048 (factors 4 and 2) would be a small change, but each would need its own tests, and the AWS
   drives have 512.
2. **`dnv_blk4k_delete` is refused with -EBUSY while the adapter is claimed** (a store on it), as
   `dnv_concat_delete`: deleting it under a store would make the lvol module unload the store on its
   own, a regular unload that writes the store's metadata. The agent unloads the store first. A base
   that goes away still takes the adapter with it (5), as in passthru.
3. **A base limit that cannot be divided by 8 is refused, not scaled, when it is a split boundary
   (flagged boundary or write unit) or below 8 blocks; any other limit is rounded down.** The
   limit of Unmap or Write Zeroes counts only when the base has the type natively. A
   boundary is refused even when only advisory, because the NVMe driver splits at NOIOB itself
   (3.2, 4.7). A base that takes fewer than 8 iovecs per IO is refused too (3.2).
4. **`phys_blocklen` is 4096 whatever the base reports.** A larger value would change the store's
   metadata page size and the atomic unit the NVMe-oF target announces; the atomic unit of these
   drives rests on row 52, not on the drive's report.
5. **The UUID, when not given, is derived from the base's UUID** (as passthru), so it is stable
   across restarts exactly when the base's is: over bdev_nvme, when the namespace reports an NGUID
   or a UUID, or bdev_nvme's `generate_uuids` is on (off by default; 3.1). Nothing keys on it.
6. **Resets go to the base at once** (`reset_io_drain_timeout` 0, as passthru); over bdev_nvme that
   resets the controller. The alternative, the recommended 5 seconds with which the layer skips a
   reset when the IO drains, would differ from passthru; nothing in the DN stack sends a reset.
7. **No memory domains, no accel sequences, no COPY.** The layer bounces domain IO above the adapter;
   the store copies by read and write when COPY is not advertised
   (`spdk-26.09/module/blob/bdev/blob_bdev.c:509-511`); the AWS drives have no Copy command.
8. **New IO after a REMOVE of the base is still passed down until the openers close** (as passthru);
   the base answers it. The adapter has no state of its own that would fail it earlier.
9. **A write that the NVMe driver would cut by its buffer layout is neither counted nor bounced.**
   On a controller without SGL support the driver cuts a multi-iovec payload between two iovecs
   where the first ends or the next starts off a memory page (4.7); a boundary inside the IO that is
   neither on a 4 KiB page of memory nor at a multiple of 4096 bytes of the IO would cut a 4 KiB
   block, against row 52's condition (9). The AWS drive's controller has no SGL support (4.7), so
   this split is the one that applies there; but on the DN path and the raw case's adapter rows
   every iovec starts on a 4 KiB page and is a whole number of 4096 bytes long, so the split never
   fires there, and could cut only at a multiple of 4096 bytes if it did (4.7, from SPDK's code and
   the drive's facts). The adapter passes the iovecs it gets unchanged, keeps no count of such
   writes and does not copy them into one buffer, so a user of the adapter with other buffers (the
   DN's stack and the raw case have none) is not covered, and the claim rests on 4.7's argument,
   not on a measure of the adapter's. Neither a counter of such writes in the status object nor a
   bounce buffer for them (a copy on the data path) is built: decision row 62 of
   [docs/DECISIONS.md](../../docs/DECISIONS.md); the limit is
   [open_questions.md](../../open_questions.md) B21.
