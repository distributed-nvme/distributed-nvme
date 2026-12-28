<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_concat: design

`dnv_concat` joins a slice's mirrors end to end under the slice's lvol store (row 13 of
[docs/DECISIONS.md](../../docs/DECISIONS.md)); its contract is section 2 of
[mirror/design/CONTRACTS.md](../../mirror/design/CONTRACTS.md). This file adds the states, the
failure cases and the SPDK facts.

References: `spdk-26.09/<path>:<line>` is SPDK v26.09 (`0bbb7fe4`); [CITATIONS.md](CITATIONS.md)
quotes each one and `make check-citations` checks them. The fork (`blobstore/spdk/`), `mirror/`,
the gate and `app/dnv_tgt/` are named by file and function. Section 13 lists the design's working
choices, kept as built (decision row 108).

## 0. In short

A pass-through with an address map: nothing on disk, no examine. Members are appended while open and
never removed on request. A member that goes away leaves a hole that fails IO, and the concat stays.
Member statuses pass up unchanged. The member table is append-only, so IO reads it without locks.
The size grows only after every channel holds the new member's channel. Delete is refused while a
store is on the concat.

## 1. Contract

1. **Order.** Members keep the order of `dnv_concat_create`, then of each `dnv_concat_append`.
   Member i starts at the sum of the sizes of members 0..i-1. Nothing reorders, shrinks or removes
   members.
2. **Nothing of its own on disk.** No examine callbacks, nothing in `save_config` (7).
3. **Append while open** grows the size and announces it with `spdk_bdev_notify_blockcnt_change`
   (`spdk-26.09/include/spdk/bdev_module.h:1505-1515`). The lvol module ignores the RESIZE event
   (fork, `vbdev_lvol.c`, `vbdev_lvs_base_bdev_event_cb()`). The agent then calls
   `bdev_lvol_grow_lvstore`, which reads the new size (`vbdev_lvol_rpc.c`,
   `rpc_bdev_lvol_grow_lvstore()`, through `spdk_bdev_update_bs_blockcnt`).
4. **Alignment A** (bytes, a create parameter). A is a multiple of the block size, and A / block
   size is at most `UINT32_MAX`. Every member's size must be a multiple of A. Other sizes are
   refused, never cut down (raid's concat cuts members to whole strips,
   `spdk-26.09/module/bdev/raid/concat.c:286-289`). The CN agent passes lcm(cluster, mirror region), 8 MiB at the pool
   defaults of a 1 MiB cluster and an 8 MiB region (`agent/cnagent/store.go`; the lab's copy
   `lab/dnvlab/sizes.py`, `alignment()`).
5. **One block size** for all members (4096 in this stack); no metadata per block, no DIF.
6. **A member's status passes up unchanged** (`spdk_bdev_io_complete_base_io_status`,
   `spdk-26.09/include/spdk/bdev_module.h:1468`). A failed or removed member never takes the concat
   offline and never makes it unregister itself. What the lvol sees is in 13, point 3.
7. **Read, write, Unmap and Write Zeroes** are cut at member ends and passed down as the same
   commands. Unmap and Write Zeroes are never turned into writes.
8. **No write cache, no flush.** A member that reports a volatile write cache is refused (4.1; 13,
   point 6).
9. **It does not know which member holds metadata.** The CN agent creates `[md mirror, data mirror
   0]` and gives the store `md_size` = the size of member 0 (fork changes 32 to 34).
10. **A status RPC** lists members, sizes, offsets and states (9).
11. **Delete is refused while the concat is claimed** (7; 13, point 1).

What raid's concat does and this one avoids: members fixed at create
(`spdk-26.09/module/bdev/raid/bdev_raid.h:179`, `spdk-26.09/module/bdev/raid/bdev_raid.c:3656`); no
resize (`spdk-26.09/module/bdev/raid/concat.c:319-326`); offline and unregistered when one member is
lost (`spdk-26.09/module/bdev/raid/bdev_raid.c:2334-2337`,
`spdk-26.09/module/bdev/raid/bdev_raid.c:2028-2031`); plain failures
(`spdk-26.09/module/bdev/raid/concat.c:39-43`); no Write Zeroes
(`spdk-26.09/module/bdev/raid/bdev_raid.c:1054-1068`); assembly at examine
(`spdk-26.09/module/bdev/raid/bdev_raid.c:1497`). The template is passthru
(`spdk-26.09/module/bdev/passthru/vbdev_passthru.c`), except where 6 and 7 below differ.

## 2. Objects and states

- **Concat:** `online` from registration. `deleting` once a delete called `spdk_bdev_unregister`,
  or the bdev layer called destruct (7). Freed at the end of destruct.
- **Member slot:** `attaching` (published by an append, but the size does not cover it yet), then
  `present`, then `removed` (REMOVE seen: new IO to it fails at once, new channels skip it), then
  `closed` (no channel holds it, descriptor closed). There is no way back: a removed slot stays a
  hole until the concat is deleted (13, point 4). A failed append clears its `attaching` slot (5.6).
- **Channel** (one per thread, `spdk-26.09/include/spdk/thread.h:688`). Per slot it holds the
  member's channel, a count of pieces in flight to it (a piece waiting for memory counts), and a
  `detaching` flag. Only the channel's own thread changes them. At most 256 members (13, point 2):
  the per-channel table is a fixed array, and lookup is a binary search over member offsets.

## 3. Concurrency rules

1. **Append-only table.** An append writes slot n completely, then stores the member count n+1 with
   release. IO and channel creation load the count with acquire and read only slots below it. A
   published slot's offset and size never change; slots are freed only in destruct, after every
   channel is gone. So no RCU or epoch is needed. The one exception, a failed append's slot, was
   never inside the size, and is cleared only after it is unpublished and every channel visited.
2. **Size last.** The bdev layer admits an IO by the current block count
   (`spdk-26.09/lib/bdev/bdev.c:5854`). The count grows only after a visit of every channel
   (`spdk-26.09/include/spdk/thread.h:798`) gave it the new member's channel. A channel created
   later reads the published table in its create callback. So a thread that sees the new size
   already holds the member and sees its slot.
3. **Removal changes one word.** `present` to `removed` is a one-way atomic store (release). IO
   loads it (acquire) before it sends a piece. A piece sent before the change ends normally.
4. **Close last.** A member channel is put only by its own thread, once its in-flight count is 0.
   The descriptor is closed only after every channel has put it, on the app thread. No piece is
   ever sent on a closed descriptor.
5. **Control is serial.** Create, append, the detach after a REMOVE, and delete run on the app
   thread (RPCs run there, and `spdk_bdev_unregister` must, `spdk-26.09/lib/bdev/bdev.c:8799`), one
   at a time in arrival order. Only the store of rule 3 happens at once when REMOVE arrives. A
   destruct that the bdev layer starts on its own (shutdown, 7) does not queue: it sets `deleting`
   at once and holds back the io_device unregister until the running operation has ended.
6. **No shared atomics on the read and write path** beyond the acquire loads of rules 1 and 3.
   In-flight counts are per channel; the status counters (9) are relaxed atomics, off that path.

## 4. The IO path

### 4.1 IO types

| Type | Advertised | How |
|---|---|---|
| READ, WRITE | yes | split by the bdev layer at multiples of A; one member IO each (4.2) |
| UNMAP, WRITE_ZEROES | yes | cut by the concat at member ends, one piece per member (4.3) |
| RESET | yes | passed to every `present` member this channel holds (4.4) |
| FLUSH | no | refused by the bdev layer with -ENOTSUP (`spdk-26.09/lib/bdev/bdev.c:7079-7081`) |
| COPY, COMPARE, ZCOPY, ABORT, SEEK, NVMe passthrough | no | - |

Types are fixed at registration (`spdk-26.09/lib/bdev/bdev.c:8539-8542`). No flush: `write_cache`
is 0 (`spdk-26.09/include/spdk/bdev_module.h:441`), the store's device has no flush operation
(`spdk-26.09/module/blob/bdev/blob_bdev.c:498-515`), mirrors offer none
(`mirror/module/dnv_mirror_io.c`, `dnv_io_type_supported()`), and DN drives have no volatile cache
(row 2). No COPY: it cannot cross members as one command, and without it the store copies
by read and write (`spdk-26.09/module/blob/bdev/blob_bdev.c:509-511`).

Since the concat reports no write cache, a write it acknowledges must be durable at the member. So
create and append refuse a member that reports one (`spdk_bdev_has_write_cache`,
`spdk-26.09/include/spdk/bdev.h:928`; 13, point 6). Mirrors report none
(`mirror/module/dnv_mirror_core.c`, `dnv_bdev_fill()`); malloc and AIO bdevs do
(`spdk-26.09/module/bdev/malloc/bdev_malloc.c:957`, `spdk-26.09/module/bdev/aio/bdev_aio.c:1049`).
Like the check of native types (4.3) this sees one hop: the flag is the member module's own
answer. Forwarding modules copy their base's (passthru,
`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:674`; every part bdev, the error bdev among them,
`spdk-26.09/lib/bdev/part.c:581`), and a mirror reports none whatever its legs report: the legs are
the mirror's concern.

### 4.2 Read and write

- `optimal_io_boundary` = A / block size and `split_on_optimal_io_boundary` = 1
  (`spdk-26.09/include/spdk/bdev_module.h:471-479`, `spdk-26.09/include/spdk/bdev_module.h:531-534`).
  The layer splits a read or write that crosses a multiple of A
  (`spdk-26.09/lib/bdev/bdev.c:3079-3091`, `spdk-26.09/lib/bdev/bdev.c:3108-3125`) and copies a
  failed child's status and NVMe detail to the parent (`spdk-26.09/lib/bdev/bdev.c:3615-3617`).
  Members start at multiples of A (1.4), so what reaches the module lies in one member. With A = 8
  MiB the mirror splits at the same points anyway (`mirror/module/dnv_mirror_core.c`,
  `dnv_bdev_fill()`).
- A read without a buffer gets one first (`spdk-26.09/include/spdk/bdev_module.h:1354`, as
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:286-289` does).
- Look up member i and check its state. Send `spdk_bdev_readv_blocks` or `spdk_bdev_writev_blocks`
  (`spdk-26.09/include/spdk/bdev.h:1375`, `spdk-26.09/include/spdk/bdev.h:1576`) on this channel's
  member channel, at the offset minus the member's offset. On completion call
  `spdk_bdev_io_complete_base_io_status(parent, child)` (as
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:163`), free the child, and lower the in-flight
  count.
- A read or write that still crosses a member end is failed and logged. It cannot happen; the mirror
  checks its regions the same way (`mirror/module/dnv_mirror_io.c`, `dnv_io_submit_request()`). No
  memory domains, accel sequences or metadata buffers: the concat declares none.

### 4.3 Unmap and Write Zeroes

- The boundary flag does not split them (`spdk-26.09/include/spdk/bdev_module.h:476-477`). The layer
  splits them only by `max_unmap` / `max_write_zeroes` (`spdk-26.09/lib/bdev/bdev.c:3152-3178`),
  which stay 0. So the concat cuts the range at member ends: one piece per member touched, the same
  command (`spdk-26.09/include/spdk/bdev.h:1963`, `spdk-26.09/include/spdk/bdev.h:1889`), sent in
  member order, all at once unless one is refused for memory (4.5).
- The parent ends with its last piece. It succeeds if every piece succeeded. Otherwise it gets the
  **first failure in completion order**, copied when it happens with
  `spdk_bdev_io_set_base_io_status` (`spdk-26.09/include/spdk/bdev_module.h:1459-1460`), which fills
  the parent's NVMe, SCSI or AIO detail (`spdk-26.09/lib/bdev/bdev.c:8416-8444`). The child is freed
  and the parent later completed with `spdk_bdev_io_complete`, which stores only the status
  (`spdk-26.09/lib/bdev/bdev.c:8159`). After a failure no further piece is sent, as in the layer's
  own split (`spdk-26.09/lib/bdev/bdev.c:3618-3620`).
- **Native only.** A member without native Write Zeroes would have it emulated by its own layer with
  zero-buffer writes (`spdk-26.09/lib/bdev/bdev.c:6929-6940`), and `spdk_bdev_io_type_supported`
  cannot tell: it says yes for any bdev that writes (`spdk-26.09/lib/bdev/bdev.c:4133-4140`). So
  create and append read the member's registered bitmap
  (`spdk-26.09/include/spdk/bdev_module.h:450`) and refuse a member without native READ, WRITE,
  UNMAP and WRITE_ZEROES. This proves one hop only: the bitmap is the member module's own answer,
  and a forwarding module answers with its base's public check, emulation included
  (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:365-370`). In this stack the members are
  mirrors, whose answer is fixed (`mirror/module/dnv_mirror_io.c`, `dnv_io_type_supported()`); the
  hops below are the mirror's concern (mirror DESIGN 5.4). An Unmap the member lacked would just
  fail: the call does not check (`spdk-26.09/lib/bdev/bdev.c:7006-7049`).

### 4.4 Reset

- Nothing in the stack sends one: the lvol fails resets itself (fork, `vbdev_lvol.c`,
  `lvol_reset()`), and the gate completes them (gate DESIGN 5.6). But `spdk_bdev_reset` does not
  check the type (`spdk-26.09/lib/bdev/bdev.c:7280-7298`), so the concat handles it.
- Drain timeout `SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE`
  (`spdk-26.09/include/spdk/bdev_module.h:37`, `spdk-26.09/include/spdk/bdev_module.h:662-679`), as
  the mirror's (`mirror/module/dnv_mirror_core.c`, `dnv_bdev_fill()`). The layer skips the reset if
  the IO drains (`spdk-26.09/lib/bdev/bdev.c:7132-7137`), else sends it on
  (`spdk-26.09/lib/bdev/bdev.c:7120-7124`).
- It then goes, as in passthru (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:316-318`), to every
  `present` member whose channel this channel holds, in flight together and aggregated as in 4.3.
  Never to an `attaching` member (an append's rollback puts the channel without waiting for IO, 5.6)
  or a `removed` one (its IO fails, 4.5). A member's reset covers its IO from all threads
  (`spdk-26.09/lib/bdev/bdev.c:7246` freezes every channel); a mirror completes it by waiting for
  its IO and never resets a leg (mirror DESIGN 5.5). A reset never completes with NOMEM
  (`spdk-26.09/include/spdk/bdev_module.h:384-389`).

### 4.5 Out of memory, and pieces the concat fails itself

- -ENOMEM from a member submit: `spdk_bdev_queue_io_wait` on that member's bdev and channel, at once
  (`spdk-26.09/include/spdk/bdev.h:2280-2284`, `spdk-26.09/include/spdk/bdev.h:2297`). The retry
  resumes at the refused piece and checks the member's state first. Member completions never carry
  NOMEM: the member's own layer retries those (`spdk-26.09/lib/bdev/bdev.c:8182`).
- The entry waits on the thread's management channel, whatever the member
  (`spdk-26.09/lib/bdev/bdev.c:7864`), and every `spdk_bdev_free_io` on that thread runs the waiting
  entries at once, on its own call stack (`spdk-26.09/lib/bdev/bdev.c:2727-2732`). So the retry of
  an Unmap, Write Zeroes or reset usually runs inside the free of one of its own pieces. A piece
  therefore stays counted in the parent until its child is freed, and only the completion code
  after the free may complete the parent: else the retry, finding nothing left, would complete it
  and the completion code would complete it again.
- A piece to a removed member, or a submit error other than -ENOMEM, fails with
  `SPDK_BDEV_IO_STATUS_FAILED`: there is no member IO whose status could be copied.

## 5. Append (`dnv_concat_append`)

On the app thread, after the running control operation (3.5):

1. Refuse if `deleting`; at 256 members; if the member is the concat itself or any `dnv_concat`
   (concat A in B, then B appended to A, would loop); or if it is already a member (checked by bdev,
   aliases included, before the open, which would fail first).
2. Open for write (`spdk-26.09/include/spdk/bdev.h:502`) with event context (concat, slot). Claim
   READ_MANY_WRITE_ONE (`spdk-26.09/include/spdk/bdev_module.h:189`,
   `spdk-26.09/include/spdk/bdev_module.h:254`), as the mirror claims legs
   (`mirror/module/dnv_mirror_core.c`, `dnv_leg_probe()`). A member in use elsewhere fails here.
3. Check 1.4, 1.5, the write cache of 4.1, the native types of 4.3 and the buffer alignment of 7
   (not above the concat's).
   On refusal close, which drops the claim (`spdk-26.09/include/spdk/bdev_module.h:240-241`).
4. Fill slot n (offset = the current size); publish the count n+1 (3.1).
5. Visit every channel: take `spdk_bdev_get_io_channel` for slot n unless already held. The visit's
   end runs on the app thread (`spdk-26.09/include/spdk/thread.h:795-796`).
6. If a visit got NULL (`spdk-26.09/include/spdk/bdev.h:1181-1183`) or the member got REMOVE:
   unpublish (count n), visit every channel to put slot n's channel, close, clear the slot, answer
   the error. The size never changed.
7. If the concat went `deleting` meanwhile (a destruct from the bdev layer, 7), roll back as in 6
   without the notify. Else add the size and call `spdk_bdev_notify_blockcnt_change`: it stores the
   count and sends RESIZE to every open descriptor (`spdk-26.09/lib/bdev/bdev.c:5806-5808`), and
   refuses only a shrink with open descriptors (`spdk-26.09/lib/bdev/bdev.c:5801-5803`). Answer with
   the status object.

## 6. Removal of a member

`SPDK_BDEV_EVENT_REMOVE` (`spdk-26.09/include/spdk/bdev.h:42`) comes on the thread that opened the
descriptor, the app thread, and the descriptor must be closed for the member's unregister to go on
(`spdk-26.09/include/spdk/bdev.h:494-497`, `spdk-26.09/lib/bdev/bdev.c:5776`). Typical cause: the
lab deletes or stops a mirror under a live concat (a deposed primary, 13, point 4).

1. At once: state `removed` (3.3). New pieces to it fail (4.5); pieces in flight end with the
   member's own status. Size, offsets and registration stay: never `spdk_bdev_unregister` (unlike
   passthru, `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:576-584`).
2. If destruct has started, nothing more: destruct closes every member once every channel is gone
   (7), and no visit may start then. Before destruct, step 3 runs even when the concat is
   `deleting`: a delete's unregister waits for the concat's unclaimed openers to close (7), and the
   member's own unregister must not wait for them.
3. Else, as a control operation, the mirror's leg detach (`mirror/module/dnv_mirror_io.c`,
   `dnv_ch_detach_visit()` and `dnv_ch_detach_leg()`; step 1 already keeps new channels off the
   slot): visit every channel and mark the slot `detaching`; once its in-flight count is 0 (now, or
   when its last piece ends) put the member channel and continue. A channel destroyed while a visit
   waits on it finishes that visit (`mirror/module/dnv_mirror_io.c`, `dnv_ch_destroy()`).
4. Then close on the app thread (`spdk-26.09/include/spdk/bdev.h:574-579`, asserted at
   `spdk-26.09/lib/bdev/bdev.c:9419`): the claim goes, the member's unregister finishes; `closed`.

RESIZE (`spdk-26.09/include/spdk/bdev.h:43`) is logged and ignored: the layout is fixed at attach,
and a member cannot shrink while the concat holds it open (`spdk-26.09/lib/bdev/bdev.c:5801-5803`).

## 7. Create, delete, destruct, module

- **Create** (synchronous). Check the parameters; open, claim and check each member as in 5.2 and
  5.3. Fill the bdev: block size; block count = the sum; `write_cache` 0; boundary and split flag
  (4.2); drain timeout (4.4); `max_unmap` and `max_write_zeroes` 0; `required_alignment` = the
  members' largest (below); `phys_blocklen` left 0, which the layer makes the block size
  (`spdk-26.09/lib/bdev/bdev.c:8574-8575`), so the store's metadata page stays 4 KiB (fork,
  `blobstore.c`, `bs_alloc()`); the UUID given, or one generated at registration
  (`spdk-26.09/lib/bdev/bdev.c:8523-8524`). Register the io_device, then the bdev. On any failure
  everything opened is closed. At least one member.
- **Buffer alignment.** The header promises that the layer double-buffers a misaligned IO
  (`spdk-26.09/include/spdk/bdev_module.h:520-525`), but in v26.09 that happens only inside
  `spdk_bdev_io_get_buf`, which the module calls (`spdk-26.09/lib/bdev/bdev.c:2014-2032`). The mirror
  calls it only for a read without a buffer (`mirror/module/dnv_mirror_io.c`,
  `dnv_io_submit_request()`), so a buffer
  that suits the concat but not a later, stricter member would reach that member's legs as it is
  (AIO legs bounce it themselves, `spdk-26.09/module/bdev/aio/bdev_aio.c:730-744`). The value cannot
  change after registration, and the lvol copies it when it is created (fork, `vbdev_lvol.c`,
  `_create_lvol_disk()`). Hence an appended member that needs more than the concat's value is
  refused (13, point 5). A value above 0 also caps `max_rw_size` at the iobuf large buffer (32
  blocks for 4 KiB alignment, `spdk-26.09/lib/bdev/bdev.c:8564-8567`); the lvol, which has the same
  value, already sends nothing larger.
- **Delete** (`dnv_concat_delete`), on the app thread after the running control operation:
  1. Refused with -EBUSY while the concat is claimed in any way. An lvol store claims its device
     READ_MANY_WRITE_ONE (`spdk-26.09/module/blob/bdev/blob_bdev.c:346-348`), so the agent unloads
     the store first (`bdev_lvol_unload_lvstore`, with `abandon` on a deposed primary). No public
     call reads a claim (the field is internal, `spdk-26.09/include/spdk/bdev_module.h:704-705`,
     `spdk-26.09/include/spdk/bdev_module.h:741`), so the check is a write open of the concat
     itself, closed at once: v26.09 refuses a write open of a claimed bdev with -EPERM
     (`spdk-26.09/lib/bdev/bdev.c:8949-8952`). Check and unregister run in one step.
  2. Else `deleting` and `spdk_bdev_unregister`. Openers without a claim (a `dnvtest` handle) get
     REMOVE (`spdk-26.09/lib/bdev/bdev.c:8700-8706`), new opens fail
     (`spdk-26.09/lib/bdev/bdev.c:8943-8946`), and IO on open descriptors goes on until they close
     (only the layer's queued IO is aborted, `spdk-26.09/lib/bdev/bdev.c:8746`). A member's REMOVE
     meanwhile is still detached at once (6.2).
  3. Destruct (app thread, `spdk-26.09/lib/bdev/bdev.c:8645-8660`) returns 1 and unregisters the
     io_device, which waits for every channel (`spdk-26.09/include/spdk/thread.h:695-702`) and every
     running visit (`spdk-26.09/lib/thread/thread.c:2315-2320`). Its callback closes the member
     descriptors still open, frees, and calls `spdk_bdev_destruct_done`
     (`spdk-26.09/include/spdk/bdev_module.h:300-304`); the RPC answers then. Passthru closes its
     base first (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:126-137`); the concat closes last
     (3.4).
- **Destruct not asked for by a delete.** At shutdown the bdev layer unregisters every bdev that
  nothing claims (`spdk-26.09/lib/bdev/bdev.c:2590-2598`), the concat once its store has let go,
  without waiting for the concat's control queue: an append or a detach may still be visiting
  channels. So destruct sets `deleting` itself and calls `spdk_io_device_unregister` only once the
  running operation has ended (3.5): a visit cannot start once an unregister is pending
  (`spdk-26.09/lib/thread/thread.c:2709-2712`), and an append's rollback needs one. An append that
  finds `deleting` after its visits must not call `spdk_bdev_notify_blockcnt_change` (5.7): the
  layer destroyed the bdev's spinlock just before destruct (`spdk-26.09/lib/bdev/bdev.c:8655`,
  `spdk-26.09/lib/bdev/bdev.c:8660`), and locking a destroyed spinlock aborts the process in every
  build (`spdk-26.09/lib/thread/thread.c:3262`, `spdk-26.09/lib/thread/thread.c:245-256`).
- **Module** `dnv_concat`: no `examine_config` or `examine_disk`
  (`spdk-26.09/include/spdk/bdev_module.h:114`, `spdk-26.09/include/spdk/bdev_module.h:122`);
  `write_config_json` writes nothing, as the mirror's (`mirror/module/dnv_mirror_core.c`,
  `dnv_bdev_write_config_json()`).

## 8. Failure cases

| Case | Result |
|---|---|
| Member IO fails, any status | The parent gets that status; the member stays `present`; `errors` and `last_error` (9) |
| Member REMOVE | Section 6: its range fails with FAILED, the rest works, the concat stays |
| Member REMOVE during a delete | Detached and closed at once while destruct has not started, else closed by destruct (6.2) |
| Every member removed | The concat stays and fails every IO until `dnv_concat_delete` |
| No member channel at channel create | The create fails (-ENOMEM), and with it the layer's channel for that thread |
| No member channel during an append | The append is rolled back (-ENOMEM) |
| REMOVE of the member being appended | The append is rolled back (-ENODEV) |
| Bad member | -ENODEV missing; -EPERM claimed or open for writing elsewhere (SPDK's own code, from the open, `spdk-26.09/lib/bdev/bdev.c:8949-8952`, or the claim, `spdk-26.09/lib/bdev/bdev.c:9672-9678`); -EINVAL block size, size 0 or not a multiple of A, metadata or DIF, a volatile write cache, a duplicate, a `dnv_concat`, a larger buffer alignment than the concat's (append), no member at all (create); -ENOTSUP no native type of 4.3; -E2BIG more than 256 |
| Bad alignment | -EINVAL: 0, not a multiple of the block size, more than `UINT32_MAX` blocks |
| Delete with a store on it (claimed) | -EBUSY; nothing changes |
| Delete with unclaimed openers or IO | They get REMOVE; IO goes on until they close, then destruct (7) |
| Read or write crossing a member end | FAILED and logged (cannot happen) |
| A member IO that never ends | The concat has no deadline of its own; it relies on the mirror's leg deadline (mirror DESIGN 5.7). Until the IO ends, a detach of that member, and every control operation queued behind it (3.5), waits |
| Shutdown during an append or a detach | Destruct waits for it; the append is rolled back without the notify (7) |

## 9. RPC interface

Runtime calls (`spdk-26.09/include/spdk/rpc.h:118-121`) on the app thread; sizes in bytes. Errors
are JSON-RPC errors with the codes of 8.

```
dnv_concat_create  {"name": "s0c", "members": ["s0md", "s0d0"], "alignment": 8388608,
                    "uuid": "..." (optional)}                      -> status object
dnv_concat_append  {"name": "s0c", "member": "s0d1"}               -> status object (new size)
dnv_concat_delete  {"name": "s0c"}                                 -> true, after destruct
dnv_concat_get     {"name": "s0c"} (name optional)                 -> [status object, ...]

{"name": "s0c", "uuid": "...", "state": "online", "block_size": 4096, "size": 2147483648,
 "alignment": 8388608, "operation": null,            (or "append s0d1", "detach 1", "delete")
 "members": [{"index": 0, "bdev": "s0md", "state": "present", "offset": 0, "size": 268435456,
              "errors": 0, "refused": 0, "unmaps": 0, "write_zeroes": 3, "last_error": null},
             {"index": 1, "bdev": "s0d0", "state": "removed", "offset": 268435456,
              "size": 1879048192, "errors": 2, "refused": 5, "unmaps": 0, "write_zeroes": 40,
              "last_error": {"status": "nvme_error", "nvme_sct": 0, "nvme_sc": 6}}]}
```

`errors`: member IO that ended in error. `refused`: pieces the concat failed itself (4.5).
`unmaps`, `write_zeroes`: pieces sent. `last_error` is one packed 64-bit atomic. `bdev_get_bdevs`
shows the same object under `driver_specific.dnv_concat`. The CN agent maps used clusters to
mirror regions with `offset` and `size` (its store step, `agent/cnagent/store.go`) and compares the
store's `md_size` with member 0's `size`.

## 10. Unit tests

Two CUnit programs in `test/unit/` of this module, `concat_io_ut.c` and `concat_ctl_ut.c`, built by
`mk/unit.mk` with ASan and UBSan, no hugepages, run by `make unit-run` with a recorded count each.
Each includes the module sources it tests and SPDK's simulated threads
(`spdk-26.09/test/common/lib/ut_multithread.c:50`; `allocate_threads(4)`: thread 0 is the app
thread, 1 to 3 hold channels), as `mirror/test/unit/io_ut.c` and
`mirror/test/unit/concurrency_ut.c` do. Members are fake io_devices; the test completes each queued
member IO with a chosen status. Mocks record the thread of each open, claim and close; the notify
mock checks that every channel already holds the new member; the close mock checks every concat
channel still alive, those whose destroy is pending included (`spdk_thread_get_first_io_channel`);
the free mock runs the thread's io_wait entries at once, as SPDK does (4.5).

| # | Program | Test | Checks |
|---|---|---|---|
| 1 | io | lookup | 1, 2, 7 and 256 members of mixed sizes; the first and last block of each |
| 2 | ctl | create refusals | each refusal of 8; nothing left open or claimed |
| 3 | io | rw status | right member and offset; success, NVMe (Capacity Exceeded, media), aborted, AIO errno, failure passed as is; a read without a buffer |
| 4 | io | rw crossing | a read or write across a member end fails |
| 5 | io | cut | Unmap and Write Zeroes over 3 members: 3 pieces, same type, right ranges; ends after the last; the first failure wins; none sent after it, even by the retry the failed piece's free runs |
| 6 | io | nomem | -ENOMEM on a piece: io_wait on that member, then resume; a free runs only its own thread's entries; a cut whose waiting piece's retry, run inside the free of its other piece, finds the member removed or the submit refused completes once |
| 7 | io | reset | one per held `present` member; the first failure wins; an `attaching`, `removed` or closed member skipped; a retry run by a free, after a success and after a failure; never NOMEM |
| 8 | io | types | io_type_supported and `write_cache` as 4.1 |
| 9 | ctl | append | channels on threads 1 and 2, one created on 3 during the visits; the size changes only after all hold the member; the new range works everywhere |
| 10 | ctl | append rollback | no channel on thread 2: size, count and claims unchanged; a channel created during the ATTACH visits is put; one created during the RELEASE visits, on a thread they passed, takes no channel; the slot reused |
| 11 | ctl | append refusals | block size, alignment, a larger buffer alignment, a volatile write cache, no native Write Zeroes, member 257, the concat itself, another concat, a duplicate (by alias too) |
| 12 | ctl | remove | pieces in flight on threads 1 and 2: new IO to the member fails, the others work, the close on thread 0 after the last piece; never unregistered |
| 13 | ctl | remove races | a piece waiting for memory; REMOVE during an append (of that member, of another) |
| 14 | ctl | delete | refused (-EBUSY) while claimed, nothing changed; every member channel put before any close; closes on thread 0; a delete queued behind an append or a detach; a member REMOVE while a delete waits for openers: detached and closed before destruct; a delete while the layer already unregisters the concat: answered after destruct, no unregister of its own; destruct called directly (as at shutdown) during an append's visits and during a detach: no notify after it, no visit started after the io_device unregister, the unregister only after the operation ended; destruct while concat channels are alive and a detach waits on a piece: no close before the piece ends, the other members closed only after every channel is gone, a REMOVE after destruct queues nothing |
| 15 | ctl | status | the JSON after 9, 12 and member errors |
| 16 | io | channel create | a member channel refused at channel create fails the create and leaks nothing; a channel created after a REMOVE skips that slot and fails IO to its range |

## 11. Lane tests (suite `concat`)

`test/lane/test_concat.py` of this module, run by `scripts/vm-run.sh concat` through
`python/dnv_lane.py`. One `dnv_tgt` on two cores with the CN settings (zero-on-allocate on,
auto-examine off); members are one-leg mirrors on AIO files unless a case says otherwise. Each case
prints `DNV-RESULT concat.<case> PASS|FAIL`. The recorded cases, in order:

1. `layout`: concat `[M0, M1]`: the status lists members in order with offsets and sizes; no
   flush; a pattern written through the concat across the M0/M1 end reads back from each member at
   its mapped offset. No write cache: `bdev_get_bdevs` does not show the flag, so the case reads it
   through the concat's own refusal (4.1). An error bdev copies its base's flag
   (`spdk-26.09/lib/bdev/part.c:581`): one over an AIO bdev is refused as a member for its cache,
   one over the concat is taken.
2. `md_on_member0` (needs `md_size`, fork changes 32 to 34): concat `[M0, M1]`, a store with
   `md_size` = |M0|, cluster 1 MiB, clear method none. After creation M1 has had no write and no
   Write Zeroes (`bdev_get_iostat`, the mirror's counters). After a `dnvtest` load on thin lvols,
   M1's `bytes_written` equals the load's bytes and M0 holds none of its pattern. After a clean
   unload, `bsinspect.py super` on M0's data area (cut from its leg file) puts all metadata within
   |M0| and the first data cluster at |M0| / cluster.
3. `grow_under_load`: a store created with `max_growable_size` at least |M0| + |M1| + |M2| (a
   live grow stops at the used-cluster mask reserved at creation: fork, `blobstore.c`,
   `spdk_bs_grow_live()`). A journaled `dnvtest` load on a thin lvol; meanwhile create M2,
   `dnv_concat_append`, `bdev_lvol_grow_lvstore`; the load moves into clusters only M2 can hold.
   `dnvtest_verify` passes, M2 has writes, the store's data clusters grew by |M2| / cluster, and no
   member reports an error.
4. `member_error_status`: concat `[M0, E]`, E an error bdev over a one-leg mirror (over malloc it
   would be refused: it copies malloc's write cache flag, 4.1). `bdev_error_inject_error`
   with NVMe statuses (Capacity Exceeded; Unrecovered Read Error): `dnvtest_io` on the concat
   returns the same `sct` and `sc` (`app/dnv_tgt/dnvtest.c`, `dnvtest_io_done()`). Then
   `dnvtest_close` (the store's claim needs no other writer,
   `spdk-26.09/lib/bdev/bdev.c:9672-9678`); with a store on the concat, lvol IO to E's range fails
   (13, point 3), the concat stays `online` with `last_error` set, and IO works again once the
   injection is used up.
5. `write_zeroes_unmap`: Write Zeroes and Unmap across the M0/M1 end: each mirror's `write_zeroes`
   (`unmaps`) counter rises by 1 and its writes by 0, and the concat's `bytes_written` does not
   rise. This works because the iostat counts no native Write Zeroes
   (`spdk-26.09/lib/bdev/bdev.c:7885-7965` has no case for it), while an emulated one is a child
   WRITE, which is counted (`spdk-26.09/lib/bdev/bdev.c:10140-10143`). For the same reason
   zero-on-allocate does not raise M1's `bytes_written` in case 2.
6. `member_removed`: with a store and IO, `dnv_mirror_delete` M1: the concat stays in
   `bdev_get_bdevs` with its size; M1 ends `closed` and shows no state but `removed` before it.
   The lane's first poll always sees `closed`, by construction, not by timing: it polls only after
   `dnv_mirror_delete` has answered; the mirror answers from its unregister callback
   (`dnv_delete_unreg_done` in `mirror/module/dnv_mirror_core.c`), which SPDK calls only after the
   last descriptor of M1 is closed (`bdev_close`, then `bdev_destroy_cb`, in
   `spdk-26.09/lib/bdev/bdev.c`); the concat sets `closed` where it closes M1
   (`dnv_concat_detached` in `module/dnv_concat.c`). Unit test 12 checks the order `removed`, then
   `closed`. M1's range fails and M0's works;
   `dnv_concat_delete` is refused (-EBUSY); `bdev_lvol_unload_lvstore` with `abandon`, then
   `dnv_concat_delete`, succeed; M0 can then be deleted.
7. `refusals`: the errors of 8 on real bdevs; nothing registered or claimed afterwards.

What the cases cover: metadata on member 0 (case 2), growth under a journaled load (3), a member's
error (4, read as 13, point 3) and Write Zeroes not emulated (5).

## 12. Build and files

As the mirror, through the rules for more modules in the top `Makefile` (`DNV_NEW_MODULES`) and
`mk/unit.mk`. The module's files: `module/dnv_concat.c` (the bdev module,
create, append, removal, delete, destruct), `module/dnv_concat_io.c` (channels and the IO path),
`module/dnv_concat_rpc.c` (the RPCs and the status JSON), `module/dnv_concat_internal.h`; no public
header, since no other C code calls it; `test/unit/Makefile` sets the module's name and includes
`mk/unit.mk`. The module's sources build into `build/lib/libdnv_concat.a` against
`$(SPDK_DIR)/build/include`, linked into `dnv_tgt` with `--whole-archive`. The top `Makefile` lists
the module in `DNV_NEW_MODULES` and sets `CHECK_APP_RPCS_concat := 4`,
`CHECK_APP_BDEV_MODULES_concat := dnv_concat`, `UNIT_EXPECT_concat_io_ut := 8` and
`UNIT_EXPECT_concat_ctl_ut := 9`; the cases of 11 are in `LANE_CASES` of `scripts/vm-run.sh`, the
lane tests have a line in `scripts/stage-files.txt`, and `python/dnv_rpc.py` has the four calls.

## 13. Working choices

Where no decision row speaks, the design takes these choices; row 108 keeps them as built. Each is
the conservative option.

1. **`dnv_concat_delete` is refused with -EBUSY while the concat is claimed** (an lvol store open on
   it). The agent unloads the store first: a clean unload, or an abandon unload on a deposed
   primary. This protects the deposed-primary flow (gate DESIGN 9), where the store may be let go
   only by the abandon unload, which writes nothing: deleting a concat under a store would make the
   lvol module unload the store on its own (fork, `vbdev_lvol.c`, `vbdev_lvs_hotremove_cb()`), and
   that regular unload writes the store's masks and super block (CONTRACTS section 1, item 4). The
   other route that CONTRACTS section 1, item 5 names (removing the concat to unload the store) is
   not taken: the fork has `bdev_lvol_unload_lvstore` (fork change 29).
2. **At most 256 members per concat.** This bounds how often a slice can grow by appending.
3. **"A member's error reaches the lvol unchanged" is read as follows.** The concat completes
   the IO with the member's exact NVMe status (`spdk_bdev_io_complete_base_io_status`), which a
   consumer of the concat sees unchanged (lane case 4 checks the exact `sct` and `sc` with
   `dnvtest_io`). Above it, the lvol store's device is SPDK's stock blob bdev
   (`spdk-26.09/module/blob/bdev/blob_bdev.c`, outside the fork's three directories), which turns
   any failure into -EIO (`spdk-26.09/module/blob/bdev/blob_bdev.c:54-64`); the lvol then completes
   FAILED (fork, `vbdev_lvol.c`, `lvol_op_comp()`). So the lvol sees a failure, not the member's
   status. Keeping the detail up to the lvol would mean changing stock code outside the fork's
   blobstore and lvol code (row 6).
4. **A removed member's slot stays a hole that fails IO until the concat is deleted;** there is no
   re-attach. Every teardown of the CN agent, the deposed primary's included, deletes the concat
   before it ends the mirrors (`agent/cnagent/deposed.go`, `teardownStack`); a slot goes `removed`
   under a live concat only when its mirror goes by other means, and the slice is then re-stacked
   in place (the repository's `doc/llm/cnagent.md` CN45).
5. **An appended member that needs a larger buffer alignment than the concat's is refused** (7).
   The alternative, to accept it and rely on leaf modules such as AIO that bounce misaligned buffers
   themselves, is safe for the lane's AIO legs but not shown for other leaves. A mirror takes the
   largest value of its legs, and the legs of one process are of one kind (AIO files in the
   concat's lane tests, `bdev_nvme` on a CN), so the CN agent does not meet the refusal.
6. **A member that reports a volatile write cache is refused** (4.1), at create and at append. The
   concat reports no write cache and offers no flush, so above it an acknowledged write counts as
   durable; a member that only cached it would break that silently. The alternative, to advertise
   FLUSH and pass it to every member, is more code and a behaviour visible to the store and the
   hosts. The CN agent does not meet the refusal: its members are mirrors, which report none, and lane
   case 4 puts its error bdev over a mirror for that reason (an error bdev copies its base's flag,
   so one over malloc or AIO would be refused).
