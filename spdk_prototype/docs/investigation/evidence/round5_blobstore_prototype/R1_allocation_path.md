# R1: SPDK 26.09 allocation path, mapped for patches P1, P2, P3, P4, P8

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Tree read | `spdk-26.09` (VERSION `26.09.0`). All paths below are relative to it unless they start with `linux-7.3:` (the Linux 7.3 tree in the same repo). |
| Method | Code reading only. Nothing was built, run or modified. |
| Inputs checked against | `docs/investigation/topics/02_spdk_lvol_blobstore.md` and `evidence/round3_custom_modules/facts_blobstore-patches.md` (C1, C4, C8, C9, C9-other). |
| Tags | **[src]** = read in source at the cited lines. **[inf]** = inferred from code that was read (a reasoning step; not run). Suggested identifiers (new field or function names) are proposals, not in the tree. |
| Date | 2026-12-05 |
| Upstream 29556 | Another agent fetched it (`blobstore/docs/upstream/29556-ps3.patch`). This file does not read it. It maps the stock code, so the two can be cross-checked. |

---

## 0. Shared background: the allocation machinery

### 0.1 Objects and where they live

- **`struct spdk_blob_store`** (`lib/blob/blobstore.h:158-208`) [src]: `md_start`/`md_len` (`:159-160`, metadata region in md pages), `md_page_size` (`:161`), `md_thread` (`:166`), `used_md_pages` bit array and `used_clusters` bit pool, both "Protected by used_lock" (`:170-171`), `used_lock` spinlock (`:175`), `num_free_clusters` "Protected by used_lock" (`:180`), `clean` (`:196`). No field records the cluster-bitmap gap or any option such as zeroing. The md thread is whichever thread calls init or load: `bs->md_thread = spdk_get_thread();` (`blobstore.c:4040`, in `bs_alloc`).
- **`struct spdk_blob`** (`blobstore.h:104-156`) [src]: `active`/`clean` copies of `struct spdk_blob_mut_data` (`:41-77`). `active.clusters[]` is "Array LBAs that are the beginning of a cluster" (`:45-48`). 0 means unallocated. `active.extent_pages[]` holds md page indexes of extent pages (`:61-64`). Also `frozen_refcnt` (`:140`), `locked_operation_in_progress` (`:141`), and `cluster_op_queue` (`:151`, md-thread serialization of cluster ops per extent page).
- **`struct spdk_bs_channel`** (`blobstore.h:210-231`) [src]: one per thread per blobstore. Fields: `reqs` pool of request sets (`:211-212`); `new_cluster_page` "only used during insert of a new cluster" (`:219-220`); `need_cluster_alloc` queue (`:222`); `queued_io` (frozen IO, `:223`); `release_cluster_page` and `pending_free_cluster` for unmap releases (`:225-228`). All lvols of a store share this channel on a thread: `spdk_lvol_get_io_channel()` returns `spdk_bs_alloc_io_channel(lvol->lvol_store->blobstore)` (`lib/lvol/lvol.c:1639-1643`) [src].
- **Request sets** (`lib/blob/request.h:83-128`) [src]: a sequence, batch or user_op, taken from `channel->reqs`. A user_op stores the op type, blob, offset, length and callback (`:114-123`). `bs_user_op_execute()` re-submits the op through the public `spdk_blob_io_*` API from scratch (`request.c:517-559`), so the allocation decision is made again. `bs_user_op_abort()` calls the user callback with the error (`request.c:561-570`) [src].

### 0.2 The thin first-write state machine (today)

| Step | Thread | Code [src] |
|---|---|---|
| 1. Write or write-zeroes arrives; decide allocated or not | IO thread T | `blob_request_submit_op_single` (`blobstore.c:3182-3359`), `is_allocated = blob_calculate_lba_and_lba_count(...)` (`:3214`); for writev `blob_request_submit_rw_iov` (`:3483-3620`, `:3549`) |
| 2. Not allocated: allocate a user_op and call `bs_allocate_and_copy_cluster` | T | `/* Queue this operation and allocate the cluster */` (`:3261-3271`); writev `:3581-3595` |
| 3. If this channel already has an allocation in flight, queue and return | T | `if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) { ... TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link); return; }` (`:2896-2902`) |
| 4. Claim cluster bit (and an md page bit if the extent page is new), under `used_lock`, without mapping it | T | `rc = bs_allocate_cluster(blob, cluster_number, &ctx->new_cluster, &ctx->new_extent_page, false);` (`:2948-2951`); `bs_allocate_cluster` (`:176-220`) |
| 5. Start the allocation sequence; queue the triggering op on `need_cluster_alloc` | T | `ctx->seq = bs_sequence_start_blob(_ch, &cpl, blob);` (`:2963`); `TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);` (`:2974-2975`) |
| 6a. Parent holds data: copy the whole cluster (device COPY, or read then write) and continue in `blob_write_copy_cpl` | T | `:2977-2987`; `blob_copy` (`:2865-2876`); `blob_write_copy` (`:2838-2854`) |
| 6b. **No parent, or the parent reads zeros: go straight to the md insert** | T | `} else { blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster, ...` (`:2988-2991`) |
| 7. Message to the md thread; serialized per extent page | md thread | `spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);` (`:9171`); `_blob_cluster_op` (`:8901-8938`) |
| 8. **Publish the in-memory mapping**, then write the extent page (for a new page: write it, publish its index, then sync the blob md) | md | `rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);` (`:9109`), then `blob_write_extent_page(...)` (`:9128` / `:9143`); `blob_insert_new_ep_cb` (`:8986-8996`) |
| 9. Reply to T | md, then T | `blob_op_cluster_msg_cb` (`:8973-8984`), then `blob_op_cluster_msg_cpl` on `ctx->thread` (`:8892-8899`) |
| 10. Revert on error, clear and release if another thread won (-EEXIST), finish the sequence | T | `blob_insert_cluster_cpl` (`:2800-2818`) |
| 11. Re-execute (or abort) **every** op queued on this channel | T | `blob_allocate_and_copy_cluster_cpl` (`:2682-2705`): `TAILQ_SWAP(&set->channel->need_cluster_alloc, ...)`, then `bs_user_op_execute(op)` or `bs_user_op_abort(op, bserrno)` |

At most one allocation is in flight per channel, which means per thread per lvstore [src: step 3 queues any op that needs an allocation while one is in flight].

---

## P1. Zero on allocate

### P1.1 The current path, confirmed

- [src] The investigation's description is right. The else branch at `blobstore.c:2988-2991` sends the insert straight to the md thread. Nothing writes to the new cluster first. The CoW branch reaches the same insert from `blob_write_copy_cpl` (`:2820-2836`):
  ```c
  cluster_number = bs_io_unit_to_cluster(ctx->blob->bs, ctx->io_unit);
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
                                   ctx->new_extent_page, ctx->new_cluster_page, blob_insert_cluster_cpl, ctx);
  ```
- [src] Branch choice (`:2927-2936`, `:2977`): `is_zeroes = is_valid_range && blob->back_bs_dev->is_zeroes(...)`. The copy branch runs only when `blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes`. A thin blob with no parent has `parent_id == SPDK_BLOBID_INVALID` and the zeroes back device (`zeroes_is_zeroes` returns true, `lib/blob/zeroes.c:121-125`), so it always takes the else branch. A clone whose snapshot chain has no data for the cluster also takes it, because `blob_bs_is_zeroes` returns true (`lib/blob/blob_bs_dev.c:172-191`).

### P1.2 Insertion point and patch shape

[inf] Replace the else branch (`blobstore.c:2988-2991`) with:

```c
} else if (blob->bs->zero_on_alloc) {           /* new bs field, see P1.9 */
        bs_sequence_write_zeroes_dev(ctx->seq,
                                     bs_cluster_to_lba(blob->bs, ctx->new_cluster),
                                     bs_cluster_to_lba(blob->bs, 1),
                                     blob_write_copy_cpl, ctx);
} else {
        blob_insert_cluster_on_md_thread(...);       /* unchanged */
}
```

- [src] `bs_sequence_write_zeroes_dev(spdk_bs_sequence_t *seq, uint64_t lba, uint64_t lba_count, spdk_bs_sequence_cpl cb_fn, void *cb_arg)` (`request.h:165-167`, `request.c:263-279`) calls `channel->dev->write_zeroes(channel->dev, channel->dev_channel, lba, lba_count, &set->cb_args)`. `lba_count` is `uint64_t`, unlike `bs_sequence_write_dev`, which takes `uint32_t` (`request.h:149-151`).
- [src] `blob_write_copy_cpl` has the signature `spdk_bs_sequence_cpl` (`(seq, cb_arg, bserrno)`), so it is a valid callback. It recomputes `cluster_number` from `ctx->io_unit`, which is set to `cluster_start_io_unit` at `:2920`. Reusing `ctx->seq` matches what the CoW path does: read and write on `ctx->seq`, then `blob_insert_cluster_cpl` finishes it (`:2817`).
- [inf] The zeros land before step 8 publishes the mapping. Any reader that sees the mapping therefore sees a zeroed cluster. This also holds for the cross-thread race: a loser's re-executed op writes into the winner's cluster, which was zeroed before the winner's insert was even sent.

### P1.3 Error paths and the missing release (confirmed)

- [src] On error, `blob_write_copy_cpl` only finishes the sequence:
  ```c
  if (bserrno) {
          /* The write failed, so jump to the final completion handler */
          bs_sequence_finish(seq, bserrno);
          return;
  }
  ```
  (`:2826-2830`). `blob_write_copy` (the read failure of CoW) does the same (`:2843-2846`). Neither releases `ctx->new_cluster` or `ctx->new_extent_page`. Both were claimed at step 4. Compare `blob_insert_cluster_revert` (`:2746-2755`), which releases both under `used_lock`.
- [inf] The leak is permanent across clean restarts. A clean unload writes the in-memory pool, leaked bit included: `spdk_bit_pool_store_mask(ctx->bs->used_clusters, ctx->mask->mask)` (`:4131-4133`). Only an unclean or forced recovery rebuilds the bitmaps.
- [src] The sequence completion is `blob_allocate_and_copy_cluster_cpl` (`:2682-2705`). It aborts **every** op on that channel's `need_cluster_alloc` with the same error: the triggering op, and also queued ops for other clusters and other lvols of the store on that thread (`:2693-2701`). Then it frees `ctx->buf` and `ctx`.
- [inf] The fix: call `blob_insert_cluster_revert(ctx)` before `bs_sequence_finish()` in both error branches. `ctx` is still valid there, because the free happens in the completion. With zero-on-allocate on, releasing a half-zeroed cluster is safe: the next thin allocation zeroes it again. Thick allocations do not (P1.4). The current code may leak on purpose, to avoid handing out a cluster that holds a partial CoW copy, but nothing in it says so.
- [src] A second small leak: when `bs_sequence_start_blob` fails (`:2963-2972`), the code releases only the cluster (`bs_release_cluster(blob->bs, ctx->new_cluster)`), not an md page claimed for a new extent page. `blob_insert_cluster_revert(ctx)` there would fix it. `ctx->blob` is already set at `:2919`.
- [src] An insert failure after a successful zeroing goes to `blob_insert_cluster_cpl`, which calls `blob_insert_cluster_revert` and finishes with the error (`:2814-2817`). The cluster is released zeroed. In the -EEXIST case (another thread won), `blob_insert_cluster_clear` clears with the blob's clear method and then reverts (`:2770-2798`, `:2757-2768`). With P1 the loser zeroes, then unmaps, then releases its cluster: extra IO, still correct [inf].

### P1.4 Every path that gives a blob a cluster

| Path | Code [src] | Allocates? | Does the else-branch patch cover it? | Must it? [inf] |
|---|---|---|---|---|
| Thin first write (write, writev) | `:3261-3271`, `:3581-3595`, then `bs_allocate_and_copy_cluster` | Yes | Yes (else branch) | Yes |
| **Write-zeroes to an unallocated cluster** | `case SPDK_BLOB_WRITE: case SPDK_BLOB_WRITE_ZEROES:` share the branch (`:3237-3274`); `lvol_write_zeroes` passes straight through (`module/bdev/lvol/vbdev_lvol.c:909-919`) | **Yes, it allocates.** It is not a no-op. The mapping is published first, and the requested range is zeroed after the op is re-executed (`bs_batch_write_zeroes_dev`, `:3257`) | Yes. The whole cluster is zeroed, then the requested range is zeroed again | Yes. Optional optimization: complete a write-zeroes on an unallocated cluster as a no-op when `back_bs_dev->is_zeroes()` holds for it (no parent, or the parent has no data there) |
| Unmap | `:3275-3352` | Never. It frees whole clusters only when thin, allocated, not locked, zero-backed, and the length is exactly one cluster (`:3284-3287`); otherwise it unmaps the allocated range only (`:3346-3348`) | n/a | n/a |
| Clone write where the parent chain has no data | `blob_bs_is_zeroes` (`blob_bs_dev.c:172-191`) returns true, so the else branch is taken | Yes | Yes | Yes |
| Clone write where the parent has data | CoW branch (`:2977-2987`), whole cluster copied (`blob_copy` `:2865-2876` uses device COPY when `blob_can_copy`, `:2856-2863`; otherwise read + `bs_sequence_write_dev` of the whole cluster, `:2849-2853`) | Yes | No | No: the whole cluster is written |
| Clone grown past its snapshot (cluster beyond the snapshot's size) | `is_valid_range` false (`blob_bs_is_range_valid`, `blob_bs_dev.c:193-216`), so `is_zeroes` false and `can_copy` false, so the copy branch runs; `blob_bs_dev_read` zero-fills the part beyond the snapshot (`zero_trailing_bytes`, `blob_bs_dev.c:108-121`) | Yes | No | No: a whole cluster of zeros is written by the copy branch |
| Esnap clone | `blob_can_copy` is false for esnap (`:2861`); `bdev_blob_is_zeroes` returns false (`module/blob/bdev/blob_bdev.c:451-455`), so read + whole-cluster write | Yes | No | No. Exception, not examined further: a cluster beyond the esnap bdev's end would make `bdev_blob_is_range_valid` return false or assert (`blob_bdev.c:457-476`) |
| Inflate (`allocate_all`) | `bs_inflate_blob_touch_next` calls `bs_allocate_and_copy_cluster(_blob, ctx->channel, offset, op)` with a dummy 0-byte READ op (`:7196-7238`, `:7222-7234`); `bs_cluster_needs_allocation` (`:7170-7194`) | Yes, every hole of a thin blob with no parent; and holes the parent lacks | Yes for those (else branch) | Yes (the inflated blob must read zeros). Cost: one write-zeroes per cluster, serially, on the RPC (app) thread |
| Decouple parent | same function with `allocate_all = false`: only clusters the parent owns (`:7193`) | Yes | No (copy branch) | No |
| **Thick blob creation** (`bdev_lvol_create` without `-t`) | `bs_create_blob` calls `blob_resize(blob, opts_local.num_clusters)` (`:6467`); `blob_resize` calls `bs_allocate_cluster(blob, i, &cluster, &lfmd, true)` (`:2355-2367`): mapped immediately, **no IO at all** | Yes | **No** | Yes, if thick lvols must read zeros. Options: forbid thick lvols on such stores, or zero them in lib/lvol after create (an `spdk_blob_io_write_zeroes` over the whole range; allocated clusters take `bs_batch_write_zeroes_dev`, `:3254-3258`). A crash before the zeroing ends leaves an unzeroed thick lvol on disk |
| Thick resize (grow) | `spdk_blob_resize` freezes, then `blob_resize`, then unfreezes (`:8015-8030`, `:8032-8068`); same `bs_allocate_cluster(..., true)` | Yes | **No** | Same as thick creation |
| Thin resize | `blob_resize` allocates only `if (spdk_blob_is_thin_provisioned(blob) == false)` (`:2355`) | No | n/a | n/a |
| `bs_allocate_cluster` callers | only `:2359` (blob_resize, `update_map=true`) and `:2949` (`bs_allocate_and_copy_cluster`, `update_map=false`) | | | |
| `blob_insert_cluster` callers | `:213` (from `bs_allocate_cluster` with `update_map`) and `:9109` (md-thread insert) | | | |
| Shallow copy target | `bs_shallow_copy_*` writes to an external `spdk_bs_dev` (`:7383-7475`); the source is read-only | Not in the source store. If the target is an lvol, its own write path allocates there | In the target store if that store has the flag (redundant: the copy writes whole clusters) | No |
| Snapshot, clone creation, set_parent, set_external_parent, delete snapshot | swap or merge maps (`:6641-6659`, `:8392-8402`); set_parent functions (`:7591-7960`) contain no allocation call | No new clusters | n/a | n/a |
| Load and recovery | rebuild bitmaps only | No | n/a | n/a |

### P1.5 How a write-zeroes reaches the base

- [src] `bs->dev->write_zeroes` for an lvstore is `bdev_blob_write_zeroes` (`blob_bdev.c:224-238`, assigned at `:507`). It always calls `spdk_bdev_write_zeroes_blocks(...)`. Unlike unmap, it does not check `io_type_supported`. Unmap returns success without IO when unsupported: "Blobstore does not rely on unmap zeroing data." (`:256-263`). Failed IO maps to `-EIO` (`:59-63`). A synchronous non-ENOMEM submit error is passed through as is (`:235-237`).
- [src] `spdk_bdev_write_zeroes_blocks` (`lib/bdev/bdev.c:6885-6939`):
  - It returns `-ENOTSUP` if the bdev supports neither WRITE_ZEROES nor WRITE (`:6902-6905`).
  - It submits natively if WRITE_ZEROES is supported, or if the IO must be split (`:6929-6933`).
  - Otherwise it **emulates with a zero buffer**: `bdev_write_zero_buffer(bdev_io)` (`:6935-6938`, `:10125-10156`) writes from `g_bdev_mgr.zero_buffer` of `ZERO_BUFFER_SIZE 0x100000` (1 MiB, `lib/bdev/bdev_internal.h:11`).
  - For a bdev without WRITE_ZEROES, registration sets `max_write_zeroes = min(write boundary, 1 MiB of blocks)` (`bdev.c:8582-8590`). So a cluster-sized write-zeroes becomes 1 MiB real writes. Emulated failures complete as `SPDK_BDEV_IO_STATUS_FAILED` (`:10158-10166`).
- [inf] The module directly under the lvstore (the custom mirror) must report `SPDK_BDEV_IO_TYPE_WRITE_ZEROES`. Otherwise each new cluster is written as zero buffers at that hop. The lvstore already depends on write-zeroes: `spdk_bs_init` zeroes the md region with `bs_batch_write_zeroes_dev(batch, 0, num_md_lba)` (`blobstore.c:5790`).
- [src] The unit-test device implements `dev_write_zeroes` as a `memset` and counts it in `g_dev_write_bytes` (`test/unit/lib/blob/bs_dev_common.c:352-381`). Its `dev_unmap` also zeroes (`:322-350`, memset at `:344`).

### P1.6 Conversion helpers to use

- [src] `bs_cluster_to_lba(bs, cluster)` returns `(uint64_t)cluster * (bs->cluster_sz / bs->dev->blocklen)` in base-device blocks (`blobstore.h:518-524`). The cluster length is `bs_cluster_to_lba(bs, 1)`. That is the idiom already used for the CoW write (`blobstore.c:2850-2853`) and the -EEXIST clear (`:2795-2796`).
- [src] Do not use `bs_dev_io_unit_to_lba` or `bs_io_unit_to_back_dev_lba` (`blobstore.h:498-502`, `:534-538`). They convert into **back device** units for CoW reads.

### P1.7 Threads

- [src] Steps 1 to 6 run on IO thread T, using T's channel. The write-zeroes is submitted on `channel->dev_channel` of T's bs channel (`request.c:277-278`), and its completion arrives on T through the bdev layer. `blob_write_copy_cpl` then sends the insert to the md thread (`:9161`, `:9171`). The reply returns to T (`:8983`).
- [src] Inflate runs on the thread that called `spdk_lvol_inflate` with the lvol's channel (`lvol.c:1716-1729` area). In vbdev_lvol that is the RPC (app) thread, which is also the md thread.

### P1.8 Interactions

- [inf] **Cost and rate:** one extra serial round trip (zeros, then md page, then data). Allocations are one at a time per channel (step 3), so the zero latency is added to every queued first write on that thread.
- [inf] **Race loser:** with P1 the loser zeroes its cluster, then clears (unmap by default) and releases it. A P3 "pending" registry (see P3.5) would remove this.
- [inf] **P3 ordering:** if P3 restructures the insert, zeroing must still finish before the extent page that maps the cluster is written. The patch should be rebased onto P3 and keep "zero, then persist mapping, then data".
- [inf] **Thick lvols and `clear_method none`:** zero-on-allocate does not make thick lvols safe (P1.4). If CN stores are created with `clear_method` "none", thick lvols on them expose old bytes.

### P1.9 Option plumbing: one process-wide switch reaching every store the lvol module creates or loads

**Entry points [src].** The lvol module reaches the blobstore in exactly two places:

1. **Create:** `rpc_bdev_lvol_create_lvstore` (`module/bdev/lvol/vbdev_lvol_rpc.c:84-115`) → `vbdev_lvs_create_ext` (`vbdev_lvol.c:212-298`): `spdk_lvs_opts_init(&opts)` (`:228`), fields set (`:229-253`, `:284`), `spdk_lvs_init(bs_dev, &opts, ...)` (`:290`) → `lib/lvol/lvol.c:677-753`: `setup_lvs_opts(&opts, o, total_clusters, lvs)` (`:717`) → `spdk_bs_init(bs_dev, &opts, ...)` (`:750`).
2. **Load (examine):** `vbdev_lvs_examine_disk` (`vbdev_lvol.c:1777-1800`) → `_vbdev_lvs_examine(bdev, req, vbdev_lvs_load)` (`:1728-1756`) → `vbdev_lvs_load` (`:1767-1775`): `spdk_lvs_opts_init(&lvs_opts); lvs_opts.esnap_bs_dev_create = vbdev_lvol_esnap_dev_create; spdk_lvs_load_ext(bs_dev, &lvs_opts, cb_fn, cb_arg);` → `lvs_load` (`lvol.c:420-473`): `lvs_bs_opts_init(&bs_opts)` (`:463`), esnap fields copied from `lvs_opts` (`:466-470`), `spdk_bs_load(bs_dev, &bs_opts, ...)` (`:472`).
3. Also in lib/lvol: `spdk_lvs_grow` (offline grow, `lvol.c:1765-1801`) uses `lvs_bs_opts_init(&opts)` and **takes no lvs opts**. No module calls it; the only callers are lib/lvol itself and a stub in `vbdev_lvol_ut.c`. All three paths go through `lvs_bs_opts_init` (`lvol.c:413-418`).

Examine passes no per-store options (`vbdev_lvs_load` above) [src]. That supports the investigation's "one switch for the process".

**Layer by layer [src for the existing code, inf for the edits]:**

| Layer | Existing pattern | Edit |
|---|---|---|
| `struct spdk_bs_opts` (`include/spdk/blob.h:270-319`, `__attribute__((packed))`, `SPDK_STATIC_ASSERT(sizeof(struct spdk_bs_opts) == 88)` at `:319`) | ABI by `opts_size`: "new added fields should be put in the end" (`:298-304`). Precedent: `uint64_t force_recover` "is a uint64_t for padding reasons, treated as a bool" (`:306-307`) | Append e.g. `uint64_t zero_on_alloc;` (size becomes 96). Update **both** static asserts: `blob.h:319` and `blobstore.c:5118` (in `bs_opts_copy`, with the comment "need to update the assert statement if you add a new field") |
| `spdk_bs_opts_init` (`blobstore.c:3876-3919`) | `SET_FIELD(field, value)` guarded by `FIELD_OK` (`:3893-3899`) | Add `SET_FIELD(zero_on_alloc, false);` |
| `bs_opts_copy` (`blobstore.c:5081-5124`) | `SET_FIELD(field)` list (`:5098-5112`) | Add `SET_FIELD(zero_on_alloc);` |
| `bs_alloc` (`blobstore.c:3986-4094`) | called by `spdk_bs_init` (`:5643`), `spdk_bs_load` (`:5160`) and `spdk_bs_grow` (`:10184`); already copies `opts->esnap_bs_dev_create` and `esnap_ctx` into `bs` (`:4064-4065`) | Add a `bool zero_on_alloc` to `struct spdk_blob_store` (`blobstore.h:158-208`) and set it in `bs_alloc`. Init, load and offline grow then all get it |
| `struct spdk_lvs_opts` (`include/spdk/lvol.h:46-76`, packed, `== 92` at `:76`) | `opts_size` pattern; `lvs_opts_copy` (`lvol.c:625-660`, assert `== 92` at `:654`) | Append a field, update both asserts, add `SET_FIELD` in `lvs_opts_copy`, set the default in `spdk_lvs_opts_init` (`lvol.c:615-623`). Note: `spdk_lvs_opts_init` takes **no size argument**; it does `memset(o, 0, sizeof(*o))` (`:618`), so growing the struct changes what it writes in old callers' memory. Plan an SO bump |
| `setup_lvs_opts` (`lvol.c:662-675`) | copies cluster_sz, clear_method, num_md_pages, md_page_size, esnap into bs_opts | Add `bs_opts->zero_on_alloc = o->...`. **Also fix the call at `:717`**: it passes the caller's raw `o`, not the validated copy `lvs_opts` (made at `:698-702`). A new field read from `o` would read past an older caller's struct. Pass `&lvs_opts` |
| `lvs_load` (`lvol.c:420-473`) | copies esnap fields from `lvs_opts` into `bs_opts` after `lvs_bs_opts_init` (`:463-470`) | Add `bs_opts.zero_on_alloc = lvs_opts.zero_on_alloc;` |
| Alternative B | none | A lib/lvol global set by a new `spdk_lvs_set_global_opts()` and applied inside `lvs_bs_opts_init` (`:413-418`). That covers init, load **and** `spdk_lvs_grow` with one line, at the cost of a new public global API |
| vbdev_lvol module global | none today. `g_lvol_if` (`vbdev_lvol.c:30-39`) has no `.config_json`; `vbdev_lvol_write_config_json` is empty: "Nothing to dump as lvol configuration is saved on physical device." (`:828-832`); `vbdev_lvs_init` is `return 0;` (`:1508-1512`) | Add `static struct ... g_lvol_opts`. Set `opts.<field>` in `vbdev_lvs_create_ext` before `spdk_lvs_init` (`:290`) and `lvs_opts.<field>` in `vbdev_lvs_load` (`:1772-1774`). Do not reset it in `vbdev_lvs_init` (it runs at framework init, after the STARTUP RPCs) |
| Options RPC | **None in vbdev_lvol today** (the `SPDK_RPC_REGISTER` list in `vbdev_lvol_rpc.c` has no set_options). Template: `bdev_raid_set_options`: `g_opts`, `raid_bdev_get_opts`, `raid_bdev_set_opts` (`module/bdev/raid/bdev_raid.c:91-112`), handler `rpc_bdev_raid_set_options` (`bdev_raid_rpc.c:348-376`), registered `SPDK_RPC_STARTUP \| SPDK_RPC_RUNTIME` (`:377-378`), config writer `raid_bdev_opts_config_json` and `.config_json = raid_bdev_config_json` (`bdev_raid.c:1450-1473`, `:1495`). `bdev_nvme_set_options` refuses changes once controllers exist: returns `-EPERM` when `g_bdev_nvme_init_done && !TAILQ_EMPTY(&g_nvme_bdev_ctrlrs)` (`module/bdev/nvme/bdev_nvme.c:6468-6470`); handler at `bdev_nvme_rpc.c:69-114`. `bdev_set_options` is STARTUP-only (`lib/bdev/bdev_rpc.c:78`) | New `bdev_lvol_set_options` (STARTUP\|RUNTIME). Refuse a change once `g_spdk_lvol_pairs` (`vbdev_lvol.c:20-21`) is non-empty, nvme-style, so all stores agree. Or document "applies to stores created or loaded afterwards", raid-style |
| Persisting with `save_config` | `spdk_bdev_subsystem_config_json` writes `bdev_set_options`, the examine allowlist, then each module's `config_json` (`bdev.c:2145-2171`) | Add `.config_json` to `g_lvol_if` that writes `{"method":"bdev_lvol_set_options","params":{...}}` |
| Replay order | `lib/init/json_config.c` runs a first pass with only STARTUP-capable methods, then `framework_start_init`, then RUNTIME methods (`:461-474`, `:555-570`, `:630-632`, `:657-663`) | With STARTUP\|RUNTIME the option is set before any bdev exists, so before any examine loads a store [inf from the cited control flow] |
| Schema and generated code | RPC structs and decoders come from `schema/schema.yaml` through `scripts/genrpc.py` into `include/spdk_internal/rpc_autogen.h` (`include/Makefile:30-33`). `vbdev_lvol_rpc.c` includes it (`:13`) and uses `rpc_bdev_lvol_create_lvstore_ctx`, `rpc_bdev_lvol_create_lvstore_decoders` and `free_rpc_bdev_lvol_create_lvstore` (`:88-113`). Lints in `scripts/genrpc.py`: the handler must be named `rpc_<name>` and listed in the schema (`:110-115`); only `rpc_<method>_decoders_manual` may be hand-written (`:124-130`); every schema method needs a CLI subparser with matching param names and types (`:205-276`); every non-private RPC needs `example_request()` in `doc/jsonrpc.md.jinja2` (`:79-89`). These run from `scripts/check_format.sh:810-822` | Add a schema entry (params, e.g. a `boolean`), a CLI subparser in `python/spdk/cli/lvol.py` (pattern at `:13-36`; raid's at `python/spdk/cli/bdev.py:760-772`), and a doc section with `example_request` |

### P1.10 A per-store place for the flag, without a blobstore format change

- **lvs super blob xattrs** [src]. Create writes them: `spdk_blob_set_xattr(blob, "uuid", ...); spdk_blob_set_xattr(blob, "name", ...); spdk_blob_sync_md(blob, super_blob_set_cb, req);` (`lvol.c:548-552`). Load reads them while the super blob is open, before any lvol is opened (`lvs_read_uuid`, `lvol.c:320-374`; reads at `:338-361`). Runtime updates follow `spdk_lvs_rename`: open the super blob, `spdk_blob_set_xattr`, `spdk_blob_sync_md`, close (`lvol.c:794-816`). Xattrs are generic descriptors (`SPDK_MD_DESCRIPTOR_TYPE_XATTR`, `blobstore.h:275`), so older SPDK ignores an extra one [inf]. Because the flag is read **after** `spdk_bs_load` completes, the blobstore needs a setter (e.g. `spdk_bs_set_zero_on_alloc(bs, bool)`) called from `lvs_read_uuid`. Nothing does IO yet at that point, so a plain bool store is safe [inf]. The create path would write the xattr in `super_blob_init_cb`.
- **Per-lvol blob xattrs** ("name", "uuid", read in `load_next_lvol`, `lvol.c:252-277`) [src]. Same mechanism per lvol.
- **Super block** (`blobstore.h:411-441`, `#pragma pack(push, 1)` at `:262`) [src]. Byte offsets [inf, from the packed layout]:

  | Field | Offset |
  |---|---|
  | `signature[8]` | 0 |
  | `version` | 8 |
  | `length` | 12 |
  | `clean` | 16 |
  | `super_blob` (u64) | 20 |
  | `cluster_size` | 28 |
  | `used_page_mask_start` | 32 |
  | `used_page_mask_len` | 36 |
  | `used_cluster_mask_start` | 40 |
  | `used_cluster_mask_len` | 44 |
  | `md_start` | 48 |
  | `md_len` | 52 |
  | `bstype` (16 bytes) | 56 |
  | `used_blobid_mask_start` | 72 |
  | `used_blobid_mask_len` | 76 |
  | `size` (u64) | 80 |
  | `io_unit_size` | 88 |
  | `md_page_size` | 92 |
  | `uint8_t reserved[3996]` | 96 |
  | `crc` | 4092 |

  The struct is asserted to be `0x1000` bytes (`:442`). There is **no features or flags field**. `version` is `SPDK_BS_VERSION 3` (`:260`). Load rejects `version > SPDK_BS_VERSION` (`blobstore.c:1845-1848`). The CRC covers bytes 0..4091, reserved included: `spdk_crc32c_update(page, SPDK_BS_PAGE_SIZE - 4, crc)` (`:1441`). Mark-dirty, unload and grow read, modify and write the on-disk super block, so reserved bytes survive (`:2621-2623`, `:5975-5991`, `:10145-10147`). Init writes a zeroed block (`:4028-4029`). Using `reserved` would be a blobstore format extension that old versions carry but do not understand. Not recommended.
- **Blob `md_ro_flags`** [src]. The per-blob clear method already lives there: `SPDK_BLOB_CLEAR_METHOD (3ULL << 0)` (`blobstore.h:353-355`). Per the comment at `:373-376`, an unknown bit opens the blob md-read-only on older SPDK. That is a format change; not recommended.

### P1.11 Unit tests to copy

- **Own store with options:** `blob_thin_prov_write_count_io` (`test/unit/lib/blob/blob.c/blob_ut.c:4681-4834`) builds `spdk_bs_opts` via `spdk_bs_opts_init(&bs_opts, sizeof(bs_opts))`, calls `spdk_bs_init(dev, &bs_opts, ...)` with `poll_threads()`, and counts `g_dev_write_bytes` per write (`:4757-4770`). A zero-on-allocate test should expect `io_unit_size + cluster_sz + md pages`. Register it under `suite` (no fixture) in `main` (`:10566-10665`).
- **Proving zeros:** after init, `memset` the data area of `g_dev_buffer` (declared in `bs_dev_common.c:18`) to a non-zero pattern. Write one block into a thin blob, read the whole cluster, and expect zeros outside the written block. Without the patch the pattern shows through. Helpers: `ut_spdk_blob_opts_init` (`:149-154`), `ut_blob_create_and_open` (`:10407-10436`), `ut_blob_close_and_delete` (`:10438-10452`), `spdk_bs_alloc_io_channel`, `bs_io_unit_is_allocated`, `spdk_bs_free_cluster_count`.
- **Failure of the zeroing step (release on failure):** use `struct spdk_power_failure_thresholds thresholds = {}; thresholds.write_zero_threshold = 1; dev_set_power_failure_thresholds(thresholds); ... poll_threads(); dev_reset_power_failure_event();` (helpers `bs_dev_common.c:28-83`; pattern in `blobstore_clean_power_failure`, `blob_ut.c:7000-7056`). Expect `g_bserrno == -EIO`, `spdk_bs_free_cluster_count` back to its old value, and the cluster still unallocated. The CoW leak can be tested the same way with `write_threshold` under the copy configs.
- **Two-thread race:** `blob_thin_prov_rw` (`:4576-4679`) uses `set_thread(1)`, a second channel, then `set_thread(0)`, and asserts the transient `free_clusters - 2` and final `free_clusters - 1` (`:4637-4653`). Its exact byte count (`:4656-4661`) changes when the flag is on.
- **Inflate:** `blob_inflate` / `_blob_inflate` (`:1103-1205`), `_blob_inflate_rw` (`:5848-6128`).
- **Clone with an empty parent:** `blob_snapshot_rw` (`:5606-5722`), `blob_clone` (`:985-1101`).
- The 5 configs (`nocopy_noextent`, ..., `copy_extent`; `:10529-10544`) run every test with and without the extent table and device COPY.

---

## P2. A distinct no-space status

### P2.1 Where -ENOSPC comes from on the IO path

- [src] Only `bs_allocate_cluster` produces it on the IO path:
  - no free cluster: `/* No more free clusters. Cannot satisfy the request */ return -ENOSPC;` (`blobstore.c:184-188`);
  - no free md page for a **new extent page**: `bs_release_cluster(blob->bs, *cluster); return -ENOSPC;` (`:197-204`). The claimed cluster is released first.
- [src] `bs_allocate_and_copy_cluster` aborts only the triggering op. The check runs before the op is queued, so other queued ops are not affected: `bs_user_op_abort(op, rc);` (`:2952-2956`). The op's callback is the caller's: `lvol_op_comp` for an unsplit IO, `blob_request_submit_op_split_next` (`:3036-3037`) or `rw_iov_split_next` (`:3424-3427`) when the blobstore split it. Both pass the errno up unchanged.
- [src] **Not ENOSPC:** md-page exhaustion while growing a blob's **md chain** returns `-ENOMEM` (`blob_persist_generate_new_md`, `:2423-2429`). That error is then **reported as success**: `blob_persist_complete_cb` always calls `ctx->cb_fn(ctx->seq, ctx->cb_arg, 0)` (`:1883-1894`), and no IO set `seq->bserrno` [inf from `request.c:71-78`, `:297-304`]. Blob creation with no free md page returns `-ENOMEM` (`:6399-6403`). Neither of these is on the write path. The base device never returns ENOSPC through blob_bdev (`-EIO`, `blob_bdev.c:59-63`).

### P2.2 Today's mapping and the patch

- [src] `lvol_op_comp` (`vbdev_lvol.c:862-877`):
  ```c
  if (bserrno != 0) {
          if (bserrno == -ENOMEM) {
                  status = SPDK_BDEV_IO_STATUS_NOMEM;
          } else {
                  status = SPDK_BDEV_IO_STATUS_FAILED;
          }
  }
  spdk_bdev_io_complete(bdev_io, status);
  ```
- [src] The constants: `SPDK_NVME_SCT_GENERIC = 0x0` (`include/spdk/nvme_spec.h:1597`) and `SPDK_NVME_SC_CAPACITY_EXCEEDED = 0x81` (`:1651`). The signature is `void spdk_bdev_io_complete_nvme_status(struct spdk_bdev_io *bdev_io, uint32_t cdw0, int sct, int sc);` (`include/spdk/bdev_module.h:1397-1408`; `bdev.c:8316-8322`). It is exported (`lib/bdev/spdk_bdev.map:165`). `nvme_spec.h` is already included through `bdev_module.h` → `bdev.h:18`.
- [inf] Patch, before the generic branch:
  ```c
  if (bserrno == -ENOSPC) {
          spdk_bdev_io_complete_nvme_status(bdev_io, 0, SPDK_NVME_SCT_GENERIC,
                                            SPDK_NVME_SC_CAPACITY_EXCEEDED);
          return;
  }
  ```
- [src] Precedent: a non-NVMe module already completes with this status: `spdk_bdev_io_complete_nvme_status(bdev_io, 0, SPDK_NVME_SCT_GENERIC, SPDK_NVME_SC_CAPACITY_EXCEEDED);` (`module/bdev/kvmalloc/bdev_kvmalloc.c:194-196`).
- [src] `spdk_bdev_io_set_nvme_status` sets `SPDK_BDEV_IO_STATUS_NVME_ERROR` for anything other than success or aborted, and stores cdw0, sct and sc (`bdev.c:8296-8314`). `_bdev_io_handle_no_mem` requeues only `NOMEM` (`:1759-1766`), so this status is not retried inside SPDK.
- **Thread:** `lvol_op_comp` runs on the thread that submitted the bdev_io. The ENOSPC abort happens synchronously on T (step 4); md replies come back to `ctx->thread` (`:8983`) [src].
- [inf] The status cannot tell cluster exhaustion (cured by a grow) from extent-page md exhaustion (not cured by a grow): both are -ENOSPC from the same function. To separate them, `bs_allocate_cluster:203` would need another errno. That is a blobstore semantics change; P8(a)'s counter is the read-only alternative.

### P2.3 Propagation checks

**(a) The bdev-layer split.** [src] lvol registers `split_on_optimal_io_boundary = true` and `optimal_io_boundary = cluster size / blocklen` (`vbdev_lvol.c:1196-1197`). The boundary applies only to READ and WRITE: `bdev_io_should_split` calls `bdev_rw_should_split` for READ/WRITE, but uses only `max_unmap` for UNMAP and only `max_write_zeroes` for WRITE_ZEROES (`bdev.c:3192-3208`, `:3151-3179`). Registration sets `max_write_zeroes` only for bdevs **without** WRITE_ZEROES (`:8582-8590`), and lvol sets neither limit. So lvol UNMAP and WRITE_ZEROES are split **inside the blobstore** (`blob_request_submit_op_split`, `blobstore.c:3129-3166`), which stops at the first error and passes its errno to `lvol_op_comp` (`:3036-3037`). For split WRITEs, `bdev_io_split_done` copies a failed child's status **and its error union** to the parent:
```c
if (!success) {
        parent_io->internal.status = bdev_io->internal.status;
        parent_io->internal.error = bdev_io->internal.error;
```
(`bdev.c:3615-3621`). The error union holds `nvme.cdw0/sct/sc` (`bdev_module.h:1053-1076`). `parent_bdev_io_complete` keeps that status unless `rc != 0`, which only the accel-sequence path passes (`bdev.c:3576-3587`, `:3589-3604`). [inf] Children are submitted concurrently (`_bdev_rw_split`), so when several fail, the last failing child's status wins.

**(b) The NVMe-oF target.** [src] `nvmf_bdev_ctrlr_complete_cmd` (`lib/nvmf/ctrlr_bdev.c:70-104`) calls `spdk_bdev_io_get_nvme_status(bdev_io, &cdw0, &sct, &sc)` (`:95`), then sets `response->status.sc = sc; response->status.sct = sct;` (`:98-100`). For `NVME_ERROR`, `spdk_bdev_io_get_nvme_status` returns the stored sct and sc; for any other failure it returns `SPDK_NVME_SC_INTERNAL_DEVICE_ERROR` (`bdev.c:8342-8357`). Nothing depends on the bdev's module type. The completion is used for Write (`ctrlr_bdev.c:520-521`) and Write Zeroes (`:683-684`); DSM unmap uses the same getter (`nvmf_bdev_ctrlr_unmap_cpl`, `:739-764`). `_nvmf_request_complete` does not rewrite sct or sc. It only sets CRD when `dnr == 0` and ACRE is enabled (`lib/nvmf/ctrlr.c:5448-5495`, `:5484-5492`).

**(c) DNR.** [src] A bdev module **cannot** set DNR. The error union has only cdw0, sct and sc (`bdev_module.h:1055-1062`). `grep dnr lib/bdev include/spdk/bdev*.h` finds nothing. The target sets only sc and sct from a bdev completion (`ctrlr_bdev.c:98-100`), and the transports zero the response first (`lib/nvmf/tcp.c:459`, `lib/nvmf/rdma.c:1969`). Expectation confirmed.

**Host behaviour** [src, `linux-7.3:`]. Linux maps `NVME_SC_CAP_EXCEEDED` to `BLK_STS_NOSPC` (`drivers/nvme/host/core.c:286-292`). Without DNR, `nvme_decide_disposition` returns RETRY until `nvme_max_retries` (default 5, `core.c:72`, `:408-431`). It is not a path error, because `nvme_is_path_error` checks SCT 3 (`drivers/nvme/host/nvme.h:812-816`). So the host retries up to 5 times on the same path, spaced by CRDT1 if ACRE is on, and then fails with no-space. [src] SPDK's own NVMe initiator does not retry it: `CAPACITY_EXCEEDED` is in the no-retry list (`lib/nvme/nvme_qpair.c:590-604`). [src] For SCSI consumers (iSCSI, vhost-scsi), NVME_ERROR goes through `spdk_scsi_nvme_translate`, which maps Capacity Exceeded to CHECK CONDITION / MEDIUM ERROR (`lib/bdev/scsi_nvme.c:38-43`). Today FAILED gives ABORTED COMMAND (`bdev.c:8249-8254`). That is a behaviour change for them.

### P2.4 Every FAILED completion in vbdev_lvol.c

| Site | Line [src] | Can ENOSPC reach it? |
|---|---|---|
| `lvol_op_comp`, generic branch | `vbdev_lvol.c:872` | **Yes**, for WRITE (`lvol_write` → `spdk_blob_io_writev_ext`, `:940-956`) and **WRITE_ZEROES** (`lvol_write_zeroes`, `:909-919`) on unallocated clusters. Not for READ. Not for UNMAP: unmap never allocates, and its errors are -ENOMEM, -EIO or md errors (`blobstore.c:3275-3352`, `:9174-9210`) |
| `lvol_reset` | `:958-964` (`spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED)`) | No |
| `lvol_get_buf_cb` (buffer allocation failed) | `:966-975` | No |
| `vbdev_lvol_submit_request` default (unsupported type) | `:1005-1008` | No |
| `lvol_seek_data` / `lvol_seek_hole` | `:891-907` (always SUCCESS) | No |

### P2.5 Unit tests to copy

- **vbdev_lvol:** `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c` includes `bdev/lvol/vbdev_lvol.c` directly (`:11`) and links no bdev library (`mk/spdk.unittest.mk:28`: thread, trace, util, log, ut). It mocks `spdk_bdev_io_complete` to just set `bdev_io->internal.status` (`:668-671`). The P2 test needs:
  - a **mock `spdk_bdev_io_complete_nvme_status`** that sets `internal.status = SPDK_BDEV_IO_STATUS_NVME_ERROR` and `internal.error.nvme.sct/sc` (otherwise the test fails to link);
  - an errno knob (e.g. `g_blob_io_rc`) in the stubs `spdk_blob_io_writev_ext` / `spdk_blob_io_write_zeroes` (`:721-757`), which today always call `cb_fn(cb_arg, 0)`.
  - Copy `ut_lvol_read_write` (`:1732-1765`) and register it with `CU_ADD_TEST(suite, ...)` (`:2087-2109`).
- **blob level:** no unit test covers ENOSPC on a thin **write**. Templates that assert `-ENOSPC`: `blob_create` (`blob_ut.c:492-498`) and `blob_resize_test` (`:1281-1284`). New test: create a thick blob with `opts.num_clusters = spdk_bs_free_cluster_count(bs)`, then write into a thin blob and expect `g_bserrno == -ENOSPC`. For md pages: init with a tiny `bs_opts.num_md_pages` and write into many 512-cluster ranges.

---

## P3. The allocation window (second write acknowledged before the mapping is durable)

### P3.1 Where the mapping is published

- [src] **Cluster LBA:** `blob_insert_cluster` (`blobstore.c:159-174`): `if (*cluster_lba != 0) return -EEXIST; *cluster_lba = bs_cluster_to_lba(blob->bs, cluster); blob->active.num_allocated_clusters++;`. It is called:
  1. from `blob_insert_cluster_msg` **before** any md write (`:9109`, then `blob_write_extent_page` at `:9128` / `:9143`);
  2. from `bs_allocate_cluster(..., update_map=true)` (`:212-217`), only for thick `blob_resize` on the md thread, with IO frozen by `spdk_blob_resize` or before any IO (`bs_create_blob`).
- [src] **Extent page index:** `blob_insert_new_ep_cb` sets `*extent_page = ctx->extent_page;` after the extent-page write completes, **without checking `bserrno`**, then calls `blob_sync_md` (`:8986-8996`). Also `bs_allocate_cluster` with `update_map` (`:214-216`).
- [src] **Array replacement:** `blob_mark_clean` (`:575-639`, run on a successful persist, `:1904-1906`) moves `active.clusters` to `clean.clusters` and **allocates a fresh `active.clusters`** copy (`:594-602`, `:621-628`). It frees the previous `clean` array (`:615-617`). IO threads read `active.clusters` with no lock [src: `blobstore.h:597-605`]. [inf] A pointer an IO thread loaded stays valid for one more persist (it becomes `clean.clusters`). This is an implicit one-generation grace. Any pending marker kept inside the array is copied along.

### P3.2 Where the IO path decides "allocated"

- [src] `bs_blob_io_unit_to_lba` (`blobstore.h:587-606`): `lba = blob->active.clusters[io_unit >> shift]; if (lba == 0) return 0;`. `bs_io_unit_is_allocated` (`:644-656`) returns false for lba 0 and asserts the blob is thin. `blob_calculate_lba_and_lba_count` (`blobstore.c:2994-3009`) chooses the blob LBA or the back-device LBA. All of this is unlocked and runs on IO threads.
- [src] Callers: `blob_request_submit_op_single` (`:3214`; READ `:3217-3236`, WRITE/WRITE_ZEROES `:3237-3274`, UNMAP `:3275-3352`), `blob_request_submit_rw_iov` (`:3549`), seek `blob_find_io_unit` (`:6276-6290`, which calls `bs_io_unit_is_allocated`), and `blob_bs_dev` (a snapshot used as a back device: `blob_bs_is_zeroes` `blob_bs_dev.c:172-191`, `blob_bs_translate_lba` `:218-240`).

### P3.3 The per-channel `need_cluster_alloc` queue

- [src] It is checked only inside `bs_allocate_and_copy_cluster` (`:2896-2902`), which runs only for ops that saw "unallocated". Ops that see "allocated" never look at it. It is per channel, so other threads never see it. It holds the triggering op plus every later op on that thread that needed **any** allocation, of any lvol in the store (`:2974-2975`). It drains all at once (`:2690-2701`). `bs_channel_destroy` aborts leftovers with -EIO (`:3730-3734`).
- [src] One `new_cluster_page` per channel is handed to the md thread as the extent-page buffer: `ctx->new_cluster_page = ch->new_cluster_page;` (`:2921`); `blob_write_extent_page` memsets and writes it (`:9074-9075`, `:9088-9099`). [inf] Any change that allows two allocations in flight per channel needs a page per allocation.

### P3.4 The window

[src for the steps, inf for the conclusion]

| Time | Event |
|---|---|
| t0 | IO thread T claims cluster C for index n (step 4) |
| t1 | md thread publishes `active.clusters[n]` (`:9109`) |
| t1 to t2 | md thread: `bs_mark_dirty` (reads and rewrites the super block if `bs->clean`, `:2592-2624`), the extent-page write (`:9054-9056`), and for a new page `blob_sync_md` (chain pages, root page, zeroing old pages: `:2229-2261`, `:2198-2227`, `:2154-2196`). This may queue behind another persist of the same blob (`:2650-2655`) |
| t2 | reply to T; T re-executes its queued ops |

Between t1 and t2, a write to n from **any** thread, including T itself (it no longer takes the unallocated branch, so it bypasses `need_cluster_alloc`), goes straight to the base and can be acknowledged. Before t1, a write from another thread claims a second cluster. Its insert queues behind the first in `cluster_op_queue` (same extent table id, `:8915-8936`), fails with -EEXIST (`:9109-9112`), and is cleared and released (`:2805-2811`). Agrees with investigation C9 and issue 2144.

### P3.5 What must change

**(i) Publish only after the md writes succeed.** [inf, touchpoints src]

1. In `blob_insert_cluster_msg` (`:9102-9146`), keep the -EEXIST check but do not set `active.clusters[n]` at `:9109`.
2. The extent-page serializer reads `active.clusters`: `lba = blob->active.clusters[i];` (`blob_serialize_extent_page`, `:1267-1292`, read at `:1284`), called from `blob_write_extent_page` (`:9093`). It needs a way to include the pending (n, LBA), for example an override argument, so the page written to disk maps n while memory does not yet.
3. New extent page: check `bserrno` in `blob_insert_new_ep_cb` (`:8986-8996`) before publishing `*extent_page` and before `blob_sync_md`. The md chain of an extent-table blob holds only extent-page indexes (`blob_serialize_extent_table_entry`, `:1087-1136`), not cluster LBAs, so the chain sync needs no cluster override.
4. Legacy blobs (`use_extent_table == false`; lvol blobs use the extent table because `SET_FIELD(use_extent_table, true)` is the default at `:262` and lib/lvol does not override it): the cluster map lives in the md chain (`blob_serialize_extent_rle`, `:1171-1235`). The pending entry must be included in that serialization. Also, `_blob_cluster_op` does **not** serialize ops for these blobs (`:8910-8913`). With delayed publish, two inserts for the same n could both see 0 (a double mapping). They need serialization or the pending check of (ii).
5. Publish (`active.clusters[n] = lba`, `num_allocated_clusters++`) on success, **before** `blob_op_cluster_rm_and_trigger` (`:8940-8971`). The next queued op on the same extent page serializes from `active.clusters` and must see n.
6. Error propagation: a failed blob persist reports its error only to the first waiter. `blob_persist_complete_cb` passes `0` to everyone (`:1889`); only the owner of the IO-carrying sequence sees `seq->bserrno`. Non-IO failures (e.g. the -ENOMEM at `:2425-2429`) report success to everyone. An insert whose `blob_sync_md` joins another persist (`:2650-2655`) can therefore be told "success" after a failed write. A durable-ack guarantee needs `blob_persist_complete` to pass `bserrno` to every waiter.
7. Other writers of the same extent page that serialize `active.clusters` while an insert's write is in flight (resize-driven `blob_persist_write_extent_pages`, `:2453-2501`, reached from `blob_persist_start` `:2524-2538`; delete-snapshot `blob_write_extent_page(ctx->clone, ...)` `:8343-8373`) would write the page **without** n. Today n is already published, so they include it. With delayed publish, a rewrite landing after the insert's write would drop n on disk. Either make freeze wait for in-flight allocations (the 29555 approach as summarized in the investigation) or include pending entries in every extent-page serialization.

**(ii) Make writes to a cluster in flight wait instead of claiming a second one.** [inf]

- Same thread: with (i), later writes to n see unallocated, reach `bs_allocate_and_copy_cluster`, and queue on `need_cluster_alloc` (`:2896-2902`). That already works.
- Other threads: a cross-thread "pending" registry is needed. Two shapes:
  - **(A) A sentinel in `active.clusters[n]`**, set at claim time. Every reader in P3.6 must handle it.
  - **(B) A separate per-blob pending set plus a waiter list**, protected by `bs->used_lock`. The claim already happens under that lock (`:2948-2951`). Check the pending set before claiming; park the op with its channel; at completion clear it and wake each waiter with `spdk_thread_send_msg` to its thread, then `bs_user_op_execute` or `bs_user_op_abort`. Re-check `active.clusters[n]` under the lock, because the unlocked read at `bs_blob_io_unit_to_lba` can be stale. B confines the change to the allocate path, the publish path, freeze, and the extent-page serializers.
- `blob_freeze_io` (`:526-548`) only bumps `frozen_refcnt` and runs a `spdk_for_each_channel` barrier (`blob_io_sync`, `:487-491`). It does **not** wait for in-flight allocations (snapshot `:6870`, resize `:8067`, delete-snapshot). Under (B) freeze must wait until the blob's pending set is empty.

### P3.6 Every reader of the mapping that must tolerate a pending state

[src for the locations; whether each needs work is inf]

| Reader | Location | Pending handling needed |
|---|---|---|
| IO allocated decision | `blobstore.h:587-606`, `:644-656`; `blobstore.c:2994-3009` | Reads: treat pending as unallocated (read the back device; nothing was acknowledged yet). Writes and write-zeroes: wait (ii). Under (A), `bs_io_unit_is_allocated` asserts thin when lba is 0 (`:651`) |
| Reads (op and iov) | `:3217-3236`, `:3551-3567` | as above |
| Write / write-zeroes | `:3237-3274`, `:3568-3596` | wait |
| Unmap release | `:3284-3331` (`is_allocated` and whole cluster), `blob_free_cluster_msg` reads the mapping (`:9180`) and `bs_lba_to_cluster` asserts alignment (`blobstore.h:526-532`) | Must not free a pending cluster. Treating it as unallocated makes the unmap a no-op, which is acceptable because the IOs were concurrent |
| Seek data / hole | `blob_find_io_unit` `:6276-6290` (used by `lvol_seek_*`, `vbdev_lvol.c:891-907`) | treat as unallocated |
| Snapshot | `bs_snapshot_swap_cluster_maps` `:6641-6659` (called at `:6842` after freeze `:6870`) | No pending entry may move into the read-only snapshot. Freeze must wait. This is also the md-page-0 race: `assert(ctx->extent_page != 0);` (`:9126`) and, in release builds, an extent-page write to md page 0 |
| Resize | `blob_resize` shrink accounting `:2369-2374`; `blob_persist_clear_clusters(_cpl)` releases truncated entries via `bs_lba_to_cluster(bs, blob->active.clusters[i])` (`:2012-2018`, `:2078-2113`); resize-driven extent-page rewrites `:2453-2501` | wait in freeze; never interpret a sentinel as an LBA |
| Inflate | `bs_cluster_needs_allocation` (`:7178`, `:7193`), `bs_inflate_blob_done` clears the thin flag (`:7141`) | A pending cluster that later fails would leave a hole in a now-thick blob, and `bs_io_unit_is_allocated` asserts thin. Wait, or count pending as needing allocation |
| Delete snapshot (merge into clone) | `:8270-8284` (`clone == snapshot` comparison), `:8392-8402` (`if (ctx->clone->active.clusters[i] == 0)`), `:8343-8373` (rewrites clone extent pages) | wait in freeze |
| Blob persist / close / sync | serializers `:1087-1292`; `blob_persist` `:2627-2659`; `spdk_blob_close` `:9283-9315` | Never serialize a sentinel. Only the insert's own write includes the pending entry |
| `blob_mark_clean` | `:575-639` | copies the array (fine either way) |
| Allocated-cluster counter | `blob_insert_cluster` `:171`; `spdk_blob_get_num_allocated_clusters` `:6268-6274` (shown by `bdev_lvol_get_lvols`, `vbdev_lvol_rpc.c:894-895`) | increment at publish |
| Md page 0 guard | `:9122-9129` | unchanged by (i); needs the freeze wait |
| Shallow copy, snapshot as back device | `:7457`; `blob_bs_dev.c:172-240` | read-only blobs, so never pending |

### P3.7 Error paths today

- [src] `blob_insert_cluster_cpl` on a non-EEXIST error calls `blob_insert_cluster_revert` (`:2814`). That releases the cluster and md page **bits** but leaves `active.clusters[n]` published at `:9109`. [inf] Later writes go to a freed cluster (investigation C3). Further, for a new extent page whose index `blob_insert_new_ep_cb` already published (`:8992-8993`), the revert releases that md page (`:2751-2753`) while `active.extent_pages[i]` still points to it. The next allocation in that range then does not claim a page, and `blob_write_extent_page` asserts `spdk_bit_array_get(blob->bs->used_md_pages, extent) == true` (`:9097`). In release builds it writes into a free md page. Publishing after success (i) removes both.

### P3.8 Unit tests to copy

- **Exact interleavings:** `blob_thin_prov_update_extpage_ordered` (`blob_ut.c:5356-5435`) steps threads with `poll_thread(1)` and `poll_thread_times(0, 2)` and inspects `blob->cluster_op_queue` (`:5397-5424`). `blob_thin_prov_unmap_update_extpage_ordered` (`:5279-5354`) inspects `bs_channel->pending_free_cluster`. In `bs_dev_common.c`, device completions are messages on the submitting thread (`:106-118`, `:151`, `:183`), so the md thread can be stopped after it published n but before the extent-page write completes. Then submit a second write to n on thread 1 and assert that its data has not reached `g_dev_buffer` and its callback has not fired. That fails on stock and passes with P3.
- **Cross-thread allocation:** `blob_thin_prov_alloc_extpage_concurrently` (`:5437-5507`) and `blob_thin_prov_rw` (`:4576-4679`).
- **Freeze mid-operation:** `blob_snapshot_freeze_io` (`:911-983`) uses `poll_thread_times(0, 5)` to stop inside snapshot creation.
- **Crash and recovery:** `ut_bs_dirty_load` (`:258-275`) after a failure injected with `dev_set_power_failure_thresholds`.
- Threads: `allocate_threads(2); set_thread(0);` in `main` (`:10668-10669`).

---

## P4. A growth reserve

### P4.1 Layout at init

[src] `spdk_bs_init` (`blobstore.c:5601-5809`):
- `bs->md_len = opts.num_md_pages` (`:5650-5660`; `SPDK_BLOB_OPTS_NUM_MD_PAGES` (UINT32_MAX) means "1 per cluster").
- Super block at page 0; used-page mask at page 1 with `used_page_mask_len = ceil((sizeof(struct spdk_bs_md_mask) + ceil(md_len/8)) / md_page_size)` (`:5709-5713`).
- Used-cluster mask: `used_cluster_mask_start = num_md_pages; used_cluster_mask_len = ceil((5 + ceil(total_clusters/8)) / md_page_size)` (`:5718-5721`).
- The **gap**:
  ```c
  max_used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
                              spdk_divide_round_up(bs->md_len, 8), ctx->super->md_page_size);
  max_used_cluster_mask_len = spdk_max(max_used_cluster_mask_len, ctx->super->used_cluster_mask_len);
  num_md_pages += max_used_cluster_mask_len;
  ```
  (`:5722-5731`). Then `used_blobid_mask_start = num_md_pages` (`:5736`), `md_start` (`:5743`), the md region (`:5744-5745`).
- Check: `if (num_md_clusters > bs->total_clusters)` fails with **-ENOMEM** (`:5753-5764`). Md clusters are claimed (`:5766-5771`). The whole md area, the reserve included, is written with zeros (`:5790`).
- [src] `sizeof(struct spdk_bs_md_mask)` is **5 bytes**: `uint8_t type; uint32_t length; uint8_t mask[0];` inside `#pragma pack(push, 1)` (`blobstore.h:262`, `:268-272`). `md_page_size = max(phys_blocklen, 4096, opts.md_page_size)` (`blobstore.c:4004-4005`).

### P4.2 The grow checks: both use the on-disk gap

- **Online** [src]: `bdev_lvol_grow_lvstore` → `spdk_bdev_update_bs_blockcnt` + `spdk_lvs_grow_live` (`vbdev_lvol_rpc.c:1011-1012`) → `spdk_bs_grow_live` (`lvol.c:1744-1763`; `blobstore.c:10106-10148`, asserts the md thread at `:10113`) → `bs_grow_live_load_super_cpl` (`:10041-10104`):
  ```c
  used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
                          spdk_divide_round_up(total_clusters, 8), ctx->super->md_page_size);
  max_used_cluster_mask = ctx->super->used_blobid_mask_start - ctx->super->used_cluster_mask_start;
  ...
  if (dev_size < ctx->super->size || total_clusters < spdk_bit_pool_capacity(...) ||
      used_cluster_mask_len > max_used_cluster_mask) {  /* -ENOSPC */
  ```
  (`:10061-10085`). On success it writes the super block (`clean=0`, new size and mask length, `:10100-10103`) and swaps the bit pool (`:9993-10039`).
- **Offline** [src]: `spdk_bs_grow` (`:10150-10209`) → `bs_grow_load_super_cpl` (`:9953-9968`) → `bs_load_try_to_grow` (`:9915-9951`) computes the same `max_used_cluster_mask` (`:9926`). With no room it continues silently: "No grow" (`:9927-9932`). An unclean store fails with -EIO (`:9849-9852`). Its only caller is `spdk_lvs_grow` (`lvol.c:1765-1801`), and no module calls that.
- [inf] So a larger gap written at init is honoured by both, **with no on-disk format change**. Nothing validates the layout on load (the only uses of the mask-start fields are reads at `:4138`, `:4162`, `:4195`, `:4490`, `:4538`, `:4558`, `:9909`, `:9947`, plus the two gap computations). Older SPDK versions also honour it.

### P4.3 The reported limit is computed differently (needs a fix)

- [src] `spdk_bs_get_max_growable_size` (`:6188-6204`) uses **only `md_len`**:
  ```c
  max_used_cluster_mask = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
                          spdk_divide_round_up(bs->md_len, 8), spdk_bs_get_page_size(bs));
  max_number_of_clusters = ((max_used_cluster_mask * spdk_bs_get_page_size(bs)) - sizeof(struct spdk_bs_md_mask)) * 8;
  ```
  It ignores the `spdk_max` with the cluster-based length and the actual on-disk gap. `bdev_lvol_get_lvstores` prints it as `max_growable_size` (`vbdev_lvol_rpc.c:820`).
- [inf] For ratio ≥ 100, `md_len ≥ C0`, so it is correct. For **ratio < 100** it under-reports and can be below the current size. Example: 1 TiB at 4 MiB clusters (C0 = 262,144), ratio 10, so md_len = 26,214. Reported: ceil((5 + 3,277)/4096) = 1 page, so 32,728 clusters ≈ 128 GiB. Actual gap: max(1, ceil((5 + 32,768)/4096) = 9) = 9 pages, so 294,872 clusters ≈ 1.125 TiB. With a reserve option the misreport gets worse.
- [inf] Fix: keep the gap in memory. Add a field to `struct spdk_blob_store` (e.g. `max_used_cluster_mask_len`, in pages). Set it in `spdk_bs_init` (`:5731`), in `bs_parse_super` (`:5015-5049`, from `super->used_blobid_mask_start - super->used_cluster_mask_start`) and in `bs_load_grow_continue` (`:9815-9856`). Then `spdk_bs_get_max_growable_size` returns `((gap * md_page_size) - 5) * 8 * cluster_sz`.

### P4.4 The formula, exactly

- [inf, from `:5719-5731`, `:10063-10066`, `blobstore.h:268-272`] With P = `md_page_size` (4096 by default):
  - pages for N clusters: G(N) = ceil((5 + ceil(N/8)) / P);
  - largest N for a gap of G pages: N_max(G) = 8 × (G × P − 5).
- Examples at P = 4096:

  | G (pages) | N_max (clusters) | Comment |
  |---|---|---|
  | 1 | 32,728 | |
  | 2 | 65,496 | |
  | 9 | 294,872 | 1 TiB at 4 MiB, ratio 100 |
  | 33 | 1,081,304 | 1 TiB at 1 MiB, ratio 100 |
  | 65 | 2,129,880 | |

  The investigation's table and the doc example agree: 31 clusters at 4 MiB with `"max_growable_size": 137271181312` = 32,728 × 4 MiB (`doc/jsonrpc.md.jinja2:7721-7737`).
- [inf] Reserve option for a stated maximum M clusters: `max_used_cluster_mask_len = max(G(md_len), G(total_clusters), G(M))`. It costs G(M) − G(C0) extra md pages: about 64 KiB for M = 2^21 clusters at P = 4096. Those pages are zeroed at init but not written at unload: `bs_write_used_clusters` writes only `used_cluster_mask_len` pages (`:4109-4141`).

### P4.5 What the option needs

[inf, with the existing code as src]

| Layer | Edit |
|---|---|
| `spdk_bs_opts` | Append e.g. `uint64_t max_growable_clusters;` (0 = today's behaviour). Same ABI steps as P1.9: both static asserts, `spdk_bs_opts_init`, `bs_opts_copy` |
| `spdk_bs_init` | `:5722-5731`: add `G(opts.max_growable_clusters)` to the `spdk_max`. Validate: ≤ UINT32_MAX (`spdk_bit_pool_create(uint32_t num_bits)`, `include/spdk/bit_pool.h:40`; `mask->length` is `uint32_t`, `blobstore.h:270`); ≥ current clusters (or take the max); the `:5753-5764` check catches a reserve that does not fit (consider an error other than -ENOMEM) |
| `struct spdk_blob_store` + getter | P4.3 |
| `spdk_lvs_opts` | Append a field (clusters, or bytes converted with `spdk_divide_round_up(size, cluster_sz)`). Update both asserts, `lvs_opts_copy`, `spdk_lvs_opts_init` |
| `setup_lvs_opts` | Copy it into `bs_opts` (and pass `&lvs_opts`, see P1.9). `total_clusters` is known at `lvol.c:709` for validation |
| vbdev_lvol | `vbdev_lvs_create_ext` (`vbdev_lvol.c:212-298`; declared in `vbdev_lvol.h:34-36`; callers `vbdev_lvol.c:307` and `vbdev_lvol_rpc.c:100`; the UT uses `vbdev_lvs_create`) gets a new parameter or an `_ext2`. Validate next to the md_page_size checks (`:255-264`) |
| RPC | `schema/schema.yaml` `bdev_lvol_create_lvstore` params (`:4424-4450`): add e.g. `max_growable_size` (uint64, bytes, matching the get_lvstores output name) or a cluster count. The generated `rpc_bdev_lvol_create_lvstore_ctx` gains the field; pass `req.<field>` at `vbdev_lvol_rpc.c:100-103` |
| CLI | `python/spdk/cli/lvol.py:13-36`: add an argparse option with `dest` equal to the schema name and `type=int`, and the kwarg. The genrpc lint checks the names and types |
| Doc | `doc/jsonrpc.md.jinja2:7633-7648` says growth needs a higher ratio; update it |

### P4.6 Unit tests to copy

- **blob:** `bs_grow_live_size` / `bs_grow_live` (`blob_ut.c:3104-3200`), `bs_grow_live_no_space` (`:3202-3291`, which uses `spdk_bs_get_max_growable_size(bs) + spdk_bs_get_cluster_size(bs)` to provoke -ENOSPC at `:3251-3255`), `bs_test_grow` (offline, `:3293-3369`), `bs_load_after_failed_grow` (`:2730`). They read the super block and mask straight from `g_dev_buffer` (`memcpy(&super_block, g_dev_buffer, ...)`; mask at `super_block.used_cluster_mask_start * g_phys_blocklen`). They set `opts.clear_method = BS_CLEAR_WITH_NONE` when `dev->blockcnt` exceeds `g_dev_buffer`. New tests:
  1. init with the reserve, then grow live past 32,728 clusters, expect success;
  2. assert `spdk_bs_get_max_growable_size` equals N_max(gap);
  3. the same at ratio 10 (num_md_pages small) **without** a reserve, to pin the P4.3 getter fix.
- **lvol:** `lvs_init_opts_success` (`test/unit/lib/lvol/lvol.c/lvol_ut.c:752-777`). The stub `spdk_bs_init` copies the opts: `memcpy(&bs->bs_opts, o, sizeof(struct spdk_bs_opts));` (`:350-368`, at `:365`), so tests assert `dev.bs->bs_opts.<field>`. The `spdk_bs_load` stub ignores opts (`:167-179`); extend it to test load plumbing.
- **vbdev_lvol:** `ut_lvs_init` (`vbdev_lvol_ut.c:1601`). The UT mocks `spdk_lvs_init` and `spdk_lvs_load_ext` (`:401-406`, `:471-...`) and has its own `spdk_lvs_opts_init` (`:461-468`); capture the opts there.

---

## P8. Small items

### P8(a) A used/total metadata-page counter in `bdev_lvol_get_lvstores`

- [src] The used set is `bs->used_md_pages`, a `spdk_bit_array` "Protected by used_lock" (`blobstore.h:170`). The total is `bs->md_len` (`:160`). Bits change from IO threads (`bs_allocate_cluster` claims extent-page md pages under `used_lock`, `:197-206`) and from the md thread (`bs_claim_md_page` / `bs_release_md_page` assert the lock, `:107-125`). Recovery and clean load set bits directly (`:4521-4527`, `:4869`).
- [src] Counting cheaply: `spdk_bit_array_count_set()` is a popcount over 64-bit words (`lib/util/bit_array.c:264-280`). A million pages is 16,384 words. The unit tests already use `spdk_bit_array_count_clear(bs->used_md_pages)` (`blob_ut.c:5449`, `:5458`, `:5488`, `:5498`). [inf] Count on demand under `spdk_spin_lock(&bs->used_lock)`. A running counter would have to be kept right in at least four places.
- [inf] New public getters in `lib/blob` (e.g. `spdk_bs_get_md_page_count(bs)` returning `md_len`, and `spdk_bs_used_md_page_count(bs)`). Add them to `lib/blob/spdk_blob.map` (`:16-18` neighbours) and declare them in `include/spdk/blob.h` (`:444-490` neighbours). Consider bumping `SO_MINOR` in `lib/blob/Makefile:9-10`.
- [src] JSON is written in `rpc_dump_lvol_store_info` (`vbdev_lvol_rpc.c:802-823`) with `spdk_json_write_named_uint64(w, "...", ...)` lines. The RPC runs on the app thread. The schema entry for `bdev_lvol_get_lvstores` (`schema/schema.yaml:4463-4471`) has no result section, so new result fields need no schema change. The doc example (`doc/jsonrpc.md.jinja2:7719-7737`) can be extended. `vbdev_lvol_rpc.c` has no unit test; `vbdev_lvol_ut.c` does not include it.

### P8(b) The 32-bit multiplication in `setup_lvs_opts`

- [src] `lib/lvol/lvol.c:670`: `bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;`. The types:
  - `num_md_pages_per_cluster_ratio` is `uint32_t` (`include/spdk/lvol.h:57`);
  - `total_clusters` is a `uint32_t` parameter (`lvol.c:663`), computed as `uint32_t total_clusters = bs_dev->blockcnt / (lvs_opts.cluster_sz / bs_dev->blocklen);` (`:709`; u64 truncated to u32);
  - `num_md_pages` is `uint32_t` (`include/spdk/blob.h:275`).
  - The product is computed in `unsigned int` and wraps modulo 2^32 [inf, C arithmetic rules].
- [inf] Thresholds:

  | Ratio | Wraps above (clusters) | At 1 MiB clusters | At 4 MiB clusters |
  |---|---|---|---|
  | 100 | 42,949,672 | 40.96 TiB | 163.84 TiB |
  | 800 | 5,368,709 | 5.12 TiB | 20.48 TiB |
  | 10 | 429,496,729 | | |

  Example: ratio 800 and 6,000,000 clusters gives (4.8e9 mod 2^32)/100 = 5,050,327 pages instead of 48,000,000. That is silent; nothing fails.
- [inf] Fix: compute in `uint64_t`, then refuse or clamp values ≥ `UINT32_MAX`. `UINT32_MAX` is the "default" sentinel `SPDK_BLOB_OPTS_NUM_MD_PAGES` (`blobstore.h:25`, used at `blobstore.c:5650`), so a clamp must stop below it, or better return `-EINVAL` from `spdk_lvs_init` before `setup_lvs_opts`, which returns void. A result of 0 is already rejected later by `bs_opts_verify` (`blobstore.c:3924-3928`).
- [inf] Test: copy `lvs_init_opts_success` (`lvol_ut.c:752-777`). Set `dev.bs_dev.blockcnt` large; the `spdk_bs_init` stub does no IO, so no buffer is needed. Set ratio 800 and assert `dev.bs->bs_opts.num_md_pages` equals the 64-bit result (or that init fails).

---

## Cross-cutting notes for the implementer

- [src] Three ABI-checked option structs get new fields: `spdk_bs_opts` (88), `spdk_lvs_opts` (92) and possibly a new vbdev_lvol opts struct. Each packed struct has its size asserted twice. SO versions: `lib/blob/Makefile:9` `SO_VER := 14`, `lib/lvol/Makefile:9` `13`, `module/bdev/lvol/Makefile:9` `8`.
- [src] Each new RPC or parameter needs four things to pass `scripts/genrpc.py` (`:79-276`): the schema entry, the C handler named `rpc_<name>`, the CLI subparser, and the doc `example_request`.
- [inf] Recommended order: P8(b) and P2 (independent, tiny); P4 (getter fix plus option); P1 (plus the revert fixes); P3 last. P1 should be rebased onto P3 so that "zero, then persist mapping, then data" is kept.

---

## Where the code disagrees with the investigation

1. **`max_growable_size` is not the real limit for ratio < 100.** Topic 02 ("Growth") says the limit "is reported as `max_growable_size`" and gives the limit as the larger of the md-based and cluster-based bitmap sizes. The grow checks do use the on-disk gap (`blobstore.c:9926`, `:10066`), so the limit formula is right. But `spdk_bs_get_max_growable_size` uses only `md_len` (`:6196-6201`). For a 1 TiB, 4 MiB, ratio-10 store it reports about 128 GiB, below the store's own size, while the real limit is about 1.125 TiB (P4.3). The investigation's plan of ratio near 10 plus a reserve needs this getter fixed in the same patch. Neither the investigation's 60-70 line estimate nor its "no format change" statement covers it, although the fix needs no format change.
2. **The bdev layer splits only READ and WRITE at cluster boundaries.** Topic 02 says "The bdev layer splits IO to an lvol at cluster boundaries." WRITE_ZEROES and UNMAP to an lvol are not split by the bdev layer. They are split inside the blobstore (`bdev.c:3192-3208`, `:3151-3179`; `blobstore.c:3129-3166`). For P2 this does not matter: the errno reaches `lvol_op_comp` either way, and for split writes the child's NVMe status is copied to the parent (`bdev.c:3615-3617`).
3. **Metadata-page exhaustion is not always "the same no-space error".** C2/C4 and topic 02 say running out of md pages "returns the same no-space error as a full store". That holds only for a **new extent page** (`bs_allocate_cluster`, `:197-204`). When a blob's md **chain** needs another page, the code returns `-ENOMEM` (`:2425-2429`), and that is reported to the waiter as **success** (`:1889`). Blob creation with no free page returns `-ENOMEM` (`:6399-6403`). A host write can therefore succeed while the blob's metadata silently stays unsaved.
4. **The missing release is worse than stated (C1).** Confirmed: `blob_write_copy_cpl` does not release (`:2826-2830`). Not stated: the same leak exists on the CoW read failure (`:2843-2846`). The md page claimed for a new extent page leaks when `bs_sequence_start_blob` fails (`:2963-2972`). And any allocation failure aborts **every** op queued on that thread's channel, including writes to other lvols of the store (`:2693-2701`). The leak survives clean restarts, because unload writes the in-memory bit pool (`:4131-4133`).
5. **The revert after a failed md write is worse than "frees the cluster bit but leaves the mapping" (topic 02, C3).** For a new extent page, `blob_insert_new_ep_cb` publishes the page index without checking the write result (`:8986-8996`). A later failure makes the revert release that md page (`:2751-2753`) while `active.extent_pages[i]` still points at it. The next allocation in that range writes an extent page into a free md page; debug builds assert at `:9097` (P3.7).
6. **"Capacity Exceeded, which Linux maps to its no-space error" (C4) is true only after retries.** The status cannot carry DNR from a bdev module (P2.3c), so a Linux 7.3 host retries it up to `nvme_max_retries` (5) times on the same path before it returns `BLK_STS_NOSPC` (`linux-7.3:drivers/nvme/host/core.c:72`, `:286-292`, `:408-431`). A further side effect not mentioned: SCSI consumers of the lvol change from ABORTED COMMAND to MEDIUM ERROR sense (`lib/bdev/scsi_nvme.c:38-43`).
7. **`setup_lvs_opts` reads the caller's raw options.** C9-other cites `lvol.c:663-670` for the 32-bit product. That line is confirmed. But `spdk_lvs_init` passes the unvalidated `o` instead of its `opts_size`-checked copy `lvs_opts` (`:717`), so any new `spdk_lvs_opts` field read there must come from `lvs_opts`. Also, `spdk_lvs_opts_init` has no size parameter and memsets the whole struct (`:618`), so growing `spdk_lvs_opts` is an ABI break for old callers despite the `opts_size` field.
8. **Additional facts, no conflict:**
   - The write-zeroes double zeroing (topic 02) is confirmed (`:3237-3274`).
   - "The patch does not cover thick lvols" is confirmed (`blob_resize`, `:2355-2367`). Note that `bdev_lvol_create` makes thick lvols by default.
   - Allocations one at a time per thread per lvstore is confirmed (`:2896-2902`; `lvol.c:1639-1643`).
   - The grow check takes the reserve from the super block, and no format change is needed: confirmed (P4.2).
   - Both grows honour the reserve: confirmed. The offline grow has no RPC and no module caller.
   - The 32-bit wrap thresholds match.
   - `lvol_op_comp` flattens everything but -ENOMEM: confirmed (`vbdev_lvol.c:868-874`).
   - The window mechanism of C9 is confirmed in every step (P3.4), including that the same thread's second write bypasses `need_cluster_alloc` once the mapping is published.
   - Freeze does not wait for in-flight allocations: confirmed (`:526-548`).
