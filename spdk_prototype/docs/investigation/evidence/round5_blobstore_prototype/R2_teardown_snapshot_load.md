# R2: teardown (P5), snapshot race guard (P6), load and unload RPCs (P7): a code map of SPDK 26.09.0

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Tree | `spdk-26.09` (`VERSION` = 26.09.0). All paths below are relative to it. |
| Method | Code reading only. Nothing was built or run. No file in the tree was changed. |
| Tags | **[read]**: read in the tree at the cited lines. **[inferred]**: follows from code that was read, with a reasoning step; not run. **[patch-text]**: from Gerrit 29555 PS3 as fetched by R3 into `blobstore/docs/upstream/29555-ps3.patch`; that change is not in the tree. |
| Line numbers | The investigation's line numbers match this tree: blobstore.c 545, 5895-5902, 5937-5939, 6925-6930, 8364-8369, 9122-9129; lvol.c 989-994; vbdev_lvol.c 430-433; blob_ut.c 3448-3458 [read]. |
| Related reports | R1 (allocation path, options plumbing), R3 (upstream patches incl. 29555), R4 (build, test tooling, error/delay bdevs). |

## 0. The findings that matter most

1. **On an IO error, `spdk_blob_close` frees the blob anyway, and lib/lvol then holds a dangling pointer.** `blob_persist_complete_cb` always calls back with 0 (`blobstore.c:1889`), so `blob_close_cpl` takes its success branch and frees the blob (`9244-9258`). The -EIO reaches the caller only through `seq->bserrno` (`request.c:72-78, 297-304`). `lvol_close_blob_cb` then skips `ref_count--` and `lvol->blob = NULL` (`lvol.c:989-995`). So the lvol stays counted as open and points at freed memory. A retried close would be a use-after-free, and so would `bdev_lvol_get_lvols` with no arguments (`vbdev_lvol_rpc.c:905-917`). [read + inferred]
2. **Only lib/lvol's `ref_count` blocks the unload** (`vbdev_lvol.c:430-433` via `407-418`). `spdk_bs_unload` would not block it: the blob is no longer in `open_blobs`. This is why `bs_unload_hotremove` gets -EIO from the unload rather than -EBUSY (`blob_ut.c:3448-3458`). [read]
3. **The blob is dirty at close in fewer cases than the investigation says.** `blob_persist_generate_new_md` sets `state = SPDK_BLOB_STATE_CLEAN` before it writes the page chain (`blobstore.c:2449`). In steady state (`bs->clean == 0`), a failed write of the metadata page chain therefore leaves the blob CLEAN. Its later close does no IO and succeeds. That covers a first write into a fresh 512-cluster range and a snapshot. The blob stays dirty in four cases: (i) the failure hits `bs_mark_dirty`, which writes only while `bs->clean == 1`, that is, before the store's first successful metadata write since this load (`5026`, `2554`, `2598-2602`); (ii) the extent-page phase of a resize fails (`2489`); (iii) -ENOMEM occurs before page generation; (iv) a change was made in memory and not yet synced. With 29555 applied, a failed write of a new extent page no longer marks the blob dirty, even in case (i) [patch-text]. Section 2.3 has the details.
4. **When an unload fails with an error other than -EIO, the store is not left "loaded"; it is orphaned.** lib/lvol frees the lvol structs and the lvs before it knows the blobstore result (`lvol.c:893-897, 909-910`), and vbdev frees the `lvs_bdev` (`vbdev_lvol.c:358-375`). The blobstore stays allocated, still holding the base descriptor and claim, and no handle is left to retry with. [read + inferred]
5. **A hot-remove of the base while a load runs is silently dropped.** This applies to examine loads and to any new load RPC. The event handler finds no `lvs_bdev`, because one is inserted only after the load and the claim (`vbdev_lvol.c:143-153`, `1705`). The base's unregister then waits for ever on the store's descriptor. [read + inferred]
6. **`bdev_lvol_create_lvstore` has a claim-failure bug; do not copy that path.** It calls `bs_dev->destroy()` while the blobstore built on that device is still alive (`vbdev_lvol.c:184-189`). The examine path does it correctly, with an unload (`1686-1691`). [read]
7. **A new RPC in 26.09 touches more files than C code.** RPC decoders and the Python client come from `schema/schema.yaml`. `scripts/genrpc.py` lints C, CLI and docs on every build (`include/Makefile:30-33`). A new RPC therefore needs a schema entry, a CLI parser in `python/spdk/cli/lvol.py` and an `example_request` in `doc/jsonrpc.md.jinja2`, or `private: true` in the schema. [read]
8. **29555 PS3 implements the per-channel freeze wait described in section 3.8**: it waits on the head of `need_cluster_alloc` and resumes from the allocation completion and from channel destroy. It also adds an md-page-0 guard. Its wait does not cover unmap frees in flight (`pending_free_cluster`); that gap is narrow and inferred. [patch-text + inferred]
9. **The blobstore already has `force_recover`** (`include/spdk/blob.h:307`, used at `blobstore.c:5074`). It is not passed through `spdk_lvs_opts` (`include/spdk/lvol.h`, `lvol.c:463-470`). Exposing it on a load RPC is a cheap guard against a stale clean flag. [read]

---

## 1. Shared background

### 1.1 Threads
- The blobstore's metadata thread is the thread that loads or initializes it: `bs->md_thread = spdk_get_thread();` (`blobstore.c:4040`, in `bs_alloc`) [read]. Metadata operations assert that thread: `assert(spdk_get_thread() == blob->bs->md_thread);` (`blobstore.c:86-91`) [read].
- lvol load runs from examine, and examine runs on the app thread. `spdk_bdev_examine` asserts it (`lib/bdev/bdev.c:843`), and so does `spdk_bdev_register`, which runs examine for a new bdev (`bdev.c:9461`). lvol creation from an RPC also runs on the app thread. So every lvol store's metadata thread is the app thread. [read + inferred]
- `spdk_bdev_register` and `spdk_bdev_unregister` assert the app thread (`bdev.c:9461`, `8799`). `spdk_bdev_close` asserts the thread that opened the descriptor: `assert(desc->thread == spdk_get_thread());` (`bdev.c:9419`) [read].
- Bdev events (REMOVE, RESIZE) arrive by message on the thread that opened the descriptor (`bdev.c:5746-5778`, `event_notify`/`_event_notify`) [read]. For an lvol store's base, that thread is the app thread [inferred].

### 1.2 How base IO errors reach the blobstore
- `bdev_blob_io_complete` maps every failed completion to -EIO: `bserrno = -EIO;` (`module/blob/bdev/blob_bdev.c:54-65`) [read].
- A submission error other than -ENOMEM is passed through as is: `cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, rc);` (`blob_bdev.c:119-121`, and the same in the write and writev variants). -EINVAL from an out-of-range LBA is one example [read]. So an IO-path error is "usually -EIO, not always" [inferred].

### 1.3 What a normal unload writes, and how the claim is released (answers question (a))
| Step | Code | Quote |
|---|---|---|
| deferral while esnap channels are being destroyed | `blobstore.c:6006-6024` | `bs->esnap_unload_cb_fn = cb_fn;` |
| refuse if a blob is still open | `blobstore.c:6026-6030` | `SPDK_ERRLOG("Blobstore still has open blobs\n"); cb_fn(cb_arg, -EBUSY);` |
| read super block | `blobstore.c:6060-6063` | `bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0), ...` |
| validate, then write used-md-page mask | `blobstore.c:5974-5992` | `bs_write_used_md(seq, cb_arg, bs_unload_write_used_pages_cpl);` |
| write used-blobid mask | `blobstore.c:5958-5972` | `bs_write_used_blobids(seq, ctx, bs_unload_write_used_blobids_cpl);` |
| write used-cluster mask | `blobstore.c:5942-5956` | `bs_write_used_clusters(seq, ctx, bs_unload_write_used_clusters_cpl);` |
| write super with clean=1 | `blobstore.c:5924-5940` | `ctx->super->clean = 1;` |
| finish: tolerate EIO, free | `blobstore.c:5886-5914` | `if (bserrno != 0 && bserrno != -EIO) { bs_sequence_finish(seq, bserrno); return; }` then `bs_free(bs);` |
| bs_free | `blobstore.c:3867-3874` | `bs_unregister_md_thread(bs); spdk_io_device_unregister(bs, bs_dev_destroy);` |
| deferred until every bs channel is released | `lib/thread/thread.c` `spdk_io_device_unregister` | `if (refcnt > 0) { /* defer deletion */ return; }` |
| destroy the device, free leftover open blobs, then call the unload callback | `blobstore.c:3751-3778` | `bs->dev->destroy(bs->dev);` ... `bs_call_cpl(&bs->unload_cpl, bs->unload_err);` |
| blob_bdev destroy closes the desc | `blob_bdev.c:412-444` | `spdk_bdev_close(desc);` (`428`) |
| closing the desc releases the claim | `bdev.c:9363-9409` | `if (desc->claim != NULL) { bdev_desc_release_claims(desc); }` |
| claim freed (v2 claim) | `bdev.c:9878-9898` | `TAILQ_REMOVE(&bdev->internal.claim.v2.claims, desc->claim, link);` |
| a base in REMOVING with its last desc closed proceeds to destruct | `bdev.c:9399-9405` | `rc = bdev_unregister_unsafe(bdev); ... spdk_io_device_unregister(__bdev_to_io_dev(bdev), bdev_destroy_cb);` |

- The claim was taken by `spdk_bs_bdev_claim`, which takes a desc-bound v2 claim: `claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE : ...; rc = spdk_bdev_module_claim_bdev_desc(desc, claim_type, NULL, module);` (`blob_bdev.c:339-355`). So it is released only by closing the descriptor. Nothing in lvol code releases it explicitly. [read]
- The unload's completion callback runs only after the descriptor is closed and the claim released (`3757` before `3775`). When an unload RPC answers, the base can be loaded again or deleted at once. [read + inferred]
- `bs_dev_destroy` runs on the thread that called `spdk_io_device_unregister`, by message (`thread.c` `io_device_free` → `spdk_thread_send_msg(dev->unregister_thread, _finish_unregister, dev)`). That is the metadata thread, which is also the thread that opened the descriptor, so the thread assert in `spdk_bdev_close` holds. [read + inferred]

### 1.4 IO channels still held at teardown
- Each lvol bdev channel holds the thread's bs channel: `vbdev_lvol_get_io_channel` → `spdk_lvol_get_io_channel` → `spdk_bs_alloc_io_channel` (`vbdev_lvol.c:834-840`, `lvol.c:1639-1643`). The bdev layer runs `destruct` only after every channel of the lvol bdev has been released (`bdev.c:8784`, `8635-8667`). [read]
- `bs_channel_destroy` aborts with -EIO every op still parked on the channel, both `need_cluster_alloc` and `queued_io`: `bs_user_op_abort(op, -EIO);` (`blobstore.c:3724-3749`) [read].
- Because `spdk_io_device_unregister(bs, ...)` defers until the refcount is 0, any channel still held delays `bs_dev_destroy`, and with it the descriptor close and the unload callback. Examples are an inflate, a shallow copy or an esnap channel. [read + inferred]
- `bs_dev_destroy` frees any blob still open (`3759-3763`). That is unsafe for a clone: `blob_free` destroys its back device (`372-374`), and `blob_bs_dev_destroy` calls `spdk_blob_close(snapshot)` (`lib/blob/blob_bs_dev.c:164-170`), which starts a sequence on a metadata channel that has already been released. Do not rely on this cleanup in an abandon design. [read + inferred]

---

## 2. P5: tolerant close and abandon unload

### 2.1 The teardown path, step by step
| # | What happens | Where | Thread | Quote / note |
|---|---|---|---|---|
| 1 | base module calls `spdk_bdev_unregister(base)` | `bdev.c:8796-8833` | app (assert 8799) | aborts queued IO per channel, then `bdev_unregister` |
| 2 | status REMOVING; REMOVE sent to each open desc | `bdev.c:8750-8786`, `8697-8707` | msg to desc thread | `event_notify(desc, _remove_notify);` |
| 3 | lvol base event cb | `vbdev_lvol.c:156-168` | app | `case SPDK_BDEV_EVENT_REMOVE: vbdev_lvs_hotremove_cb(bdev);` |
| 4 | find store and start the unload | `vbdev_lvol.c:143-154` | app | `vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);`. The lookup skips stores already being removed (`127-134`) |
| 5 | `_vbdev_lvs_remove(..., destroy=false)` | `vbdev_lvol.c:436-487` | app | `lvs_bdev->removal_in_progress = true;` (462). If every lvol is closed it unloads at once (468-475); otherwise, per lvol, `spdk_bdev_unregister(lvol->bdev, _vbdev_lvs_remove_bdev_unregistered_cb, lvs_bdev);` (485), or `spdk_lvol_close` if the lvol has no bdev (481-483) |
| 6 | each lvol bdev is unregistered; its users (for example nvmf) get REMOVE; once their descs close and channels are released, `destruct` runs | `bdev.c:8635-8667`; `vbdev_lvol.c:1110` | app (8645-8648 hops there) | `.destruct = vbdev_lvol_unregister,` |
| 7 | destruct closes the lvol, async | `vbdev_lvol.c:614-629` | app | `spdk_lvol_close(lvol, _vbdev_lvol_unregister_cb, lvol_bdev); return 1;` |
| 8 | `spdk_lvol_close` | `lvol.c:1601-1637` | md (= app) | ref>1: decrement; ref==0: -EINVAL; else `lvol->action_in_progress = true; spdk_blob_close(lvol->blob, lvol_close_blob_cb, req);` (1634-1636) |
| 9 | `spdk_blob_close` → `blob_persist` (not `blob_sync_md`) | `blobstore.c:9283-9315`, `2626-2659` | md | a CLEAN blob returns at once with no IO: `if (blob->state == SPDK_BLOB_STATE_CLEAN && TAILQ_EMPTY(&blob->persists_to_complete)) { cb_fn(seq, cb_arg, 0);` (2635-2638) |
| 10 | a DIRTY blob does IO; it fails | `blobstore.c:2503-2512`, `1898-1926` | md | error goes to `blob_persist_complete(seq, ctx, bserrno)`; `blob_mark_clean` only `if (bserrno == 0)` (1904-1906) |
| 11 | completion always reports 0 to the close callback | `blobstore.c:1883-1894` | md | `ctx->cb_fn(ctx->seq, ctx->cb_arg, 0);` |
| 12 | `blob_close_cpl` frees the blob; the caller still gets -EIO | `blobstore.c:9239-9262`; `request.c:72-78, 297-304` | md | `if (bserrno == 0) { blob->open_ref--; ... RB_REMOVE(...); blob_free(blob);` then `bs_sequence_finish(seq, 0)` keeps the -EIO that `bs_sequence_completion` stored |
| 13 | lib/lvol close callback | `lvol.c:983-1002` | md | `if (lvolerrno < 0) { SPDK_ERRLOG("Could not close blob on lvol\n"); goto end; }` skips `lvol->ref_count--; lvol->blob = NULL;` (994-995) |
| 14 | vbdev destruct completes with the error | `vbdev_lvol.c:599-612`; `bdev.c:8669-8675` | app | `spdk_bdev_destruct_done(&lvol_bdev->bdev, lvolerrno); free(lvol_bdev);`. `destruct_done` calls the unregister cb synchronously |
| 15 | **block point** | `vbdev_lvol.c:420-434` | app | `if (_vbdev_lvs_are_lvols_closed(lvs)) { spdk_lvs_unload(...) }`, which is false because `ref_count != 0` (413) |
| 16 | (if no block) `spdk_lvs_unload` | `lvol.c:869-913` | md | checks `action_in_progress`/`ref_count` (881-891), frees all lvol structs (893-897), `spdk_bs_unload(...)`, `lvs_free(lvs);` (909-910) |
| 17 | (if no block) bs unload: the -EIO from the super read is tolerated, bs freed, desc closed, claim released, callback | section 1.3 | md | |
| 18 | `_lvs_unload_cb` → `_vbdev_lvs_remove_cb`: remove `lvs_bdev` and free it; call `req->cb_fn` | `lvol.c:858-867`; `vbdev_lvol.c:358-375` | app | |

### 2.2 What `spdk_blob_close` does on failure, by error source
| Failure | Blob freed / ref dropped in blobstore? | Error seen by the caller | Evidence |
|---|---|---|---|
| IO completion error anywhere in the persist chain (mark-dirty read/write, extent pages, page chain, zeroing) | **yes** | -EIO | `1889`, `9244-9258`; UT `bs_unload_hotremove` `blob_ut.c:3448-3458` [read] |
| blob_bdev submission error other than ENOMEM (e.g. -EINVAL) | yes | that rc | `blob_bdev.c:119-121`, same chain [inferred] |
| non-IO error inside the chain: `blob_serialize` -ENOMEM (`2401-2404`), md page exhaustion -ENOMEM (`2425-2429`), super validate failure in mark-dirty (`2578-2582`) | yes | **0: the error is lost** (only `bs_sequence_completion` stores errors in `seq->bserrno`) | [inferred] |
| `blob_persist` calloc -ENOMEM | no | -ENOMEM | `2640-2643`: `cb_fn(seq, cb_arg, -ENOMEM)` reaches `blob_close_cpl` with an error [read] |
| no request set on the md channel | no | -ENOMEM | `9302-9306` [read] |
| `open_ref == 0` | not open | -EBADF | `9293-9296` [read] |
| esnap channel destroy error (alloc failure) | no | that error | `9264-9274`, `382-386` [read] |

So, after a close that returns an error, the blobstore has dropped its reference for **every error except -ENOMEM and -EBADF** (-EBADF: the blob was not open in the first place). This is the rule lib/lvol must follow [inferred].

The lvol_ut stub already behaves this way: it decrements and then reports the status, `b->ref--; cb_fn(cb_arg, b->close_status);` (`test/unit/lib/lvol/lvol.c/lvol_ut.c:421-427`) [read].

### 2.3 When a blob is dirty at close
- **CLEAN before the write.** `blob_persist_generate_new_md` ends with `blob->state = SPDK_BLOB_STATE_CLEAN; blob_persist_write_page_chain(seq, ctx);` (`blobstore.c:2448-2450`). A failure while writing the page chain or root page (`2199-2227`, `2155-2196`, `2118-2152`) therefore leaves state CLEAN, and a later close is a no-op. [read + inferred]
- **Failures before page generation leave the blob DIRTY.**
  - `bs_mark_dirty` failure: `blob_persist_start` → `blob_persist_complete(seq, ctx, bserrno)` (`2509-2512`). `bs_mark_dirty` does IO only while `bs->clean == 1`: `if (bs->clean == 0) { ... cb_fn(seq, cb_arg, 0); return; }` (`2598-2602`).
  - `bs->clean` is set to 1 at every load (`bs_parse_super`: `ctx->bs->clean = 1;`, `5026`) and set to 0 only by a successful mark-dirty (`2553-2555`). So it is 1 until the first successful metadata write after this process loaded the store.
  - Extent-page phase of a resize: `blob->state = SPDK_BLOB_STATE_DIRTY;` before each extent page write (`2489`); errors go to `2468-2471`. This phase runs when `clean.num_clusters < active.num_clusters` or after a shrink (`2524-2538`). [read]
- **In 26.09, a first write into a fresh 512-cluster range.** `blob_insert_new_ep_cb` ignores the result of the extent page write: `*extent_page = ctx->extent_page; ctx->blob->state = SPDK_BLOB_STATE_DIRTY; blob_sync_md(...)` (`8986-8996`).
  - With `bs->clean == 1`, the mark-dirty read fails, then the sync's mark-dirty fails again, and the blob stays DIRTY. **Trap.**
  - With `bs->clean == 0`, the sync reaches `2449` (CLEAN), then fails. **No trap.** [inferred]
- **Snapshot.** The two syncs during snapshot creation (`6848`, `6787`) do not change `num_clusters`, so they go through `2449` (CLEAN before IO). When the new blob's creation fails at mark-dirty, the original blob is untouched. **No trap from a snapshot.** [inferred]
- **Rename, set_read_only, resize after load.** Rename and set_read_only (`lvol.c:1501-1544`, `1468-1484`) and resize (`lvol.c:1420-1457`) set state in memory, then sync. With `bs->clean == 1` the sync fails at mark-dirty, and the blob stays DIRTY. **Trap.** [inferred]
- **With 29555.** `blob_insert_new_ep_cb` gains `if (bserrno != 0) { blob_insert_cluster_undo(ctx); blob_op_cluster_msg_cb(ctx, bserrno); return; }`. A failed write of a new extent page then never marks the blob dirty [patch-text].

**Trigger list.** A blob is dirty at teardown if:
- the base failed before the store's first successful metadata write since this load, and an lvol metadata change was attempted (a fresh-range write in 26.09 without 29555, a resize, a rename, set_read_only); or
- the extent-page phase of a resize failed at any time; or
- -ENOMEM hit before page generation.

The first case is exactly a takeover followed by a quick failure. [inferred]

### 2.4 What leaks when the close fails (stock 26.09)
All [read] for the state and [inferred] for the consequences:
- **`lvs_bdev`** stays in `g_spdk_lvol_pairs` with `removal_in_progress = true` and its `req` (`vbdev_lvol.c:453-466`). Later lookups by lvs or bdev return NULL (`54-59`, `127-134`). So `bdev_lvol_delete_lvstore` gets -ENODEV (`444-451`), and a second REMOVE event is ignored.
- **`lvs`** stays in `g_lvol_stores`, so its name stays reserved: a later load of the same name fails with -EEXIST (`lvol.c:43-61`, `363-369`).
- **The zombie lvol**: `ref_count == 1`, `lvol->blob` points at freed memory, and `lvol->bdev` points at the freed `lvol_bdev`. `lvol->bdev` is never reset anywhere in `vbdev_lvol.c` (`grep "bdev = NULL"` finds nothing).
- **The blobstore**: the bs struct, md channel, registered io_device, bit arrays and `bs->dev`, which still holds an open write descriptor and a READ_MANY_WRITE_ONE claim on the base.
- **The base bdev** stays in REMOVING for ever, so its module's destruct never runs, and anything below it stays claimed. Example: `bdev_error_delete` answers only from its unregister callback (`module/bdev/error/vbdev_error_rpc.c:44-51, 69`; `vbdev_error.c:590-594`), so the RPC never returns.
- **RPC exposure**: `bdev_lvol_get_lvstores` with no arguments still lists the zombie store, because the iteration `vbdev_lvol_store_first/next` (`502-530`) does not filter it. `bdev_lvol_get_lvols` with no arguments dumps the zombie lvol, `if (lvol->ref_count == 0) continue;` (`vbdev_lvol_rpc.c:911-916`), and `rpc_dump_lvol` reads `lvol->blob` (`889-895`): **use-after-free**.
- **Process shutdown.**
  - Case A, the close failed at runtime: `vbdev_lvs_fini_start_iter` skips stores with open lvols (`vbdev_lvol.c:1532-1548`). Late in `bdev_finish` the base is unregistered while claimed (`bdev.c:2602-2613`), and its REMOVE is ignored (`removal_in_progress`), so `spdk_bdev_finish` never completes.
  - Case B, the close fails during shutdown (`g_shutdown_started` path, `vbdev_lvol.c:599-612`): the store is not unloaded, and `removal_in_progress` is still false. The base's later REMOVE runs `_vbdev_lvs_remove`, which calls `spdk_bdev_unregister(lvol->bdev)` on every lvol's dangling bdev pointer (`480-486`): **use-after-free**.
  - So "restart the process" may itself need SIGKILL.

### 2.5 Other teardown problems found while tracing
- **A failed unload orphans the blobstore.** A non-EIO failure (super validate `5985-5989`, ENOMEM `6032-6058`, a passed-through submission error) leaves the bs allocated (`5899-5901`), but lib/lvol has already freed the lvols and `lvs` (`lvol.c:893-897, 909-910`) and vbdev frees `lvs_bdev`. The public contract says `On success or -EIO the blobstore pointer is no longer valid` (`include/spdk/blob.h:406`); lib/lvol ignores the other half of that contract. [read + inferred]
- **`spdk_bs_unload` returns -EBUSY synchronously while a blobstore operation still holds a blob open**, for example a snapshot in flight that opened `origblob` and `newblob` (`6026-6030`). lib/lvol has already freed `lvs` by then, so the result is again an orphan, and a later completion of that operation touches freed lvol state. lib/lvol blocks unload only on `action_in_progress`, which only close and destroy set (`lvol.c:1596`, `1634`). [read + inferred]
- **`spdk_lvs_unload` returns -ENOMEM without calling `cb_fn`** if the `lvs_req` calloc fails (`899-903`), after it has already freed the lvols. The vbdev path never completes. [read]
- **Its -EBUSY pre-check is no better.** It calls `cb_fn(cb_arg, -EBUSY)` (`881-891`). In vbdev that callback is `_vbdev_lvs_remove_cb`, which removes and frees `lvs_bdev` while `lvs` stays alive (`358-375`). [read + inferred]

### 2.6 Destroy versus unload on a dead base
- `spdk_lvs_destroy` requires every lvol to be closed (`lvol.c:951-961`) and deletes the super blob. `_lvs_destroy_super_cb` ignores the result of that delete (`927-937`), then calls `spdk_bs_destroy`, which zeroes the super block (`blobstore.c:5875-5879`). `bs_destroy_trim_cpl` has **no EIO exception**: `if (bserrno != 0) { bs_sequence_finish(seq, bserrno); return; }` (`5823-5826`). On a dead base the bs is orphaned and the base stays claimed. [read]
- `vbdev_lvs_destruct` with lvols present deletes them one at a time through `_vbdev_lvs_remove_lvol_cb` → `_vbdev_lvol_destroy` (`377-405`, `649-687`).
  - If the close fails, `_vbdev_lvol_destroy_cb` returns the error without destroying (`637-643`). The loop then picks the same lvol again and calls `spdk_bdev_unregister(lvol->bdev)` on the freed `lvol_bdev`: use-after-free.
  - If the blob delete fails, `lvol_delete_blob_cb` does a "forced removal" (`lvol.c:1020-1021`), which is fine.
  - Conclusion: destroy is not a teardown path for a failed base. [read + inferred]

### 2.7 Fix design (minimal)
**P5a, tolerant close (about 20 lines plus tests)** [inferred design]
1. `lib/lvol/lvol.c:983-1002` `lvol_close_blob_cb`: on any error except -ENOMEM (and -EBADF, which is treated as closed), still do `lvol->ref_count--; lvol->blob = NULL;`. Keep `action_in_progress = false;`. On -ENOMEM, keep the lvol open; a retry is legal there because the blob was not freed. Either propagate the error or return 0 with an ERRLOG. Propagating is more honest, but every caller then has to cope with "closed with error" (item 3). There is no need for an `lvs->unloading` condition: the blob is gone in blobstore whatever the context.
2. `module/bdev/lvol/vbdev_lvol.c:599-612` `_vbdev_lvol_unregister_cb`: in the non-unload branch, set `lvol_bdev->lvol->bdev = NULL` **before** `spdk_bdev_destruct_done()`. The callback chain may unload the store and free the lvol. Do not touch the lvol in `_vbdev_lvol_unregister_unload_lvs` (`583-597`): `spdk_lvs_unload` has already freed it (`lvol.c:893-897`).
3. `vbdev_lvol.c:631-647` `_vbdev_lvol_destroy_cb`: if `bdeverrno < 0` but `lvol->ref_count == 0`, continue with `spdk_lvol_destroy`. Otherwise the destruct loop and `bdev_lvol_delete` revisit a dangling bdev.
4. Optional hardening in `lvol.c:858-867`/`869-913`: keep the `bs` pointer in `lvs_req`. If `spdk_bs_unload` completes with an error other than -EIO, set abandon (P5b) and call `spdk_bs_unload` again, which then frees without IO. Make the -EBUSY and -ENOMEM returns consistent (always call `cb_fn`, never free `lvs` on a synchronous refusal).

With P5a only, a base that fails every IO is torn down in-process even with a dirty blob. The close returns -EIO, the lvol counts as closed, and `spdk_bs_unload` tolerates the -EIO from its super read and frees the store (section 1.3). [inferred]

**P5b, abandon: write nothing even if the base still takes writes (about 60 to 100 lines with API, maps, RPC and tests)** [inferred design]
1. API: `void spdk_bs_set_abandoned(struct spdk_blob_store *bs);` in `include/spdk/blob.h`, exported in `lib/blob/spdk_blob.map`. Add `bool abandoned;` to `struct spdk_blob_store` (`lib/blob/blobstore.h:158-207`). A setter is better than an unload variant alone: dirty blobs are persisted at close (step 9), which runs before the unload.
2. `blobstore.c:9283-9315` `spdk_blob_close`: if `blob->bs->abandoned`, skip `blob_persist` and call `blob_close_cpl(seq, blob, 0)` directly; for an esnap clone, do the same after the esnap channels are destroyed (`9264-9281`). The blob is freed and the close returns 0.
3. `blobstore.c:5994-6064` `spdk_bs_unload`: after the esnap deferral and the `open_blobs` check, if abandoned, fill `bs->unload_cpl` with the BS_BASIC cpl, set `bs->unload_err = 0;` and call `bs_free(bs);`. Use the same deferral as `bs_unload_finish` (`5904-5913`) so that the callback still runs after the descriptor is closed. No super read, no masks, no clean=1.
4. Optional, for a real guarantee that nothing is written: in `lib/blob/request.c`, make the seven write helpers complete with -EIO without submitting when `set->channel->bs->abandoned` is set. They are `bs_sequence_write_dev` 178, `bs_sequence_writev_dev` 240, `bs_sequence_write_zeroes_dev` 264, `bs_sequence_copy_dev` 282, `bs_batch_write_dev` 406, `bs_batch_unmap_dev` 420 and `bs_batch_write_zeroes_dev` 435. All blobstore writes to its own base go through them; the only direct `dev->write` in blobstore.c is the shallow copy to a different device (`7444`). This also fails host writes (wanted for a deposed node). The flag is written on the metadata thread and read on IO threads; a plain bool is a benign race, or the flag can be set through `spdk_for_each_channel`.
5. lib/lvol: `void spdk_lvs_set_abandoned(struct spdk_lvol_store *lvs)` (`lib/lvol/spdk_lvol.map`). Also call it on every load-failure unload (`lvol.c:221, 300, 317, 334, 387`); see section 2.8.
6. vbdev: `void vbdev_lvs_unload_ext(struct spdk_lvol_store *lvs, bool abandon, spdk_lvs_op_complete cb_fn, void *cb_arg)`: when abandon is set, call `spdk_lvs_set_abandoned(lvs)` first, then `_vbdev_lvs_remove(lvs, cb_fn, cb_arg, false)`. Use abandon for the examine failure unloads (`vbdev_lvol.c:1690, 1698`). Leave hot-remove at a normal unload: a planned removal wants the clean writes, and a deposed node should run the abandon unload before deleting its base.
7. Optional: in `bs_unload_finish` (`5899`), free on any error when abandoned.

**Thread context.** Everything above runs on the metadata thread, which is the app thread (section 1.1). The only exception is the read of the flag in `request.c` on IO threads.

**Interactions**
- P6/29555 removes the fresh-range write as a dirty-blob trigger (2.3).
- P7's unload RPC needs P5a, or it can hang for ever on a dirty blob.
- R1's zero-on-allocate writes would be refused by the request.c guard, which is correct.
- A module under the store that fails every IO after its first error (the investigation's rule) makes P5a sufficient. P5b adds protection when the legs can still be written.
- A base that hangs instead of failing is not solved by any of this: nothing has a timeout (`lvol_reset` fails at once, `vbdev_lvol.c:958-964`; the blobstore has no timer).

### 2.8 The stale clean flag: where clean=1 comes from, and cheap guards
**Where clean=1 is written** [read]
- every `spdk_bs_unload` (`5937`);
- an orderly stop: `vbdev_lvs_fini_start_iter` (`vbdev_lvol.c:1541`) and the shutdown unload in `_vbdev_lvol_unregister_cb` (`605-606`);
- a failed claim after an examine load (`1686-1691`; also `1694-1699`);
- a failed lvol load after the blobstore loaded: name already in use, `req->lvserrno = -EEXIST;` (`lvol.c:363-369`) → `close_super_blob_with_error_cb` → `spdk_bs_unload` (`308-318`); also `221`, `300`, `334`, `387`.

**What the owner does not do.** It never rewrites the super block once `bs->clean == 0` (`2598-2602`) [read].

**Cheap guards** [inferred design]
- G1: in the lib/lvol and vbdev load-failure paths above, unload with abandon (P5b) instead of a normal unload. That removes "failed claim" and "failed load / name collision" as sources. Cost: none.
- G2: a `force_recover` load option. `spdk_bs_opts.force_recover` exists (`blob.h:307`, `bs_opts_copy` `blobstore.c:5110`) and forces `bs_recover` (`5074`). Add a field to `spdk_lvs_opts` (packed, `SPDK_STATIC_ASSERT(sizeof(struct spdk_lvs_opts) == 92` in `lvol.c:654` and `include/spdk/lvol.h`; extend it the R1 way), set it in `lvs_load` (`lvol.c:463-470`), and expose it on the P7 load RPC. A takeover then ignores any clean flag, at the cost of a full scan every time.
- G3: unload writes only if this process changed metadata, that is, skip the unload IO when `bs->clean == 1`. A process that only loaded (including the failure paths and a foreign orderly stop) then writes nothing. If the store was loaded clean and unchanged, the disk is already correct. If it was loaded unclean and is unchanged, it stays unclean, and the next load scans again. Gap: a foreign process that did write metadata, for example the snapshot cleanup in `bs_load_iter` (`4343-4368`), still writes clean=1.
- No code-level guard stops a foreign process that loads and changes metadata. Only fencing does, or an owner/epoch record, which changes the on-disk format. This agrees with the investigation.

### 2.9 Tests: existing ones and how to write new ones
**blob_ut** (`test/unit/lib/blob/blob.c/blob_ut.c`; includes `blob/blobstore.c` directly, so static functions are callable, line 17)
- `bs_unload_hotremove` (`3408-3466`, suite `suite`, registered at `10599`) is the template for "base dies, dirty blob, close, unload". The fault is injected with `struct spdk_power_failure_thresholds thresholds = {}; thresholds.general_threshold = 1; dev_set_power_failure_thresholds(thresholds);` (`3432-3433`) and reset with `dev_reset_power_failure_event()`.
- Fault device: `test/unit/lib/blob/bs_dev_common.c:28-83, 105-200`. Once the threshold is reached, the global `g_power_failure_rc = -EIO` is returned by **every** completion, including IOs submitted earlier (`dev_complete_cb` reads the global, `105-112`). Counters `g_dev_write_bytes` and `g_dev_read_bytes` (`19-21`) let an abandon test assert that nothing was written.
- Also useful: `bs_unload` (`3375-3402`), `blobstore_clean_power_failure` (`7000-7057`), `ut_bs_reload` and `ut_bs_dirty_load` (`238-275`), `ut_blob_create_and_open` and `ut_blob_close_and_delete` (`10408-10453`).
- New tests:
  - (1) abandon: a bs on a healthy device, a dirty blob (`spdk_blob_resize`), `spdk_bs_set_abandoned`, close → 0 with `g_dev_write_bytes` unchanged, unload → 0 with no reads or writes;
  - (2) close error semantics per errno, using `MOCK_SET(spdk_zmalloc, NULL)`-style mocks as in `bs_unload` (`3397-3401`).

**lvol_ut** (`test/unit/lib/lvol/lvol.c/lvol_ut.c`; includes `lvol/lvol.c`, stubs the blobstore)
- **`lvol_close` (`1029-1085`) encodes today's behaviour and must change.** Its "blob close fails" step sets `lvol->blob->close_status = -1`, expects `cb_res.err == -1`, then closes again successfully (`1070-1079`). With P5a, a non-ENOMEM error closes the lvol, so the retry must expect -EINVAL; add an -ENOMEM case where the retry succeeds.
- Add: lvs plus one lvol, close fails -EIO, then `spdk_lvs_unload` returns 0.
- `test_lvs_load` (`1212-1309`) shows how each load failure is injected (`dev.load_status`, `get_super_status`, `open_status`, `close_status`); copy it for abandon on load failure.
- The stub `spdk_bs_unload` just calls back (`371-375`); add a flag to it to assert that the abandon path was taken.

**vbdev_lvol_ut** (`test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`)
- `ut_lvol_hotremove` (`1184-1210`) covers an empty store only. `ut_lvs_unload` (`1564-1598`) covers a store with one lvol.
- Stubs to change: `spdk_lvol_close` always succeeds (`638-645`): add `g_lvol_close_rc`. `spdk_bdev_destruct_done` asserts `CU_ASSERT(bdeverrno == 0);` (`147-152`); relax it if errors propagate.
- New test: store plus lvol, close returns -EIO, `vbdev_lvs_hotremove_cb(&g_bdev)`, then expect `g_lvol_store == NULL` and `TAILQ_EMPTY(&g_spdk_lvol_pairs)` (same checks as `1206-1209`).
- The suite runs on one thread (`allocate_threads(1)`, `2111`).

**Functional:** see section 5(c).

---

## 3. P6: the snapshot race guard

### 3.1 Snapshot creation, step by step (all on the metadata thread)
| Step | Function | Lines | Note |
|---|---|---|---|
| 1 | `spdk_bs_create_snapshot` | `6957-6978` | opens the original blob |
| 2 | `bs_snapshot_origblob_open_cpl` | `6902-6955` | refuses read-only; `if (_blob->locked_operation_in_progress) { ... -EBUSY` (6925-6930); sets the lock (6932); creates a thin new blob with the same `num_clusters` and xattr SNAPSHOT_IN_PROGRESS (6934-6954) |
| 3 | `bs_snapshot_newblob_create_cpl` → open | `6873-6888` | |
| 4 | `bs_snapshot_newblob_open_cpl` | `6851-6871` | `blob_freeze_io(origblob, bs_snapshot_freeze_cpl, ctx);` (6870) |
| 5 | `blob_freeze_io` | `526-548` | `blob->frozen_refcnt++;` (545); `spdk_for_each_channel(blob->bs, blob_io_sync, ctx, blob_io_cpl);` (547); `blob_io_sync` is a no-op: `spdk_for_each_channel_continue(i, 0);` (487-491) |
| 6 | `bs_snapshot_freeze_cpl` | `6790-6849` | moves `back_bs_dev` and parent; **`bs_snapshot_swap_cluster_maps(newblob, origblob);`** (6842); then sync of the new blob (6848) |
| 7 | swap | `6641-6659` | swaps `active.clusters`, `num_allocated_clusters`, `active.extent_pages` |
| 8 | `bs_snapshot_newblob_sync_cpl` | `6716-6788` | origblob gets parent and `back_bs_dev = bs_create_blob_bs_dev(newblob)` (6751), becomes thin, sync (6787) |
| 9 | `bs_snapshot_origblob_sync_cpl` | `6684-6714` | removes SNAPSHOT_IN_PROGRESS, marks read-only, sync of the new blob (6713) |
| 10 | cleanup | `6597-6618`, `6574-6595` | `blob_unfreeze_io` (`550-573`: `frozen_refcnt--`, then replays `queued_io` on every channel, `493-514`), unlocks, closes origblob |

- The snapshot blob stays open, held by the clone's `back_bs_dev`: `blob_bs_dev_destroy` closes it (`blob_bs_dev.c:164-170`). That is not a leak. [read]
- The lvol layer adds no drain: `spdk_lvol_create_snapshot` calls `spdk_bs_create_snapshot` directly (`lvol.c:1291-1350`) [read].

### 3.2 What the freeze guarantees, and what it does not
- **Guaranteed**: any op submitted after a channel's thread has run `blob_io_sync` sees `frozen_refcnt > 0` and is parked in `ch->queued_io`. The check is on every submit path: `blob_request_submit_op_single` (`3198-3211`) and `blob_request_submit_rw_iov` for reads and writes (`3531-3547`). Ops replayed after an allocation completes go through `bs_user_op_execute` → `spdk_blob_io_*` (`request.c:518-555`), so they are checked too. [read]
- **Not guaranteed**: anything already in flight. The freeze completes after one round trip over the channels (`blob_io_cpl` always reports 0, `516-524`), whether or not allocations are in flight. [read]

### 3.3 Per-channel allocation state
`struct spdk_bs_channel` (`blobstore.h:209-231`) [read]:
- `new_cluster_page` (220): the one extent page buffer used by an insert;
- `need_cluster_alloc` (222): the head op owns the channel's only allocation in flight; later ops wait behind it;
- `queued_io` (223): frozen ops;
- `release_cluster_page` (226) and `pending_free_cluster` (228): unmap frees, done one at a time per channel.

**The allocation path** [read]:
- `bs_allocate_and_copy_cluster` (`2878-2992`): if `need_cluster_alloc` is not empty, the op only queues (`2896-2902`).
- Otherwise it claims a cluster and, **only if the blob's extent slot is 0 at that moment**, a new extent md page (`bs_allocate_cluster`, `176-220`; `if (*extent_page == 0) { ... bs_claim_md_page(...) }`, `190-206`; the search starts at 1, with the comment "Extent page shall never occupy md_page so start the search from 1", `193`).
- It queues the op at the head, `TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);` (`2975`).
- With a parent and a cluster that is not zero, it copies first: read from the back device, then `blob_write_copy` (`2838-2854`), then `blob_write_copy_cpl` → insert (`2820-2836`). Otherwise it inserts at once (`2988-2991`).
- Completion: `blob_allocate_and_copy_cluster_cpl` swaps out the whole queue and replays or aborts every op (`2682-2705`).

### 3.4 The insert on the metadata thread, and the per-page queue
- `blob_insert_cluster_on_md_thread` sends `_blob_cluster_op` to the metadata thread (`9148-9172`) [read].
- `_blob_cluster_op` (`8901-8938`) serializes ops on the same extent table id through the per-blob `blob->cluster_op_queue` (`blobstore.h:151`). A queued op is started later by `blob_op_cluster_rm_and_trigger` → `spdk_thread_send_msg(... _blob_cluster_op, ctx_to_trigger)` (`8940-8971`). So a queued insert can run arbitrarily late. [read]
- `blob_insert_cluster_msg` (`9102-9146`):
  - `blob_insert_cluster()` writes into **whatever `active.clusters` is current** (`159-174`).
  - `extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);` returns a pointer into the current `active.extent_pages` (`blobstore.h:546-553`).
  - If that slot is 0: `assert(ctx->extent_page != 0); ... blob_write_extent_page(ctx->blob, ctx->extent_page, ...)` (`9123-9129`). In a release build the assert is compiled out and the page is written to md page 0.
  - `blob_write_extent_page` (`9059-9100`) only asserts that the page is marked used (`9097`). md page 0 is the first blob ever created, and lvol creates its super blob first (`lvol.c:592-613`, `bs_create_blob` searches from 0 at `blobstore.c:6399`). [read + inferred]

### 3.5 The race paths
- **Path 1, copy-on-write on a clone** [read + inferred]. The origin is a clone with an existing extent page E for range R. A write to cluster c in R that is not allocated: `bs_allocate_cluster` sees slot = E (not 0), so `ctx->extent_page = 0`. The copy IO runs, and a snapshot freezes and swaps meanwhile. The insert is sent only after the copy completes (`2834-2835`). It finds the swapped, empty table: slot 0 and `ctx->extent_page == 0`, so it writes to md page 0. `blob_insert_new_ep_cb` then sets the slot to 0 and syncs the clone with no extent page for R. Cluster c is mapped in memory only; the replayed user write lands in it, and the data is lost at a restart. One thread is enough.
- **Path 2, an insert queued behind another op on the same extent page** [read + inferred]. That other op can be an insert from another channel, or an unmap free (which uses the same queue, `9214-9234`). A plain allocation with `ctx->extent_page == 0` waits in `cluster_op_queue` and runs after the swap, with the same result.
- **Path 3, a new extent page published after the swap** (not in the investigation) [inferred].
  - A plain allocation into a range with **no** extent page gets `ctx->extent_page = P`. Its insert message runs before the swap: it was queued on the metadata thread before the freeze's round trip, by causality and FIFO order. It maps c into the old array, which becomes the snapshot's, and starts the write of P.
  - The id P is stored into the table only in `blob_insert_new_ep_cb` after the write completes (`8986-8995`). That can be after the swap, so P lands in the **clone's** table, and the snapshot's synced extent table lacks P.
  - Not md-page-0 corruption: the snapshot loses that cluster after a reload, and its in-memory view keeps a cluster whose data was never written (stale bytes without zero-on-allocate). The user write is replayed after the unfreeze and copies into the clone, which is correct for the clone.
  - A "refuse inserts whose page would be 0" guard does not cover this path; the freeze-wait guard does.
- **Unmap frees in flight** [read + inferred]. A thin, zero-backed blob frees whole clusters through `pending_free_cluster`. `ctx->extent_page` is captured at submit (`3325-3327`). After the swap, `blob_free_cluster_msg` finds the slot empty and returns at once: `if (ctx->cluster == 0) { blob_op_cluster_msg_cb(ctx, 0); return; }` (`9180-9186`). That is harmless. It becomes harmful only if a write after the unfreeze has meanwhile allocated the same index in the clone: the stale free would then release the clone's new cluster, and `9206` asserts. This is narrow. Clones never take this path, because frees require `blob_backed_with_zeroes_dev(blob)` (`3284-3287`).

### 3.6 Snapshot delete
- `update_clone_on_snapshot_deletion` → `delete_snapshot_open_clone_cb` checks the lock and **freezes the clone**: `blob_freeze_io(clone, delete_snapshot_freeze_io_cb, ctx);` (`8453-8477`). [read]
- It then copies the snapshot's clusters into the clone's free slots (`8392-8400`) and merges extent pages. Where both blobs have a page, it rewrites the clone's page in place: `blob_write_extent_page(ctx->clone, *extent_page, i * SPDK_EXTENTS_PER_EP, ctx->page, delete_snapshot_update_extent_pages, ctx);` (`8364-8369`). That write bypasses `_blob_cluster_op`. [read]
- An insert to the same clone page that is in flight from before the freeze can therefore race with it on disk (lost update). [inferred]
- If the clone's metadata sync fails after the freeze, the code restores and unfreezes through `delete_snapshot_sync_snapshot_cpl` → `blob_unfreeze_io` (`8244`). The cleanup branches (`delete_snapshot_cleanup_clone`, `8164-8173`) do **not** unfreeze. That matches the investigation's "a snapshot delete whose metadata write fails after the clone's IO was frozen leaves that IO frozen". [read]

### 3.7 Other users of the freeze
`blob_set_back_bs_dev` (`457-480`, used by set-parent and set-external-parent), `spdk_blob_resize` (`8067`) and snapshot delete (`8476`). A freeze-wait guard protects all of them [read + inferred].

### 3.8 What a guard must do
**Wait (the main fix)** [inferred design; matches 29555 PS3 [patch-text]]
- Replace the no-op `blob_io_sync` (`487-491`). Run on each channel's thread, it checks whether the head of `need_cluster_alloc` belongs to this blob: `op->u.user_op.blob == blob` (`request.h:114-123`). If so, it parks the iterator (`ctx->iter = i`) in a new per-channel list (`TAILQ_HEAD(...) freeze_waits` in `struct spdk_bs_channel`) and returns without calling continue.
- Only the head counts. A channel allocates one cluster at a time (`2896-2902`, `2975`). Ops of the frozen blob that wait behind another blob's allocation are replayed into `queued_io` when that allocation completes.
- Resume in `blob_allocate_and_copy_cluster_cpl` (`2682-2705`), after the replay: for each parked entry whose blob is no longer at the head, call `spdk_for_each_channel_continue(wait->iter, 0)`. This runs on the channel's own thread, as `spdk_for_each_channel_continue` requires (`assert(i->cur_thread == spdk_get_thread())` in `thread.c`).
- Also resume in `bs_channel_destroy` (`3724-3749`). The iterator holds no reference on the channel (`thread.c` `_call_channel` looks the channel up by thread), so a parked entry must not outlive its channel.
- No deadlock: the insert, the extent page write and the sync all run on the metadata thread by message while the iteration is parked; nothing in them checks the freeze.
- Several freezes on different blobs can park on one channel, hence a list. One freeze visits one channel at a time, so one wait struct per freeze context is enough (29555 does this).
- Cost: a freeze now waits for the slowest allocation in flight, with no timeout. If the base hangs, a snapshot, resize, set-parent or snapshot delete hangs with it.
- Covers path 1, path 2 and path 3, and snapshot delete, resize and set-parent.

**Never write md page 0 (a second line of defence)** [inferred design; 29555 does the equivalent [patch-text]]
- `blob_write_extent_page`: `if (extent == 0) { cb_fn(cb_arg, -EINVAL); return; }`.
- `blob_insert_cluster_msg`: if the slot is 0 and `ctx->extent_page == 0`, either claim a fresh page on the metadata thread, searching from 1 under `used_lock` (29555), or fail the insert like -EEXIST so that the op is replayed (`blob_insert_cluster_cpl` already clears and frees on -EEXIST and then replays, `2800-2818`, `2757-2798`). After the swap the blob is the clone, so mapping the cluster into the clone with its own new page is correct (the copy came from the old parent, and the new snapshot does not have the cluster). 29555 takes the claim branch.
- Undo the in-memory mapping when the extent page write fails. In 26.09 `blob_insert_new_ep_cb` ignores the error (`8986-8996`), and `blob_insert_cluster_cpl` → `blob_insert_cluster_revert` releases the cluster while the blob still maps it (`2746-2755`, `2814`). 29555 adds `blob_insert_cluster_undo` and `blob_insert_existing_ep_cb` [patch-text].

**Not covered by 29555's wait** [inferred]
- Unmap frees in flight (`pending_free_cluster`). To cover them, also wait while the head of `ch->pending_free_cluster` is for the blob, and resume from `blob_free_cluster_cpl` (`2707-2727`).
- Snapshot semantics: an allocation that completes before the swap (even with the wait) puts in the snapshot a cluster whose user write is still frozen. The snapshot shows that cluster's bytes before the write: zeros only with zero-on-allocate (R1 / patch P1).

### 3.9 Tests: existing ones and how to write new ones
- **Runs.** blob_ut runs every test under five configurations: nocopy/copy × noextent/extent, plus 16K physical blocks (`10537-10543`). Extent-page tests must check `blob->use_extent_table`, as in `5397` and `5486`. There are two threads, `allocate_threads(2)` (`10668`), and the store is loaded on thread 0, which is the metadata thread.
- **`blob_snapshot_freeze_io`** (`911-975`) shows how to stop a snapshot exactly after the freeze: `poll_thread_times(0, 5);` with the comment "Four async I/O operations happen before that", then `CU_ASSERT(blob->frozen_refcnt == 1);`.
- **`blob_thin_prov_update_extpage_ordered`** (`5357-5437`) is the template for path 2: a write to cluster 1 plus an unmap of cluster 0 on `channel1` queue two ops on one extent page. Then `poll_thread(1); poll_thread_times(0, 2);` and the length of `blob->cluster_op_queue` is checked.
- **`blob_thin_prov_alloc_extpage_concurrently`** (`5438-5513`): two channels on two threads (`set_thread(0/1)`, `spdk_bs_alloc_io_channel`).
- **`blob_snapshot_rw`** (`5606-5721`): copy-on-write on a clone after a snapshot. Starting point for path 1; it first needs an extent page in the clone, for example from one copy-on-write into the same 512-cluster range.
- **`blob_nested_freezes`** (`9153-9212`): calls `blob_freeze_io`/`blob_unfreeze_io` directly, with `freeze_done`/`unfreeze_done` counters (`9135-9150`).
- **`blob_insert_cluster_msg_test`** (`4509-4574`): calls `bs_allocate_cluster` plus `blob_insert_cluster_on_md_thread` directly.
- Power-failure tests during snapshot create and delete: `blob_create_snapshot_power_failure` (`7173-7281`) and `blob_delete_snapshot_power_failure` (`7059-7171`).
- **29555's own tests** (names from its commit message [patch-text]): `blob_snapshot_waits_for_cluster_alloc`, `blob_snapshot_waits_for_cow_alloc`, `blob_insert_cluster_write_fails`, `blob_insert_cluster_after_snapshot_write_fails`, helper `ut_md0_race_setup`.
- **Without the fix**, a race test aborts on the assert at `9126`, because the UT build has asserts on. So the test must be written to pass after the fix: reload the store, open the blob at md page 0 (`bs->super_blob` or the first blob), and check the clone's data.

---

## 4. P7: load and unload RPCs outside examine

### 4.1 The examine path, step by step
| Step | Code | Thread | Note |
|---|---|---|---|
| bdev registered | `bdev.c:9455-9492` | app | opens a temporary read desc, "A descriptor is opened to prevent bdev deletion during examination" (9468), `bdev_examine(bdev)` (9483), then `spdk_bdev_wait_for_examine(bdev_register_finished, desc)` (9485) closes it only when **all modules in the process** are idle |
| allow check | `bdev.c:714-729` | | `if (g_bdev_opts.bdev_auto_examine) return true; else return bdev_in_examine_allowlist(bdev);` |
| examine_config for all modules | `bdev.c:742-754` | | `module->internal.action_in_progress++` then `examine_config` |
| examine_disk only if the bdev is unclaimed, or by a module holding a claim on it | `bdev.c:756-834` | | |
| lvol examine_config: esnap hotplug, then done | `vbdev_lvol.c:1650-1662` | app | `spdk_bdev_module_examine_done(&g_lvol_if);` |
| lvol examine_disk | `vbdev_lvol.c:1777-1800` | app | skips bdevs with md (`1782-1787`); `req->cb_fn = vbdev_lvs_examine_done;` (1796); `_vbdev_lvs_examine(bdev, req, vbdev_lvs_load);` (1799) |
| create bs_dev and load | `vbdev_lvol.c:1728-1756`, `1767-1775` | app | `spdk_bdev_create_bs_dev_ext(bdev->name, vbdev_lvs_base_bdev_event_cb, NULL, &bs_dev)` (1743; write open, event_ctx NULL); `spdk_lvs_load_ext(bs_dev, &lvs_opts, ...)` with `esnap_bs_dev_create = vbdev_lvol_esnap_dev_create` (1773-1774) |
| lib/lvol load | `lvol.c:420-473` → `394-411` → `376-392` → `320-374` → `289-306` → `197-287` | md = app | `spdk_bs_load` (472) → super blob → uuid/name → `add_lvs_to_list` (363) → iterate blobs → `lvs->lvol_count++` (281) |
| examine callback | `vbdev_lvol.c:1664-1726` | app | -EEXIST / other errors → done (1672-1684); **claim only after the load**: `spdk_bs_bdev_claim(lvol_store->bs_dev, &g_lvol_if)` (1686); claim failure → `spdk_lvs_unload` (1690, writes clean=1); insert `lvs_bdev` (1705); `ori_req->lvol_store = lvol_store;` (1712); open every lvol (1714-1722) |
| per lvol | `vbdev_lvol.c:1577-1616` | app | open errors other than ENOMEM: drop the lvol, `lvol_count--` (1583-1593); `_create_lvol_disk(lvol, false)` (1595); done when `lvols_opened >= lvol_count` (1612-1615): **always reports 0** |
| bdev per lvol | `vbdev_lvol.c:1154-1237` | app | degraded esnap clones get no bdev (1164-1168); `spdk_bdev_register(bdev)` (1213); alias `"<lvs>/<lvol>"` (1220-1233) |
| examine done | `vbdev_lvol.c:1758-1765` | app | `spdk_bdev_module_examine_done(&g_lvol_if); free(req);` |

The process-wide counter [read]:
- `spdk_bdev_module_examine_done` → `bdev_module_action_done`: `assert(module->internal.action_in_progress > 0); module->internal.action_in_progress--;` (`bdev.c:2335-2358`). The counter is a `uint32_t` (`include/spdk/bdev_module.h:162`).
- `bdev_module_all_actions_completed` checks every module (`bdev.c:2293-2304`). Callers that wait on it: the temporary desc of every newly registered bdev (`9485`), the `bdev_nvme_attach_controller` RPC (`module/bdev/nvme/bdev_nvme_rpc.c:190`) and `spdk_bdev_finish` (`bdev.c:2680`).

### 4.2 The bdev_examine RPC
- `rpc_bdev_examine` → `spdk_bdev_examine(req.name)`, then `spdk_jsonrpc_send_bool_response(request, true);` (`lib/bdev/bdev_rpc.c:107-134`). It answers before the load ends and reports no result. [read]
- `spdk_bdev_examine` (`bdev.c:837-871`) [read]:
  - asserts the app thread;
  - with auto-examine on: `"Manual examine is not allowed if auto examine is enabled"` → -EINVAL;
  - a duplicate name gives `"Duplicate bdev name for manual examine"` → -EEXIST;
  - adds the name to the allowlist and runs `bdev_examine` if the bdev exists; otherwise the name waits for registration.
- The entry is removed only when the bdev unregisters (`bdev.c:8715-8719`). So: once per registration, and a failed load can be retried only by registering the base again. [read]
- Auto-examine can be set only before init: `bdev_set_options --no-auto-examine` with `--wait-for-rpc`, as in `test/bdev/chaining.sh:186-193`. Public read access: `spdk_bdev_get_opts()` (`include/spdk/bdev.h:320`, field `209`). [read]

### 4.3 For comparison: the bdev_lvol_create_lvstore RPC
- `rpc_bdev_lvol_create_lvstore` (`vbdev_lvol_rpc.c:84-115`) → `vbdev_lvs_create_ext` (`vbdev_lvol.c:212-298`).
  - Option checks, then `spdk_bdev_create_bs_dev_ext(base_bdev_name, vbdev_lvs_base_bdev_event_cb, NULL, &bs_dev)` (272-278), then `spdk_lvs_init` (290).
  - `_vbdev_lvs_create_cb` **claims after init** (184).
  - On a claim failure it calls `req->bs_dev->destroy(req->bs_dev);` (187) while the lvs and blobstore stay alive. That is a bug; use the examine pattern (unload) or an abandon unload instead.
  - The answer is the lvs UUID string (`vbdev_lvol_rpc.c:64-82`). [read]
- A write open fails at once if anyone holds a claim: `if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) { ... return -EPERM; }` (`bdev.c:8949-8953`). A store already loaded therefore makes create and a second load fail with -EPERM. [read]

### 4.4 Functions a load RPC can reuse
| Function | Where | Exported? |
|---|---|---|
| `spdk_bdev_create_bs_dev_ext` | `blob_bdev.c:567-572` | public |
| `spdk_bs_bdev_claim` | `blob_bdev.c:338-355` | public |
| `spdk_lvs_opts_init`, `spdk_lvs_load_ext` | `lvol.c:615-623, 481-486`; `include/spdk/lvol.h:339`; `lib/lvol/spdk_lvol.map:21` | public |
| `vbdev_lvol_esnap_dev_create` (needed for esnap clones) | `vbdev_lvol.c:1919-...`; `vbdev_lvol.h:118` | module |
| `_vbdev_lvs_examine(bdev, ori_req, action)` + `vbdev_lvs_load` + `_vbdev_lvs_examine_cb` + `_vbdev_lvs_examine_finish` + `_create_lvol_disk` | `vbdev_lvol.c:1728, 1767, 1664, 1577, 1154` | static: the new code must live in `vbdev_lvol.c` |
| `vbdev_get_lvs_bdev_by_bdev` (skips stores being removed) | `vbdev_lvol.c:120-141` | static |
| `vbdev_get_lvol_store_by_uuid/_by_name`, `vbdev_get_lvs_bdev_by_lvs` | `vbdev_lvol.c:548-574, 45-68` | module |
| `rpc_dump_lvol_store_info` (shape of the result) | `vbdev_lvol_rpc.c:802-823` | static in the RPC file |

`_vbdev_lvs_examine` is generic. Its `ori_req` is a `struct spdk_lvs_req` (`include/spdk_internal/lvolstore.h:23-28`): `cb_fn(cb_arg, lvserrno)` is called once at the end, and `ori_req->lvol_store` is set on success (`1712`). A load RPC can pass its own `cb_fn`. That callback must free the req, read the uuid and name from `req->lvol_store`, and **must not** call `spdk_bdev_module_examine_done` (section 4.5, item 1). [read + inferred]

### 4.5 Pitfalls
1. **Never call `spdk_bdev_module_examine_done` on the RPC path.** The counter was not raised for it. Debug builds assert (`bdev.c:2341`); release builds wrap the `uint32_t`. After that, every bdev registration keeps its temporary desc for ever, every unregister of a new bdev hangs, `bdev_wait_for_examine` and nvme attach never answer, and shutdown hangs. [read + inferred]
2. Not raising that counter is exactly what decouples an RPC load from the process-wide examine state. A load that runs while some other examine-based load is in progress still waits behind it for its new lvol bdevs' temporary descs (`9485`). Do not mix the two ways of loading. [inferred]
3. **The examine path writes before it claims.** Recovery writes the masks (`blobstore.c:4834-4842`, `4812-4816`), and `bs_load_iter` deletes or rewrites blobs with unfinished-snapshot markers (`4343-4368`). Two concurrent loads of one bdev both open for write and both recover. When the first one tries to claim, the second's write desc makes `claim_verify_rwo` refuse it: `"Cannot obtain read-write-once claim while another descriptor is open for writing"` (`bdev.c:9649-9682`). The loser then unloads with writes (clean=1). Mitigation: a module-level list of loads in progress, keyed by bdev, checked by both the RPC and `vbdev_lvs_examine_disk`; or claim right after `spdk_bdev_create_bs_dev_ext`. An early claim conflicts with the re-claim in `_vbdev_lvs_examine_cb`, `if (claim_type_is_v2(type) && desc->claim != NULL) ... -EPERM` (`bdev.c:9834-9838`), so the RPC needs a variant of that callback without the claim. [read + inferred]
4. **A hot-remove during the load is lost.** `vbdev_lvs_hotremove_cb` finds no `lvs_bdev` (`143-153`), because it is inserted at `1705`. When the load completes, nothing unloads, and the base's unregister waits on the store's desc for ever. Fix: in the hot-remove handler, also look up loads in progress for that bdev and mark them `remove_pending`; at the end of the load, unload (abandon) and fail the RPC with -ENODEV. This also fixes examine. [read + inferred]
5. **Name collisions.** `add_lvs_to_list` compares names only (`lvol.c:43-61`). A second store with the same name fails with -EEXIST after a full load, and the error unload writes clean=1 and masks to it (`308-318`; use abandon, G1). UUIDs are not compared. Duplicate lvol UUIDs make `spdk_bdev_register` fail, and that lvol stays open with no bdev (`vbdev_lvol.c:1595-1598`). [read]
6. **Clean-up after a failure, and its timing.**
   - Failures inside the blobstore load: `bs_load_ctx_fail` calls back **before** `bs_free` (`4401-4412`), and early `spdk_bs_load` failures call `dev->destroy` (`5138-5165`). So a failure answer can come before the desc is closed.
   - Failures after the load (super blob, name, iteration): lib/lvol's `spdk_bs_unload` calls back **after** `bs_dev_destroy`.
   - A -ENOMEM in the load's blob iteration finishes the sequence and never frees the bs: `bs_sequence_finish(ctx->seq, bserrno); free(ctx);` (`4369-4385`). That leaks the desc.
   - Blobs that fail to open are skipped silently, `bs_iter_cpl` (`9407-9431`). A load through a base with read errors can "succeed" with lvols missing.
   - If the RPC takes an early claim, a retry right after a failure can see -EPERM until the old desc closes. To answer only once the device is gone, interpose `bs_dev->destroy` (a public function pointer in `struct spdk_bs_dev`, `include/spdk/blob.h:183-256`). [read + inferred]
7. **The result is weak.** `_vbdev_lvs_examine_finish` reports 0 even when lvols failed to open or got no bdev, and `lvol_count` is decremented, so the number found is lost (`1583-1598`). To report found versus opened, the per-lvol counting must change. [read]
8. **Esnap hotplug.** With auto-examine off, an external snapshot bdev appearing later attaches only if it is examined: `vbdev_lvs_examine_config` → `spdk_lvs_notify_hotplug` (`1650-1662`). [read]
9. **Base with md.** Copy the check at `vbdev_lvol.c:1782`. [read]
10. **Thread.** Everything on the app thread (section 1.1). A different metadata thread is not small (investigation C6, confirmed: `lvs->thread = spdk_get_thread();` `lvol.c:79`; assert at `bdev.c:9461`). [read]
11. **RPC plumbing in 26.09** [read]:
    - Add the method to `schema/schema.yaml` (for example next to `bdev_lvol_create_lvstore`, `4424-4451`); give an object result a `class: <name>_result` in `objects:` (example `framework_get_scheduler_result`, `482-498`).
    - C handler `rpc_<name>` registered with `SPDK_RPC_REGISTER("<name>", rpc_<name>, SPDK_RPC_RUNTIME)`. `lint_c_code` requires the function name to be `rpc_<name>` (`scripts/genrpc.py:114-117`). Use the generated `struct rpc_<name>_ctx`, `rpc_<name>_decoders`, `free_rpc_<name>` from `spdk_internal/rpc_autogen.h` (`vbdev_lvol_rpc.c:13`, `88-108`).
    - CLI parser in `python/spdk/cli/lvol.py`, with parameter parity (`genrpc.py:192-278`).
    - `example_request("<name>", ...)` in `doc/jsonrpc.md.jinja2` (`genrpc.py:79-89`).
    - Or `private: true`, which skips the CLI and doc checks (`schema.yaml:3507`).
    - The build runs `genrpc.py`, and with it all the lints (`include/Makefile:28-33`). The Python client needs no change: its methods are dynamic, `__getattr__` (`python/spdk/rpc/client.py:224-232`).
12. **Shared-library maps.** New public functions in `lib/blob` and `lib/lvol` must be added to `lib/blob/spdk_blob.map` and `lib/lvol/spdk_lvol.map` (SO_VER 14 and 13). The lvol bdev module uses `spdk_blank.map` (`module/bdev/lvol/Makefile:15`). `test/make/check_so_deps.sh` runs abidiff upstream. [read]

### 4.6 Load RPC sketch
[inferred design]
- `int vbdev_lvs_load_bdev(const char *base_bdev_name, const struct vbdev_lvs_load_opts *opts, spdk_lvs_op_with_handle_complete cb_fn, void *cb_arg);` in `vbdev_lvol.c`/`.h`. The name `vbdev_lvs_load` is already taken by the static action at `1767`.
- Steps:
  1. `bdev = spdk_bdev_get_by_name(name)`; -ENODEV if missing. Refuse a base with md.
  2. Refuse if the bdev already has a store (walk `g_spdk_lvol_pairs` comparing `lvs_bdev->bdev`, including stores being removed): -EEXIST or -EBUSY. Refuse if a load is in progress for it: -EBUSY.
  3. Record the load as in progress.
  4. `_vbdev_lvs_examine(bdev, req, action)`, with `req->cb_fn` set to the RPC completion and `action` able to set `force_recover` (G2).
  5. At completion, remove the in-progress entry. If a remove arrived meanwhile, unload with abandon and fail with -ENODEV. Otherwise answer `{uuid, name, base_bdev, ...}`.
- RPC: `bdev_lvol_load_lvstore {bdev_name, force_recover?}`.

### 4.7 Unload: what exists, and why there is no RPC
- `vbdev_lvs_unload(lvs, cb_fn, cb_arg)` exists and is declared (`vbdev_lvol.c:489-493`, `vbdev_lvol.h:38`). It unregisters every lvol bdev and unloads the store **without touching the base bdev**. [read]
- It has one caller in the tree, the hot-remove handler with NULL callbacks (`vbdev_lvol.c:152`), plus the unit test `ut_lvs_unload` (`vbdev_lvol_ut.c:1594`). The only lvstore RPCs are create, rename, delete (destroy), get and grow (`vbdev_lvol_rpc.c:115, 162, 209, 877, 1017`). [read]
- Why there is no unload RPC: no code comment or document says (doc/lvol.md and CHANGELOG have nothing on it). [inferred] The module ties a store's life to its base bdev: examine loads it, and there is no load RPC. An unload RPC would leave a store that can be loaded again only by registering the base again, or by `bdev_examine`, and only once per registration.
- **Unload RPC sketch** [inferred design]: `bdev_lvol_unload_lvstore {uuid | lvs_name, abandon?}` → `vbdev_get_lvol_store_by_uuid_xor_name` (`vbdev_lvol_rpc.c:33-61`) → `vbdev_lvs_unload_ext(lvs, abandon, cb, request)`.
  - The callback fires after the desc is closed and the claim released (section 1.3), so the agent can load or delete the base at once.
  - Without P5a it can hang for ever on a dirty blob (section 2.4).
  - A second call gets -ENODEV, because `vbdev_get_lvs_bdev_by_lvs` returns NULL while removal is in progress (`444-451`).
  - lvol bdevs exported by nvmf are hot-removed from their subsystems first: the bdev layer sends REMOVE to their descs (`bdev.c:8697-8707`).

### 4.8 Tests: existing ones and how to write new ones
- **vbdev_lvol_ut**:
  - `ut_lvol_examine_disk` (`1258-1324`) and `ut_lvs_examine_check` (`1233-1255`) drive `vbdev_lvs_examine_disk` with knobs `g_lvserrno`, `g_lvolerrno`, `g_num_lvols`, `g_lvol_open_enomem`, `lvol_already_opened`. A load RPC test copies them, but asserts on the RPC callback, and asserts that `g_examine_done` stayed false. The stub `spdk_bdev_module_examine_done` fails fatally on a second call (`823-827`).
  - Stub `lvs_load` (`358-392`): on error it calls back, then `dev->destroy(dev)`, "On error blobstore destroys bs_dev itself ... completed after calling the callback". `spdk_bs_bdev_claim` (`408-418`) uses the `lvol_already_opened` knob.
- **Functional**:
  - `test/lvol/tasting.sh` reloads by `bdev_aio_delete`/`bdev_aio_create` (`12-125`); copy it for "unload RPC, then load RPC on an aio file".
  - Auto-examine off: start `spdk_tgt --wait-for-rpc`, `bdev_set_options --no-auto-examine`, then `framework_start_init` (as in `test/bdev/chaining.sh:186-193`).

---

## 5. Answers to the extra questions

**(a) How the claim is released on unload.**
- Section 1.3 has the chain: `spdk_bs_unload` → `bs_unload_finish` → `bs_free` → `spdk_io_device_unregister(bs, bs_dev_destroy)`, which is deferred until every bs channel is released → `bs_dev_destroy` → `bdev_blob_destroy` → `spdk_bdev_close` → `bdev_close` → `bdev_desc_release_claims`. Then the unload callback runs (`blobstore.c:3757, 3775`; `blob_bdev.c:428`; `bdev.c:9375-9377`). [read]
- No explicit "release claim" call exists. An unload that fails with an error other than -EIO never releases the claim (section 2.5). [read + inferred]

**(b) What the lvol module does when its base is resized.** [read]
- It only logs: `default: SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);` (`vbdev_lvol.c:164-166`).
- blob_bdev caches `blockcnt` at open (`blob_bdev.c:495`). Only `spdk_bdev_update_bs_blockcnt` (`519-525`) refreshes it, and only `rpc_bdev_lvol_grow_lvstore` calls that, before `spdk_lvs_grow_live` (`vbdev_lvol_rpc.c:1011-1012`).
- A base with open descriptors cannot shrink: `if (!TAILQ_EMPTY(&bdev->internal.open_descs) && bdev->blockcnt > size) { ret = -EBUSY;` (`bdev.c:5800-5803`).
- Events on an external snapshot bdev are also only logged (`vbdev_lvol.c:1911-1916`), REMOVE included.

**(c) Existing functional tests of base hot-remove.** [read]
- `test/lvol/hotremove.sh`:
  - `test_hotremove_lvol_store_base` (`68-80`): malloc base deleted under an empty store;
  - `test_hotremove_lvol_store_base_with_lvols` (`83-101`): base deleted under a store with one lvol; checks that the lvol bdev and the store are gone, and that `bdev_lvol_delete_lvstore` then fails;
  - `test_unregister_lvol_bdev` (`157-204`): base deleted with a snapshot, a clone and a second snapshot present.
- Harness: `spdk_tgt &`, `waitforlisten`, `run_test ...` (`206-219`); `check_leftover_devices` (`test/lvol/common.sh:24-29`).
- All of them use a **healthy** malloc base, so the unload's writes succeed. No test in `test/lvol` uses `bdev_error`, a failing base or a dirty blob.
- New-test pattern [inferred]:
  1. `bdev_malloc_create`, then `bdev_error_create Malloc0` gives `EE_Malloc0`.
  2. Create the store and a thick lvol on `EE_Malloc0`.
  3. `bdev_error_inject_error EE_Malloc0 all failure -n <large>` (schema `schema.yaml:2620-2650`).
  4. `bdev_lvol_resize` (fails, and leaves a dirty blob via the extent-page phase), or, in a fresh process right after load, `bdev_lvol_rename`.
  5. `bdev_error_delete EE_Malloc0` must **return**: stock code hangs until the RPC times out, because the reply comes from the unregister callback (`vbdev_error_rpc.c:44-51`).
  6. Then `bdev_lvol_get_lvstores` is empty, `bdev_malloc_delete Malloc0` succeeds, and `check_leftover_devices` passes.
- Count semantics of `-n` are in R4.

---

## 6. Where the code disagrees with the investigation

1. **"Blobstore itself does close the blob, as its unit test shows"** (facts C7). This is true, but for a subtle reason, and the consequence is worse than stated.
   - `blob_persist_complete_cb` passes 0 (`blobstore.c:1889`), so `blob_close_cpl` frees the blob (`9244-9258`), and the caller sees -EIO only through `seq->bserrno`.
   - lib/lvol keeps `ref_count = 1` **and a dangling `lvol->blob`** (`lvol.c:989-995`). A retried close, or `bdev_lvol_get_lvols` with no arguments (`vbdev_lvol_rpc.c:911-916`), is a use-after-free. [inferred]
   - Errors that are not IO completions inside the persist chain are reported as success, with the blob freed and nothing persisted. [inferred]
2. **The dirty-blob triggers are narrower** than "a first write into a fresh range of 512 clusters, a snapshot or a resize" (topics/02 line 205; skeptic schedule "Demotion with a dirty blob", step 2).
   - The state is set to CLEAN before the page chain is written (`2449`). In steady state (`bs->clean == 0`), a failed fresh-range write or snapshot leaves the blob CLEAN, and teardown completes.
   - The trap needs `bs->clean == 1`, that is, no successful metadata write since this load (`5026` vs `2554`, `2598-2602`), or a resize whose extent-page phase failed (`2489`), or -ENOMEM.
   - A snapshot never leaves the original blob dirty. 29555 removes the fresh-range trigger in every case [patch-text]. Section 2.3 has the details. [inferred]
3. **"Other errors leave it loaded"** (facts C7; topics/02 line 204). In effect it is orphaned, not loaded.
   - lib/lvol frees the lvols and `lvs` regardless of the result (`lvol.c:893-897, 909-910`), and vbdev frees `lvs_bdev` (`vbdev_lvol.c:358-375`). The blobstore keeps the desc and claim, and nothing can retry.
   - "Only -EIO is tolerated" also means: submission errors from blob_bdev other than -ENOMEM are not mapped to -EIO (`blob_bdev.c:119-121`). [read + inferred]
4. **"Only a restart of the SPDK process frees them"** (skeptic). A clean shutdown may not work either.
   - After a runtime failure, the base's REMOVE at shutdown is ignored because `removal_in_progress` is set, and `spdk_bdev_finish` waits.
   - After a failure during shutdown, `_vbdev_lvs_remove` calls `spdk_bdev_unregister` on dangling `lvol->bdev` pointers (`vbdev_lvol.c:480-486`; `lvol->bdev` is never reset).
   - Plan for SIGKILL. [inferred]
5. **"Unload with a base that fails every IO writes nothing and releases the base, as long as no blob is dirty"** (skeptic, could-not-break). This is also false while a blobstore operation holds a blob open (a snapshot or clone in flight). `spdk_bs_unload` then returns -EBUSY synchronously (`6026-6030`), after lib/lvol has freed `lvs`. [inferred]
6. **Destroy was not examined by the investigation.** `spdk_bs_destroy` has no EIO exception (`5823-5826`), and `_lvs_destroy_super_cb` ignores the result of the super blob delete (`lvol.c:927-937`). `vbdev_lvs_destruct` with a failed close revisits a freed `lvol_bdev` (`vbdev_lvol.c:637-643`, `393-398`). Destroy is not a teardown path for a failed base. [read + inferred]
7. **The trace step "spdk_blob_close (blob_sync_md on dirty blob)"** (task brief): close calls `blob_persist` directly (`9314`). This changes nothing.
8. **"A plain allocation with no copy and no waiting is safe: its insert is sent before the thread answers the freeze"** (topics/02 line 235, re-check L2.3). The insert message does run before the swap. But a *new* extent page id is stored only in `blob_insert_new_ep_cb` after the page write completes (`8986-8995`), possibly after the swap. It then lands in the clone's table, and the snapshot's persisted table misses it ("path 3", section 3.5). This is not md-page-0 corruption. The freeze-wait guard covers it; a guard that only refuses page 0 does not. [inferred]
9. **"No lvol RPC can force a recovery"** (topics/02 line 114). True of RPCs, but the blobstore already supports it (`spdk_bs_opts.force_recover`, `blob.h:307`, `blobstore.c:5074`). It is only missing from `spdk_lvs_opts` (`lvol.c:463-470`). A load-RPC option is cheap. [read]
10. **"Loading a named bdev needs no patch"** (facts C6) and the corrected "examine ties all slices together" (topics/02). Both confirmed. Two more traps:
    - a hot-remove during any load is silently dropped, and the base's unregister then hangs (`vbdev_lvol.c:143-153` vs `1705`);
    - the examine path writes (recovery masks, snapshot-marker cleanup) before it takes its claim (`1686`), so two concurrent loaders both write. [read + inferred]
11. **The P7 effort estimate** "load RPC about 60 to 80 lines in the lvol module" (facts C6). The C part is plausible, but 26.09 also requires a schema entry, a CLI parser and a doc example (or `private: true`), linted at build time (`include/Makefile:28-33`, `scripts/genrpc.py:79-278`). Coordinating with examine (a list of loads in progress), handling a remove during the load, and reporting per-lvol counts (`1583-1598`) add to it. [read + inferred]
12. **`bdev_lvol_create_lvstore` has a claim-failure bug** that the investigation did not mention: `req->bs_dev->destroy(req->bs_dev)` runs while the store is alive (`vbdev_lvol.c:184-189`). Do not copy that path. [read]
13. **Confirmed, no disagreement.**
    - md page 0 holds the lvol store's super blob: lvol creates it first (`lvol.c:611-612`), and `bs_create_blob` takes the first free page from 0 (`blobstore.c:6399`).
    - The md-page-0 outcome needs an extent page that already existed: `ctx->extent_page` is 0 only when the slot was non-zero at allocation (`190-206`).
    - Snapshot delete rewrites clone extent pages outside the per-page queue (`8364-8369`), and since it freezes the clone (`8476`), a freeze-wait guard covers it (agrees with R3).
    - bdev_examine works once per registration (`bdev.c:850-853`, `8715-8719`).
    - Neither this report nor the investigation found any upstream change for an unload without writes.

## 7. Not verified, or open
- Nothing was run. The use-after-free consequences, race path 3, the stale-unmap case and the shutdown hang are inferred from code.
- I did not trace how nvmf handles REMOVE on an lvol namespace, or how long that takes. That delay is part of steps 2 to 6 of the teardown.
- I read only the commit message and the blobstore.c/.h hunks of 29555 PS3, not its 839 lines of tests. R3 holds the authoritative account of that patch.
- The P5 sketches (`spdk_bs_set_abandoned`, `spdk_lvs_set_abandoned`, `vbdev_lvs_unload_ext`, `bdev_lvol_unload_lvstore`, `bdev_lvol_load_lvstore`) and the P7 sketch (`vbdev_lvs_load_bdev`) are proposals, not code that exists in the tree.
- Test line numbers were re-checked after writing; function start and end lines are exact for 26.09.0.
