# The blobstore fork

The fork holds SPDK's lvol stack with dnv's fixes and additions: copies of SPDK v26.09's
`lib/blob` (the blobstore), `lib/lvol` (lvol stores) and `module/bdev/lvol` (the lvol bdev and its
RPCs), with the 69 changes of the table in "The fork's changes against SPDK v26.09" below. It is
built out of tree against an unmodified, built SPDK v26.09 and linked into `dnv_tgt` and into
rebuilds of SPDK's own programs. Start with the top-level [README.md](../README.md) for the rules
and the quick start.

## Why it exists

dnv's data plane puts thin volumes in SPDK lvol stores: one store per slice on the pool's primary
controller node, and one per disk on each data node, whose thick lvols are the legs' sides. Stock
SPDK v26.09 has defects that matter for that use: a write acknowledged before its new
cluster's mapping is on disk, a snapshot race that overwrites metadata page 0, metadata persist
errors reported as success, leaked clusters after a failed allocation, a store on a failing base
that cannot be torn down, old bytes visible in a new thin cluster, a full store that answers a
generic error, and more. The F-suite reproduces them on stock SPDK (the stock baseline: 14 of its
23 cases fail there), and the fork fixes each. The fork also adds what dnv's flows need from the
lvol stack (the metadata region's size at creation, the clusters in use, the clusters that hold
data, hydrate and detach of an esnap clone, the load and unload RPCs), and carries upstream's
batched dirty recovery. It is a fork of the three directories, with SPDK's own function, library
and RPC names and its on-disk format, not a patched SPDK tree.

## What it is

| | |
|---|---|
| Base | SPDK `v26.09` = commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9` (the tag is an annotated tag; compare with `v26.09^{commit}`) |
| Changes | 69, one row each in the table of "The fork's changes against SPDK v26.09" below: 63 of dnv's own, and six upstream Gerrit reviews carried with their upstream authors (29522, 29523, 29524 and 29525 by David Cheng; 29555 and 29556 by Dilip Dalton) |
| Difference | `scripts/fork-diff.sh --stat`: 93 files, about +37,800 and -510 lines against `spdk-26.09/` |
| Files | 99 under `spdk/`: 27 of SPDK v26.09's files (21 that the fork changes, and 6 identical to upstream: the three `Makefile`s, `request.h` and `zeroes.c`, and SPDK's `LICENSE`) and 72 of the fork's own (23 in `test/lvol/dnv/`, 49 in `changelog.d/`) |

`spdk/` keeps SPDK's own directory layout, so a path under it is the same path in an SPDK tree, and
an upstream diff applies by path. It holds:

- `lib/blob/`, `lib/lvol/`, `module/bdev/lvol/`: the complete three directories;
- `include/spdk/blob.h`, `include/spdk/lvol.h`, `include/spdk_internal/lvolstore.h`;
- the three unit tests (`test/unit/lib/blob/blob.c/blob_ut.c`, `test/unit/lib/lvol/lvol.c/lvol_ut.c`,
  `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`; the directories are named like C files, as in
  SPDK);
- `test/lvol/dnv/`: the functional tests (the F-suite), their helpers `common.sh` and the on-disk
  inspector `bsinspect.py`, and the upstream reproducer `issue3113_md0_race.sh`;
- `test/json_config/config_filter.py`, `schema/schema.yaml`, `doc/jsonrpc.md.jinja2`, `doc/lvol.md`,
  the lvol part of SPDK's Python RPC client (`spdk/python/spdk/cli/lvol.py`), and `changelog.d/`.

The three upstream `Makefile`s in `lib/blob/`, `lib/lvol/` and `module/bdev/lvol/` are never run.
The build reads only their `C_SRCS` line (which C files make each library). They are kept so that
the three directories stay complete copies of SPDK's.

`blobstore/docs/upstream/` holds the six carried Gerrit reviews as saved from Gerrit,
byte-identical, with their `From:` and `Change-Id:` lines: `29522-ps1.patch`, `29523-ps2.patch`,
`29524-ps2.patch`, `29525-ps2.patch`, `29555-ps3.patch` and `29556-ps3.patch` (the review and the
patch set the fork carries), and the reproducer posted in SPDK issue 3113,
`issue-3113-repro-md0.sh`, which the F-suite runs as `test/lvol/dnv/issue3113_md0_race.sh` (the
same script with a line naming its origin).

## The fork's changes against SPDK v26.09

The fork is SPDK v26.09's files listed above with the 69 changes of the table below. To print its
whole difference from upstream, from the top-level folder:

```
scripts/fork-diff.sh            # a unified diff per changed file, against spdk-26.09/
scripts/fork-diff.sh --stat     # one line per changed file, then the totals
```

`--stat` gives 93 files, about +37,800 and -510 lines: SPDK's 21 changed files and the fork's 72
new ones. The diff compares every file under `spdk/` with the same path in an unmodified SPDK tree
(`spdk-26.09/`, which `scripts/bootstrap.sh` makes, or `--spdk-dir DIR`); it reads the files on
disk and uses no git, and it applies to a copy of that tree with `patch -p1`.

**How a change is made.** Every change to the fork gets a row in this table and a test, and keeps
SPDK's layout and names (rule 3 of the top-level [README.md](../README.md)); the steps are in "How
to change the fork" below. Elsewhere in this folder a change is cited as "fork change N".

The changes are numbered in the order in which they apply; a later one builds on the earlier ones.
Changes 2, 3, 4, 25, 61 and 62 are upstream Gerrit reviews, carried with their upstream author,
message, `Signed-off-by` and `Change-Id`; the patch set each one carries is saved in
[blobstore/docs/upstream/](docs/upstream/). The other 63 are dnv's. Each title is the change's
SPDK-style subject. Unit tests are in `blob_ut` (names that start with `blob_` or `bs_`),
`lvol_ut` (`lvol_`, `lvs_`, `test_lvs_load`) and `vbdev_lvol_ut` (`ut_`); F-suite scripts are in
`spdk/test/lvol/dnv/`. Later changes extend some of the tests a row names. "Upstream draft N" is
a draft report of a stock defect in [docs/upstream/](../docs/upstream/README.md).

| # | Title | What it changes, and why | Tests | Upstream review, author |
|---|---|---|---|---|
| 1 | `test/lvol: add dnv reproducers for blobstore and lvol defects` | Twelve F-suite scripts (`PHASE1` of `scripts/vm-run.sh`: ten that reproduce stock defects, and the controls `smoke` and `bsinspect_selftest`), their helpers `common.sh` and `bsinspect.py` (a read-only inspector of the on-disk format), and a copy of the reproducer of SPDK issue 3113. Each case reports the fixed behaviour as PASS and the defect as FAIL, so that each fix below has a test that fails on stock SPDK. | F-suite: the 12 scripts of `PHASE1`; `scripts/vm-run.sh stock-baseline` | - |
| 2 | `blob: preserve earlier errors in sequence-to-batch completion` | A batch made with `bs_sequence_to_batch()` that completes in `bs_batch_completion()` reports the accumulated error, as `bs_batch_close()` does: it reported the last I/O's status, so a failed earlier I/O counted as success and a buffer it never filled was used. | `blob_ut`: `blob_batch_read_error` | 29522, David Cheng |
| 3 | `lib/blob: never write an extent page over md page 0` | `blob_freeze_io()` waits for each channel's cluster allocation of the blob, so that a snapshot or a resize does not swap the cluster maps under an insert, and md page 0 is refused as an extent page: the insert wrote an extent page over md page 0, the lvol store's super blob, and the store then failed to load (SPDK issue 3113). A failed extent page write undoes the mapping. | `blob_ut`: `blob_snapshot_waits_for_cluster_alloc`, `blob_snapshot_waits_for_cow_alloc`, `blob_insert_cluster_write_fails`, `blob_insert_cluster_after_snapshot_write_fails`, `blob_insert_cluster_after_snapshot_md0`, `blob_insert_cluster_after_snapshot_enospc`, `blob_write_extent_page_refuses_md0`; F-suite: `snapshot_md0_race` | 29555, Dilip Dalton |
| 4 | `lib/blob: don't complete I/O to a new cluster before its mapping is persisted` | With an extent table, a new cluster is mapped in memory only once its extent page (and, for a new page, the metadata that points at it) is on disk, and an op of the allocating channel on that cluster queues behind the allocation: a second write to the cluster was acknowledged before its mapping was durable, and lost in a crash (SPDK issue 2144). A failed metadata sync undoes the mapping. | `blob_ut`: `blob_alloc_window_keeps_order`, `blob_alloc_window_other_channel`, `blob_alloc_failure_fails_queued_ops`, `blob_alloc_md_sync_fails`; F-suite: `alloc_window` | 29556, Dilip Dalton |
| 5 | `lib/blob: freeze also waits for cluster frees in flight` | A freeze also waits while a channel has a cluster free of the blob in flight (a new per-channel list): during the free of a whole-cluster unmap, a snapshot let the stale free release the clone's new cluster, which holds an acknowledged write, and a shrink let it read past the end of the cluster map. | `blob_ut`: `blob_snapshot_waits_for_cluster_free`, `blob_resize_waits_for_cluster_free` | - |
| 6 | `lib/blob: undo snapshot and delete-snapshot changes when their md sync fails` | A snapshot create or delete whose later metadata sync fails puts back everything it changed in the blob it had already modified (its parent, xattrs, place in the clone lists, back device, thin flag and cluster map): stock puts back part of it, the rest reaches the disk with that blob's next metadata write, and after a reload two blobs map the same clusters. Items 1, 2, 3, 5, 6 and 7 of upstream draft 17. | `blob_ut`: `blob_snapshot_origblob_sync_fails`, `blob_snapshot_newblob_sync_fails`, `blob_esnap_snapshot_sync_fails`, `blob_delete_snapshot_clone_sync_fails`, `blob_delete_snapshot_last_sync_fails`, `blob_delete_snapshot_clone_sync_landed_fails` | - |
| 7 | `lib/blob: report metadata persist errors to every waiter` | A failed persist reaches every waiter coalesced into it and leaves the blob dirty, so that its next sync or close writes it; no free md page is -ENOSPC; a close frees the blob on every error but -ENOMEM. In stock only the waiter whose own I/O failed learns of it, and an error without I/O reaches none: running out of md pages while a blob's metadata grows loses an acknowledged write. | `blob_ut`: `blob_persist_failure_redirties`, `blob_persist_error_reaches_all_waiters`, `blob_persist_md_exhausted_fails_write`, `blob_snapshot_newblob_md_exhausted`, `blob_close_frees_on_io_error_keeps_on_enomem`, `blob_persist_serialize_enomem_keeps_blob`, `blob_persist_queued_uses_own_seq`, `blob_unmap_free_fails_keeps_cluster`, `blob_create_failure_releases`, `blob_persist_failure_root_on_disk_keeps_pages`, `blob_persist_failed_insert_not_written_by_next`; F-suite: `md_exhaustion` | - |
| 8 | `lib/lvol: put the old name back when a rename fails` | A store or lvol rename whose metadata sync fails sets the old name again, which the blob's next metadata write writes: otherwise the new name reached the disk, and after a reload the store or lvol had the name the caller was told could not be set, a name another lvol may have taken meanwhile. | `lvol_ut`: `lvol_rename`, `lvs_rename` (with a failing sync) | - |
| 9 | `lib/blob: release the cluster and md page of a failed allocation` | A failed copy-on-write read, a failed write or device copy, and a missing request set give back the cluster and the extent md page that the allocation claimed (after a failed write or copy the cluster is first cleared with the blob's clear method, as it may hold part of the parent's data): they leaked until a dirty load. A failed insert whose metadata write may have reached the disk keeps its claim (change 58). | `blob_ut`: `blob_alloc_cow_write_fails_releases`, `blob_alloc_cow_read_fails_releases`, `blob_alloc_no_reqs_releases_md_page`, `blob_alloc_spare_md_page_released_once` | - |
| 10 | `lib/lvol: pass the validated options copy to setup_lvs_opts` | `spdk_lvs_init()` builds the blobstore options from its own copy of `spdk_lvs_opts`, which honours `opts_size`: for a caller built against an older, shorter struct it read the md page size and the esnap callback from the memory after the caller's struct. | `lvol_ut`: `lvs_init_short_opts` | - |
| 11 | `lib/blob: optionally zero a thin cluster before mapping it` | `spdk_bs_opts.zero_on_alloc` (default off, nothing on disk): a new thin cluster that gets no data from a parent is zeroed with one Write Zeroes before its mapping is persisted, and a Write Zeroes to never-written thin space completes without allocating. Without it a new cluster reads what a deleted blob left there, another volume's data. | `blob_ut`: `bs_opts_zero_on_alloc`, `blob_zero_on_alloc_thin`, `blob_zero_on_alloc_clone_empty_parent`, `blob_zero_on_alloc_write_zeroes_fails_releases`, `blob_zero_on_alloc_two_threads`, `blob_write_zeroes_unallocated_noop`; F-suite: `zero_on_alloc` | - |
| 12 | `lib/lvol: pass zero_on_alloc to the blobstore` | `spdk_lvs_opts.zero_on_alloc` (default false), passed to the blobstore by `spdk_lvs_init()` and `spdk_lvs_load_ext()`, so that an lvol store can turn it on. It is not stored: every load passes it again, and `spdk_lvs_load()` loads with it off. | `lvol_ut`: `lvs_init_zero_on_alloc`, `lvs_load_zero_on_alloc` | - |
| 13 | `bdev/lvol: add bdev_lvol_set_options with zero_on_allocate` | The RPC `bdev_lvol_set_options {zero_on_allocate}` (CLI `--zero-on-allocate`): a setting of the lvol bdev module for every store it creates or loads, as a per-store flag on disk would change the format. It is in `save_config`, and a change is refused with -EBUSY while a store exists or a create or a load is in flight. | `vbdev_lvol_ut`: `ut_lvol_set_opts`; F-suite: `options_config`, `zero_on_alloc` | - |
| 14 | `bdev/lvol: complete ENOSPC as NVMe Capacity Exceeded` | An lvol write or Write Zeroes that fails with -ENOSPC (no free cluster, or no free md page) completes with the NVMe status Capacity Exceeded, not as a generic failure that a Linux host reports as EIO: a host can tell a full store, which growing it cures, from a failing device. | `vbdev_lvol_ut`: `ut_lvol_io_enospc`; `blob_ut`: `blob_thin_write_enospc`; F-suite: `no_space_status` | - |
| 15 | `lib/blob: report the real growth limit` | `spdk_bs_get_max_growable_size()` (`max_growable_size` of `bdev_lvol_get_lvstores`) is computed from the used-cluster mask region the store has on disk (`max_used_cluster_mask_len`), not from `md_len` alone: with a metadata ratio below 100 it reported too little, even less than the store's own size. | `blob_ut`: `bs_max_growable_size_small_md`, `bs_max_growable_size_v2`, `bs_grow_limit_32bit`, `bs_test_grow_unclean`; F-suite: `growth_reserve` | - |
| 16 | `lib/blob, lib/lvol, bdev/lvol: optional growth reserve at lvstore creation` | An opt-in room for the used-cluster mask at creation, off by default: `spdk_bs_opts.max_growable_clusters`, `spdk_lvs_opts.max_growable_size` and `max_growable_size` of `bdev_lvol_create_lvstore` (CLI `--max-growable-size`). Without it a store created small grows only as far as a high metadata ratio allows, which also allocates md pages in proportion. | `blob_ut`: `bs_grow_reserve`; `lvol_ut`: `lvs_init_max_growable_size`; `vbdev_lvol_ut`: `ut_lvs_create_max_growable_size`; F-suite: `growth_reserve` | - |
| 17 | `lib/lvol: compute the md page count in 64 bits` | `spdk_lvs_init()` computes the cluster count and the md page count in 64 bits, and refuses (-EINVAL) a device of more than UINT32_MAX clusters or an md page count of UINT32_MAX or more: the 32-bit arithmetic wrapped, and a large store got a fraction of the md pages it asked for. | `lvol_ut`: `lvs_init_md_pages_64bit` | - |
| 18 | `lib/blob, bdev/lvol: report total and used md pages` | `spdk_bs_total_md_page_count()` and `spdk_bs_used_md_page_count()`, and `total_md_pages` and `used_md_pages` in `bdev_lvol_get_lvstores`: a store's md pages are fixed at creation, when they run out lvol creates and writes fail while clusters may be free, and nothing reported how many were used. | `blob_ut`: `bs_md_page_counters`; F-suite: `md_exhaustion` | - |
| 19 | `lib/blob: add spdk_bs_set_abandoned()` | `spdk_bs_set_abandoned()` and `spdk_bs_is_abandoned()`: a one-way switch after which the blobstore writes nothing more to its device (each write completes with -EIO; one already submitted is not recalled), a close writes no metadata, and the unload writes neither the masks nor the clean flag but still releases the device. For a failed load, a deposed primary, a failing base. | `blob_ut`: `bs_abandon_no_writes`, `bs_abandon_unload_busy`, `bs_abandon_zero_on_alloc`, `blob_esnap_abandon_close`, `blob_esnap_abandon_deferred_unload` | - |
| 20 | `lib/lvol: abandon on failed loads, and spdk_lvs_set_abandoned()` | Every unload after a failed lvol store load abandons the blobstore first, and `spdk_lvs_set_abandoned()` lets a caller abandon a store: a load that failed after the blobstore loaded (a name collision, say) wrote the masks and the clean flag to a store this process never used, and a dirty store's next load skipped recovery. | `lvol_ut`: `lvs_load_failure_abandons`, `lvs_set_abandoned`; F-suite: `failed_load_clean_flag` | - |
| 21 | `bdev/lvol: vbdev_lvs_unload_ext() with abandon` | `vbdev_lvs_unload_ext(lvs, abandon, ...)` unloads a store without writing to its base (host writes to its lvol bdevs fail with -EIO from then on), and the examine path abandons a store it loaded but cannot claim: it wrote the masks and the clean flag to a store whose base another module held. | `vbdev_lvol_ut`: `ut_lvs_unload_abandon`, `ut_lvol_examine_failure_abandons`; F-suite: `load_unload_rpc` | - |
| 22 | `lib/lvol: a failed blob close still closes the lvol (except on -ENOMEM)` | `lvol_close_blob_cb()` closes the lvol on every error but -ENOMEM, as `spdk_blob_close()` closes the blob: the lvol stayed open with a freed blob, which a retried close or `bdev_lvol_get_lvols` read, and its store, on a failing base, could never unload. | `lvol_ut`: `lvol_close_enomem`, `lvol_close_error_then_unload`; F-suite: `failing_base_teardown` | - |
| 23 | `lib/lvol: spdk_lvs_unload always calls back, and never orphans the blobstore` | `spdk_lvs_unload()` and `spdk_lvs_destroy()` always call back: 0 or -EIO once the store is unloaded and its base released, -EBUSY or -ENOMEM when they refused before touching it. Stock frees the lvols and the store before it knows the blobstore's result, so a failed blobstore unload leaves a blobstore that keeps the base claimed with nothing to retry it, and two of its exits never call back. | `lvol_ut`: `lvs_unload_enomem`, `lvs_unload_bs_result`, `lvs_unload_bs_error_abandons`, `lvs_unload_bs_busy_retry`, `lvs_unload_lvol_busy`, `lvs_destroy_refused`, `lvs_destroy_bs_error_releases`, `lvs_super_blob_close_enomem`; F-suite: `failing_base_teardown` | - |
| 24 | `bdev/lvol: tolerate failed lvol closes and refused unloads` | The lvol bdev module follows changes 22 and 23: it clears `lvol->bdev` when the bdev goes, closes again an lvol whose close failed with -ENOMEM, keeps the store of a refused unload (at a removal, the shutdown, the module's fini, a failed examine; a hot-remove of the base retries), and its RPCs and lookups skip stores being removed and lvols without a bdev. It used freed memory, left removals hanging and kept bases claimed. With changes 19 to 23, one stuck store (a failing base, a failed load) can be dropped without restarting the process. | `vbdev_lvol_ut`: `ut_lvol_hotremove_close_fails`, `ut_lvs_unload_refused`, `ut_lvs_create_claim_fails`, `ut_lvs_unload_close_enomem_retry`, `ut_lvs_removal_hidden`, `ut_lvol_hotremove_refused_retry`, `ut_lvol_destroy_close_fails`, `ut_lvs_remove_skips_closed_lvol`, `ut_bdev_finish_unload_refused`, `ut_lvol_examine_failure_unload_refused`, `ut_lvol_destroy_in_progress`, `ut_lvs_destroy_refused_or_final`, `ut_lvs_unload_close_in_flight`, `ut_lvs_unload_close_retry_cancelled`, `ut_lvs_unload_lvol_delete_in_flight`, `ut_lvs_destroy_lvol_delete_in_flight`; F-suite: `failing_base_teardown` | - |
| 25 | `blob: validate metadata during dirty recovery` | Dirty recovery checks descriptor lengths and extent and page numbers before it uses them, counts once a cluster that two blobs map, and fails the load with -EILSEQ when a page of a live metadata chain is invalid: it truncated such a chain silently, dropping a blob or counting its clusters twice, and still wrote the rebuilt masks. | `blob_ut`: `bs_load_blobid_mask_read_failure`, `bs_load_pool_nomem`, `blob_dirty_recovery_pool_nomem`, `blob_dirty_recovery_multiple_extent_pages`, `blob_dirty_recovery_invalid_extents`, `blob_dirty_recovery_force_write_failure`, `blob_dirty_recovery_reserved_cluster`, `blob_dirty_recovery_corrupt_chain`; F-suite: `recovery_validation` | 29523, David Cheng |
| 26 | `lib/lvol: add force_recover to spdk_lvs_opts` | `spdk_lvs_opts.force_recover` (default false), passed to the blobstore by `spdk_lvs_load_ext()`: the masks of a store whose super block says clean are rebuilt all the same, for a store whose clean state is not trusted (`force_recover` of the load RPC, change 28). | `lvol_ut`: `lvs_load_force_recover`; F-suite: `load_unload_rpc` | - |
| 27 | `bdev/lvol: track loads in progress; a base removed during a load is unloaded` | The module keeps a list of loads in progress: a removal of the base during a load unloads the store, abandoned, once the load is over; an unload or a destroy while the store's lvols open is refused with -EBUSY; a second examine of the bdev is skipped; the shutdown waits for a load. Stock drops such a removal and keeps the base claimed for ever, or frees lvols whose opens are in flight. | `vbdev_lvol_ut`: `ut_lvol_hotremove_during_lvs_load`, `ut_lvol_hotremove_during_lvol_open`, `ut_lvol_examine_load_in_progress`, `ut_lvs_remove_during_lvol_open`, `ut_lvol_destroy_during_lvol_open`, `ut_bdev_finish_during_load`, `ut_lvol_examine_open_enomem_retry`, `ut_lvs_rename_during_lvol_open`; F-suite: `hotremove_during_load` | - |
| 28 | `bdev/lvol: add bdev_lvol_load_lvstore` | The RPC `bdev_lvol_load_lvstore {bdev_name, force_recover}` (`vbdev_lvs_load_bdev()`) loads the store on a named bdev, with auto examine off, and answers once the load and the lvol opens are over with `{uuid, name, base_bdev, lvols_found, lvols_opened}`, or with the error. Examine loads a store once per registration of its base and reports nothing; a controller that takes over a store must load it, know the result, and retry. | `vbdev_lvol_ut`: `ut_lvs_load_bdev`, `ut_lvs_load_bdev_refused`, `ut_lvs_load_bdev_hotremove`; F-suite: `load_unload_rpc`, `hotremove_during_load` | - |
| 29 | `bdev/lvol: add bdev_lvol_unload_lvstore` | The RPC `bdev_lvol_unload_lvstore` (`uuid` or `lvs_name`, and `abandon`) unloads a store and answers `true` once its base bdev is released; with `abandon`, nothing more is written to the base. In stock only a hot-remove of the base or the shutdown unloads a store, and a controller that hands a store over, or is deposed, must unload it. | `vbdev_lvol_ut`: `ut_lvs_unload_rpc_path`; F-suite: `load_unload_rpc` | - |
| 30 | `bdev/lvol: track lvol store creates in progress` | `bdev_lvol_create_lvstore` waits for a load that is reading its bdev, a create on a bdev with a create in flight is refused with -EBUSY, and a removal of the base during the create ends it with -ENODEV: stock writes a new store over one being loaded, and drops a removal during `spdk_lvs_init()`, keeping the base for ever. | `vbdev_lvol_ut`: `ut_lvs_create_during_load`, `ut_lvol_hotremove_during_lvs_create` | - |
| 31 | `lib/blob: zero a deleted blob's root md page before its other md pages` | A delete zeroes the blob's root md page before its other md pages, so that an interrupted delete leaves the whole blob or nothing: with change 25, an interrupted delete of a blob whose metadata spans more than one page made the whole dirty load fail. | `blob_ut`: `blob_delete_md_chain_power_failure` | - |
| 32 | `lib/blob: size the metadata region at creation (md_size)` | `spdk_bs_opts.md_size`: the metadata region's size at creation, a whole number of clusters, after which data starts, also after loads and grows, with no on-disk format change; `spdk_bs_get_md_size()` reports the region. The store's metadata region is the concat's member 0 (decision row 13). | `blob_ut`: `bs_md_size_helper`, `bs_md_size_layout`, `bs_md_size_refused`, `bs_md_size_io_split`, `bs_md_size_grow_live`; F-suite: `md_size` | - |
| 33 | `lib/lvol: pass md_size to the blobstore at lvol store creation` | `spdk_lvs_opts.md_size`, passed to the blobstore by `spdk_lvs_init()`, which then does not use the metadata ratio. | `lvol_ut`: `lvs_init_md_size`; F-suite: `md_size` | - |
| 34 | `bdev/lvol: md_size on bdev_lvol_create_lvstore; report md_size` | The parameter `md_size` of `bdev_lvol_create_lvstore` (CLI `--md-size`; refused together with `num_md_pages_per_cluster_ratio`), and the field `md_size` of `bdev_lvol_get_lvstores`. | `vbdev_lvol_ut`: `ut_lvs_create_md_size`; F-suite: `md_size` | - |
| 35 | `lib/blob: add spdk_bs_get_used_clusters()` | The store's set of clusters in use (the metadata region, every cluster a blob maps, the clusters claimed whose metadata is not on disk yet), copied under the lock that claims and releases take: the agent builds each data mirror's bitmap from it ([mirror/design/CONTRACTS.md](../mirror/design/CONTRACTS.md) section 1, item 1). | `blob_ut`: `bs_used_clusters`, `blob_used_clusters_in_flight`; F-suite: `used_clusters` | - |
| 36 | `bdev/lvol: add bdev_lvol_get_lvstore_used_clusters` | The RPC of change 35: the set as ranges of the store's clusters, in pages (`start_cluster`, `max_ranges`; `next_cluster`, `more`), each page a copy of its own. | `vbdev_lvol_ut`: `ut_lvol_cluster_ranges`; F-suite: `used_clusters` | - |
| 37 | `lib/blob: document that a failed insert releases its cluster` | Documentation and a test step: the clusters that the metadata on disk may map and the set of change 35 leaves out. Change 58 replaces the rule for a failed insert (its claim is kept); the cluster that an unmap frees in a blob without an extent table (lvol blobs always have one) stays out. | `blob_ut`: a step of `blob_used_clusters_in_flight` | - |
| 38 | `lib/blob: add spdk_blob_get_allocated_clusters()` | The clusters that hold data in a blob or in its ancestor snapshots, and the external snapshot its chain ends in: the has-data bitmap of a clone's source (decision row 24), which the CN agent's `GetThinDeviceBm` answers from. | `blob_ut`: `blob_allocated_clusters`, `blob_allocated_clusters_busy`, `blob_esnap_allocated_clusters`; F-suite: `allocated_clusters` | - |
| 39 | `bdev/lvol: add bdev_lvol_get_allocated_clusters` | The RPC of change 38, paged as in change 36, also for a degraded lvol (found by UUID or `lvs_name/lvol_name`). | `vbdev_lvol_ut`: `ut_lvol_get_allocated_clusters`; F-suite: `allocated_clusters` | - |
| 40 | `lib/blob: correct two claims of the allocated clusters docs` | Documentation and two test steps: a cluster is listed from its mapping on, while its first write may still be in flight; a clear bit reads the external snapshot only below the smallest size in the chain, and zeroes past it. | `blob_ut`: steps of `blob_allocated_clusters` and `blob_esnap_allocated_clusters` | - |
| 41 | `lib/blob: hydrate a range of a clone's clusters` | `spdk_bs_blob_hydrate_range()`: every cluster of the range that the clone does not map, and whose parent does not read zeroes there, is allocated and filled with its parent's data (the others stay unallocated), on the metadata thread, while host I/O goes on, for the clone and transfer of decision row 24. A cluster is looked at again after each step, so that a step queued behind another allocation does not skip it. | `blob_ut`: `blob_esnap_hydrate_races_write`; the mutant `hydrate_race` | - |
| 42 | `lib/blob: detach an esnap clone from its external snapshot` | `spdk_bs_blob_detach_external_parent()`: the clone keeps the clusters it maps, the others become holes that read zeroes, and the external snapshot's device is released (decision row 24). It waits for the cluster allocations in flight, not for reads in flight to the external snapshot, which `blob.h` leaves to the caller. | `blob_ut`: `blob_esnap_detach_reads_zeros`, `blob_esnap_detach_split_op` | - |
| 43 | `test/lvol: add dnv cases for md_size, used and allocated clusters` | The F-suite scripts `md_size.sh`, `used_clusters.sh` and `allocated_clusters.sh`, and two `bsinspect.py` commands they use: changes 32 to 39 through their RPCs on a test VM. | F-suite: `md_size`, `used_clusters`, `allocated_clusters` | - |
| 44 | `lib/blob: complete the error lists of the allocated clusters docs` | Documentation only: the -EBUSY lists of changes 38 and 39 name hydrate and detach (changes 41 and 42), which hold the same lock, and the RPC's documents name -ENOMEM and -EOVERFLOW. | none (no code) | - |
| 45 | `test/lvol: dnv F-suite: a degraded lvol, paging, and a firmer in_flight` | `allocated_clusters.sh` gets the case `degraded` (the RPC on an esnap clone whose external snapshot is gone, found by UUID and by alias) and reads a three-range lvol one range per page; `used_clusters.sh`'s `many_ranges` also reads its answer in pages of 100 ranges, and `in_flight` waits for the write's claim instead of a fixed second (INCONCLUSIVE when the claim does not come). | F-suite: `allocated_clusters`, `used_clusters` | - |
| 46 | `test/lvol: dnv F-suite: exact paging and setup checks` | Three checks as strong as their cases claim: `many_ranges` checks every page of the answer (its range count, `more`, `next_cluster`); `degraded` reports FAIL, not INCONCLUSIVE, when a setup step fails after its check before the unload found a mismatch; `in_flight` takes "the write took one cluster" from `free_clusters` of `bdev_lvol_get_lvstores`, not from the RPC under test. | F-suite: `used_clusters`, `allocated_clusters` | - |
| 47 | `bdev/lvol: no destruct error for a failed unload at shutdown` | At shutdown, the destruct of a store's last lvol bdev completes with 0 when the store's unload fails (the module logs the error): with the error, `spdk_bdev_finish()` read the bdev's name, freed with its lvol by the unload, and removed the bdev from its list a second time. Stock has the same code (upstream draft 14). | `vbdev_lvol_ut`: `ut_bdev_finish_unload_error` | - |
| 48 | `bdev/lvol: no destruct error for a failed close at shutdown` | While the module shuts down, a failed close of an lvol bdev that is not its store's last completes the destruct with 0 (the error logged), except with -ENOMEM: `spdk_bdev_finish()` took the error for a failed unregister and removed the bdev from its list a second time. Outside shutdown the error goes on. | `vbdev_lvol_ut`: `ut_bdev_finish_close_error` | - |
| 49 | `bdev/lvol: refuse an lvol delete at shutdown` | `vbdev_lvol_destroy()` refuses with -ESHUTDOWN once the module's fini started, as a store create is refused: a `bdev_lvol_delete` answered then closed the store's last open lvol, that close unloaded the store and freed its lvols, and the delete went on with the freed lvol. | `vbdev_lvol_ut`: `ut_lvol_destroy_at_shutdown` | - |
| 50 | `lib/blob: clear a stale cluster shift at load` | `bs_init_per_cluster_fields()` clears `io_units_per_cluster_shift` and `pages_per_cluster_shift` when their count is not a power of two: a load kept the options' shift for a store whose cluster is not a power-of-two number of io units, and IO past a blob's first cluster went to the wrong cluster, with no error (decision row 77; upstream draft 1). | `blob_ut`: `bs_load_cluster_not_pow2_io_units` | - |
| 51 | `lib/blob: changelog: the stale cluster shift misplaced IO past a blob's first cluster` | The changelog entry of change 50 says what goes wrong: the blob's whole first cluster maps right, and every io unit past it maps into a lower cluster. No code change. | none (no code) | - |
| 52 | `lib/lvol: hydrate a range of an lvol and detach its external parent` | `spdk_lvol_hydrate_range()` and `spdk_lvol_detach_external_parent()`: changes 41 and 42 for an lvol, on the store's thread; -ENODEV for an lvol not open or degraded, -EBUSY while it is being closed or deleted or another hydrate or detach runs. A new field of the private `struct spdk_lvol`, `parent_op_in_progress`, makes `spdk_lvol_destroy()`, `spdk_lvs_unload()` and `spdk_lvs_destroy()` refuse with -EBUSY while either runs, as they would free the lvol under its completion. The hydrate gives its channel back with `spdk_put_io_channel()`, as `spdk_bs_free_io_channel()` would drop the esnap channels of other clones on the thread. | `lvol_ut`: `lvol_hydrate_range`, `lvol_detach_external_parent` | - |
| 53 | `bdev/lvol: add bdev_lvol_hydrate and bdev_lvol_detach_parent_bdev` | The RPCs of change 52. `bdev_lvol_hydrate {name, start_cluster, num_clusters}` answers when the range is done, with `{cluster_size, start_cluster, num_clusters, unallocated_clusters}`; `bdev_lvol_detach_parent_bdev {name, parent}` answers `true`, `parent` being a guard that must equal the stored external snapshot id (case ignored) on an esnap clone, and a thin lvol without a parent answers `true` with or without it (a retried detach whose answer was lost). Errors are the negative errno. The module refuses a delete of the lvol, and an unload or a destroy of its store, with -EBUSY during either, before it unregisters anything; a removal of the base is retried until the operation ends; at shutdown the unload waits for it. | `vbdev_lvol_ut`: `ut_lvol_hydrate_detach`; F-suite: `esnap_hydrate_detach` | - |
| 54 | `test/lvol: add dnv cases for hydrate and detach of an esnap clone` | The F-suite script `esnap_hydrate_detach.sh`, on an esnap clone of a source over NVMe-oF: hydrate of ranges, again (idempotent), under host writes (reads of the source slowed by bdev QoS); detach and its holes, the source's delete and a reload; the refusals with their codes (also a degraded clone, and a delete and an unload during a hydrate); a kill -9 in mid-hydrate, a dirty load and a second hydrate. | F-suite: `esnap_hydrate_detach` | - |
| 55 | `lib/blob: a hydrate takes turns with the writes queued behind it` | A hydrate step's completion sends the next step to its thread as a message, so that the writes queued behind its allocation on the same channel run between two steps: they queued again behind each next allocation and waited for the whole range. Stock inflate and decouple have the same pattern, unchanged (upstream draft 19). | `blob_ut`: `blob_esnap_hydrate_yields_to_writes` | - |
| 56 | `lib/blob: a failed channel to an external snapshot fails the op, not the process` | When an external snapshot's device cannot give a channel (its source unreachable: a bdev_nvme controller resetting, with `bdev_retry_count` 0), `bs_sequence_start_blob()` fails the op with -ENOMEM in a debug build too, where stock asserts; every caller already fails its op with that error (upstream draft 20). | `blob_ut`: `blob_esnap_channel_fails` | - |
| 57 | `lib/blob: give an esnap channel back through its device when a channel goes` | A blobstore channel that goes gives its channels to external snapshots back through the device that made them (its `destroy_channel()`), not with `spdk_put_io_channel()`: the bdev esnap device counts its channels there, and stock never frees the device of an esnap clone read on a thread whose blobstore channel goes before the clone's close or detach (a leak LeakSanitizer reports; upstream draft 18). | `blob_ut`: `blob_esnap_bs_channel_gives_back` | - |
| 58 | `lib/blob: keep the claim of a failed cluster insert` | A cluster insert whose metadata write fails after it may have reached the disk (the existing extent page's write submitted, the sync's root page write submitted, or the entry written by an earlier persist) keeps its cluster, and a new extent page, claimed: in the used-cluster set, mapped by no blob, kept by a clean unload, freed by a load that runs recovery unless the metadata on disk maps it. A failure before any such write still releases everything. With a release, a thick blob created next could take the cluster, and after a reload two blobs mapped it; with the claim kept, the set, and a mirror's data bitmap built from it, covers every cluster the disk may map (decision row 76). | `blob_ut`: `blob_insert_cluster_write_landed_keeps_claim`, `blob_alloc_md_sync_landed_keeps_claim`, `blob_insert_written_by_earlier_persist_keeps_claim`, `blob_insert_cluster_after_snapshot_sync_landed_fails`, `blob_insert_cluster_dirty_mark_fails_releases` | - |
| 59 | `lib/blob: a clone create fails when its new blob is not made` | A clone create whose new blob is not made (its create, the metadata sync, fails, or its open) releases the snapshot and fails with the error: stock opens the id the failed create gave back and adds a NULL blob to the snapshot's clones (an assert in a debug build, a NULL dereference). After a failed open the clone stays on disk, listed at the next load. Item 4 of upstream draft 17. | `blob_ut`: `blob_clone_newblob_create_fails` | - |
| 60 | `lib/blob: free a snapshot's own clusters when a load ends its delete` | The load's recovery of a snapshot delete interrupted after the clone's metadata sync (`bs_delete_corrupted_blob()`) clears only the cluster entries that the clone maps, rewrites the snapshot's extent pages with what it keeps, and frees the rest. It does so only while the clone is as the delete's clone sync left it; otherwise (the store went on after two failed writes of the delete), and when a rewrite fails, it clears the whole map, as stock always does: the snapshot's clusters under the clone's own then stay in use, mapped by no blob (a leak, not a double use; upstream draft 21). | `blob_ut`: `blob_delete_snapshot_power_failure_own_clusters` | - |
| 61 | `blob: add batched dirty recovery` | `recovery_qd` of `spdk_bs_opts` (default 0, the serial scan). Above 1, a dirty load reads the metadata region in chunks of up to 256 pages with up to `recovery_qd` reads in flight, then the chains and extent pages of the blobs it found, and rebuilds the masks serially; a chunk whose read fails is read again page by page, a read that still fails or invalid metadata fails the load without rewriting the masks, and a failed allocation falls back to the serial scan. The serial scan's dependent reads, one page at a time, make a dirty load of a large store slow. In the fork `recovery_qd` follows the fork's own fields, and `spdk_bs_opts` is 116 bytes. | `blob_ut`: `blob_dirty_recovery_replay_read_failure`, `blob_dirty_recovery_replay_bad_crc`, `blob_dirty_recovery_multiple_extent_pages_batched`, `blob_dirty_recovery_multiple_extent_pages_fallback`, `blob_dirty_recovery_force_write_failure_batched`, `blob_dirty_recovery_reserved_cluster_batched`, `blob_dirty_recovery_reserved_cluster_fallback`, `blob_dirty_recovery_corrupt_chain_batched`, `blob_dirty_recovery_corrupt_chain_fallback`, `blob_dirty_recovery_scan_read_retry`, `blob_dirty_recovery_scan_read_failure`, `blob_dirty_shutdown_batched_recovery`, `blob_dirty_shutdown_batched_recovery_fallback_after_partial_commit`, `blob_dirty_shutdown_recovery_compare_legacy_and_batched` | 29524, David Cheng |
| 62 | `lvol: enable batched dirty recovery` | `lvs_bs_opts_init()` sets `recovery_qd` to 16, upstream's constant, so that every lvol store load (`spdk_lvs_load()`, `spdk_lvs_load_ext()`, and through them examine, `bdev_lvol_load_lvstore` and `force_recover`) takes the batched scan, with no option, RPC parameter or environment variable to turn it off (decision row 137); the blob API's default stays the serial scan. | `lvol_ut`: `test_lvs_load` (asserts the `recovery_qd` the load gets) | 29525, David Cheng |
| 63 | `test/blob: run every dirty load in both recovery modes` | `ut_bs_dirty_load()` first loads a copy of the image in the mode the caller did not ask for, then does the caller's load; both must succeed and agree on the used-page, used-blobid and used-cluster masks, the free-cluster count and the whole device, and a batched load must not fall back. The states the fork's tests build (failed persists and inserts, md page exhaustion, the allocation window, interrupted deletes and snapshots, esnap clones) are then recovered by the batched scan that every lvol store load takes. | `blob_ut`: every test whose dirty load goes through `ut_bs_dirty_load()`, upstream's included | - |
| 64 | `test/lvol: dnv F-suite: hotremove_during_load: a read delay for the batched scan` | `hotremove_during_load` delays every read by 500 ms (`F9_READ_US`), so that the removal of the base still arrives during the dirty load: the batched scan makes that load about 14 delayed reads long (the serial scan, about 76). | F-suite: `hotremove_during_load` | - |
| 65 | `test/blob: run the md_size and grow tests' recovery loads in both modes` | The recovery loads of `ut_bs_load_logged()` and `ut_bs_load_blockcnt()` run in both modes too (on a logged device the caller's write log is kept, and the other load's writes are held to the caller's rule); `bs_md_size_layout` gets a dirty load of a store with `md_size` and a growth reserve; every batched load of an image that needs recovery must read several md pages at once. So the batched scan is tested on the layout of every slice store the lab makes, a store grown live, a version 2 store and a store after a failed offline grow, and a silent fall-back to the serial scan fails. | `blob_ut`: `bs_md_size_layout`, `bs_md_size_io_split`, `bs_md_size_grow_live`, `bs_max_growable_size_small_md`, `bs_max_growable_size_v2`, `bs_test_grow_unclean`; with change 63, the 288 dirty loads through the load helpers (24 tests in the 5 configurations) run in both modes; the file's other direct `spdk_bs_load()` calls (about 45, mostly upstream's) run one | - |
| 66 | `test/blob: make the dirty load of blob_esnap_detach_reads_zeros recover` | The test writes and syncs an xattr before its dirty load, so that the load finds a dirty super block and replays the metadata (it found a clean one, and tested a second clean load), and `ut_bs_dirty_load()` asserts that every image it loads needs recovery. | `blob_ut`: `blob_esnap_detach_reads_zeros` | - |
| 67 | `lib/blob: check the super block's layout before a load uses it` | `bs_super_check_layout()`, at the end of `bs_super_validate()` (after the bstype's -ENXIO and the size check) and in `spdk_bs_dump()` before the parse, answers -EILSEQ, with a notice that names the field, for a layout the blobstore cannot use: a cluster size of 0, not a multiple of 4 KiB or below the block length; a metadata page below 4 KiB or above the cluster; an io unit above the cluster; no cluster or more than `UINT32_MAX`; no metadata pages; masks out of `spdk_bs_init()`'s order, shorter than what they track or past the next region; metadata pages past the store or past 32-bit page numbers. Each rule holds for every layout `spdk_bs_init()` and both grows write (lengths "at least", never "equal"). A clean load answers -EILSEQ for a mask page of the wrong type or a length that does not fit (a used-cluster mask longer than the store is still clipped), where stock asserts; the mask buffers are sized in 64 bits. Stock used every other field as read: a division by zero, a mask read past a buffer sized in 32 bits, metadata pages past the store (upstream draft 22). | `blob_ut`: `bs_load_super_layout`, `bs_load_mask_header`, `bs_dump_super_layout`, `bs_grow_super_layout`, and `bs_grow_limit_32bit` with its faked room in a layout the checks accept; F-suite: `super_fields` | - |
| 68 | `lib/blob: free the blobstore when the blob iteration of a load fails` | `bs_load_iter()` frees the blobstore after the callback of a load that ends in an error, as `bs_load_ctx_fail()` does: every blob still open is freed, among them the one the iteration holds and each snapshot a clone holds through its back device, and the device is destroyed, so its descriptor on a bdev is closed and a new load of it works. `bs_dev_destroy()` frees a clone's back device without closing the snapshot (`blob_bs_dev_free_unclosed()`), as the close would start metadata I/O on the released metadata channel and the loop frees the snapshot anyway. Stock finished the load with the error and freed only its context; the caller got no handle, and the blobstore leaked with its descriptor open (upstream draft 23). | `blob_ut`: `bs_load_iter_error_frees_bs` (the iteration fails at a plain blob, at a thin clone, at a snapshot held for its repair and at such a snapshot that is itself a clone) | - |
| 69 | `lib/lvol: answer -EILSEQ for a store whose create never completed` | `lvs_open_super()` answers -EILSEQ, the answer for "no valid store", when the blobstore names no super blob (`spdk_bs_get_super()` answers -ENOENT), and `lvs_read_uuid()` when the super blob has no `uuid` xattr, each with a notice; the failed load abandons the blobstore and releases the base, as every failed load does. A create writes `uuid` and `name` in one metadata write, its last, and hands the store to its caller only in the callback that follows it (the lvol bdev module lists the store there), so such a store never held an lvol; dnv's agents create a store only where the load answers -EILSEQ, and a create cut short between its super block and that write left a slice or a disk node without a store for good. Every other answer keeps its errno: -ENODEV for a super blob that does not open (whatever the open's errno, also the -ENOENT of a root page whose CRC failed) or does not close, -EINVAL for a `uuid` that is not valid and for a `name` absent or too long, -EEXIST for a name that is taken. Stock answers -ENODEV and -EINVAL for the two states; it has no defect there (its examine reports no errno, and the RPC that answers one is change 28's). | `lvol_ut`: `lvs_load_create_cut_short`, `test_lvs_load`, `lvs_load_failure_abandons`; F-suite: `create_cut_short` | - |

**What it changes for a user of SPDK.** New RPCs: `bdev_lvol_set_options`,
`bdev_lvol_load_lvstore`, `bdev_lvol_unload_lvstore`, `bdev_lvol_get_lvstore_used_clusters`,
`bdev_lvol_get_allocated_clusters`, `bdev_lvol_hydrate`, `bdev_lvol_detach_parent_bdev`. Changed:
`bdev_lvol_create_lvstore` (`max_growable_size`, `md_size`), `bdev_lvol_get_lvstores`
(`total_md_pages`, `used_md_pages`, `md_size`). New lib/blob calls `spdk_bs_blob_hydrate_range()`
and `spdk_bs_blob_detach_external_parent()`, reached through the new lib/lvol calls
`spdk_lvol_hydrate_range()` and `spdk_lvol_detach_external_parent()` and the two last RPCs. A new
option with no RPC (no switch, decision row 137): `recovery_qd` of `spdk_bs_opts` (change 61),
which lib/lvol sets to 16 (change 62). **No on-disk format change.** `spdk_bs_opts` grows from 88
to 116 bytes (the fork's `zero_on_alloc`, `max_growable_clusters` and `md_size`, then review
29524's `recovery_qd`) and `spdk_lvs_opts` from 92 to 110, appended and copied by `opts_size`;
`spdk_lvs_opts_init()` takes no size and clears the whole struct, so a caller built against the
stock struct must be rebuilt. `struct spdk_bs_dev` is unchanged; the private `struct spdk_lvol`
has one more field (`parent_op_in_progress`). A user who calls no new RPC and sets no new option
sees the fixes of the table (for example: a full store answers Capacity Exceeded, a failed load
leaves a dirty store dirty, a teardown on a failing base completes, a store whose create never
completed loads as no valid store), the new fields of
`bdev_lvol_get_lvstores`, `bdev_lvol_set_options` in every `save_config`, and the batched scan at
every dirty load of an lvol store.

## How it is built

`make` does all of this (top-level [Makefile](../Makefile) and [mk/fork.mk](../mk/fork.mk));
everything lands in `build/` (or `build-rel/`), nothing is written into an SPDK tree.

1. **Generated RPC decoders.** `vbdev_lvol_rpc.c` includes `spdk_internal/rpc_autogen.h`, which
   SPDK generates from `schema/schema.yaml`. The stock header does not know the fork's RPCs. The
   build runs SPDK's own generator on the fork's schema, writes the header to
   `build/gen/spdk_internal/`, and puts that folder first on the include path. Its SHA-256 must
   equal `RPC_AUTOGEN_SHA256` in `mk/fork.mk`; the build stops otherwise.
2. **The fork's objects.** The seven C files are compiled with SPDK's own compiler and flags (read
   from SPDK's make fragment), from inside their directories, so that SPDK's log lines read
   `blobstore.c:<line>` as in an in-tree build. Include order: the generated header, the fork's
   `include/`, then SPDK's.
3. **forklib and link order.** The objects go into `build/forklib/libspdk_blob.a`,
   `libspdk_lvol.a` and `libspdk_bdev_lvol.a`: SPDK's own library names. That folder comes first on
   every link path, so each `-lspdk_blob`, `-lspdk_lvol`, `-lspdk_bdev_lvol` that pkg-config or
   SPDK's Makefiles emit resolves to the fork, and the stock three are left out. No flag is
   filtered and no SPDK make logic is copied.
4. **SPDK's programs with the fork.** `spdk_tgt`, `nvmf_tgt`, `bdevperf`, `bdev_svc` and `esnap`
   are built by SPDK's own Makefiles, driven from our output folders
   ([mk/spdk-ext.mk](../mk/spdk-ext.mk)), into `build/spdk/<name>/`. SPDK's own suites run them.
   The fork's three unit tests are built the same way from the fork's test sources, into
   `build/fork-unit/<name>/`.
5. **The guard** ([scripts/fork-guard.py](../scripts/fork-guard.py)) reads the compiler's
   dependency files and fails the build when a fork object, or a program that compiles fork
   sources into itself, depends on a stock SPDK file whose path also exists in the fork.
6. **The `nm` audit** ([scripts/nm-audit.sh](../scripts/nm-audit.sh)) checks every linked binary,
   and later every binary of a test stage: the fork's lvol stack is in it when it defines
   `spdk_bs_set_abandoned` (which only the fork has), exactly once, beside one `spdk_bs_init`.

**Why the guard matters.** The fork changes the layout of the private `struct spdk_blob_store`: a
field is inserted in the middle. An object compiled against the stock `lib/blob/blobstore.h` and
linked with fork objects links cleanly, and then reads and writes the wrong fields at run time:
silent data corruption, with no error from the compiler or the linker. That is why the fork holds
the complete three directories (every private header comes from the fork), and why the guard runs
on every build. `make check` also proves that the guard fires on SPDK's own
`lib/blob/zeroes.c` compiled from SPDK's folder, and that the audit refuses SPDK's stock
`spdk_tgt` as a fork build. The audit covers the other trap: a stock binary under a fork label (a
wrong `-L` order, or a stock program copied into a stage).

## Tests

**Unit tests**, on the build host: `make unit-run UT="blob_ut lvol_ut vbdev_lvol_ut"` (or
`make unit-run` for all 21 programs). Expected: `blob_ut` 1021 tests, `lvol_ut` 59,
`vbdev_lvol_ut` 65, all pass, no sanitizer report (stock v26.09: 500, 37, 23). The runner fails
when a count differs from the expected one (`UNIT_EXPECT_*` in the top-level `Makefile`).
`blob_bdev_ut` tests SPDK's `module/blob/bdev`, which the fork does not change, so it is not built
here.

**The mutant `hydrate_race`** (a hydrate that races a host write), run by hand on the build host:
`scripts/mutant-hydrate-race.sh` (or `make mutant-hydrate-race`) builds `blob_ut` against a copy
of the fork in `build/mutant-hydrate-race/` whose `bs_hydrate_blob_next()` advances before its
step, as inflate does, and runs `blob_esnap_hydrate_races_write` in its five configurations.
Expected: CAUGHT (exit 0), the test failing in its five configurations; MISSED exits 1, a failed
build or patch 2.

**The F-suite**, on a test VM only: 20 scripts, 67 cases, in `spdk/test/lvol/dnv/`. Each prints
`DNV-RESULT <script>.<case> PASS|FAIL|INCONCLUSIVE <detail>` and exits non-zero when a case did not
pass. The tests start one CN process (core mask 0xF, NVMe/TCP port 4420) that holds the store and
up to three DN processes (0x10, 0x20, 0x40, ports 4421-4423), and do host IO through the VM's
kernel NVMe/TCP host on 127.0.0.1. They run from a **dnv stage**, in which `build/bin/spdk_tgt` is
`dnv_tgt`: the scripts start whatever program has that name.

| Script | Cases | What it checks |
|---|---|---|
| `smoke` | 1 | the harness itself |
| `bsinspect_selftest` | 4 | the on-disk inspector |
| `zero_on_alloc` | 3 | old bytes in a new thin cluster; Write Zeroes on unwritten space |
| `alloc_window` | 1 | a second write acknowledged before the mapping is durable |
| `snapshot_md0_race` | 1 | the snapshot race on metadata page 0 (rounds from `ROUNDS`) |
| `failing_base_teardown` | 2 | teardown of a store on a failing base |
| `growth_reserve` | 2 | growth past one bitmap page; the reported limit |
| `no_space_status` | 3 | Capacity Exceeded on a full store |
| `md_exhaustion` | 2 | acknowledged writes when metadata pages run out; the page counters |
| `failed_load_clean_flag` | 2 | a failed load must not mark the store clean |
| `hotremove_during_load` | 1 | a base removed during a load is released (every read delayed by 500 ms, so that the removal arrives during the batched scan) |
| `load_unload_rpc` | 8 | the load and unload RPCs, abandon, `force_recover` |
| `options_config` | 5 | `bdev_lvol_set_options` in a saved configuration |
| `recovery_validation` | 2 | dirty recovery rejects a broken metadata chain |
| `md_size` | 6 | the metadata region of `--md-size`: layout, the size reported (also for a store made with a ratio), refusals, placement of metadata and data writes, the same after a clean load, a dirty load, `force_recover` and a grow |
| `used_clusters` | 6 | `bdev_lvol_get_lvstore_used_clusters`: creates, writes, frees, a write in flight, a dirty load, many ranges (also in pages of 100), refusals |
| `allocated_clusters` | 6 | `bdev_lvol_get_allocated_clusters`: own clusters (also one range per page), ancestors, an esnap clone, unmap, refusals, a degraded lvol |
| `esnap_hydrate_detach` | 6 | `bdev_lvol_hydrate` and `bdev_lvol_detach_parent_bdev` on an esnap clone of an NVMe-oF source: hydrate of ranges, again, under host writes; detach, its holes, the source's delete and a reload; refusals (also a degraded clone, and a delete and an unload during a hydrate); a kill -9 in mid-hydrate |
| `super_fields` | 4 | a load of a crafted super block (`bsinspect.py craft`) with a zero cluster size, a used-page mask whose 32-bit size wraps, or md pages past 32-bit page numbers answers -84 (-EILSEQ) with the notice of the field, leaves the process up and the bdev unclaimed and unwritten; a store created on the same bdev loads again |
| `create_cut_short` | 2 | a store create cut short by a kill -9 (each write held 2 s by a delay bdev): with the super block naming no super blob, and with a super blob without its `uuid`; the next process's load answers -84 (-EILSEQ) twice, leaves the process up, no store listed, the bdev unclaimed and the super block dirty; a store created on the bdev then loads again with its lvol |

Run them from the top-level folder (`dataplane/`), after the setup of the top-level README,
section 4:

```
scripts/vm-run.sh f-smoke                                # one script: f-<name>
scripts/vm-run.sh --rounds 5 fsuite                      # all 20, debug with sanitizers
scripts/vm-run.sh --variant release --rounds 30 fsuite   # all 20, release
scripts/vm-run.sh --env DNV_KEEP=1 f-zero_on_alloc       # a knob (keep the images): --env NAME=VALUE
```

Expected: 67 of 67 `DNV-RESULT` lines PASS on each variant, and no sanitizer report on debug.
`--rounds` sets `ROUNDS`, the rounds of `snapshot_md0_race` (10 when not given); the examples give
it 5 on debug and 30 on release. Every dirty load of an lvol store in these scripts takes the
batched scan (changes 61 and 62). Each script's knobs are documented at its top and at the top of
`common.sh`. The scripts and their expected cases are listed in
[scripts/vm-run.sh](../scripts/vm-run.sh): a new script goes into `FSUITE` (else `fsuite` never
runs it), its cases into `FSUITE_CASES`.

**The stock baseline**: `scripts/vm-run.sh stock-baseline` runs the 12 scripts of `PHASE1` in
`scripts/vm-run.sh` (the F-suite scripts whose cases reproduce defects of stock SPDK that the fork
fixes, with their controls) on stock SPDK programs (a **stock stage**). Expected: 23 cases, 14
FAIL and 9 PASS, each case as `STOCK_EXPECTED` in `scripts/vm-run.sh` lists it. The tests detect
the defects; FAIL is the expected outcome on stock. The stage takes the scripts from
`spdk/test/lvol/dnv/` as they are in this folder; the other eight F-suite scripts test RPCs and
options that only the fork has.

**SPDK's own suites** with the fork-linked programs (a **spdk stage**): `scripts/vm-run.sh
spdk-all` runs `test/lvol/lvol.sh`, `test/blobstore/blobstore_grow/blobstore_grow.sh`,
`max_growable.sh` and `NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp`. Expected:
each exits 0, with 70, 0, 0 and 2 `END TEST` lines; the same with `--variant release`.

**Diagnosis**: the F-suite with SPDK's own `spdk_tgt` (fork-linked) instead of `dnv_tgt`:
`scripts/vm-run.sh --stage build/stage-spdk --rounds 5 fsuite`. A failure that shows only with
`dnv_tgt` is an interaction of the fork with dnv's own modules.

## Known limits and the fork's choices

What the fork leaves as it is, and the choices its code makes. The open points are in
[open_questions.md](../open_questions.md).

**Defects the fork does not fix.** All but three, two in the first item and the last item, are
stock SPDK v26.09's. Each stock one has a draft report for upstream in
[docs/upstream/](../docs/upstream/README.md), and none is posted, but three that have none: the
failed metadata write of a set external parent, the masks of a clean load, and the free of a
discarded cluster.

- Six failure paths of snapshot create, clone create and snapshot delete after a failed metadata
  write: items 8 to 11 of upstream draft 17; a failed close in `bs_delete_corrupted_blob()` that
  hands a freed blob to `spdk_bs_iter_next()`, which needs the close rule of change 7; and two
  failures in a row that leave the snapshot's root page on disk, a state after change 6's fix.
  Changes 6 and 59 fix the draft's other items ([open_questions.md](../open_questions.md) B1).
- A crash after a snapshot delete's in-place rewrite of the clone's extent page, and before the
  clone's metadata sync, leaves the snapshot kept while the clone maps its clusters too (upstream
  draft 21; the test of change 60 shows it; [open_questions.md](../open_questions.md) A13).
- A store's creation in lib/lvol that fails after the blobstore was created leaves the base
  descriptor open (upstream draft 10; [open_questions.md](../open_questions.md) B2).
- A load sizes the metadata channel's two extent-page buffers (`new_cluster_page`,
  `release_cluster_page`) by the md page size of the load's options, before it reads the store's
  md page size from the super block: with an md page larger than 4 KiB and than the device's
  physical block, every extent page written from those buffers overflows them on the heap
  (upstream draft 2). dnv's stores use 4 KiB md pages ([open_questions.md](../open_questions.md) B3).
- Five more of lib/blob, each in its upstream draft: a snapshot does not swap
  `cluster_array_size` (draft 4); inflate and decouple skip a cluster queued behind another
  allocation (draft 3); a split op creates an esnap channel before the frozen check (draft 7); a
  freeze does not wait for reads in flight to an external snapshot (draft 8);
  `spdk_bs_free_io_channel()` drops every esnap channel of the thread (draft 9). dnv's flows do
  not reach these and the one above, or avoid them as the choices below say (decision row 77),
  save draft 7 in a clone's set of an external parent on a created volume, which runs under a
  suspend of the volume's gates.
  [open_questions.md](../open_questions.md) B4.
- When the metadata write of a set external parent fails, `lvol_set_external_parent_cb()` in
  lib/lvol destroys the device the blob reads through since the swap, so the lvol's next read of
  an unallocated cluster, or its close, uses freed memory. The CN agent sets an external parent
  once on each created, empty volume of a clone ([open_questions.md](../open_questions.md) B4).
- Five of lib/blob, lib/lvol and the lvol bdev, each in its upstream draft: a thick blob grown
  while a persist of it is in flight loses the growth (draft 5); `spdk_lvol_open()` answers its
  own allocation failure with a NULL lvol, which the examine dereferences (draft 11); the early
  failures of `lvs_load()` and the -ENOMEM returns of `spdk_lvs_grow()` leak the `bs_dev` and its
  base descriptor (draft 12); a store's unload does not see a rename in flight (draft 13); inflate
  and decouple hold back the writes queued behind their allocations (draft 19; change 55 makes the
  fork's hydrate take turns with them). dnv's lvols are thin, and its flows rename no store and
  call neither inflate nor decouple ([open_questions.md](../open_questions.md) B5).
- At shutdown, an unregister whose callback holds the lvol can still end in the shutdown unload
  that frees it: a delete already in flight when the module's fini starts, and
  `_create_lvol_disk`'s unregister when the alias cannot be added (changes 47 to 49 close the
  other paths; upstream draft 14). A `dnv_tgt` stops by its unit's SIGTERM with its stores
  loaded; a CN-role process is stopped after its primaries are handed over and holds no store
  then; a DN-role stop that meets a delete in flight, or a create whose alias fails, reaches these
  paths (decision row 83; [open_questions.md](../open_questions.md) B6).
- A load of a store unloaded clean takes its three masks, of the used metadata pages, clusters
  and blob ids, as read. Change 67 refuses a mask of the wrong type or of a length that does not
  fit, but the bits carry no checksum and nothing holds them against the blobs' metadata: a used
  cluster or metadata page read as free is given to a second lvol. The `force_recover` load
  option (change 26) rebuilds the masks, and no agent passes it. A disk node's store, which holds
  the sides of every pool with a leg on its disk, loads clean after each orderly stop
  ([open_questions.md](../open_questions.md) B35).
- A discard of a whole cluster of a thin blob frees the cluster without waiting for a write to it
  in flight on another thread (`blob_request_submit_op_single()`, its unmap case): the cluster can
  go to another lvol, and the late write then lands in that lvol's cluster. It needs a host that
  discards a range it is still writing ([open_questions.md](../open_questions.md) B36).
- A latent defect of change 4: with an extent table a new cluster is mapped only once its extent
  page is written, so a persist of a resized blob that writes the same extent page meanwhile
  (`blob_persist_write_extent_pages()`) writes it without the new cluster, and the write that
  lands last stays on disk; stock SPDK maps first, so that both writes carry the cluster. No agent
  resizes an lvol, a volume or a side ([open_questions.md](../open_questions.md) B37).

**Choices.**

- **`md_size`** (changes 32 to 34): `md_size` equal to the whole device is accepted (a store with
  no data cluster, which only grows); `md_size` with an explicit metadata page count
  (`num_md_pages`, or `num_md_pages_per_cluster_ratio` of the RPC) is refused with `-EINVAL`; loads
  neither take `md_size` nor check it (the caller compares the size the store reports); the name
  stays `md_size`, though SPDK's bdev layer uses the name for per-block metadata (decision row 81).
  A direct C caller of lib/lvol that sets both `md_size` and a metadata ratio is not refused: the
  ratio is ignored, as `include/spdk/lvol.h` says (decision row 80).
- **The used clusters, one copy per page.** Each page of `bdev_lvol_get_lvstore_used_clusters` is
  a copy of its own, taken when the page is asked for, so the pages of one walk can come from
  different instants; the agent reads the set only after the mirror asked for its bitmap, which is
  all the mirror's contract needs (decision row 79).
- **Detach and host reads in flight.** The detach of change 42 freezes the blob, which waits for
  the cluster allocations in flight but not for reads in flight to the external snapshot; `blob.h`
  leaves that to the caller. The CN agent detaches after its final check with every gate on the
  clone's lvols or stripe suspended, checked still suspended before each slice
  (`agent/cnagent/clones.go`); no fork code (decision row 71). A detach whose metadata writes
  fail answers the error with the blob detached in memory alone: the agent holds a clone detached
  only once every slice's detach answered with no error, and sends the call again (with no parent,
  which writes the dirty blob) for a slice that lists no external snapshot.
- **A snapshot of a volume that still hydrates.** Decision row 26 forbids it, but the blobstore
  refuses it only during a hydrate call; after it the volume is a clone of a read-only snapshot,
  which a hydrate refuses (-EPERM), and the volume cannot be detached (-EINVAL). The CN agent's
  take of such a snapshot waits, with a pending row, for the clone's detach
  (`agent/cnagent/snapshots.go`; the lab case `clone_snapshot`); the
  fork does not refuse it, as stock SPDK allows a snapshot of an esnap clone and tests it
  (`blob_esnap_clone_snapshot`; decision row 72).
- **Review 29523's other -EILSEQ branches** have no test: five chain-corruption tests are not in
  the fork ([open_questions.md](../open_questions.md) A11).

Rule: a "bug fix" that amounts to one of these is a decision, not a fix.

## How to change the fork

- Edit under `spdk/` as you would in SPDK, keeping SPDK's layout and names. One logical change at
  a time: an SPDK-style subject (`lib/blob: ...`, `bdev/lvol: ...`); a description that says the
  problem, the fix and the test; a unit test or an F-suite case that fails before and passes after;
  a `changelog.d/` fragment for a visible change, as SPDK asks.
- Add the change's row to the table of "The fork's changes against SPDK v26.09": the next number,
  the subject as its title, what it changes and why in one or two sentences, its tests, and for a
  carried upstream review its Gerrit number and author (save its patch set in
  `blobstore/docs/upstream/`).
- Build and test: `make`, `make unit-run`, `make check`; for RPC changes the header checksum, then
  `make lint-rpc`, in the order of "How to add an RPC" below; then the VM suites. A change of a
  unit test count goes into `UNIT_EXPECT_*` of the top-level `Makefile`, a new F-suite case into
  `FSUITE_CASES` of `scripts/vm-run.sh`.
- Review the whole difference from upstream at any time, from the top-level folder:
  `scripts/fork-diff.sh --stat`, then `scripts/fork-diff.sh` for the diff itself.
- One patch of the whole fork for an SPDK v26.09 tree, with SPDK's paths: `scripts/fork-diff.sh >
  fork.patch`, then `patch -p1 < fork.patch` at the top of a copy of that tree.

## How to add an RPC

Change, together, `blobstore/spdk/schema/schema.yaml` (the schema SPDK generates the decoders
from), the Python CLI `blobstore/spdk/python/spdk/cli/lvol.py`, the C handler in
`blobstore/spdk/module/bdev/lvol/vbdev_lvol_rpc.c`, and the documentation template
`blobstore/spdk/doc/jsonrpc.md.jinja2`. Then, from the top-level folder, in this order:

1. `make gen` (or `make`) regenerates the decoder header and stops with its new SHA-256. The new
   header is kept as `rpc_autogen.h.tmp` beside the old one in `build/gen/spdk_internal/`: compare
   them.
2. Put that value into `RPC_AUTOGEN_SHA256` in [mk/fork.mk](../mk/fork.mk).
3. `make lint-rpc` runs SPDK's own consistency lints over the four files and checks that its header
   equals the build's. It needs the header too, so it stops at the same message until step 2 is
   done.

Add a changelog file under `blobstore/spdk/changelog.d/` and a test, as SPDK would, and the
change's row to the table.

## How to move to a new SPDK version

1. Branch. Keep the v26.09 tree (`spdk-26.09/`), the base of the fork's difference, and put the
   new version's tree beside it.
2. Carry the fork's files under `blobstore/spdk/`, one at a time, from the top-level folder:
   - a file that the fork changes (`scripts/fork-diff.sh --stat` lists it without "(new)"):
     `git merge-file blobstore/spdk/<path> spdk-26.09/<path> <new tree>/<path>` writes into the
     fork's file the new version's changes since v26.09 and marks the conflicts. Resolve each so
     that every change of the table keeps its meaning; a change that upstream made unnecessary is
     taken out, and its row says so;
   - a file of the three directories that the fork does not change (identical to v26.09), and a
     file the new version adds to them: the new version's file;
   - the fork's own files (`test/lvol/dnv/`, `changelog.d/`) stay.
3. Pin the version: `TAG` and `COMMIT` in [scripts/bootstrap.sh](../scripts/bootstrap.sh),
   `DNV_SPDK_VERSION` and `DNV_SPDK_COMMIT` in [mk/dnv.mk](../mk/dnv.mk). The tree names
   `spdk-26.09/` and `spdk-26.09-rel/` are written into the bootstrap, `mk/dnv.mk` and the scripts
   (`scripts/fork-diff.sh` compares with `spdk-26.09/` by default, and warns when the tree's
   `VERSION` does not say 26.09): rename them there, or decide to keep them. In
   [scripts/stage-files.txt](../scripts/stage-files.txt), check which SPDK files a stage takes. Run
   the bootstrap. If the new generator changes the header, `make gen` stops with its new SHA-256:
   put it into `RPC_AUTOGEN_SHA256` in `mk/fork.mk` first, then run `make lint-rpc` (it needs the
   header too).
4. Run everything: unit tests (the expected counts in the top-level `Makefile`, `UNIT_EXPECT_*`,
   change only with a reason), `make check`, every VM suite, the stock baseline on the new stock
   (its expected results, `STOCK_EXPECTED` and `PHASE1` in `scripts/vm-run.sh`, change only with a
   reason). `scripts/fork-diff.sh --stat` against the new tree then gives the fork's new
   difference.
5. The design documents (`<module>/design/`, whose citations `make check` verifies with
   `mirror/design/tools/check_citations.py`) and the upstream drafts (`docs/upstream/`) cite SPDK
   v26.09 by line (`spdk-26.09/<path>:<line>`): keep a v26.09 tree to read them, or decide how to
   re-check the citations against the new version.
