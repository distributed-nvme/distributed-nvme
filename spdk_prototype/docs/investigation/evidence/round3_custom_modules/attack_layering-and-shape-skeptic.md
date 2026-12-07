# Attack on the draft layering: thin above or under the mirror, slices, growth, clone

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 3: the custom mirror and suspend-module proposal (single active cntlr) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-custom-modules-review-wf_3aa065fe-365.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | The item numbers R1 to R10 refer to `draft_recommendation_R_as_attacked.md` in this folder. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The skeptic's overall verdict

R2 can be made to work, but it is the costlier and riskier of the two workable shapes in SPDK, and the draft gives the author no comparison. Thin above the mirror buys one real thing: legs stay plain blocks, so snapshots, rebuild, migration and scrub are exact. It pays with a blobstore that is one logical authority copied to all legs (its faults cost the volume, not a replica), errors that cannot pass through it, an unclean load at every takeover, three to four serial network rounds per first write, copy-on-write over the network, fork patches in the allocation path and growth machinery. Thin below the mirror puts the author's mirror and gate directly under the namespace, where his suspend-and-replace idea is safe, and needs no lvstore on the controller node; it pays with per-replica snapshots that a rebuild must reproduce, and per-disk space. R8 and R9 as drafted have two gaps: re-creation under a hold inside the stack, and a start rule that breaks while a fourth leg exists. Several slices buy little while one node serves the volume.

Ranking: (1) thin below the mirror with dnv's own mirror and gate, one mirror per volume, snapshots staged; (2) R2 repaired; (3) shared pools as a mode of 2; (4) R2 as drafted. Put (2) first if fully redundant, cheaply rebuilt snapshots, hard per-pool reservation or plain disk nodes are first-release needs.

## Objections

### L1 (major)

**Target:** R2: thin provisioning above the mirror

**Objection.** R2 keeps thin above the mirror 'from dnv' and gives no comparison, though the author allows discarding everything. In SPDK this makes each slice's blobstore one logical authority that the mirror copies byte for byte to all legs. Its metadata is updated in place, with no journal and no check or repair tool, so a blobstore fault (a snapshot-delete fault of the kind Longhorn reports against upstream code, a missed drain, a metadata write error) costs the volume on all three legs. In the peers' shape the same fault costs the replicas on one disk, and the mirror heals them. dm-thin, which R2 replaces in the same position, commits transactionally and ships thin_check and thin_repair. Three legs do not protect against the thin layer itself.

**Proposed change.** Tell the author this is the main price of R2 and show the peers' shape beside it. If R2 stays, treat lib/blob as owned code: a metadata check tool and crash injection at every blobstore step, before any tenant data.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/doc/blob.md` lines 289

  ~~~
  form a linked list. The first page in the list will be written in place on update, while all other pages will
  ~~~

- `https://github.com/longhorn/longhorn/issues/14474` lines issue text, read 2026-12-04 through a fetch tool

  ~~~
  The disk's lvstore fails to load (`-EILSEQ`), so every replica on it goes offline
  ~~~

- `new-repo/linux-7.3/Documentation/admin-guide/device-mapper/persistent-data.rst` lines 53

  ~~~
  On power failure your metadata will be as it was when last committed.
  ~~~

- `new-repo/linux-7.3/Documentation/admin-guide/device-mapper/thin-provisioning.rst` lines 43-44

  ~~~
  Userspace tools for checking and repairing the metadata have been fully developed and are available as 'thin_check' and 'thin_repair'.
  ~~~


### L2 (major)

**Target:** R2 with R4 ('after a bound IO fails') and R7 (fail-stop)

**Objection.** Below two legs R4 holds IO and 'after a bound IO fails'. Under an lvstore that failure becomes -EIO and then a plain FAILED; if it hits a metadata write the store is inconsistent, R7's fail-stop follows, and the slice must be abandoned and reloaded with a scan. The volume is down meanwhile, because it is striped over all slices. R names no step that brings the slice back. This re-creates a limit dnv records today: the pool holds a broken array and only a failover rebuilds it. With the mirror directly under the namespace it could answer with a path status, go ANA inaccessible and continue in place when the legs return, with nothing above it to reload.

**Proposed change.** Write the below-quorum path end to end: the mirror never fails IO into the lvstore; the top switch answers hosts with a path status and an ANA change; a defined abandon-and-reload of the slice with a deadline. Or move thin below the mirror, where this state does not exist.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 61-62

  ~~~
  } else {
  		bserrno = -EIO;
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 871-872

  ~~~
  } else {
  			status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `dnv/doc/human/scope.md` lines 1084-1085 (lines joined)

  ~~~
  that builds thin pools the pool holds every array, and md cannot stop an array that is held.
  ~~~


### L3 (moderate)

**Target:** R2 and R6: cost of a first write and of copy-on-write

**Objection.** A first write to a cluster is three serial network rounds on three legs (zero the cluster, metadata page, data), four when the mirror's region is cold; one chain at a time per IO thread per lvstore, each through the app thread. After a snapshot every first write copies a whole cluster through the controller node: 1 MiB read and 3 MiB written at 1 MiB clusters, so one 10 GbE port carries about 400 such writes a second, 100 at 4 MiB clusters (computed, not measured). dnv pays this today with two legs; R2 keeps it with three. R6's skip for a whole-cluster write never fires at the target's default 128 KiB maximum IO. With thin on the disk node, zeroing and copy are local and a first write is one round.

**Proposed change.** State these costs to the author; choose the cluster size from them; measure the write rate right after a snapshot before committing to the layering. Drop the whole-cluster skip from R6.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2896-2897

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  		/* There are already operations pending. Queue this user op
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2981-2982

  ~~~
  /* Read cluster from backing device */
  			bs_sequence_read_bs_dev(ctx->seq, blob->back_bs_dev, ctx->buf,
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 45

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_MAX_IO_SIZE 131072
  ~~~


### L4 (moderate)

**Target:** R5 takeover and R7's large-read patch

**Objection.** For per-volume pools the draft patches the wrong term. A slice created at 4 GiB with 1 MiB clusters has 4,096 metadata pages at the default ratio: well under a second alone. But 256 volumes of 4 slices are 1,024 unclean loads, about 4.2 million page reads, each completing on the one app thread that also runs RPC, admin queues, resets and every first write's metadata step: on the order of 10 to 20 s for a whole-node failover (computed at 3 to 5 microseconds of thread work per read; not measured). Fewer pages cure that without a patch: ratio 10 to 25, 4 MiB clusters, one slice. The unmerged upstream batched-scan change (about 1,160 lines per the established facts) pays only for large shared pools. Thin below the mirror loads nothing at takeover.

**Proposed change.** Take the large-read patch out of R7 for per-volume pools; set the ratio per slice from the blobs and snapshots expected; keep the app thread's core free of poll groups; measure a whole-node failover at 256 volumes early.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4962-4964

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
  			     bs_load_replay_md_cpl, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4040

  ~~~
  bs->md_thread = spdk_get_thread();
  ~~~


### L5 (major)

**Target:** R2 'bdev_nvme legs' together with R5's host NQN per term

**Objection.** R5 gives every side its own allowed host NQN that carries the slice's term. In bdev_nvme a host NQN belongs to a controller; each controller opens a TCP connection on every thread that uses it and has an admin queue polled every 10 ms. For 256 volumes of 4 slices that is 3,072 controllers, up to 30,720 connections on one controller node at 8 poll threads, about 8 GiB of pinned memory there and 20 GiB across the disk nodes at default queue sizes (computed from struct sizes), and 3,072 fence calls at a whole-node failover. One controller per disk node needs about 10 connections per disk node, but then a host NQN cannot be the fence and one reset fails every leg on that node. R2 does not say which.

**Proposed change.** Decide the controller granularity in R2 and derive the fence from it: per disk node with a per-side gate keyed by term (the author's module on the disk node) or namespace visibility; or per leg with smaller queues and the socket counts written into the limits.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/module/bdev/nvme/bdev_nvme_rpc.c` lines 411

  ~~~
  /* Different HOSTNQN is not allowed when specifying the same controller name. */
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 3746

  ~~~
  return nvme_qpair_create(nvme_ctrlr, ctrlr_ch);
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 282

  ~~~
  .nvme_adminq_poll_period_us = 10000ULL,
  ~~~

- `spdk-26.09/lib/nvme/nvme_tcp.c` lines 354

  ~~~
  tqpair->send_pdus = spdk_zmalloc((tqpair->num_entries + 2) * sizeof(struct nvme_tcp_pdu),
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 1371

  ~~~
  tqpair->bufs = spdk_zmalloc(tqpair->resource_count * in_capsule_data_size, 0x1000,
  ~~~


### L6 (moderate)

**Target:** R2: one lvstore per slice per volume (object counts and memory)

**Objection.** Counts on one controller node for 256 volumes of 4 slices as drafted: 1,024 mirrors, 1,024 lvstores, 3,072 legs, 1,024 thin lvols, 256 stripes, 1,280 switches: 6,656 bdevs. The target opens every namespace's channel on every poll group, so each volume holds 26 bdev channels per poll thread. Each lvstore channel preallocates 512 request sets of 168 bytes (my count of the struct) plus two metadata pages: about 92 KiB per lvstore per thread, 0.8 GiB at 8 poll threads plus the app thread. Blob maps take 16 bytes per cluster: 420 MiB at 1 MiB clusters, and again for each snapshot. Thin below the mirror: no lvstore, 4,608 bdevs, or 1,280 with one mirror per volume. Shared pools (8 pools of 4 slices): 32 lvstores, 26 MiB.

**Proposed change.** Put the counts in the recommendation. Default to one slice; make the channel request count an option (it is a constant in lib/lvol) and set it low for one-volume stores.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1836-1838

  ~~~
  /* A namespace appeared but there is no channel yet */
  			ns_changed = true;
  			ch = spdk_bdev_get_io_channel(ns->desc);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3675

  ~~~
  channel->req_mem = calloc(max_ops, sizeof(struct spdk_bs_request_set));
  ~~~

- `spdk-26.09/lib/lvol/lvol.c` lines 16

  ~~~
  #define SPDK_LVOL_BLOB_OPTS_CHANNEL_OPS 512
  ~~~


### L7 (major)

**Target:** R (accepted from the author): several slices per volume under CSI

**Objection.** R accepts several slices without asking what they buy when one node serves the whole volume. In SPDK, IO to allocated clusters takes no per-lvstore lock and all lvstores share the app thread for metadata. Slices add only allocation chains (one per IO thread per lvstore), parallel scans and spread over 3N disk nodes. Three-leg fan-out limits a 10 GbE port to about 0.4 GB/s of host writes, below one allocation chain (computed). The price: N times the mirrors, lvstores, legs, fences and grows; N times the leg sets whose loss stops or loses the volume; a snapshot in N steps that can tear; at least N extents on three legs for the smallest volume. dnv's own record says slices split work inside one node; under CSI a pool has one slice today.

**Proposed change.** Ask the author what he expects from slices. Default to one; allow more where a volume cannot fit three disks, or after a measurement shows the allocation chain as the limit (most likely on shared pools).

**Basis:** `inferred_from_source`.

**Evidence.**

- `dnv/doc/human/scope.md` lines 2771-2772 (lines joined)

  ~~~
  pool is served by its one primary, and slices split the work inside that node, never across nodes.
  ~~~

- `dnv/doc/llm/architecture.md` lines 9846-9848 (lines joined)

  ~~~
  losing every leg of one group loses that slice's thin pool, and with it every thin device of the pool, since every thin device is striped over all slices
  ~~~

- `dnv/doc/llm/csi.md` lines 48

  ~~~
  A pool has one slice, with a meta group of one
  ~~~


### L8 (major)

**Target:** R4/R8/R9: changes 'by re-creating the mirror under a hold of the dnv_switch above it'

**Objection.** Every membership or size change is a hold under the lvstore plus destroy and create, driven by several RPCs from the Go agent. Under an lvstore a hold can only wait: no timeout, no way to fail it, the store's metadata IO parked, its RPCs hanging. A disk node restart then costs one such cycle per mirror with a leg there (256 on this node in the example at 12 disk nodes) just to re-admit the legs. Stock raid shows the other way: it quiesces its own bdev, changes the member set on every channel and unquiesces in one call, and it grows in place. The author's wish, one assembly path and no online replacement code, survives if a new immutable configuration is swapped in behind the registered bdev inside one RPC.

**Proposed change.** Replace hold, destroy, create, resume by one in-process call (reconfigure) with a deadline and rollback to the old configuration. Keep the module under the lvstore for what only it can do: load and unload handle, latch on first error, write-free teardown.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2197-2198

  ~~~
  return spdk_bdev_quiesce(&base_info->raid_bdev->bdev, &g_raid_if,
  				 raid_bdev_remove_base_bdev_on_quiesced, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 607

  ~~~
  rc = spdk_bdev_notify_blockcnt_change(&raid_bdev->bdev, min_blockcnt);
  ~~~


### L9 (major)

**Target:** R8: growth by enlarging the three legs

**Objection.** A leg is a thick lvol in one disk's lvstore, so R8 ties a slice's growth to free space on its three disks. When one is full the slice cannot grow until a whole leg has been copied elsewhere, at the moment the pool passes its watermark. Today dnv appends a group whose legs go to any disk nodes, and its measured fill already waits about 4 s per grow. Under CSI a volume starts at one eighth; with 4 slices it needs about 24 grow operations to fill, each three resizes plus a mirror and an lvstore step. The alternative keeps mirrors fixed and appends a mirror through a linear map under the lvstore: no leg resize, no hold (the new range is not addressable until the block count changes), any disks; more objects.

**Proposed change.** State the trade to the author: three legs for life with pinned placement, or appended groups with free placement and more objects. If in-place growth stays, add the rule for a full disk and reserve headroom at placement.

**Basis:** `inferred_from_source`.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 1861-1862 (lines joined)

  ~~~
  already carry another group of the slice or SP stay allowed on purpose: a grow spreads the new group, it does not avoid the slice's existing ones.
  ~~~

- `dnv/doc/llm/csi.md` lines 50-51 (lines joined)

  ~~~
  Auto-grow adds a data group of that size each time the pool's data use passes the mark the
  ~~~

- `dnv/doc/human/introduction.md` lines 644-645 (lines joined)

  ~~~
  Each grow took about 4 s from the pool passing half of its data space, and the writes spent most of the fill
  ~~~


### L10 (moderate)

**Target:** R8 'metadata reserve chosen at creation' and R7's patch list

**Objection.** Stock code has no separate growth reserve: the room is the used-cluster bitmap space derived from the metadata page count, never less than one bitmap page. One page covers 32,728 clusters, so a slice up to about 32 GiB at 1 MiB clusters (128 GiB at 4 MiB) grows from any start at the default ratio with no patch. Above that, 'reserve for the largest planned size' means a ratio of 100 times largest over initial, so the store carries the metadata region and the unclean scan of its final size from the first day. R7 lists four patches and not the reserve option that would avoid this.

**Proposed change.** Add the bitmap-reserve option to R7, or state a limit of 32,728 clusters per slice and size slices under it.

**Basis:** `verified_in_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 5726-5728

  ~~~
  max_used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
  				    spdk_divide_round_up(bs->md_len, 8),
  				    ctx->super->md_page_size);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 10081-10082

  ~~~
  used_cluster_mask_len > max_used_cluster_mask) {
  		SPDK_DEBUGLOG(blob, "No space to grow blobstore\n");
  ~~~

- `spdk-26.09/lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~


### L11 (critical)

**Target:** R9 leg move and replacement, with R4's start rule and R5's 'labels run ahead of etcd'

**Objection.** R4's argument (two fenced legs always meet the latest in-sync set) holds for exactly three legs. R9 configures four during a move (three in sync, one rebuilding), and after the switch the old leg still exists with a label that says in sync. As worded, a takeover may count a rebuilding or a removed leg toward 'at least two' and then pick a stale leg as source; the first schedule shows it. R also does not say when etcd's leg list changes relative to the two re-creations, while R5 lets labels change without etcd. This is logic of the draft, not of any code.

**Proposed change.** Define voters: only legs the committed configuration lists as in sync count toward the two. Make a change of the three two-phase (etcd first; a start in between needs two of the old and two of the new); write label changes to rebuilding legs too; tombstone a removed leg.

**Basis:** `inferred_from_source`.

**Evidence.**

- (no evidence listed)

### L12 (moderate)

**Target:** R9: leg move as a mirror rebuild

**Objection.** Copy first, switch after is right. But the copy now runs through the controller node: each region is read from one disk node and written to another over the primary's network port, beside host IO. Today the destination disk node pulls from the source itself. Emptying a disk node therefore sends every leg on it through the primaries. Host writes also wait for the rebuilding leg, because the target frees the data buffers when the request completes (established fact), so a slow new disk node slows the volume unless the per-leg deadline covers a rebuilding leg as well.

**Proposed change.** Add a per-node copy budget; let the leg deadline demote a slow rebuilding leg without changing the in-sync set; keep a disk-node-to-disk-node copy as a later option.

**Basis:** `inferred_from_source`.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 7337-7338 (lines joined)

  ~~~
  IO then flows host → primary cntlr → destination side, whose dm-clone pulls missing regions from the source on demand and hydrates in the background.
  ~~~


### L13 (moderate)

**Target:** R9 dnv_clone and R10 'clone last'

**Objection.** With one pool per CSI volume every CSI clone and every restore from a snapshot is a transfer between pools: a full background copy through dnv_clone, although a blobstore clones inside one lvstore at once. Today the CSI driver serves no snapshot, clone or expansion, so under CSI the lvstore above the mirror buys only lazy growth and zeros until those exist. R should make the author choose: a clone lives in its source's pool (blobstore clone, same primary, shared fate) or in a new pool (dnv_clone). The choice decides whether 'clone last' is safe. With several slices the region map 'in a small lvol of the same lvstore' also needs a rule for which slice holds it.

**Proposed change.** Add the clone placement decision to R9 before fixing the order of work in R10.

**Basis:** `inferred_from_source`.

**Evidence.**

- `dnv/doc/llm/csi.md` lines 183

  ~~~
  A create from a snapshot or another volume is refused.
  ~~~

- `dnv/doc/llm/csi.md` lines 334-335 (lines joined)

  ~~~
  unpublish, and get capacity, and nothing else; the volume list, snapshots, expansion and modification are not served.
  ~~~


### L14 (moderate)

**Target:** Alternative A (thin below the mirror): its price

**Objection.** So that the comparison is fair. A snapshot becomes one replica snapshot per leg and slice; a leg that was out lacks it, and a new leg must get the whole chain. Longhorn copies the stack layer by layer; Mayastor's documentation says snapshots are not reconstructable after a node failure, and a restore needs every replica cloned from the snapshot, so clones stay on the snapshot's disks. A scrub through the mirror sees only what the head sees. Space is per disk with no reservation; a full disk shows as leg errors. A disk node crash scans a whole disk's metadata: about a million pages for 4 TiB at 4 MiB and ratio 100. Blob maps exist three times. Zero-on-allocate and a no-space status are still patches, on the disk node.

**Proposed change.** If thin goes below the mirror: stage snapshots after the mirror is proven; let the mirror issue the replica snapshot under its own quiesce; record snapshot presence per leg in the label; rebuild chains with shallow copy and set-parent; keep the disk node's metadata ratio low; set a commitment limit per disk.

**Basis:** `inferred_from_source`.

**Evidence.**

- `https://docs.datacore.com/Puls8/Puls8-WebHelp/Volume_Snapshots.htm` lines read 2026-12-04 through a fetch tool

  ~~~
  Snapshots are not reconstructable in the event of node failure, unlike volume replicas.
  ~~~

- `https://docs.datacore.com/Puls8/Puls8-WebHelp/Snapshot_Restore.htm` lines read 2026-12-04 through a fetch tool

  ~~~
  By default, a restore requires every replica of the new volume to be cloned from the source snapshot.
  ~~~

- `https://raw.githubusercontent.com/longhorn/longhorn/master/enhancements/20221213-reimplement-longhorn-engine-with-SPDK.md` lines read 2026-12-04 through a fetch tool

  ~~~
  we have to recreate the entire snapshot stack of each volume that are hosted on that node.
  ~~~

- `scratchpad/review/mayastor/src/nexus_io.rs` lines 309-310 (downloaded copy of openebs/mayastor develop)

  ~~~
  IoCompletionStatus::LvolError(LvolFailure::NoSpace) => {
                  self.fail_nvme_status(NvmeStatus::Generic(SPDK_NVME_SC_CAPACITY_EXCEEDED))
  ~~~


### L15 (moderate)

**Target:** R10 order of work: effort and upstream coverage of each shape

**Objection.** My estimates. Both shapes need the same mirror (8 to 12 thousand lines; the kernel's dm mirror family is 4,168, raid1 plus the lockless bitmap 5,128), the gate (1 to 1.5 thousand) and, with slices, a stripe (about a thousand). Thin above adds a clone module (dm-clone is 3,228 lines), growth, hold-while-full and four to seven lib/blob patches in the allocation path, and leans on paths upstream barely tests: an lvstore on a mirror (one test, two local files), an unclean load at every failover, repeated online grow. Thin below adds snapshot orchestration and chain rebuild, mostly control-plane code over shallow copy and set-parent (one 100-line upstream test; Longhorn uses them), and two or three small patches on the disk node; lvol under NVMe-oF is what both peers run.

**Proposed change.** Put an effort line for both shapes into the recommendation; for either, own a fault-injection suite for the exact nesting it uses.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 124-126

  ~~~
  $rpc_py bdev_raid_create -r raid1 -b "'Base_1 Base_2'" -n raid
  
  	$rpc_py bdev_lvol_create_lvstore raid lvs -c 8192
  ~~~

- `spdk-26.09/test/lvol/external_copy.sh` lines 43

  ~~~
  shallow_copy=$(rpc_cmd bdev_lvol_start_shallow_copy "$lvol_uuid" "$ext_malloc_name")
  ~~~


### L16 (minor)

**Target:** Alternative C (R2 with pools shared by many CSI volumes)

**Objection.** Shared pools cut the objects about 30-fold in the example (32 lvstores for 1,024) and make a CSI clone a blobstore clone. They cost: a whole pool fails over and suffers a blobstore fault together; one primary serves all its volumes; a full pool stops all; first writes of all its volumes queue behind one allocation chain per thread per slice (here slices do pay); and the scan needs a low ratio or the upstream batched change: a slice created at 250 GiB with 1 MiB clusters and ratio 100 is 256,000 serial reads, about 26 s at 100 microseconds each (computed). The top-of-volume hold stays per volume. R2's stack carries this unchanged, so offer it as a mode for clone-heavy tenants, not as the default.

**Proposed change.** Mention shared pools as an opt-in mode with its blast radius stated; no stack change is needed.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2896-2897

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  		/* There are already operations pending. Queue this user op
  ~~~

- `spdk-26.09/lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~


## Schedules that break the draft

### Takeover during a leg move starts from a stale leg (R9 with R4's start rule) (confidence high)

**Steps.** 1. A slice has legs A, B, C in sync; R9 adds D as a rebuilding member, so four legs are configured. 2. C's disk node drops out. The primary writes the label with generation+1 and in-sync set {A,B} to A and B (R4: 'to every remaining in-sync leg'), then acknowledges writes W; D also receives W as a rebuilding leg. 3. The primary's node dies together with the network to A and B (same rack). C's node is back. 4. The new primary gets fence confirmations from the disk nodes of C and D: R = {C, D}, which is 'at least two'. D is labelled rebuilding; C still carries the old label that says in sync. 5. The rule picks the in-sync-labelled leg with the highest label in R: C. The mirror starts and serves.

**Outcome.** W is lost although it was acknowledged. D is then rebuilt from C, and when A and B return their labels carry an older term than the new ones, so they are rebuilt from C as well: the only copies of W are erased. Nothing reports it.

**Missing rule.** Only legs that the committed configuration lists as in sync count toward the two; a rebuilding or removed leg never does. A change of the three is two-phase: recorded in etcd before the mirror takes it, and a start during the change needs two of the old three and two of the new three. Label changes are also written to rebuilding legs, a start is refused when the newest label seen names no in-sync leg inside R, and a removed leg's label is overwritten with a tombstone.

### A grow or a leg re-admission stops half-way under the lvstore (R8, R4) (confidence high)

**Steps.** 1. A pool is at its watermark under write load; the worker enlarges the three legs. 2. The agent holds the switch between lvstore and mirror; the quiesce drains. 3. The agent destroys the mirror. 4. The create fails or never comes: for example one leg's new size has not reached bdev_nvme yet, a disk node is away for a moment, or the agent restarts between two RPCs. 5. The switch has no base. Data and metadata IO of the slice stay parked; lvol RPCs on that store hang; every host write that touches the slice waits.

**Outcome.** There is no way back: the old mirror is gone, the hold has no timeout and cannot be failed into the lvstore. Hosts time out after 30 s and reconnect; a held bdev cannot be deleted. The exits are a re-create by hand or a restart of the data-plane program, which is a failover of every pool on that node.

**Missing rule.** No hold under an lvstore may span more than one RPC. A change is one in-process operation with a deadline and a rollback to the old configuration, which is kept until the new one serves. An agent that restarts finds a recorded intent and finishes or undoes it.

### The resync source changes while the lvstore loads (R2 layering with R5's order 'resync in the background; lvstores are loaded') (confidence medium)

**Steps.** 1. The old primary dies while the extent-page write for a newly allocated cluster c is in flight; the new page reached leg B only. 2. The new primary starts the mirror; the labels are equal; the source is A, which holds the old page; the region is needs-sync and the resync runs in the background. 3. bdev_examine starts the unclean load: the scan reads the old page from A, so c is not marked used; the masks are written. 4. A's disk node drops out before the resync reaches that region; to stay live the mirror reads from B. 5. The blob is opened: its extent page, now read from B, lists c; the check against the used-cluster map returns -EINVAL (blobstore.c 866-867) and the iteration ends the load with 'Error in iterating blobs' (blobstore.c 4378).

**Outcome.** The slice does not load, so the volume does not come up, after one leg flap during a takeover, the time when flaps are likely. Per the established facts bdev_examine cannot be repeated for the same bdev. In the opposite order of pages a cluster is leaked. Read in the code, not run. If the mirror instead holds when its source is lost, one leg loss stalls the slice for the whole resync.

**Missing rule.** Before the lvstore is examined, resync every needs-sync region that overlaps its metadata area (block 0 to md_start + md_len). A source change during a load aborts and restarts the load. The load is an RPC that reports its result and can be retried. R4 must say what the mirror does when the resync source is lost.

### A snapshot of a striped volume tears at a primary crash (R2 slices, R3 barrier) (confidence high)

**Steps.** 1. The top switch is held and drained. 2. bdev_lvol_snapshot is done on slices 0 and 1. 3. The primary dies before slices 2 and 3. 4. The new primary loads four lvstores: two hold snapshot S, two do not. 5. If the control plane retries 'create S', it succeeds on slices 2 and 3 at a later time, after more host writes.

**Outcome.** S exists on every slice and reads as whole, but mixes two points in time. dnv records exactly this today ('A torn snapshot can read as whole', scope.md 666-668), with a mark that can be lost.

**Missing rule.** An intent record in etcd before the hold; after a takeover a snapshot whose intent is not marked complete is deleted on every slice and never completed. With one lvstore per volume the snapshot is one blobstore step and this state does not exist.

## What the skeptic tried to break and could not

- The disk-node half of R2: one lvstore per disk, a thick lvol per side, NVMe-oF export. It matches both peers, has upstream tests (spdk-26.09/test/nvmf/target/nvmf_lvol.sh), and with 1 GiB clusters a 4 TiB disk has about 4,096 metadata pages, so a disk node restart is quick.
- The real merit of thin above the mirror: legs are plain blocks, so rebuild, migration and scrub need no knowledge of snapshots and also cover data that only a snapshot owns. I could not make that fail.
- R9's order for a leg move (copy first, switch after): it removes today's window in which a leg needs two disk nodes. It holds once the start rule counts voters only.
- A separate dnv_clone above the lvstore instead of a clone mode inside the mirror: a copy made under the lvstore would carry the source's lvstore identity; above it this does not arise.
- Per-volume pools fit the blobstore's serial scan: 4,096 pages for a 4 GiB slice at the default ratio, loads run side by side, and one bitmap page already allows growth to 32,728 clusters without a patch.
- The switch on top of each volume as snapshot barrier, as the place to hold a full pool and as the place to answer hosts with a chosen status.
- Standbys that hold no mirror and no lvstore: I found no path to a double load.
- A stripe above thin lvols: a discard still frees whole clusters if the stripe hands each slice its contiguous share in one request, as stock raid0 does.

## Changes the skeptic recommends

- Send the author two shapes, not one. Shape ranked first: disk node = disk, one lvstore, one thin lvol per leg (zero-on-allocate and a no-space status patched there), the author's gate per side, namespace; controller node = bdev_nvme legs, dnv_mirror (one per volume; per slice plus dnv_stripe only when a volume must span more than three disks), top gate, namespace. No lvstore, no growth step and no unclean load on the controller node; snapshots come later as replica snapshots that the mirror issues under its own quiesce.
- If the author needs fully redundant, cheaply rebuilt snapshots first, keep R2 but repair it: one slice by default; mirror changes and growth as one in-process reconfigure call with deadline and rollback; the module under the lvstore kept as load handle, error latch and, if groups are wanted, linear map.
- Add to R4 and R9: only committed in-sync legs count toward the two; membership changes are two-phase with etcd first; label changes also go to rebuilding legs; a removed leg gets a tombstone.
- Takeover order for R2: resync the needs-sync regions over the lvstore metadata area, then load; make the load a retryable RPC that reports its result; say what the mirror does when the resync source is lost.
- Write the below-quorum path: the mirror holds, the top gate answers with a path status and an ANA change, and the slice has an abandon-and-reload procedure with a deadline.
- Decide growth with the author: legs enlarged in place (pinned to three disks, three legs for life) or mirrors appended through a linear map (free placement, more objects). Write the rule for a full disk.
- Decide the controller granularity (per disk node or per leg), derive the fence from it, and put socket and memory counts into the limits.
- Correct the patch list: no large-read patch for per-volume pools (ratio 10 to 25 instead); add the bitmap-reserve option or a 32,728-cluster limit per slice; drop R6's whole-cluster skip.
- For snapshots over several slices add an intent record in etcd and the rule that an incomplete snapshot is deleted, never completed. Decide where CSI clones live.
- Measure before choosing: a whole-node failover at 256 volumes, the write rate right after a snapshot, and the fill rate with grows, on the lab's network.

## Questions the skeptic could not settle

- Are snapshots and clones a first-release need, and must a snapshot keep three copies after a leg is replaced? This one answer decides the layering.
- What does the author expect from several slices: throughput, spread over disk nodes, or volumes larger than a disk?
- How many disk nodes and what network speed are planned? At 10 GbE the three-leg fan-out, not the lvstore, limits writes.
- Which cluster size: 1 MiB or 4 MiB? It sets the zeroing and copy cost, RAM, scan length and the 32,728-cluster growth limit.
- May a disk node run thin lvols and snapshots, or must it stay a plain extent server?
- Is a hard space reservation per pool required, or is over-commit per disk with a commitment limit acceptable?
- Should the mirror hold or re-elect when its resync source is lost after an unclean start? R4 does not say.
- Nothing was built or run by me: every rate, time and memory figure here is computed from code read today and needs a measurement. I did not re-check the state of the upstream changes 29524, 29555 and 29556.
