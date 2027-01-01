<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_stripe: design

`dnv_stripe` spreads a volume over the thin lvols of its pool's slices, one lvol per slice, one
stripe unit after the other. The same module has a second kind of bdev, the **member
view**: a read-only bdev that shows what member i of an N-way stripe would hold if that stripe were
laid over one source bdev. A view is the external snapshot (esnap) device of one slice's clone when
the destination volume of a clone has several slices. The module follows decision rows 16 (an own
module, not raid0) and 19 (the stripe unit) of
[docs/DECISIONS.md](../../docs/DECISIONS.md), with row 24 (clones) for the view's use; "row N"
below is a row of that file. The closest model is the concat
([concat/design/DESIGN.md](../../concat/design/DESIGN.md)): this file says where the stripe does
the same, and spells out only what differs.

References: `spdk-26.09/<path>:<line>` is SPDK v26.09 (`0bbb7fe4`); [CITATIONS.md](CITATIONS.md)
quotes each one and `make check-citations` checks them. The fork (`blobstore/spdk/`) is named by
file and function, because its changes move its lines; "fork change N" is row N of the change
table of [blobstore/README.md](../../blobstore/README.md). The concat's and the gate's designs are
named by section ("concat DESIGN 6"). The lab (`lab/`) is named by file and case. The CN agent
that drives the stripe is dnv's Go agent; its rules are the repository's `doc/llm/cnagent.md` (CN15
for the stripe, CN18 and CN52 for clones). Section 15 lists the module's working choices, the
view's questions that the clone code answers, and two points of the agent's use.

## 0. In short

A pass-through with an address map and no state of its own on disk, like the concat, but with its
members fixed at create: no superblock, no examine, no append, no member change. The bdev layer
cuts reads and writes at stripe-unit boundaries, so every read or write the module sees lies in
one member. The module cuts Unmap and Write Zeroes itself, into one whole range per member, so a
large discard still frees whole clusters in every member's lvol. A member's status passes up
unchanged, so Capacity Exceeded from one full slice reaches the host. A member that goes away is
closed at once and leaves a hole that fails IO; the stripe stays registered. Delete is refused
while a gate is on the stripe. A view maps member i of a stripe (N, U) over one source, which it
opens read-only under a shared read-many-write-none claim, so that N views share one source.

## 1. Contract

1. **Members.** N bdevs (the volume's lvols, one per slice), N from 2 to 32, in the order of
   `dnv_stripe_create`; the lab gives them in slice-index order. All have one size, a whole number
   of stripe units. Members never change: no append, no removal on request, no re-attach.
2. **Stripe unit U** (bytes, a create parameter, 1 MiB by default, row 19): a power of two from
   4 KiB to 1 MiB, a multiple of the block size, and U x N <= 4 MiB (2.1).
3. **Nothing of its own on disk.** No superblock, no examine callbacks, nothing in `save_config`.
   N, U and the member order live only in the caller's record (15, point 9).
4. **Read and write** are cut by the bdev layer at multiples of U; each piece goes to one member
   unchanged (5.2).
5. **Unmap and Write Zeroes** go to each member as one piece covering the member's whole share of
   the range, as the same command (2.3, 5.3). They are never cut per unit and never turned into
   writes.
6. **A member's status passes up unchanged** (`spdk_bdev_io_complete_base_io_status`,
   `spdk-26.09/include/spdk/bdev_module.h:1468`): NVMe status type, code and dword 0, so Capacity
   Exceeded survives (5.4).
7. **No write cache, no flush.** A member that reports a volatile write cache is refused, as the
   concat does (concat DESIGN 4.1).
8. **Removal.** On a member's REMOVE event the stripe closes that member's descriptor as soon as
   its pieces in flight have ended, and fails IO to that member's units; it never unregisters
   itself (7).
9. **Reset** is never passed to a member; one that the layer does not skip ends with FAILED (5.5).
10. **Delete is refused while the stripe is claimed** (a gate on it), as the concat's (8).
11. **Status RPCs** for stripes and views (10).
12. **Member view:** read-only; shows member i of a stripe (N, U) over one source; its UUID is given
    at create; it opens the source read-only and claims it READ_MANY_WRITE_NONE, so N views share
    one source; it is the esnap device of a clone (6).

What SPDK's raid0 does and this module avoids: member errors become plain failures
(`spdk-26.09/module/bdev/raid/raid0.c:49-50`, `spdk-26.09/module/bdev/raid/raid0.c:276-279`), so
Capacity Exceeded would not reach the host (row 16); a lost member takes the array offline and
unregisters it (`spdk-26.09/module/bdev/raid/bdev_raid.c:2334-2337`,
`spdk-26.09/module/bdev/raid/bdev_raid.c:2028-2031`); members are cut to the smallest member's
whole strips (`spdk-26.09/module/bdev/raid/raid0.c:374`); no Write Zeroes
(`spdk-26.09/module/bdev/raid/bdev_raid.c:1054-1068`); assembly at examine
(`spdk-26.09/module/bdev/raid/bdev_raid.c:1497`); a read of every new member's head, looking for a
raid superblock, at create too (`spdk-26.09/module/bdev/raid/bdev_raid.c:3600`,
`spdk-26.09/module/bdev/raid/bdev_raid_sb.c:312`), which on member 0 is a tenant's data; and a
reset passed to every member (`spdk-26.09/module/bdev/raid/bdev_raid.c:799`). What it shares with
raid0: the layer's boundary split for reads and writes
(`spdk-26.09/module/bdev/raid/raid0.c:391-392`) and one range per member for Unmap
(`spdk-26.09/module/bdev/raid/raid0.c:177-260`). The module is written from these requirements;
nothing is copied.

## 2. Geometry and the map

Notation: B is the block size (4096 in this stack); u = U / B blocks per unit; R = N x u blocks per
row; M is the member size in blocks, a multiple of u; the stripe has N x M blocks. The same
functions serve the IO path, the view and the lab (whose Python copy is tested against the same
properties, 13.3).

### 2.1 Parameters and refusals

| Parameter | Rule | Refusal |
|---|---|---|
| N (members, or a view's `count`) | 2 to 32 | -EINVAL below 2, -E2BIG above 32 |
| U (`unit`, bytes) | power of two, 4096 to 1048576, a multiple of the block size; default 1048576 | -EINVAL |
| U x N | at most 4 MiB | -EINVAL |
| member size | all equal, at least u blocks, a multiple of u | -EINVAL (never cut down) |
| member block size | all equal; no metadata per block, no DIF | -EINVAL |
| view `index` | below N | -EINVAL |
| view source size | a multiple of R, at least R | -EINVAL |

The bounds are a pool's: a stripe unit, a power of two, from 4 KiB to 1 MiB, at most 32 slices per
pool, and unit x slices at most 4 MiB (the repository's `common/constants.go`: `MinStripeUnit`,
`MaxStripeUnit`, `MaxSliceCntPerSp` and `MaxNvmeTcpCmdBytes`; row 19). With the default unit, N
above 4 is refused: the caller narrows U, as the control plane narrows the unit of a pool whose
create names none (`model.FitStripe`); the module never changes a layout by itself (15, point 1). N = 1 is refused: with one
slice there is no stripe, and the gate's base is the lvol.

### 2.2 The map of a block

Stripe block x lies in unit s = x / u (a shift), on member i = s mod N, at member block
m = (s / N) x u + (x mod u). The inverse is x = ((m / u) x N + i) x u + (m mod u). N need not be
a power of two (a pool may have any slice count up to 32), so a read or write costs one 64-bit
division by N.

### 2.3 The map of a range (Unmap, Write Zeroes)

Let F_i(x) be the number of member i's blocks that lie below stripe block x:

    F_i(x) = (x / R) x u + min(max((x mod R) - i x u, 0), u)

Member i's share of the range [a, b) is the member range [F_i(a), F_i(b)): one contiguous range,
empty when F_i(a) = F_i(b), and the shares add up to b - a. Contiguous because member i's units, in
member order, are the stripe's units i, i + N, i + 2N, ... in stripe order; a range meets a run of
them, and only the first and the last can be met in part. This is the mapping raid0 computes for
its Unmap and flush (`spdk-26.09/module/bdev/raid/raid0.c:177-260`), written as one function.

Examples with N = 4 and U = 1 MiB (a row of 4 MiB): [0, 4 MiB) gives every member [0, 1 MiB);
[0, 3 MiB) gives members 0 to 2 [0, 1 MiB) and member 3 nothing; [5 MiB, 6 MiB) gives member 1
[1 MiB, 2 MiB) and the others nothing; [3.5 MiB, 4.5 MiB) gives member 3 [0.5 MiB, 1 MiB) and
member 0 [1 MiB, 1.5 MiB).

### 2.4 Why whole ranges

A thin lvol frees a cluster only when one Unmap piece covers the whole cluster: the blobstore cuts
a request at cluster boundaries (`spdk-26.09/lib/blob/blobstore.c:3382-3388`) and releases a
cluster only when its piece is a whole cluster, of a thin blob with no parent
(`spdk-26.09/lib/blob/blobstore.c:3284-3287`; the fork keeps both). A member's share
[F_i(a), F_i(b)) therefore frees every whole cluster inside it. Pieces of one unit each would free
nothing when U is smaller than the cluster C: with N = 8 and U = 512 KiB, a discard of [0, 8 MiB)
gives each member [0, 1 MiB), one whole cluster, but as two 512 KiB pieces it frees none.

U is at most 1 MiB, and the lab's clusters are 1 MiB (row 19) or 4 MiB (one of the performance
kit's settings); both are powers of two, so U divides C, and cluster c of every member
lies in the stripe range [c x N x C, (c + 1) x N x C). A discard aligned to N x C frees the same
clusters in every member; the discard checks of 13.4 follow from 2.3. When U = C,
pieces of one unit would free the same clusters, but whole ranges still bound the pieces to N per
command: a 1 GiB discard over 4 members is 4 pieces, not 1024.

Write Zeroes takes the same map. At a member lvol in a CN process (zero-on-allocate on, fork
changes 11 to 13) it is a no-op on an unallocated cluster that reads as zeros through the lvol's
back device: a thin lvol without parent, or a clone whose parent chain holds no data there (fork,
`blobstore.c`,
`blob_write_zeroes_unallocated_is_noop()`, through `blob_bs_dev.c`, `blob_bs_is_zeroes()`); on an
allocated cluster it is sent down as Write Zeroes; on an unallocated cluster whose parent holds
data (a snapshot's cluster, or any cluster of an esnap clone, whose device never reads as zeros,
`spdk-26.09/module/blob/bdev/blob_bdev.c:452-455`) it allocates first
(`spdk-26.09/lib/blob/blobstore.c:3271`) and may answer Capacity Exceeded, which passes up (5.4).

### 2.5 The view's map

View i of a stripe (N, U) over source S maps view block m to source block
((m / u) x N + i) x u + (m mod u), the inverse of 2.2 for member i. Its size is |S| / N blocks, and
|S| must be a whole number of rows. N and U are the **destination** stripe's: the source is a flat
volume (the transfer gate exports the origin's stripe as one namespace), so a
stripe (N, U) over the N views reads the source unchanged, block for block (unit test 11).

## 3. Objects and states

- **Stripe** and **view**: `online` from registration; `deleting` once a delete called
  `spdk_bdev_unregister` or the bdev layer called destruct (8). Freed at the end of destruct. A
  view is the same object with one member slot, its source, and the view's map; the channels, the
  removal and the delete are shared code.
- **Member slot** (a view's source is its slot 0): `present` (opened, claimed and checked at
  create), then `removed` (REMOVE seen: new pieces to it fail, new channels skip it), then `closed`
  (no channel holds it, descriptor closed). There is no way back. There is no `attaching` state:
  members are fixed at create, so the concat's append rules (concat DESIGN 3, rules 1 and 2, and
  5) do not apply.
- **Channel** (one per thread per stripe or view, `spdk-26.09/include/spdk/thread.h:688`, which
  takes a context size per io_device): per slot, the member's channel, a count of pieces in flight
  to it (a piece waiting for memory counts), a `detaching` flag. Sized for this object's N at its
  io_device registration, so there is no fixed member array. Only the channel's own thread changes
  it.

## 4. Concurrency rules

The concat's rules (concat DESIGN 3), less the append:

1. **Fixed table.** Every slot is written before the io_device and the bdev are registered and
   never changes, except its state word. IO reads the table without locks.
2. **Removal changes one word**: `present` to `removed`, a one-way atomic store (release); IO loads
   it (acquire) before it sends a piece. A piece sent before the change ends normally.
3. **Close last.** A member channel is put only by its own thread, once its in-flight count is 0.
   The descriptor is closed only after every channel has put it, on the app thread.
4. **Control is serial**, on the app thread, per object, in arrival order: create (synchronous),
   the detach after a REMOVE, delete. A destruct the bdev layer starts on its own (shutdown) holds
   back the io_device unregister until a running detach has ended (8).
5. **No shared atomics on the read and write path** beyond the acquire load of rule 2. In-flight
   counts are per channel; the status counters are relaxed atomics.

## 5. The IO path

### 5.1 IO types

| Type | Stripe | View | How |
|---|---|---|---|
| READ | yes | yes | split by the layer at multiples of U; one member IO each (5.2) |
| WRITE | yes | no | as READ |
| UNMAP, WRITE_ZEROES | yes | no | one piece per member with a non-empty share (5.3) |
| RESET | no | no | the layer skips it when the IO drains; else failed, never passed down (5.5) |
| FLUSH | no | no | refused by the layer with -ENOTSUP (`spdk-26.09/lib/bdev/bdev.c:7079-7081`) |
| COPY, COMPARE, ZCOPY, ABORT, SEEK, NVMe passthrough | no | no | - |

Types are fixed at registration (`spdk-26.09/lib/bdev/bdev.c:8539-8542`). The stripe's four are
exactly those the gate's attach requires in its base's registered bitmap (gate DESIGN 6), with
`write_cache` 0 (`spdk-26.09/include/spdk/bdev_module.h:441`). No COPY: a copy cannot cross
members as one command. No memory domains, accel sequences or metadata buffers are declared. A
write, Unmap or Write Zeroes that reaches a view anyway is failed (FAILED); nothing reaches the
source, which the view opened read-only.

### 5.2 Read and write

- `optimal_io_boundary` = u and `split_on_optimal_io_boundary` = 1
  (`spdk-26.09/include/spdk/bdev_module.h:471-479`, `spdk-26.09/include/spdk/bdev_module.h:531-534`).
  The layer splits a read or write that crosses a multiple of u
  (`spdk-26.09/lib/bdev/bdev.c:3108-3125`), cutting each child at the next boundary
  (`spdk-26.09/lib/bdev/bdev.c:3398`), and submits the children to the stripe again on the
  parent's descriptor and channel. They are in flight together a round at a time: a round uses at
  most `SPDK_BDEV_IO_NUM_CHILD_IOV` (32) child iovs (`spdk-26.09/include/spdk/bdev_module.h:856`,
  `spdk-26.09/lib/bdev/bdev.c:3396-3397`), and the next round starts once every child of the round
  has ended (`spdk-26.09/lib/bdev/bdev.c:3628`); this changes no result. So every read or write
  the module sees lies in one unit, hence one member, and the module has no split of its own for
  them. This is the split raid0 uses (`spdk-26.09/module/bdev/raid/raid0.c:391-392`).
- Map the offset (2.2), check the slot's state, and send `spdk_bdev_readv_blocks` or
  `spdk_bdev_writev_blocks` (`spdk-26.09/include/spdk/bdev.h:1375`,
  `spdk-26.09/include/spdk/bdev.h:1576`) on this channel's member channel. On completion copy the
  member's status into the IO and complete it (5.4), free the member IO, lower the in-flight count.
  An IO completes on the thread that submitted it (`spdk-26.09/lib/bdev/bdev.c:8009`).
- A read without a buffer gets one first (`spdk-26.09/include/spdk/bdev_module.h:1354`, as
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:286-289`). The layer gives a buffer to a read
  it splits before it splits it.
- A read or write that still crosses a unit end is failed and logged. It cannot happen.
- A block never crosses a unit, so the stripe keeps a host's per-block write atomicity. A write cut
  in two is two member writes: one can fail while the other succeeds, as with any stripe;
  the host gets the failure.
- With `required_alignment` above 0 the layer also caps a read or write at the iobuf large buffer
  (`spdk-26.09/lib/bdev/bdev.c:8564-8567`): 32 blocks with 4 KiB alignment and the default 132 KiB
  buffer (concat DESIGN 7). The member lvols carry the same alignment and the same cap, so this
  splits nothing they would not; but a test that predicts member IO counts must cut at every
  32 blocks as well as at unit ends (an AIO-backed store, as in the lane, has alignment 4 KiB,
  `spdk-26.09/module/bdev/aio/bdev_aio.c:1090-1092`).

### 5.3 Unmap and Write Zeroes

- The boundary flag does not split them (`spdk-26.09/include/spdk/bdev_module.h:476-477`); the
  layer splits them only by `max_unmap` and `max_write_zeroes`
  (`spdk-26.09/lib/bdev/bdev.c:3152-3178`), which stay 0. So the stripe receives the whole range
  and sends each member with a non-empty share (2.3) one piece of the same command
  (`spdk-26.09/include/spdk/bdev.h:1963`, `spdk-26.09/include/spdk/bdev.h:1889`), in member order,
  all at once unless one is refused for memory (5.6). A member's own layer splits its piece by its
  own limits.
- The parent ends with its last piece. It succeeds if every piece succeeded; otherwise it gets the
  **first failure in completion order**, copied when it happens with
  `spdk_bdev_io_set_base_io_status` (`spdk-26.09/include/spdk/bdev_module.h:1459-1460`), which
  fills the NVMe, SCSI or AIO detail (`spdk-26.09/lib/bdev/bdev.c:8416-8444`); the parent is later
  completed with `spdk_bdev_io_complete`, which stores only the status
  (`spdk-26.09/lib/bdev/bdev.c:8159`). After a failure no further piece is sent, as in the layer's
  own split (`spdk-26.09/lib/bdev/bdev.c:3618-3620`). This is the concat's code (concat DESIGN
  4.3) with another cut.
- **Native only.** Create refuses a member without native READ, WRITE, UNMAP and WRITE_ZEROES in
  its registered bitmap (`spdk-26.09/include/spdk/bdev_module.h:450`): the public check says yes to
  Write Zeroes for any bdev that writes (`spdk-26.09/lib/bdev/bdev.c:4133-4140`), and an emulated
  one is a child WRITE of zeros (`spdk-26.09/lib/bdev/bdev.c:10140-10143`), which would allocate
  clusters in a thin lvol. The fork's lvol answers all four natively while it is writable (fork,
  `vbdev_lvol.c`, `vbdev_lvol_io_type_supported()`); this proves one hop only, as the concat's check
  (concat DESIGN 4.3).

### 5.4 Statuses

- **Copied unchanged**: an NVMe status with its type, code and dword 0, a SCSI status, an AIO
  errno, or a plain status (`spdk-26.09/lib/bdev/bdev.c:8416-8453`; passthru does the same,
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163`).
- **What members send.** The fork's lvol answers a full store with NVMe 0/0x81 Capacity Exceeded
  (`spdk-26.09/include/spdk/nvme_spec.h:1651`), turns every other error but -ENOMEM into FAILED
  (fork, `vbdev_lvol.c`, `lvol_op_comp()`), and -ENOMEM into NOMEM, which the member's own layer
  retries and never shows the stripe (`spdk-26.09/lib/bdev/bdev.c:8182`). The store's device turns
  any failure below it into -EIO (`spdk-26.09/module/blob/bdev/blob_bdev.c:54-64`), so a mirror's
  or a leg's own NVMe status stops at the lvol (concat DESIGN 13, point 3).
- **To the host.** The gate passes no-space unchanged unless its hold on no-space is on, and holds
  on other errors (gate DESIGN 1 point 9, and its table of statuses in 7); the target copies the
  namespace bdev's NVMe status into the completion (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:95-101`). So
  Capacity Exceeded from one full slice reaches the host as 0/0x81, which a Linux host reports as
  ENOSPC; with the hold on, the gate holds it first, for its hold, while the pool can grow.
- **Several failures in one IO.** For a read or write the layer copies each failed child's status
  and detail into the parent as the child ends (`spdk-26.09/lib/bdev/bdev.c:3615-3617`), so the last
  failure wins; for Unmap and Write Zeroes the first one does (5.3). A single failing member (one
  full slice, the others healthy) gives its status either way (15, point 3).
- **Failed by the stripe itself**: a piece to a removed member, a submit error other than -ENOMEM,
  a read or write that crosses a unit end. These complete with FAILED: there is no member IO whose
  status could be copied.
- Member IO that ends in error is counted per member, with the last status (10).

### 5.5 Reset

`spdk_bdev_reset` does not check the type (`spdk-26.09/lib/bdev/bdev.c:7280-7298`), so a reset can
reach a stripe or a view although neither advertises it. Both set `reset_io_drain_timeout` to
`SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE` (`spdk-26.09/include/spdk/bdev_module.h:37`,
`spdk-26.09/include/spdk/bdev_module.h:662-679`), as the lvol does: the layer completes the reset
itself when the IO drains in time (`spdk-26.09/lib/bdev/bdev.c:7132-7137`). A reset that reaches
the module is completed with FAILED and passed to no member. A member lvol fails every reset anyway
(fork, `vbdev_lvol.c`, `lvol_reset()`), and a view's source is a `bdev_nvme` bdev, whose reset
resets its controller (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3207`), which every bdev on that
controller shares. Nothing in the stack sends one: the
gate completes resets itself (gate DESIGN 1, point 10). A reset is never completed with NOMEM
(`spdk-26.09/include/spdk/bdev_module.h:384-389`).

### 5.6 Out of memory

As the concat (concat DESIGN 4.5): -ENOMEM from a member submit is answered with
`spdk_bdev_queue_io_wait` on that member's bdev and channel, at once
(`spdk-26.09/include/spdk/bdev.h:2280-2284`, `spdk-26.09/include/spdk/bdev.h:2297`). The retry
resumes at the refused piece and checks the member's state first. The entry waits on the thread's
management channel whatever the member (`spdk-26.09/lib/bdev/bdev.c:7864`), and every
`spdk_bdev_free_io` on that thread runs the waiting entries on its own stack
(`spdk-26.09/lib/bdev/bdev.c:2727-2732`); so a piece stays counted in its parent until its child is
freed, and only the completion code after the free may complete the parent.

The per-IO context is the concat's shape: the channel, a wait entry, the range cursor, the count of
pieces outstanding and the first failure, about 100 bytes. That is below `bdev_nvme`'s
(`spdk-26.09/module/bdev/nvme/bdev_nvme.c:403-406`), which with the mirror's sets the size of every
process's bdev IO pool (section 9 of the folder's [README.md](../../README.md), "Add a bdev module
besides the mirror"); a unit test bounds it at 128 bytes. A host IO through the stripe takes one
bdev IO more than without it, and one more per child when the layer splits it; the IO pool's size
counts them.

## 6. The member view

- **What it is.** A read-only bdev showing member i of a stripe (N, U) over a source (2.5). In a
  clone the destination's slice i lvol is an esnap clone of view i, and the
  destination volume is a stripe (N, U) over those clones.
- **Create** (`dnv_stripe_view_create`, synchronous). Check N, U and the index (2.1); the source
  exists; its block size; no metadata, no DIF; native READ in its registered bitmap; its size a
  whole number of rows. Open the source read-only (`spdk-26.09/include/spdk/bdev.h:502`) with the
  view as event context, and claim it READ_MANY_WRITE_NONE
  (`spdk-26.09/include/spdk/bdev_module.h:192-194`,
  `spdk-26.09/include/spdk/bdev_module.h:254`), claim name `dnv_stripe_view`.
- **N views share one source.** Any number of read-many-write-none claims may coexist; the first
  is refused while the source is open for writing (`spdk-26.09/lib/bdev/bdev.c:9704-9712`), for
  instance by a test's cached write handle, and once one is held, a write open of the source fails
  (`spdk-26.09/lib/bdev/bdev.c:8949-8952`). Nothing can change the source while a view shows it.
- **Registration.** Block size = the source's; block count = the source's / N; the UUID given
  (required); `write_cache` 0; boundary u with the split flag, so every view read lies in one unit
  and is one source read; READ only; the reset drain time of 5.5; `required_alignment` = the
  source's. The layer registers the UUID as an alias (`spdk-26.09/lib/bdev/bdev.c:8528-8536`), and
  a second bdev with the same UUID fails to register with -EEXIST
  (`spdk-26.09/lib/bdev/bdev.c:5119-5122`).
- **The UUID is the clone's link.** `bdev_lvol_clone_bdev` opens the view by name, read-only
  (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1338`), and stores the view's UUID as the clone's
  external snapshot ID (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1346`,
  `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1366`). Every later open of the clone looks the device
  up by that UUID (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1956-1957`) and claims it
  read-many-write-none (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1962`,
  `spdk-26.09/module/blob/bdev/blob_bdev.c:346-348`). So a takeover re-creates each view with the
  UUID it had. The clone's size is the view's, which must be a whole number of clusters
  (`spdk-26.09/lib/lvol/lvol.c:1251-1256`; the same rule holds for an external parent set on an
  existing blob, `spdk-26.09/lib/blob/blobstore.c:7952-7958`): the lab sizes volumes in whole
  multiples of N x max(U, C) (11).
- **Views before the store load.** At a takeover in mid-clone the new primary attaches
  the source and creates the views **before** `bdev_lvol_load_lvstore`, which then opens each
  clone's device directly. After the load, the lvol module learns of a device that appears late
  only through its `examine_config` (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:35-36`,
  `spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1651-1660`), which a CN process (auto-examine off) runs
  for a new bdev only if its name or an alias is on the allow-list
  (`spdk-26.09/lib/bdev/bdev.c:715-729`); putting a view there would also let every examine module
  read the source's tenant data at registration (raid's examine reads the head of every bdev it
  is offered, `spdk-26.09/module/bdev/raid/bdev_raid.c:4043`). Lane case `view_clone` shows both
  orders; the CN agent creates the views first (15, point 15; lab case `clone_takeover`).
- **Delete** (`dnv_stripe_view_delete`) is refused with -EBUSY while the view is claimed, that is
  while a clone uses it (8). A clone lets go when its store unloads, or when the fork's detach
  removes its external parent (fork, `blobstore.c`, `spdk_bs_blob_detach_external_parent()`; its
  RPC is `bdev_lvol_detach_parent_bdev`, fork change 53). The lvol module ignores every event on an
  esnap device, REMOVE included
  (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:1912-1917`; the fork keeps this,
  `vbdev_lvol_esnap_bdev_event_cb()`), so a view unregistered under a clone would wait for the
  clone's close; refusing says so at once.
- **Source REMOVE** (`bdev_nvme` gives up the source after its controller-loss timeout): section 7.
  The view stays registered and fails reads; there is no re-attach (15, points 8 and 14).

## 7. Removal of a member or of a view's source

`SPDK_BDEV_EVENT_REMOVE` (`spdk-26.09/include/spdk/bdev.h:42`) comes on the thread that opened the
descriptor, the app thread, and the descriptor must be closed for the member's unregister to go on
(`spdk-26.09/include/spdk/bdev.h:494-497`, `spdk-26.09/lib/bdev/bdev.c:5776`). Causes: a store
unload, which unregisters every lvol of the store (the abandon unload of a deposed primary);
`bdev_lvol_delete` of a member, which the fork does not refuse for a claimed lvol (fork,
`vbdev_lvol_rpc.c`, `rpc_bdev_lvol_delete()`, and `vbdev_lvol.c`, `_vbdev_lvol_destroy()`):
the lab's teardown order, not the stripe, protects members from it (11); `bdev_nvme` removing a
view's source.

1. At once: state `removed` (4.2). New pieces to it fail (5.4); pieces in flight end with the
   member's status. Size, map and registration stay: never `spdk_bdev_unregister` (unlike passthru,
   `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:576-584`).
2. If destruct has started, nothing more: destruct closes every member once every channel is gone
   (8), and no visit may start then.
3. Else, as a control operation, the concat's detach (concat DESIGN 6.3): visit every channel and
   mark the slot `detaching`; once its in-flight count is 0, put the member channel and go on.
4. Then close on the app thread (`spdk-26.09/include/spdk/bdev.h:574-579`, asserted at
   `spdk-26.09/lib/bdev/bdev.c:9419`): the claim goes, the member's unregister finishes; `closed`.

This lets the stack below be torn down in any order: the stripe never holds on to a member that is
going, as no gate holds on to its base (gate DESIGN 5.5). RESIZE
(`spdk-26.09/include/spdk/bdev.h:43`) is logged and ignored: the map is fixed at create. A
member's bdev cannot shrink while the stripe holds it open (`spdk-26.09/lib/bdev/bdev.c:5801-5803`),
but that does not protect its data: `bdev_lvol_resize` shrinks the blob first, freeing the
clusters at its end, and only then asks the layer, whose refusal comes back as the RPC's error
(fork, `lvol.c`, `spdk_lvol_resize()`, and `vbdev_lvol.c`, `_vbdev_lvol_resize_cb()`). The
stripe keeps its size, and IO to the lost tail fails, since the blobstore refuses a range past the
blob's end (`spdk-26.09/lib/blob/blobstore.c:3378-3380`; the fork keeps it). Volume resize is out
of scope (row 12) and the lab never shrinks an lvol: as for `bdev_lvol_delete`, its discipline is
the protection (15, point 12).

## 8. Create, delete, destruct, module

- **Create** (`dnv_stripe_create`, synchronous). Check the parameters (2.1). Resolve every member
  name to its bdev (the name tree holds aliases, `spdk-26.09/lib/bdev/bdev.c:553-565`) and refuse a
  duplicate before any open. Open each for writing (`spdk-26.09/include/spdk/bdev.h:502`) with
  (stripe, slot) as event context, and claim it READ_MANY_WRITE_ONE
  (`spdk-26.09/include/spdk/bdev_module.h:189`, `spdk-26.09/include/spdk/bdev_module.h:254`), claim
  name `dnv_stripe`; SPDK refuses the claim while another descriptor is open for writing
  (`spdk-26.09/lib/bdev/bdev.c:9672-9678`), such as a test's cached write handle; a member that is
  already claimed (a gate on the lvol) fails earlier, at the write open
  (`spdk-26.09/lib/bdev/bdev.c:8949-8952`). Both are -EPERM. Check block sizes, no metadata or DIF,
  equal sizes that are a whole number of units, no volatile write cache
  (`spdk_bdev_has_write_cache`, `spdk-26.09/include/spdk/bdev.h:928`), and the native types of 5.3.
  Fill the bdev: block size; block count N x M; `write_cache` 0; boundary and split flag (5.2);
  `max_unmap` and `max_write_zeroes` 0; the reset drain time (5.5); `required_alignment` = the
  members' largest (members never change, so the concat's appended-member problem does not arise,
  concat DESIGN 7); `phys_blocklen` left 0, which the layer makes the block size
  (`spdk-26.09/lib/bdev/bdev.c:8574-8575`); the UUID given, or one generated at registration
  (`spdk-26.09/lib/bdev/bdev.c:8523-8524`). Register the io_device, with the channel context sized
  for N, then the bdev. On any failure close everything opened, which drops the claims
  (`spdk-26.09/include/spdk/bdev_module.h:240-241`).
- **Delete** (`dnv_stripe_delete`, `dnv_stripe_view_delete`), on the app thread after the running
  control operation, as the concat's (concat DESIGN 7):
  1. Refused with -EBUSY while the object is claimed in any way: a gate claims the stripe
     READ_MANY_WRITE_SHARED, a clone claims a view READ_MANY_WRITE_NONE. No public call reads a claim
     (`spdk-26.09/include/spdk/bdev_module.h:704-705`, `spdk-26.09/include/spdk/bdev_module.h:741`),
     so the check is a write open of the object itself, closed at once: a claimed bdev refuses a
     writer (`spdk-26.09/lib/bdev/bdev.c:8949-8952`). Check and unregister run in one step.
  2. Else `deleting` and `spdk_bdev_unregister` (app thread only,
     `spdk-26.09/lib/bdev/bdev.c:8799`). Openers without a claim (a transfer gate's read-only
     attach, gate DESIGN 6; a test handle) get REMOVE (`spdk-26.09/lib/bdev/bdev.c:8700-8706`); new
     opens fail (`spdk-26.09/lib/bdev/bdev.c:8943-8946`).
  3. Destruct returns 1 (`spdk-26.09/include/spdk/bdev_module.h:300-304`) and unregisters the
     io_device, which waits for every channel (`spdk-26.09/include/spdk/thread.h:695-702`). Its
     callback closes the member descriptors still open, frees, and calls `spdk_bdev_destruct_done`;
     the RPC answers then.
- **Destruct not asked for by a delete.** At shutdown the layer unregisters every bdev nothing
  claims (`spdk-26.09/lib/bdev/bdev.c:2590-2598`): the stripe once its gate has let go. As in the
  concat (concat DESIGN 7), destruct sets `deleting` itself and calls `spdk_io_device_unregister`
  only once a running detach has ended, since no visit can start once an unregister is pending
  (`spdk-26.09/lib/thread/thread.c:2709-2712`).
- **Module** `dnv_stripe`: one bdev module for both kinds (15, point 7); product names
  `dnv_stripe` and `dnv_stripe_view`; no `examine_config` or `examine_disk`
  (`spdk-26.09/include/spdk/bdev_module.h:114`, `spdk-26.09/include/spdk/bdev_module.h:122`);
  `write_config_json` writes nothing, as the concat's and the mirror's.

## 9. Failure cases

| Case | Result |
|---|---|
| Member IO fails, any status | The IO gets that status unchanged; the member stays `present`; `errors` and `last_error` (10) |
| One full slice | Writes and Write Zeroes that need a new cluster on that member get 0/0x81 at once; the other members' IO succeeds; the gate holds nothing, unless its hold on no-space is on |
| Two members fail one IO | Read, write: the last failure (layer); Unmap, Write Zeroes: the first (5.4) |
| Member REMOVE | Section 7: its units fail with FAILED, the others work, the stripe stays |
| Every member removed | The stripe stays and fails every IO until deleted |
| View's source REMOVE | The view fails every read and stays; the clone's reads of clusters it has not copied fail |
| Member REMOVE during a delete | Detached and closed at once while destruct has not started, else closed by destruct |
| No member channel at channel create | The create fails (-ENOMEM), and with it the layer's channel for that thread |
| Bad geometry | -EINVAL or -E2BIG (2.1); nothing opened stays open |
| Bad member | -ENODEV missing; -EPERM claimed or open for writing elsewhere (SPDK's own code, `spdk-26.09/lib/bdev/bdev.c:9672-9678`, or `spdk-26.09/lib/bdev/bdev.c:8949-8952`); -EINVAL block size, size, metadata or DIF, a volatile write cache, a duplicate (aliases included); -ENOTSUP a missing native type (5.3); -EEXIST the stripe's name or given UUID in use (`spdk-26.09/lib/bdev/bdev.c:5119-5122`) |
| Bad view | -EINVAL no UUID, index, size (2.1); -ENODEV no source; -EPERM the source open for writing (`spdk-26.09/lib/bdev/bdev.c:9704-9712`); -EEXIST a name or a UUID in use (`spdk-26.09/lib/bdev/bdev.c:5119-5122`); -ENOTSUP no native READ |
| Delete while claimed (a gate; a clone) | -EBUSY; nothing changes |
| Delete with unclaimed openers or IO | They get REMOVE; IO goes on until they close, then destruct |
| Reset | Skipped by the layer if the IO drains in 5 s, else FAILED; no member sees it |
| A member IO that never ends | No deadline of its own: the mirror's leg deadline bounds it (concat DESIGN 8). A detach of that member, and control operations behind it, wait |
| Shutdown during a detach | Destruct waits for it (8) |

## 10. RPC interface

Runtime calls (`spdk-26.09/include/spdk/rpc.h:118-121`) named `rpc_dnv_stripe_*`, on the app
thread; sizes in bytes. Errors are JSON-RPC errors with the codes of 9.

```
dnv_stripe_create       {"name": "dnv-...-c4-...", "members": ["<lvs0>/c3-<td>", ...],
                         "unit": 1048576 (optional), "uuid": "..." (optional)}  -> status object
dnv_stripe_delete       {"name"}                                    -> true, after destruct
dnv_stripe_get          {"name"} (name optional)                    -> [status object, ...]
dnv_stripe_view_create  {"name": "dnv-...-cd-...", "source": "<bdev>", "count": 4, "index": 2,
                         "unit": 1048576 (optional), "uuid": "..." (required)}
                                                                    -> view status object
dnv_stripe_view_delete  {"name"}                                    -> true, after destruct
dnv_stripe_view_get     {"name"} (name optional)                    -> [view status object, ...]

{"name": "dnv-...-c4-...", "uuid": "...", "state": "online", "block_size": 4096,
 "size": 536870912, "unit": 1048576, "operation": null,            (or "detach 2", "delete")
 "members": [{"index": 0, "bdev": "<lvs0>/c3-<td>", "state": "present", "size": 134217728,
              "errors": 0, "refused": 0, "unmaps": 3, "write_zeroes": 1, "last_error": null},
             {"index": 1, "bdev": "<lvs1>/c3-<td>", "state": "present", "size": 134217728,
              "errors": 2, "refused": 0, "unmaps": 3, "write_zeroes": 1,
              "last_error": {"status": "nvme_error", "nvme_sct": 0, "nvme_sc": 129}}, ...]}

{"name": "dnv-...-cd-...", "uuid": "...", "state": "online", "block_size": 4096,
 "size": 134217728, "count": 4, "index": 2, "unit": 1048576, "operation": null,
 "source": {"bdev": "<bdev_nvme bdev>", "state": "present", "size": 536870912,
            "errors": 0, "refused": 0, "last_error": null}}
```

A member's `bdev` (and a view's source `bdev`) is the name as given at create, as the concat
keeps it: for an lvol, the alias the lab passed, not the lvol bdev's UUID name. A view's source is
its slot 0, so its detach shows as `"operation": "detach 0"`.
`errors`: member IO that ended in error. `refused`: pieces the module failed itself (5.4).
`unmaps`, `write_zeroes`: pieces sent. `last_error` is one packed 64-bit atomic, as the concat's.
`bdev_get_bdevs` shows the same objects under `driver_specific.dnv_stripe` and
`driver_specific.dnv_stripe_view`. The lab compares `members`, `unit` and `size` with its record
before it attaches a gate (11).

## 11. How the CN agent uses it

- **Record.** A pool keeps its stripe unit: 1 MiB by default, narrowed when the pool's create names
  none (`model.FitStripe`: the largest power of two at most 1 MiB with unit x slices <= 4 MiB; 1 MiB
  at 4 slices). A volume's size is a whole number of N x max(U, C), which the gateway asks of
  every volume (N x 1 MiB with 1 MiB clusters; a 4 MiB cluster needs N x 4 MiB). Members are the
  volume's lvols `dnv-{c}-{sp}-{slice}/c3-{td}` in slice-index order. The stripe is
  `dnv-{c}-{cn}-c4-{sp}-{td}` with UUID `StripeUuid` (`dnv-stripe`, c, sp, td); a view is
  `dnv-{c}-{cn}-cd-{sp}-{clone}-{i}` with UUID `ViewUuid` (`dnv-view`, c, sp, clone, i), so that a
  takeover re-creates the same UUIDs (the repository's `common/name_fmt.go`; the lab's copy
  `lab/dnvlab/names.py`); a view's i is the destination stripe's member index (2.5; 15, point 17).
- **Bring-up** (step 11 of the CN agent's converge, CN15). Once the volume's lvol exists in every
  slice: `dnv_stripe_get`; absent: `dnv_stripe_create`; present with the request's members, unit,
  size and every member `present`: adopt; else an error row naming the difference, nothing
  deleted (15, point 13). Step 12 attaches the gate to the stripe.
- **Teardown** (the `NO_STORE` level, the sweep, a release and the deposed teardown; a re-stack of
  a slice, 15 point 18). Top-down: gates released (`set_mode`, then `suspend` with a fail action,
  which closes the base and drops the claim), or, in a planned handover's hold, suspended with
  their base closed; stripes deleted, then stores unloaded and concats deleted. A stripe whose gate
  still holds it is refused with -EBUSY: the gate lets go first. The sweep deletes stripes and
  views of this CN that no syncup names, after their gate or clone has let go. In the sweep's
  order (`agent/cnagent/sweep.go`) stripes go between gates and lvols; views sit under the
  clones, so they go after the lvols and stores (a clone lets go of its view only when its lvol is
  deleted, detached or unloaded) and before the source's controller.
- **Deposed primary.** The same order. If a store is unloaded with `abandon` while a stripe still
  holds its lvol, the stripe lets the lvol go (7), so the unload still ends; the stripe writes
  nothing at any time, so the deposed primary writes nothing to a leg. Such a stripe (its gate's
  release failed) stays, its members closed, and keeps the pool's stack old: nothing is built
  under a new term until a later pass releases the gate and deletes it (15, point 13).
- **Snapshot** (CN47). Under the suspend of every gate that reads the origin, per slice
  `bdev_lvol_snapshot` (the stripe keeps its claims on the origin lvols meanwhile: the fork's
  snapshot does not check claims, `vbdev_lvol.c`, `vbdev_lvol_create_snapshot()`; the gate's
  suspend has drained every IO); after the resume, per slice `bdev_lvol_clone`; then the snapshot
  volume's stripe over the clones, with the origin's N and U.
- **Transfer** (CN17). A second gate attaches the origin's stripe read-only; the origin's parked
  gate keeps its READ_MANY_WRITE_SHARED claim, which admits claimless readers (gate DESIGN 6). A
  volume with no namespace has no such claim (15, point 16).
- **Clone** (CN18 and CN52; `agent/cnagent/clones.go`). Attach the source with `bdev_nvme`; per
  slice i `dnv_stripe_view_create` and `bdev_lvol_clone_bdev` {esnap_name: view i, the slice's
  store}; then the volume's stripe over the clones. At a takeover: source, views, store loads (6;
  15, point 15). After the detach of every clone: views deleted, then the source.
- **Status.** The CN agent's row of a volume of more than one slice reads its stripe: `online`,
  every member `present`, members, unit and size equal to the request; the lab's "pool sound"
  predicate checks the same.

## 12. Unit tests

Two CUnit programs in `test/unit/` of this module, `stripe_io_ut.c` and `stripe_ctl_ut.c`, built by
`mk/unit.mk` with ASan and UBSan, no hugepages, run by `make unit-run` with a recorded count each.
As the concat's (concat DESIGN 10): SPDK's simulated threads
(`spdk-26.09/test/common/lib/ut_multithread.c:50`; `allocate_threads(4)`: thread 0 is the app
thread, 1 to 3 hold channels); members and sources are fake io_devices whose queued IO the test
completes with a chosen status; mocks record the thread and claim type of each open, claim and
close; the claim mock refuses a READ_MANY_WRITE_NONE claim while a writer is open and a write open
while claimed, as SPDK does; the register mock refuses a UUID in use with -EEXIST; the close mock
checks that no channel of the object still holds the member; the free mock runs the thread's
io_wait entries at once.

| # | Program | Test | Checks |
|---|---|---|---|
| 1 | io | block map | N in {2, 3, 4, 5, 8, 32}, u in {1, 2, 8, 256} blocks: every block of 3 rows maps as a brute-force table does; the inverse returns it; every member block is hit once |
| 2 | io | range map | every range [a, b) inside 3 rows, for small N and u: each member's share is one contiguous range equal to the brute-force set, empty shares give no piece, the shares add up to b - a; the examples of 2.3 |
| 3 | io | rw route and status | right member and offset; success; NVMe 0/0x81 with dword 0, 0/0x06, 2/0x81, 3/0x02; ABORTED; an AIO errno; FAILED; each copied exactly; a read without a buffer |
| 4 | io | rw crossing | a read or write across a unit end, submitted directly, fails and sends nothing |
| 5 | io | pieces | Unmap and Write Zeroes over random ranges, N 3 and 4, u below and equal to a fake cluster: one piece per non-empty share, the same type, member order; the parent ends after the last; the first failure wins with its detail; nothing sent after it, even by a retry that a free runs |
| 6 | io | capacity exceeded | one member answers a write piece, and another IO's Write Zeroes piece, with 0/0x81 while the others succeed: each parent ends 0/0x81 with dword 0 unchanged |
| 7 | io | nomem | -ENOMEM on a read or write, and on the k-th of N pieces: io_wait on that member, then resume; a retry run inside the free of another piece completes once; the member removed while a piece waits: FAILED once |
| 8 | io | reset | a reset submitted to a stripe and to a view completes FAILED; no member or source sees one; the drain time is set |
| 9 | io | types and fields | the types of 5.1 for each kind; `write_cache` 0; boundary and split flag; `max_unmap` and `max_write_zeroes` 0; `required_alignment` the members' largest; block count; context size at most 128 bytes |
| 10 | io | channel create | a member channel refused at channel create fails the create and leaks nothing; a channel created after a REMOVE skips that slot and fails IO to its units, the others work |
| 11 | io | view | view i's block m reads source block 2.5; a view read inside a unit is one source read; the source's status is copied; the stripe map of 2.2 over the N view maps is the identity on every block of 3 rows; a write, Unmap or Write Zeroes submitted to a view fails and reaches nothing |
| 12 | ctl | create refusals | each refusal of 9 for stripes; nothing left open or claimed; members claimed READ_MANY_WRITE_ONE on thread 0 |
| 13 | ctl | remove | pieces in flight on threads 1 and 2: new IO to the member fails, the others work, the close on thread 0 after the last piece; never unregistered; the status shows `removed` then `closed` |
| 14 | ctl | remove races | a piece waiting for memory; two members removed at once (detaches in arrival order); a REMOVE while a delete waits for openers: detached and closed before destruct; a REMOVE after destruct started queues nothing |
| 15 | ctl | delete | refused (-EBUSY) while claimed, nothing changed; unclaimed openers get REMOVE; every member channel put before any close; closes on thread 0; answered after destruct; a delete queued behind a detach; destruct called directly (shutdown) during a detach: the io_device unregister only after the detach ended |
| 16 | ctl | status and RPCs | the JSON of 10 for a stripe and a view, after create, member errors and a removal; the six RPCs: runtime registration, parameters that do not decode, the module's errors as negative errno codes, the default unit |
| 17 | ctl | views | each view refusal of 9; four views on one source, each claimed READ_MANY_WRITE_NONE; a write open of the source then fails; a view's delete refused while a fake clone claims it, accepted after; a source REMOVE: reads in flight end, new reads fail, the close on thread 0, the view stays registered |

`UNIT_EXPECT_stripe_io_ut := 11`, `UNIT_EXPECT_stripe_ctl_ut := 6` (tests 12 to 17).

## 13. Lane tests (suite `stripe`) and the lab cases at several slices

### 13.1 Suite `stripe`

`test/lane/test_stripe.py` of this module, run by `scripts/vm-run.sh stripe` through
`python/dnv_lane.py`. One `dnv_tgt` with the CN settings (auto-examine off, zero-on-allocate on).
Members are thin lvols in four stores, each store on its own AIO file (fallocate), cluster 1 MiB,
clear method none, and a metadata region of one cluster (`md_size`, fork change 34), so that a
store holds exactly one data cluster per MiB of its file beyond the first (case 5 fills one); an
lvol reports no write cache whatever its store's device does, so the stripe takes it. Test handles
(`dnvtest_close`) are closed before a claim they would make fail (a view on its source, a gate on
the stripe), since a cached write handle makes the claim fail. Member and view blocks are read raw
and decoded by their stamped LBA against the suite's own copy of the maps of 2.2, 2.3 and 2.5,
which it checks against brute force before the first case. `dnvtest_io` moves at most 1024 blocks
(4 MiB) per call, which bounds every single Unmap and Write Zeroes below. Each case prints
`DNV-RESULT stripe.<case> PASS|FAIL`. The recorded cases, in order:

1. `layout`: a stripe over four lvols, U = 1 MiB: the status lists members in order, the unit and
   the size; no write cache; `driver_specific`; a `dnvtest` pattern written through the stripe over
   three rows and a part of a fourth reads back from each member lvol at the offsets of the
   lab's map, and each member's `bdev_get_iostat` write count rises by the number of pieces the map
   predicts for it. The member reads are `dnvtest_read_raw`, decoded in Python by the block's
   stamped LBA (bytes 8-15 of the pattern): `dnvtest_io`'s `lba_offset` only maps a bdev LBA to a
   lower one, and a member block m holds stripe block x >= m. The prediction cuts at unit ends and
   at every 32 blocks (5.2: the AIO-backed stores give the lvols, and so the stripe, a 4 KiB
   alignment).
2. `refusals`: the refusals of 9 that real bdevs can produce, each with its code and a word of its
   reason (sizes differ; a size not a whole number of units, a 300-block null bdev, since an lvol's
   size is a whole number of MiB; U x N above 4 MiB; units out of range or not a power of two; N of
   0, 1 and 33; a missing member; a duplicate, also an alias and the UUID of one lvol; 512-byte
   blocks; per-block metadata; the name or the UUID of an existing bdev or stripe; a member claimed
   by a gate or by another stripe, -EPERM; a member with a volatile write cache, a spare AIO bdev
   of the members' size, -EINVAL (not a store's own AIO bdev: the store's claim would make it
   -EPERM); a member without native Unmap, a null bdev, -ENOTSUP; a member held by a test's write
   handle, -EPERM; a UUID that does not parse, invalid params); nothing registered or claimed
   afterwards; then two good stripes (a given UUID; U = 4 KiB) and their deletes.
3. `unmap_whole_ranges`: N = 4, U = 512 KiB, cluster 1 MiB: one block written into each member's
   cluster 0 and 1; a discard of [0, 4 MiB) frees exactly cluster 0 of every member (the fork's
   `bdev_lvol_get_allocated_clusters`, fork change 39, and each store's free clusters), each
   member's `num_unmap_ops` rises by exactly 1 and the stripe's `unmaps` by 1 per member. Then
   stripes with U = 1 MiB at N = 2 and N = 4 and the checks of 13.4 (the lab's 4-slice pass
   covers only 4).
4. `write_zeroes`: N = 4, U = 1 MiB. First a pattern written into units 0, 2 and 4 (both partial
   ends of the range and a unit inside it), which includes the last block before 0.5 MiB and the
   first block from 4.5 MiB; units 1 and 3 left unallocated. Then Write Zeroes over
   [0.5 MiB, 4.5 MiB), the most one `dnvtest_io` sends: member 0's share is one piece across two
   of its clusters, each other member's a whole unit; each member's `write_zeroes` counter rises
   by 1, and neither the members' nor the stripe's `bytes_written` or write count rises (the
   iostat counts no native Write Zeroes, `spdk-26.09/lib/bdev/bdev.c:7885-7965`; an emulated one is
   a counted child WRITE, `spdk-26.09/lib/bdev/bdev.c:10140-10143`); the range reads zeros, the
   two blocks outside it keep their pattern; the unallocated clusters stay unallocated. Without
   the pattern a wrong share would still read zeros. `bdev_get_iostat` has no Write Zeroes field,
   so "one piece per member" rests on the module's own counter here; unit test 5 is the check of
   the cut.
5. `nvme_status`: member 2 is an error bdev over an lvol (it copies the lvol's write cache flag, 0,
   and forwards the lvol's types); `bdev_error_inject_error` with NVMe 0/0x81, 2/0x81 and 0/0x06,
   and a plain failure (0/0x06 at the consumer, `failed` in `last_error`), on writes: `dnvtest_io`
   on the stripe returns the same type and code, member 2 counts the error with its `last_error`,
   and IO to the other members succeeds. (The error bdev injects on read, write, unmap and flush
   only, so Write Zeroes statuses are unit test 6's.) The injection is then cleared
   (`bdev_error_inject_error` with `io_type` `clear`), so that member 2 answers normally below.
   Then a real full store: member 1's store holds 8 clusters and is filled through the stripe; a
   write into a new cluster of member 1 returns 0/0x81; writes into new clusters of the other
   members, and an overwrite on member 1, succeed; a 128 KiB write across the unit end from member
   1 into member 2 returns 0/0x81.
6. `member_removed`: under a `dnvtest` load, `bdev_lvol_delete` of member 2 finishes (the stripe
   closed it); the stripe stays in `bdev_get_bdevs` with its size; member 2 is `closed` once the
   delete has answered (its status passes only `removed` on the way); the load sees failures and
   no violation; IO to member 2's units fails with FAILED and IO to the others succeeds;
   `dnv_stripe_delete` then succeeds and leaves the other lvols unclaimed.
7. `delete_claimed`: a gate attached on the stripe: `dnv_stripe_delete` gets -EBUSY and nothing
   changes; the gate's release as the lab's teardown does it (`set_mode` `fail_all`, then a
   suspend with a fail action); the delete then succeeds.
8. `reset`: `dnvtest_io` reset on an idle stripe succeeds (the layer skips it); no member's iostat
   moves. An idle stripe never sees the reset, so the module's own reset path needs IO that does
   not drain: with member 2 the error bdev of case 5, `bdev_error_inject_error` `pending` on one
   write, an async write to a unit of member 2 stays pending; a reset of the stripe then ends
   FAILED after the 5 s drain time, and the pending write is still pending (a reset passed to the
   error bdev would have aborted it, `vbdev_error_reset()` of SPDK's error module); then
   `bdev_error_resume_pending` lets the write end with success.
9. `view_read_only`: a 16 MiB malloc source filled with a pattern; while the test's write handle
   on it is still open, a view create fails (-EPERM, 6), and the handle is closed
   (`dnvtest_close`); the other view refusals of 9 then leave no view and the source unclaimed
   (N of 1 and 33, U x N above 4 MiB, a unit not a power of two, an index not below N, no UUID or
   the null UUID, a missing source, a source with metadata or not a whole number of rows, a name
   in use); then four views (N = 4, U = 1 MiB) with given UUIDs: `bdev_get_bdevs` shows
   those UUIDs, 4 MiB each and only READ supported; each view's blocks equal the source's blocks of
   2.5; a write open of the source and a write to a view fail; a view with a UUID in use fails
   (-EEXIST). (The order matters: once one view holds its claim, no write handle on the source
   can be opened, so the -EPERM check must come first.)
10. `view_clone`: per store i an esnap clone of view i (`bdev_lvol_clone_bdev`); a stripe (4,
    1 MiB) over the four clones reads the source's pattern exactly; writes to that stripe do not
    change the source; `dnv_stripe_view_delete` gets -EBUSY while a clone holds its view. Then, as
    a takeover would: the stripe deleted, the four stores unloaded, the four views deleted (now
    accepted); views 0 to 2 created again with the same UUIDs and stores 0 to 2 loaded: their
    clones open normally. Store 3 is loaded before view 3 exists: its clone is degraded and has no
    bdev, and creating view 3 afterwards does not change that (auto-examine off, 6); after an
    unload and a load of store 3 it opens. The stripe over the four clones, created again, reads
    what it read before.
11. `view_source_removed`: views with no clone; the malloc source deleted: each view closes the
    source (the delete finishes), whose slot is `closed` once the delete has answered, fails
    reads, stays registered; the views are then deleted.

### 13.2 What the tests show

The lab's cases of 13.4 pass at one slice and at four. Capacity Exceeded from one full slice reaches
the host: the lab case `stripe_no_space` (13.4) shows it through the kernel host and the SPDK host,
with `nvme_status` (13.1, case 5) as its in-process check.

### 13.3 The lab's own unit tests

`lab/tests/unit/` gets the Python copy of 2.2, 2.3 and 2.5 with the properties of unit tests 1, 2
and 11 (brute force over small geometries), and the record's unit and size rules of 11. The flows
use only that copy to predict which member and which cluster a volume block lands on.

### 13.4 Lab cases (suite `lab`)

- **`stripe_no_space`** (always 4 slices, whatever `--slices` says): fill slice 2 only, by
  writing one block into each volume cluster whose map lands on member 2 until slice 2's store has
  no free cluster. Then a write into a new cluster of member 2 gets 0/0x81 at once through the SPDK
  host and ENOSPC at the kernel host; writes into new clusters of the other members and an
  overwrite on member 2 succeed; a 128 KiB write across the unit end from member 2 into member 3
  gets 0/0x81; the gate's state stays `active` with no new hold; after a growth of slice 2 the same
  writes succeed: the check of one full slice.
- **The cases of `flows.py`, `flows_m5.py` and `flows_m7.py` at 4 slices**: `scripts/vm-run.sh lab
  --slices=4`, the same case names as at one slice. What changes in their checks:
  - every flow: one stripe per volume; the gate's base is the stripe; teardown deletes the stripe
    after the gate's release and before the store unloads; nothing is left on any node;
  - `volume_create_delete`: a new volume reads zeros through the stripe;
  - `host_io`: the raw leg reads find each written block on the slice that 2.2 gives, at the leg
    LBA that its store cluster (the store's used-cluster set before and after,
    `bdev_lvol_get_lvstore_used_clusters`, fork change 36, as at one slice) and the concat's
    layout give; the host's `queue/optimal_io_size` and `queue/max_sectors_kb` stay within 4 MiB:
    the stripe's unit does not reach the host, since the target takes the namespace's
    boundary from its bdev, the gate (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:212-215`), which declares
    none;
  - `growth`: slice 0 grows under a journaled load over all four slices; new clusters of slice 0
    land on its new mirror; the other slices do not change;
  - `data_bitmap`: the used-cluster and allocated-cluster sets per slice, predicted by 2.2;
  - `discard` (U = 1 MiB): an aligned discard of 4 x 1 MiB frees one cluster per slice; one
    unit short frees on slices 0 to 2 only; an aligned 1 MiB frees one cluster on one slice; a
    512 KiB discard frees nothing; `fstrim` frees at least the removed files' whole clusters;
  - `no_space`: every slice filled; 0/0x81 for a new cluster on any slice; after growing all four,
    writes succeed;
  - `status`: the "pool sound" predicate (11) names a volume's stripe deleted under its suspended
    gate, as missing and as the gate's base not the stripe, and the converge makes it again;
  - the failover cases (`standby planned_handover takeover deposed_primary host_acl host_cut park
    read_only teardown_ladder`): the takeover builds four stores, then the stripes, then attaches
    the gates; the deposed primary deletes its stripes after the gate release and writes nothing
    to a leg; the ladder's `no_thinpool` rung includes the stripes;
  - the snapshot cases (`snapshot snapshot_diverge snapshot_torn snapshot_delete_order`): one gate
    suspend across four slices; the snapshot volume is a stripe over the four clones;
    `snapshot_torn` kills the primary between slice 1 and slice 2.

At one slice the same flows run without a stripe.

`lab/dnvlab/flows.py`, `flows_m5.py` and `flows_m7.py` run at 1, 2 or 4 slices and check each
slice as above, predicting every member and member cluster only by the lab's copy of 2.2 and 2.3;
`lab/dnvlab/flows_m8.py` holds `stripe_no_space`, whose pool has four slices whatever `--slices`
says. `scripts/vm-run.sh lab --slices=4` also runs `clone`, `clone_takeover` and
`clone_force_delete` (through the member views, 6) and `shared_volume` (two gates on one stripe,
each with the gates' shared claim), 30 cases in all, and leaves out the cases that run at one slice
only (the leg-operation cases, `transfer`, `clone_source`, `clone_snapshot`, `live_migration` and
`single_path`: `LAB_ONE_SLICE` of `scripts/vm-run.sh`; the runner fails them at several slices,
and vm-run.sh leaves them out of the expected cases and refuses a run that names one), so no
`--only` is needed. The hidden snapshots of a snapshot volume over several slices have no single
bdev: the snapshot cases read them raw and decode each block by the volume LBA of 2.2, and hold
that image to what the snapshot volume's stripe reads. The lab's choices for these flows are its
working choices for several slices ([lab/README.md](../../lab/README.md)). The expected result of
the 4-slice run: 30 of 30 `DNV-RESULT lab.*` lines PASS, no sanitizer report and no assertion line
([lab/README.md](../../lab/README.md) says what each case checks).

The 4-slice pass has four times the mirrors, the legs (24 `bdev_nvme` controllers per CN at 3
legs) and the stores of a one-slice pass, against the lab's defaults of 1024 MB of hugepage memory
per CN (`--cn-mem-mb`) and a 4 GiB disk per DN (`--dn-disk-gib`). Checked by estimate, it keeps
the defaults (a working choice of the lab's for several slices): a controller's
queue pairs take about half a MiB of DMA memory on the CN, against fixed pools that do not grow
with the slices, and the largest case, `lab.takeover` (d)'s three pools, takes 3192 MiB of each
DN's 4 GiB image. Should a process run out on the lane, the World's needs give the 4-slice world
its own `--cn-mem-mb` or `--dn-disk-gib`.

## 14. Build and files

As the concat (concat DESIGN 12): the module's sources build into `build/lib/libdnv_stripe.a`
against `$(SPDK_DIR)/build/include` and are linked into `dnv_tgt` with `--whole-archive`.

- `module/dnv_stripe.c`: the bdev module, the registry, create (stripe and view), the control
  queue (detach after a REMOVE, delete), open, claim and close, destruct.
- `module/dnv_stripe_io.c`: channels, the IO path of both kinds, the channel visits of the detach.
- `module/dnv_stripe_map.h`: the functions of 2.2, 2.3 and 2.5, static inline, with no SPDK
  dependency, so that unit tests 1, 2 and 11 test them alone.
- `module/dnv_stripe_rpc.c`: the six RPCs and the status JSON.
- `module/dnv_stripe_internal.h`; no public header, since no other C code calls the module.
- `test/unit/Makefile` (sets the module's name and includes `mk/unit.mk`), `stripe_io_ut.c`,
  `stripe_ctl_ut.c` and their `.mk` fragments; `test/lane/test_stripe.py`; `README.md`;
  `design/DESIGN.md` and `design/CITATIONS.md`.

The top `Makefile` lists the module in `DNV_NEW_MODULES` and sets `CHECK_APP_RPCS_stripe := 6`,
`CHECK_APP_BDEV_MODULES_stripe := dnv_stripe` and the two `UNIT_EXPECT_stripe_*` of 12;
`python/dnv_rpc.py` has the six calls. The cases of 13.1 are `LANE_CASES[stripe]` of
`scripts/vm-run.sh` (suite `stripe`, set up as the concat's), and a line of
`scripts/stage-files.txt` puts `test/lane/` into the dnv stage; `stripe_no_space` is in
`LANE_CASES[lab]`. The regression (`scripts/regression.sh`) runs `scripts/vm-run.sh stripe
--repeat 1`, and the 4-slice pass of 13.4 beside the one-slice `lab` run. The module has one
mutant, `stripe_view_member` (view i maps member i + 1 of its source: `DNV_MUTANTS_stripe` of the
top `Makefile`), which the lane case `view_clone` catches. No model checker: the module has no
state on disk.

## 15. Working choices

Where the requirements leave a point open, the module takes the conservative option. Points 1 to
13 are the module's working choices, kept as built (decision row 108). Points 14 to 17 are the
view's questions that only a clone needs answered, each with the answer of the clone and transfer
code; the view itself is as sections 6 and 7 describe it. Points 18 and 19 are the CN agent's use.

1. **Geometry bounds are a pool's and refusals, never adjustments**: N from 2 to 32, U a power of
   two from 4 KiB to 1 MiB, U x N <= 4 MiB (2.1). The default unit is refused above 4 members
   rather than narrowed in the module, since a silent change of U would change where every block
   lives; the control plane narrows it when it makes the pool (`model.FitStripe`), and the lab
   does the same.
2. **N = 1 is refused.** A volume of one slice has no stripe: the gate's base is the lvol;
   accepting N = 1 would allow two stacks for the same volume.
3. **One status when several members fail one IO**: the last failure for a read or write (the
   layer's split, which the module does not control) and the first for Unmap and Write Zeroes (the
   concat's rule). The case that matters, one full slice and the others healthy, gives Capacity
   Exceeded either way. Giving no-space precedence over other failures would need the module to
   cut reads and writes itself instead of using the layer's split.
4. **A removed member is a hole until the stripe is deleted**: its pieces fail with FAILED, a
   status the gate holds on, while the other members keep serving; there is no re-attach, and the
   stripe stays registered (7), as the concat does (concat DESIGN 13, point 4). Failing the whole
   stripe at once is the alternative; the gate holds after the first failure either way.
5. **Delete is refused with -EBUSY while claimed** (the gate on a stripe, a clone on a view), as the
   concat's and the gate's deletes are (concat DESIGN 13 point 1, gate DESIGN 15 point 12).
6. **A reset is never passed down**; one the layer does not skip ends with FAILED (5.5), as the
   lvol's.
7. **One bdev module, `dnv_stripe`, for stripes and views**, rather than a second module for the
   views: the claims, the channels, the removal and the delete are the same code; the claim names
   and product names still tell the two kinds apart. Six RPCs: views get their own create, delete
   and status calls.
8. **A view requires a UUID and has no re-attach.** The UUID is the clone's link (6), so the
   CN agent derives it from the pool, the clone and the index (`ViewUuid`), and a takeover re-creates the same one.
   A null UUID counts as none (the layer would replace it with a random one).
   A source that `bdev_nvme` gave up leaves a view that fails reads until it is deleted (7); point
   14 says why that is enough.
9. **The stripe has no record of its geometry.** N, U and the member order live only in the pool's
   record in etcd, which the CN agent's request carries. A stripe created with another order or
   unit would show scrambled data with no error, so the agent compares `dnv_stripe_get` with its
   request before it attaches a gate (11).
10. **Members must be exactly equal and a whole number of units**: refused otherwise, never cut to
    the smallest as raid0 does (`spdk-26.09/module/bdev/raid/raid0.c:374`).
11. **A member with a volatile write cache, or without the four native types, is refused**, as the
    concat's members (concat DESIGN 13 point 6). Lvols pass both checks.
12. **Nothing protects a member from `bdev_lvol_delete` or from a shrinking `bdev_lvol_resize`**
    while the stripe holds it: the fork deletes a claimed lvol, and the stripe lets it go; a shrink
    frees the blob's tail before the layer refuses it (7). The CN agent's top-down order, and its
    never shrinking an lvol, are the protection.
13. **A stripe that differs from the request is never adopted, and the bring-up deletes
    nothing** (11): an error row names the difference. This includes a stripe of the agent's own name
    with a `removed` or `closed` member, which the converge therefore does not heal. It arises only
    after a hand-made `bdev_lvol_delete` or an abandon unload under a live stripe: the deposed
    primary's teardown deletes its stripes after its gates' release, and the CN agent's re-stack of a
    slice deletes the stripes over it before the store's clean unload (point 18). A stripe whose
    gate could not be released stays through the deposed teardown's abandoned unloads, its members
    closed; that teardown then counts as not done, and the stripe as part of the pool's old stack,
    so the agent's next converge under a new term, or as a standby, runs the deposed teardown again
    (the gate's release, the stripe's delete) before it builds anything; once the pool is gone,
    the sweep deletes it. The alternative: since the stripe holds no state, the converge could
    delete it once nothing claims it and create it again.

The view's questions, answered by the clone and transfer code:

14. **No re-attach of a view's source.** A source that `bdev_nvme` gave up would stay a failing
    view until it is deleted, which a clone's claim prevents until its store unloads or the clone
    detaches (6). There is no re-attach verb: the destination's `bdev_nvme` controller of the
    source keeps it registered through an outage (`ctrlr_loss_timeout_sec` -1, reconnect every
    1 s, `fast_io_fail_timeout_sec` 1: the `cloneSrc*` constants of `agent/cnagent/clones.go`), so
    the views' source never goes; while it has no path, reads fail and the gate above holds them for
    its hold deadline (10 s), and a silent path is reset by the agent at the keep-alive timeout
    (`agent/cnagent/clones.go`, `resetSourceConns`).
15. **The order at a takeover in mid-clone: views before the stores load** (6), since after the
    load the lvol module finds a late device only through `examine_config`, and allow-listing a
    view would let every examine module read the source. Lane case `view_clone` shows both orders.
    The CN agent's step 6b, before any slice's mirrors start and its store loads, attaches the
    source and makes every view with the UUID it had (`ViewUuid`), so at a takeover in
    mid-clone the esnap clones open, not degraded (lab case `clone_takeover` at four slices).
16. **A transfer of a volume with no namespace.** The delete refusal relies on a claim. A snapshot
    volume with no namespace has no gate, so a transfer gate's read-only attach (no claim) is the
    stripe's only opener, and a sweep's `dnv_stripe_delete` would succeed under the transfer (the
    transfer gate gets REMOVE). The record covers it, with no claim: a volume under a
    transfer is a namespace of the transfer's subsystem, so the record's `remove_volume` refuses
    it ("is a namespace") until the transfer is removed, and the CN's sweep keeps its stripe while
    the syncup names the volume. Lab case `transfer` transfers, at one slice (the gate on the
    lvol), a volume with no namespace and a served one whose namespace is parked; no case
    transfers a volume over several slices.
17. **The view's name.** A view's third id is the destination stripe's member index (2.5):
    `KIND_VIEW`'s comment and `names.clone_view` in `lab/dnvlab/names.py` say "destination member
    index".

The CN agent's use (`agent/cnagent`; the lab's copy, `lab/dnvlab/stripes.py`; the lab's own
choices for several slices are in [lab/README.md](../../lab/README.md)):

18. **A re-stack deletes the stripes over the slice and makes them again.** The CN agent's in-place
    re-stack of a slice whose concat lost a member suspends the gates, unloads the slice's store
    (clean) and loads it again. Over several slices the agent deletes the pool's stripes over
    that slice after the suspend and before the unload, and makes them again over the reloaded
    lvols in the same pass, with the same name and UUID, which the gates' resume reopens (the
    gate checks the UUID). A stripe kept across the unload would keep a closed member, which point
    13 never heals. A stripe that will not go keeps the store loaded, and the re-stack is called
    off as when the store will not unload.
19. **Adoption compares the list of 11, not the UUID.** Members in order, unit, size, every
    member `present`, and the state `online`; a stripe of the agent's name with the request's
    geometry shows the same blocks whatever its UUID. A stripe whose state is not `online` (a
    delete running) is a pending row rather than an error.
