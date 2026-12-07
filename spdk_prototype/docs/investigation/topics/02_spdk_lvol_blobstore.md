# SPDK lvol and blobstore: thin provisioning, snapshots, recovery, growth, and the patches needed

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../README.md).

| | |
|---|---|
| Covers | SPDK's lvol store where dnv would use it: thin lvols in place of dm-thin (the kernel thin pool that dnv uses today) and thick lvols as sides. An lvol store is SPDK's pool of logical volumes (lvols). It is built on the blobstore, SPDK's block allocator. The brief also writes "store" for an lvol store. |
| Words | dnv's words. CN: a controller node, the machine that serves volumes to hosts. DN: a disk node, the machine that holds the disks. Primary: the one CN that serves a pool. Pool: a set of volumes with one primary; under CSI today, one pool per volume. Slice: a part of a volume; a volume is striped over its slices. Leg: one of the three copies that the mirror writes, a device on a DN reached over NVMe-oF. Side: the device on a DN that serves as a leg. A bdev is an SPDK block device. |
| Module names | The author's second custom module (decision 5) has several names in the evidence: suspend module, gate, switch, pass-through and `dnv_switch`. All of them mean the same module. This brief says "pass-through", and names its two places "the module on top of a volume" and "the module under a store". |
| Rests on | SPDK 26.09.0 source. Linux v7.0 (`drivers/md/dm-thin.c`, `drivers/nvme/host/core.c`) and Linux 7.3 documentation, for comparison. dnv's docs. Web pages read on 2026-12-03 and 2026-12-04. Round 1 was on 2026-12-03, rounds 2 and 3 on 2026-12-04. Where two evidence files disagree, this brief says which one the SPDK tree supports, with file and line. Round 5, on 2026-12-05, read the tree again for the blobstore prototype; the facts it changed point into `evidence/round5_blobstore_prototype/`. |
| Nothing was built or run | Every fact comes from reading. Every time, rate, memory size and patch size is computed or estimated. No load time was measured. |
| Tags | `[checked]` read in source and confirmed by a second, independent reader: a round 2 verdict that confirms it, or a second reader, such as a round 3 skeptic, who read the same code and agrees. `[read]` read in source or docs by one reader. `[inferred]` reasoning from code that was read; not run. `[estimate]` a computed number, with its assumption. `[web]` from a web page read during the investigation. `[memory]` a reader's own knowledge; no fact here needs it. |
| Decisions | The author's decisions of 2026-12-04, numbered as in `DECISIONS.md`: (1) one active cntlr, the primary, per pool; (2) DN drives have no volatile write cache; (3) a volume may be striped over several slices; (4) a custom out-of-tree mirror in place of SPDK's raid1; (5) a second custom module, a pass-through with suspend and resume; (6) a custom SPDK branch where core code must change; (7) the kernel data plane need not be kept. Still open (`DECISIONS.md` O1): thin provisioning in an lvol store on the CN above the mirror, or in thin lvols on the DNs under it. The brief serves both. |

## In short

Each point is backed under Facts, with its tag and pointer.

- **What it is.** An lvol store cuts its device into clusters of 4 MiB by default and keeps 4 KiB metadata pages at the front. A thin lvol gets a cluster at its first write there.
- **Write path.** When the metadata writes succeed, the mapping of a new cluster reaches the device before the write that needed it is submitted. There is no commit timer. Two gaps remain. A second write into the same new cluster can be acknowledged before the mapping is durable. And a failed metadata write can leave a write acknowledged with no mapping on the device, and leaves the loaded store wrong in memory; nothing stops it.
- **Zeros.** Nothing zeroes a new cluster of a thin lvol. A partial first write shows the bytes that the device below holds there. dnv's promise that unwritten blocks read zeros needs a blobstore patch; the way without a patch is incomplete.
- **Flush.** No layer sends a flush, and hosts are told there is no write cache. That fits decision 2. The drives must also write 4 KiB atomically and have a native Write Zeroes command.
- **Load after a crash.** A takeover from a dead primary reads every metadata page, one read after the other: at least 262,144 reads for 1 TiB at the defaults. All stores of a process load on one thread, where the work per page adds up. No load time was measured; every time in this brief rests on an assumed cost per read or per page.
- **Growth.** A store grows only to a limit fixed at creation. At the default ratio that is the rest of its last reserved bitmap page: a store under 32,728 clusters can reach 32,728 clusters, and the large examples gain 2.4 to 12.5 percent. More room costs a longer scan, or one small patch.
- **Ownership.** There is no owner record. With auto-examine on, which is the default, any SPDK process that sees the device loads the store and writes to it. The only stock way to load is `bdev_examine`. It reports no result and works once per registration of a device.
- **Errors.** Every error from below, except "no memory", reaches the host as Internal Device Error. The module under a store must hold IO or fail for good. A blob with unsaved metadata blocks the unload when the device fails, until the process restarts.
- **Full store.** Writes fail at once with the status of a broken device. No event warns.
- **Snapshots.** A snapshot taken while certain cluster allocations are in flight aborts a debug build and, in a release build, overwrites metadata page 0. The store then never loads again. Draining every writer first avoids it.
- **Patches.** Five are unavoidable for an lvol store above the mirror, three of them with a condition. Three more are advised. Two are named for thin lvols on DNs. Three exist as open upstream reviews (changes proposed on SPDK's review site); their state was read on the web. The blobstore prototype of round 5 carries fourteen, these five among them; see "The patch list, in its final form".
- **Tests.** Upstream does not test a device that keeps data after unmap, a fault inside an allocation, or this nesting of layers. Two upstream reports describe hangs of an lvol store on SPDK's own raid1.

## Facts

### The store on the device

- The blobstore owns one device, here called the base, and stores objects called blobs. An lvol is one blob shown as an SPDK block device (a bdev). There is no separate metadata device and no way to add a device. [read] (lvol-core Q10)
- The base is cut into clusters, the unit of allocation: 4 MiB by default for an lvol store (1 MiB for a bare blobstore), a multiple of 4 KiB and of the base's block size, below 4 GiB. [read] (lvol-core Q5a)
- The front of the base holds the super block, three bitmaps and the metadata pages. The super block has the geometry, a clean flag and a checksum. The bitmaps record the used metadata pages, blob ids and clusters. An extent page is a metadata page that maps 512 clusters of one blob. [read] (lvol-core Q5a, Q7a, Q1a)
- A metadata page is 4 KiB, or the base's physical block size or a chosen size if that is larger. Each page, and the super block, goes to the base as one write. [read] (mirror-needs Q1-md-page)
- The block size of an lvol bdev is the base's block size; the docs' "always 4096" is stale. [read] (lvol-features Q11d)
- The page count is fixed at creation: cluster count times `num_md_pages_per_cluster_ratio`, divided by 100. This brief calls that option "the ratio". The default of 100 gives one page per cluster: 0.1 % of the base at 4 MiB clusters, 0.4 % at 1 MiB, 6 % at 64 KiB. [checked] (lvol-core Q5a; re-check L2.1)
- A store has at most 2^32 clusters (16 PiB at 4 MiB), and at most as many blobs as metadata pages, because a blob's id is the index of its first page. [read] (lvol-core Q5b)
- Pages have a checksum and are updated in place. There is no journal. So the design needs atomic page writes: 4 KiB on every leg. [checked] (lvol-core Q4b; patches C9-other)
- A torn page, one that was written only in part, is detected but not repaired. A bad root page (the first page of a blob's metadata) makes the recovery skip that blob with no error. A bad extent page fails the blob's open, or the whole recovery. A bad super block makes the store "not found". One torn extent page can lose up to 512 mappings, 2 GiB at 4 MiB clusters. [read] (lvol-core Q4b)
- When a blob gets a new extent page, the writes go in this order: the extent page, the other pages of the blob's metadata chain to new places, the root page in place, then the old pages are zeroed. A crash before the root write leaves orphan pages that the recovery ignores. [read] (lvol-core Q4b)
- No tool checks or repairs a store as `thin_check` and `thin_repair` do for dm-thin. `blobcli`, an example program, can force a recovery. No RPC (a call on SPDK's JSON-RPC management interface) can. [read] (ops OPS-15; layering L1; re-check L2 other 1)

### The thin write path

- On the first write into an unallocated cluster, the IO thread claims a free cluster in memory. It then sends a message to the store's metadata thread, the one thread that changes the store's metadata. That thread sets the mapping in memory and rewrites the blob's extent page in place. For the first cluster of a range of 512 it writes a new extent page and then the blob's metadata chain. If the store was marked clean, it first rewrites the super block with clean=0. Only when these writes have completed is the data write submitted. The error paths are below. [checked] (lvol-core Q1a; re-check L1.1)
- There is no timer and no batched commit, so this write has no commit window like dm-thin's one second. "Written" means that the base completed the write. Nothing is flushed. [checked] (lvol-core Q1a; re-check L1.1)
- A first write costs two writes to the base in series, the extent page and then the data, and two thread hops. Once per 512 clusters the blob's metadata chain adds more writes (two to four, by one reader's count). Over a three-leg mirror each metadata write goes to three legs. [checked] (lvol-core Q8b; re-check L1 other 3)
- One allocation is in flight per IO thread per store, shared by all its lvols. Other first writes on that thread wait behind it. Updates of one extent page run one at a time on the metadata thread. [checked] (lvol-core Q8b; re-check L1 other 3)
- IO to allocated clusters takes no lock and no thread hop: a lookup in the in-memory cluster map, then a submit to the base. [read] (lvol-core Q8a)
- The bdev layer splits IO to an lvol at cluster boundaries. Only the offset, the length and the buffers pass through the lvol layer. [read] (re-check L1 other 6)

### The window for a second write into a new cluster

- The metadata thread sets the mapping in memory before it submits the extent page write. The IO path decides "allocated" from memory alone. So a second write to the same new cluster, from any thread, also the one that started the allocation, goes straight to the base. It can be acknowledged before the mapping is on the base. The window lasts until all metadata writes of that allocation have completed: the extent page, the blob's metadata when the extent page is new, and the super block if the store was clean. A slow leg makes it longer. If the metadata write then fails, the second write stays acknowledged and the mapping stays in memory. [checked] (lvol-core Q1b; re-check L1.2)
- A crash in the window loses the mapping and the acknowledged write: afterwards the cluster reads zeros, or the snapshot's data. No flush and no module outside the blobstore can close the window. [inferred] (lvol-core Q1b; patches C9)
- Upstream has it as issue 2144, opened in 2021 and closed without a fix. Upstream review 29556 maps the cluster only after the page is persisted. When it was read on 2026-12-04 it had status NEW, last updated 2026-12-02. [web] (patches C9)

### Error paths of an allocation

- The order "mapping first, then the write" holds only when the metadata writes succeed. If the write of a new extent page fails, the next step ignores the error. If the blob metadata write after it succeeds, the data write is acknowledged with no extent page on the base. [checked] (lvol-core Q9b; re-check L1.1, L1.5)
- That blob then fails to open. After an unclean stop the whole load of the store fails. [checked] (re-check L1.5; lvol-core Q4b)
- On a clean load the store loads without that blob: a load skips a blob that fails to open (see "The unclean load"). [read] (re-check L2 other 1; read again in the tree for this brief, `lib/blob/blobstore.c` lines 9408-9431)
- A failed metadata sync reports its error only to its first waiter. Syncs that joined it go on as if it had succeeded. [checked] (re-check L1.1, L1 other 2)
- Error reports are weaker still. A failure that is not an IO error, such as "no free metadata page", also reports success. A failed write of a chain page can be hidden by a later successful write of the root page. After a failed chain write the blob counts as saved, so a repeated sync writes nothing. [read] (re-check L1 other 2)
- Round 5 read the first of these points again in the tree and drew its consequence. A first write into a new range of 512 clusters makes the blob save its metadata, so that it lists the new extent page. If that save finds no free metadata page for the blob's page chain, it fails with "no memory", and the write is still acknowledged. The blob's metadata on the base then does not list the new extent page, and after a restart the mapping and the data are gone. Review 29556 does not change this. [inferred] (round5 R1 P2.1, P3.5, "Where the code disagrees" 3; round5 checks; round5 grilling Q22)
- When a metadata write fails, the revert frees the cluster bit but leaves the mapping in memory. Later writes go to a cluster that the allocator may give to another blob. The next successful write of that extent page saves the stale mapping. Every write queued behind the failed allocation on that thread fails too. The unmap path frees the cluster even when its page write failed. [checked] (lvol-core Q9b; re-check L1.5)
- The blobstore has no failed state, no read-only mode and no error count. After a metadata write error the loaded store cannot be trusted. Nothing stops it or marks it. [checked] (lvol-core Q9a, Q9b; re-check L1.5)

### Zeroing of new clusters and the tenant promise

- dnv promises that a block never written to a volume reads zeros, whatever the disk holds. dm-thin gives that today: it zeroes a block before a partial first write. [read] (patches C1; ops OPS-10)
- A thin lvol with no snapshot parent neither zeroes nor copies when it allocates. The same holds for a clone whose parent holds no data for that cluster. Blocks that the first write does not cover keep the bytes that the base holds: almost 4 MiB of them at the default cluster size. [checked] (lvol-core Q2a; re-check L1.3; patches C1)
- The blobstore relies on earlier clearing: at store creation, and when an lvol is deleted or shrunk. At creation the metadata region is always written with zeros, and the data region is cleared with the store's clear method; at delete and shrink the lvol's own clear method is used. The clear method is unmap (SPDK's word for discard) by default; "write zeroes" and "none" also exist. A host unmap always clears with unmap, whatever the clear method. [checked] (lvol-core Q2a; re-check L1.3)
- Six paths leave old bytes in a cluster that a blob can then read [read] (patches C1-no-patch-alternative; re-check L1.3):
  1. a crash between the removal of a deleted blob's pages and the clearing of its clusters;
  2. a crash, or a failed insert of the mapping, after a copy-on-write copy: the cluster is freed with the copy in it;
  3. a clear that fails: it is logged, or at store creation not even reported, and the cluster is freed anyway;
  4. a base with no unmap, where the answer is success and nothing is done;
  5. growth of the store, whose new region is never cleared;
  6. allocation by a thick lvol, a resize or an inflate (a call that allocates every cluster of an lvol), which clears nothing and relies on the clearing above.
- The recovery only rebuilds bitmaps; it clears nothing. Upstream unit tests cannot see these cases, because their test device zeroes on unmap. [read] (patches C1-no-patch-alternative; re-check L1 other 4)
- Nothing in SPDK checks what a block reads after unmap: the NVMe driver can report a drive's read value after deallocate, but only the identify tool asks for it. An unmap to a side that is a thick lvol frees nothing on the DN and reaches the disk only if the disk supports unmap; otherwise nothing is done and the answer is success. The legs may then read old data, zeros or anything else, and may differ. The lab's aio disks have no unmap by default, so old bytes stay. [read] (re-check L1 other 4; mirror-needs Q5-unmap; lvol-core Q2b)
- So with no patch the promise needs every side filled with zeros before its first export, and a mirror that turns unmap into zero writes. Old bytes of the same pool would still remain after the crash cases. dnv's rule today is that data sides are never zeroed. [inferred] (patches C1-no-patch-alternative)
- Zero-on-allocate means: write zeros to a new cluster before its mapping exists. Its place is the branch of `bs_allocate_and_copy_cluster` that now goes straight to the metadata insert; the zeros go through the step that a copy-on-write copy already uses. Thin first writes, inflate of holes, and a clone's write to a cluster that its snapshot never wrote all pass it. A copy-on-write from a snapshot or an external snapshot already writes the whole cluster. [checked] (patches C1, C1-cost; integration could-not-break)
- A module above the lvol cannot do it, because a write-zeroes sent through an lvol maps the cluster first and zeroes it after. [read] (patches C1)
- With the patch, a host Write Zeroes into an unallocated cluster allocates it and so zeroes it twice. One skeptic names an option: complete a Write Zeroes of a whole unallocated cluster without allocating it. [inferred] (integration zero-cost)
- With the patch a first write is three round trips to the legs in series: zeros, metadata page, data. It is four when the mirror must first mark its region dirty. A write to an allocated cluster needs one. [estimate] (patches C1-cost; integration zero-cost; layering L3)
- If the mirror does not pass Write Zeroes to the legs as a command, the bdev layer above it writes real zeros: a 1 MiB cluster then sends 3 MiB of zeros in 24 commands of 128 KiB, at least 2.5 ms on the wire at 10 GbE, and fresh-space writes are capped at a few hundred MiB/s per IO thread. A drive without a native Write Zeroes writes real zeros on its DN. [estimate] (mirror-needs Q5-write-zeroes, Q5-cost)
- The lab's aio disks carry out a Write Zeroes as real writes of zeros. [read] (integration zero-cost; mirror-needs Q5-write-zeroes)
- The zero step must not be skipped when the first write covers the whole cluster. The mapping is persisted before the data, so a crash between them leaves a mapped cluster with old bytes, possibly another pool's. dm-thin can skip because it writes the data first. Three readers agree. [inferred] (patches C1-cost; integration zero-skip-unsafe; protocol O8)
- At 1 MiB clusters such a skip would never come into play, because the target's largest IO is 128 KiB by default; at clusters of 64 or 128 KiB it would. A skip done in dm-thin's order, data first and mapping after, is a larger change than the 30 lines of the patch. [inferred] (integration zero-skip-unsafe; layering L3)
- The patch does not cover thick lvols; they must be zeroed some other way, for example at creation. The patch should be one switch for the process, because a load through examine passes no option per store. [inferred] (integration zero-cost)
- With the patch and no skip, the CN reads no byte of a thin lvol from a leg that it did not write first. Legs may then differ in unallocated ranges with no harm, every mapped cluster is the same on all legs, and the mirror needs no first sync. [inferred] (integration could-not-break; protocol could-not-break; patches C1)

### Flush

- The blobstore never flushes its base. The lvol bdev does not support flush, and the NVMe-oF target answers a host Flush with success. The target tells hosts there is a volatile write cache only if a namespace's bdev says it has one; lvol and raid bdevs never do, so hosts are told there is none. bdev_nvme drops a flush unless its option `enable_flush` is set, which is off by default. In the whole stack a completed write is taken as durable. [checked] (lvol-core Q1c; re-check L1.4)
- That is correct under decision 2: no flush path is needed. The decision does not give two other drive properties that the stack needs: atomic 4 KiB writes (a 4Kn format, or an atomic write unit of at least 4 KiB) and a native Write Zeroes command. Without zero-on-allocate the stack would also need a known read value after deallocate. [read] (author message 2; patches C9-other, advice, C1-no-patch-alternative)

### Unmap

- Only whole clusters are released, and only on a thin lvol with no snapshot parent. The base is unmapped first, then the extent page is rewritten, then the cluster goes back to the store, then the host's unmap completes. A released cluster reads zeros. [checked] (lvol-core Q3; lvol-features Q1c; re-check L1.3)
- A smaller range, or any range of a thick lvol or of a clone, is only passed down as an unmap of the allocated blocks. It then reads what the base returns: the old data if the base has no unmap. There is no switch like dm-thin's `no_discard_passdown`. [read] (lvol-core Q3)
- A large unmap runs one cluster at a time, each with one unmap and one metadata write in series. [read] (lvol-core Q3; patches C9-other)
- The subsystem options `dmrsl` and `wzsl` cap one host discard (2,097,152 blocks by default, 1 GiB at 512-byte blocks) and one host Write Zeroes (16 MiB). The target cuts a longer discard range to that cap and still answers success. [read] (patches C9-other; mirror-needs Q5-unmap, Q5-write-zeroes)
- A stripe above thin lvols still frees whole clusters if it hands each slice its contiguous share in one request, as stock raid0 does. [inferred] (layering could-not-break)

### Clean or unclean on disk

- The super block is written with clean=0 at creation, at the first metadata change after each load, and by a grow. For a thin lvol the first allocation is such a change; so are an lvol create, a resize and a snapshot. It is written with clean=1 only by an unload. So a store in use is normally unclean on disk. A takeover from a crashed primary is an unclean load, unless no metadata changed since the store was last loaded clean. [checked] (lvol-core Q7a; re-check L2.1)
- A recovery does not rewrite the super block. So after one unclean takeover the store stays unclean on disk until an unload, and each later crash repeats the full scan, even with no metadata change. There is no checkpoint while the store runs. [checked] (re-check L2.1, L2 other 2)
- A clean flag can be stale. Another process that loads and then unloads the store writes its own bitmaps and clean=1. That happens at an orderly stop, after a failed claim, or after a failed load such as a store name already in use there. The live owner does not mark the store unclean again. The next takeover then skips the recovery and trusts stale bitmaps: blobs that own newer clusters fail to open and are skipped, and newer blobs are not seen. No lvol RPC can force a recovery. [checked] (lvol-core Q7b; re-check L2 other 1)

### The unclean load

- The recovery reads the metadata region page by page up to the page count: one 4 KiB read per IO, each sent when the one before completes. The pages listed in one blob's extent table are read as one batch, still one page per IO. Some pages are read twice, so the total is at least the page count. The recovery rebuilds the three bitmaps and writes them. The cost follows the page count, not the allocated space. [checked] (lvol-core Q4a; re-check L2.1)
- Then every blob is opened, and each open reads the blob's extent pages one at a time. All lvols stay open. [checked] (lvol-features Q8c; patches C2-read-counts)
- One reader counts up to three opens per blob. A clean load reads the three bitmaps instead of scanning. [read] (patches C2-read-counts, C2-batched-scan)
- Every load also deletes or rewrites blobs that carry a marker of an unfinished snapshot operation. [checked] (re-check L2.5; lvol-features Q1a)

| 1 TiB store | Metadata pages: the scan makes at least this many reads of 4 KiB | Time if each read takes 100 microseconds (assumed, not measured) | Reads if a changed scan read runs of 1 MiB |
|---|---|---|---|
| 4 MiB clusters, ratio 100 | 262,144 | 26 s | 1,024 |
| 4 MiB clusters, ratio 10 | 26,214 | 2.6 s | 103 |
| 1 MiB clusters, ratio 100 | 1,048,576 | 105 s | 4,096 |
| 1 MiB clusters, ratio 10 | 104,857 | 10.5 s | 410 |

- The counts at ratio 100 were confirmed in round 2. [checked] (re-check L2.1)
- The counts at ratio 10 follow from the same rule; one reader computed them. [read] (patches C2-read-counts)
- The last column assumes a scan changed to read runs of 1 MiB; the stock scan reads one page at a time. [estimate] (patches C2-read-counts)
- No load time was measured, and no single time stands as a fact. The time column assumes 100 microseconds per serial read through the mirror (round 3). Round 1 assumed 0.2 to 0.3 milliseconds per read, which gives 50 to 80 s for the first row. A third assumption, 2 to 5 microseconds of app-thread work per page summed over all stores, is below; it matters when many stores load at once. [estimate] (patches C2-read-counts; prior-art f2; integration scan-sum-on-app-thread)
- Mayastor's documentation advises clusters of 16 or 32 MiB for large pools, because they speed up pool creation and import. At 32 MiB clusters on devices of up to 20 TiB the pool import takes about three minutes on a fast cloud disk. That is the figure for the large clusters; the page gives none for the default 4 MiB. [web] (prior-art f2; prior-art re-check P8)
- Mayastor pays this at pool import, on a local disk. A store above the mirror would pay it at each takeover from a dead primary, through the mirror and NVMe/TCP, for each slice. [inferred] (prior-art f2)
- `bdev_examine` runs on SPDK's app thread, the one thread that also runs every RPC handler. The thread that loads a store becomes its metadata thread. So every store of the process loads on the app thread. [checked] (lvol-core Q8a; patches C6; integration scan-sum-on-app-thread)
- The reads of different stores overlap in time. But the app thread handles every page of every store. With many stores the takeover takes at least the sum of that work over all stores, not the time of the largest store alone. Reads in large runs save round trips, not that work. [inferred] (integration scan-sum-on-app-thread; layering L4)
- Two skeptics put numbers on it, at 1 MiB clusters and ratio 100. 1,024 slices of 32 GiB are 33.5 million page reads: 1 to 3 minutes at an assumed 2 to 5 microseconds of thread work per page. 1,024 slices of 4 GiB (256 volumes of 4 slices) are 4.2 million: about 10 to 20 s at an assumed 3 to 5 microseconds. RPCs and the first writes of healthy pools wait behind that work. [estimate] (integration scan-sum-on-app-thread; layering L4)
- A lower ratio, larger clusters, smaller slices and a clean unload at planned handovers shorten the load with no patch. [read] (patches C2-batched-scan)
- Smaller slices shorten each store's own scan. With many stores on the one app thread they do not shorten the sum. [inferred] (integration scan-sum-on-app-thread)
- A low ratio has limits. A ratio below 100 is accepted. Each blob needs at least one page, plus one extent page per 512-cluster range that it has written. When pages run out, a write that needs a new extent page fails with the same no-space error as a full store, and growing does not cure it; a metadata save that finds no free page is reported as success instead (see "Error paths of an allocation"). No RPC shows page usage. And in stock code only a higher ratio buys more room to grow (see Growth). [checked] (patches C2-batched-scan, C4; re-check L2 other 3; lvol-core Q5b; round5 R1 P2.1; round5 checks)
- The page count comes from the cluster count at creation and never grows. A store that starts small keeps the page count of its start. The writer of this brief also read `lib/lvol/lvol.c` lines 670 and 709. [checked] (lvol-core Q5a, Q6; re-check L2.1, L2.2)
- Upstream review 29524, with 29525 to turn it on for lvol, reads chunks of 256 pages with several reads in flight. It is off by default and about 1,160 lines. Both were open. Its message reports that in Longhorn an NVMe-backed store took about 12 minutes per disk to recover after an unclean shutdown. [web] (patches C2-batched-scan, UPSTREAM-open-changes)
- The recovery marks a cluster as used without checking whether another page already claimed it. An extent page that is not valid ends the whole load. [read] (protocol O6; lvol-core Q4b; re-check L1.5)
- A blob whose extent page lists a cluster that is not marked as used fails to open. The load does not stop there: it skips that blob and goes on, so that lvol is missing from the loaded store. The two evidence files differ on this: the layering skeptic's schedule says the load ends; re-check L2 other 1 says such blobs are skipped. The tree supports the second: `lib/blob/blobstore.c` lines 864-867 fail the open, and lines 9408-9431 move the load's blob iteration on to the next blob when an open fails; `lib/lvol/lvol.c` line 305 uses the same iteration. [read] (re-check L2 other 1; layering schedule "The resync source changes")
- Legs that differ after a crash make a metadata page read differently from one read to the next, and the checksums are valid on both legs, so nothing notices. The store can then load without one of its lvols, leak a cluster, or, if it serves writes and a later load reads the other version, give one cluster to two owners. So the metadata region must be equal on all legs before the load. [inferred] (protocol O6, schedule 9; layering schedule "The resync source changes"; lvol-core Q4c; lvol-features Q11e)

### Growth

- `bdev_lvol_grow_lvstore` grows a store with IO running, after the base has grown. A resize event from the base is only logged. The new region is not cleared. A store cannot shrink, and its metadata region never grows. [checked] (lvol-core Q6; re-check L2.2)
- An offline grow call also exists, with no RPC. It refuses an unclean store and does nothing, with no error, when there is no room. [read] (lvol-core Q6)
- The limit is the space of the used-cluster bitmap, fixed at creation. It is reported as `max_growable_size`, wrongly below ratio 100 (see below). Let md be the metadata page count and C0 the cluster count at creation. With pages of 4,096 bytes and a bitmap header of 5 bytes, the bitmap gets M pages: the larger of ceil((5 + ceil(md / 8)) / 4096) and ceil((5 + ceil(C0 / 8)) / 4096). The largest store is 8 x (M x 4096 - 5) clusters. [checked] (re-check L2.2)

| Store at creation | Ratio | Largest size it can grow to |
|---|---|---|
| 1 TiB, 4 MiB clusters | 100 | 294,872 clusters: 1,151.8 GiB (1.125 TiB) |
| 1 TiB, 1 MiB clusters | 100 | 1,081,304 clusters: 1,056.0 GiB (1.031 TiB) |
| 500 GiB, 4 MiB clusters | 100 | 511.8 GiB |
| 1 TiB, 4 MiB clusters | 200 | about 2.125 TiB |
| Any store under 32,728 clusters | 100 | 32,728 clusters: about 32 GiB at 1 MiB clusters, about 128 GiB at 4 MiB |

- Rows one to four were confirmed in round 2. [checked] (re-check L2.2)
- The last row: one bitmap page holds 8 x (4,096 - 5) = 32,728 clusters, not 32,768. The writer of this brief read `lib/blob/blobstore.h` lines 262 to 272 (the 5-byte header, packed) and `lib/blob/blobstore.c` lines 10063 to 10081 (the grow check). Re-check L2.2's formula gives the same number for one page, though its text says 32,768. [read] (layering L10)
- So at the default ratio the room to grow is the rest of the last bitmap page. A large store gains less than one page's worth of clusters: 2.4 to 12.5 percent in the examples above. Any store under 32,728 clusters can grow to 32,728. [checked] (re-check L2.2; layering L10)
- Room for N times the size needs a ratio of about 100 x N: 800 for eight times. The metadata region and the scan then have the final size from the first day. [checked] (patches C8; layering L10; integration scan-sum-on-app-thread)
- A creation option could reserve bitmap pages for a stated largest size, apart from the ratio. It changes no on-disk format, because the grow check already takes the reserve from the super block. About 60 to 70 lines. [read] (patches C8)
- The reported `max_growable_size` is computed from the metadata page count alone, while the grow checks use the bitmap room on disk. At ratio 100 or more the two agree. Below it the report is too low, even below the store's own size: a 1 TiB store at 4 MiB clusters and ratio 10 reports about 128 GiB, though it can grow to about 1.125 TiB. A growth reserve would widen the gap, and the 60 to 70 lines above do not include fixing the report; that fix needs no format change either. [read] (round5 R1 P4.3, "Where the code disagrees" 1)
- Upstream's own grow test creates its store with ratio 300. [read] (lvol-features Q9a)
- lvol multiplies the ratio by the cluster count in 32 bits. The product wraps above 42.9 million clusters at ratio 100 (about 164 TiB at 4 MiB clusters, 41 TiB at 1 MiB), and above 5.4 million at ratio 800 (about 5 TiB at 1 MiB clusters, computed for this brief). The metadata region then comes out far too small. The fix is one line. [checked] (lvol-core Q5b; re-check L2 other 6; patches C9-other)
- dnv's "add a data group" has no stock counterpart. A store grows only when its one base grows, and SPDK's concat bdev cannot grow. [checked] (lvol-core Q10; patches C8)
- Two ways to grow a slice were named. The three legs can grow in place and the mirror with them; that ties the slice to free space on its three disks. Or a linear map under the store can append a mirror; that places freely but adds objects. Neither needs a hold under the store: a bdev may grow while open, and the store grows with IO running. [inferred] (layering L9; integration growth-needs-no-hold; patches C8)

### No owner record, auto-examine, and loading

- The super block holds no owner, lease or generation. The only exclusion is the bdev claim, a lock inside one process, taken after the load. [checked] (lvol-core Q7a; re-check L2.5)
- Examine is the step in which SPDK modules read a new bdev to look for their on-disk format. Auto-examine is on by default. The lvol module then loads any store it finds on a new bdev that is unclaimed, has no per-block metadata format and holds a valid super block of an lvol store; an unclean store gets recovery writes at once. That includes a bare leg whose first block holds a super block, and a volume into which a tenant wrote a store. [checked] (lvol-core Q7b; re-check L2.5)
- The raid and gpt modules do the same for their own formats. [read] (lvol-features Q11b; ops OPS-09)
- Two processes that load one store corrupt it with no error: each allocates from its own bitmaps in memory and overwrites the same extent pages. One owner per store must be enforced outside the store, by fencing the old owner at the DNs before the new one loads. An owner field in the super block would change the on-disk format; one reader puts the owner record in the mirror's own metadata instead. [inferred] (lvol-core Q7a; patches LIST)
- Auto-examine can be turned off only at startup (`bdev_set_options` is a startup RPC). After that `bdev_examine` examines one bdev by name. [checked] (re-check L2.5; ops OPS-09)
- No stock RPC zeroes a range of a bdev, for example the head of a new side. [read] (lvol-core Q7b)
- No RPC loads or unloads a store. Loading is only through examine. Unloading happens when the base is removed, or at shutdown. [checked] (re-check L2 other 5; patches C6, C7; integration load-via-examine)
- `bdev_examine` answers before the load ends and reports no result; the agent must read `bdev_lvol_get_lvstores`. It works once per registration of a bdev: a second call for the same bdev is refused, so a failed load can be tried again only after the base is registered again. It passes no options, and it opens every lvol, snapshots included. [checked] (patches C6; integration load-via-examine)
- A name given to `bdev_examine` before its bdev exists is loaded when the bdev registers. [read] (patches C6)
- Examine is tracked for the whole process. While a load runs, a bdev registered in the meantime cannot finish unregistering, the stock `bdev_nvme_attach_controller` RPC does not answer, and shutdown waits. So the slices of a node are not independent during a takeover. [read] (integration load-via-examine)
- Every linked bdev module that has an examine step (raid, gpt, ftl, ocf) also reads a bdev that the agent examines by name. [read] (integration load-via-examine)
- `spdk_lvs_load_ext()` is public, but a store loaded with it gets no lvol bdevs and no RPCs. [read] (patches C6)
- A store's name and UUID and its lvols' UUIDs live inside it. A block copy of a store has its source's identity. Loading it beside the source fails, and the failure writes bitmaps and a clean flag to the copy. [inferred] (mirror-needs Q9-lba0-and-identity; re-check L2 other 1)
- The blobstore takes its block size from the super block and does not compare it with the base. A base smaller than the saved size fails the load. [checked] (mirror-needs Q1-md-page; integration standby-geometry)
- The module under a store can change its own base unseen, if it keeps its size (or grows), block size, physical block size and IO types. The store's device layer (`blob_bdev`, the code that connects a store to the bdev under it) caches only the block count, block size, physical block size and COPY support of that bdev, and the bdev layer caches a module's IO types once, at registration. The bdev layer lets a virtual bdev close its base and open another; SPDK's raid does it. [checked] (integration could-not-break; module-api Q4-allowed, Q4-must-handle)

### The metadata thread

- A store's metadata thread is the thread that loaded it. That is the app thread for every store of the process. The app thread also runs all RPCs, the admin queues of bdev_nvme and its controller resets. Create, delete, open, close, resize, snapshot and grow run there. From IO threads only the insert of a new cluster and the release of an unmapped one go there. So the first writes of every pool on a node pass one thread, and a slow RPC stalls them. [checked] (lvol-core Q8a; lvol-features Q1b; mirror-needs Q6-threads)
- Each metadata sync of a blob also copies the blob's whole cluster map in memory. [checked] (lvol-features Q1a; patches risks)
- Another thread is not a small change: the lvol code never changes threads, and bdev register and unregister must run on the app thread, so every RPC and teardown path would need hops. The option `poll_groups_mask` can keep the app thread's core free of NVMe-oF IO threads. [read] (patches C6)

### Errors from the base, removal and teardown

- The blobstore turns any failed base IO into one error code and never retries. The lvol bdev turns every error but "no memory" into a plain failure. The host sees Internal Device Error without the do-not-retry bit. A status chosen below a store never reaches the host. [checked] (mirror-needs Q1-errors; nvmf re-check N1.4; ticket-plumbing T1.3)
- A Linux host retries such a status up to 5 times on the same path, with no delay unless the target sets a retry delay, and then reports an IO error. It does not move the IO to another path. [checked] (host-mechanics H3; integration auto-park)
- "No memory" is the one answer that is retried. A submit that returns it is queued and sent again. A completion with that status from the module below is retried by the bdev layer and never reaches the blobstore. [read] (mirror-needs Q1-errors; re-check L1.5)
- Nothing in the blobstore or lvol code has a timeout; the only timer is the lvol's 5 s wait in a reset. While the base holds IO, that store's IO waits and every lvol RPC on it hangs. Other stores keep working. [checked] (module-api Q5-lvstore; re-check L1.1)
- A reset sent to an lvol never reaches the base. It succeeds with no effect if the lvol's IO drains within 5 s, and fails if not. [checked] (ticket-plumbing T1.4)
- When the base bdev is removed, the lvol module unregisters every lvol bdev and unloads the store. An unload reads the super block, then writes the three bitmaps and the super block with clean=1, if the base still takes writes. It does so at an orderly process stop too. [checked] (lvol-core Q9a; patches C7; integration demotion-still-writes)
- If the base fails every IO at that moment, the unload tolerates the error code EIO: nothing is written, the store is freed and the base is released. This holds only when no blob is dirty (next point). [checked] (patches C7; integration could-not-break)
- Teardown with a dirty blob. If a blob has an unsaved metadata change when the base fails, its close reports an error. The lvol library keeps the lvol counted as open, and the store is never unloaded. The store keeps its base claimed: the delete of the module under the store hangs, and the mirror and the legs stay claimed until the process restarts, which fails over every pool on the node. [checked] (patches C7; integration teardown-dirty-blob and its schedule "Demotion with a dirty blob")
- The failed close is worse than that: the blobstore has freed the blob. The metadata save reports success to the close even when its IO failed, so the close frees the blob, and the IO error reaches the caller only through the request. The lvol library keeps its count and its pointer to the freed blob, so a retried close, or `bdev_lvol_get_lvols` with no arguments, reads freed memory. [checked] (round5 R2 0, 2.1, 2.4; round5 checks)
- A blob is dirty at teardown in fewer cases than round 3 said. The blobstore marks a blob saved before it writes the blob's page chain, so in steady state a failed first write into a fresh range of 512 clusters, or a failed snapshot, leaves no dirty blob. A blob stays dirty if the base fails before the store's first successful metadata write since it was loaded and a metadata change is tried, such as a first write into a fresh range, a resize or a rename: that is a takeover followed by a quick failure. It also stays dirty if the extent-page step of a resize fails, or if "no memory" occurs before the pages are generated. With review 29555 a failed first write into a fresh range leaves no dirty blob in any case. [read] (round5 R2 2.3, section 6 item 2)
- An unload that fails with an error other than EIO leaves the store orphaned, not loaded as round 3 said. The lvol library frees its lvols and its record of the store before it learns the result, and the lvol module frees its own record; the blobstore keeps the base's descriptor and claim, and nothing is left to retry with. One such error is the "busy" that the blobstore's unload returns while one of its operations, such as a snapshot in flight, still holds a blob open. If `spdk_lvs_unload` cannot allocate its request, it returns "no memory" and never calls back; its own "busy" answer makes the lvol module free its record of the store while the store stays alive. [read] (round5 R2 2.5, section 6 items 3 and 5)
- An error mode in the module on top of a volume stops host IO only. It does not stop the unload's writes below. [inferred] (integration demotion-still-writes)
- A fail flag in the blobstore is not needed if the module directly under the store fails every later IO, reads too, after its first error. The flag would not help the teardown either. [inferred] (patches C3; integration patch-list-incomplete)
- A snapshot delete whose metadata write fails after the clone's IO was frozen leaves that IO frozen. [read] (lvol-features Q1c)

### A full store

- A write that needs a cluster when none is free fails at once with the no-space error. So does a write that needs a metadata page for a new extent page. Nothing is queued. The host sees Internal Device Error without the do-not-retry bit, the status of a broken device. [checked] (lvol-features Q9b; lvol-core Q9a; patches C4; nvmf re-check N1.4)
- A distinct status needs a five-line patch in the lvol bdev: Capacity Exceeded, which Linux maps to its no-space error after up to five retries on the same path, because a bdev module cannot set the do-not-retry bit. [read] (patches C4; round5 R1 P2.3)
- Such a status would survive the bdev layer's split of lvol IO at cluster boundaries, which copies a failed child's status to the parent. [checked] (integration could-not-break; ticket-plumbing T1.3)
- Mayastor's own mirror answers an lvol's no-space failure with Capacity Exceeded. [read] (layering L14)
- There is no low-space event. The agent must poll `free_clusters` in `bdev_lvol_get_lvstores`; per lvol, `num_allocated_clusters` counts only the lvol's own clusters. Metadata page usage is not reported. Growing cures only a lack of clusters. [checked] (lvol-core Q9a; lvol-features Q9a; patches C4)
- dm-thin by default queues writes for up to 60 s when its pool is full. [read] (patches C4)
- The bdev layer's quiesce call, which holds new IO on a bdev, cannot hold writes that the lvol has already failed. So a module that holds writes while the store is full needs its own queue. Free space is only polled, so such a hold lasts at least one turn of the control loop. Inside the blobstore such a queue would be 100 to 150 lines. [inferred] (integration quiesce-top-switch, growth-needs-no-hold; patches C4)

### Snapshots and clones

- A snapshot is a new read-only lvol that takes over the lvol's cluster map. The lvol becomes its thin clone. Clones can be made only of snapshots or of read-only lvols. Creation queues the lvol's IO across three small metadata syncs; extent pages are not rewritten, so it costs a handful of 4 KiB writes. A crash in the middle is repaired at the next load. [read] (lvol-features Q1a)
- A read of a cluster that the lvol does not own goes up the parent chain in memory, with no extra IO per level. Each level uses one request slot, and a thread has 512 slots per store, a constant in the code. So chain depth times concurrent reads per thread must stay below 512; beyond that, IO gets "no memory" and is retried. [read] (lvol-features Q1b)
- The first write to a shared cluster copies the whole cluster first, on the IO thread, then persists the mapping, then writes. [checked] (lvol-features Q1b; lvol-core X2; mirror-needs Q6-threads)
- At 1 MiB clusters and three legs each such write reads 1 MiB and writes 3 MiB through the CN, so one 10 GbE port carries about 400 of them per second, and about 100 at 4 MiB. [estimate] (layering L3)
- A read of an unallocated cluster of a thin lvol with no parent returns zeros from memory, with no IO to the base. So a deposed primary can return zeros for blocks that its successor wrote, and the mirror does not see it. [inferred] (protocol O7)
- A snapshot with more than one clone cannot be deleted. With one clone it is merged into the clone, metadata only, while the clone's IO is frozen. There is no fixed limit on snapshots. Discards free space only on lvols with no parent. No snapshot spans two stores. [read] (lvol-features Q1c, Q2b; lvol-core X2)
- With several slices a volume snapshot is one step per store. A primary crash between the steps leaves it on some slices only. A later retry would mix two points in time. [inferred] (layering schedule "A snapshot of a striped volume tears")
- Longhorn issue 14474, open since 2026-11-03, reports that an interrupted snapshot deletion can corrupt data, crash the SPDK process or leave a disk's store unloadable, in code that comes from upstream SPDK. After one bad end every later load of that disk fails the same way. One reader found that code path in the 26.09 tree; nobody checked which of the bugs it has. [web] (prior-art f1; layering L1)
- Longhorn 1.12.2 also fixed lvol metadata that SPDK fails to load, an extent-page race assertion and a double free in rebuild. [web] (prior-art f1)

### The snapshot race

- Snapshot creation freezes new IO but does not wait for allocations in flight. If the metadata insert of one runs after the snapshot swapped the cluster maps, a debug build aborts on an assert. A release build, which is SPDK's default build, writes the extent page over metadata page 0, which holds the lvol store's own super blob. The store never loads again. [checked] (lvol-features Q2a; re-check L2.3)
- Two ways lead there. Both need an extent page that already existed. In the first, a write to a clone, also an external snapshot clone, allocates, copies the cluster and only then sends the insert. One thread is enough, so any second or later snapshot of an lvol under write load is exposed. In the second, the insert waits behind another operation on the same extent page, from a second thread or an unmap. A plain allocation with no copy and no waiting is safe: its insert is sent before the thread answers the freeze. [checked] (re-check L2.3)
- In that case, in a release build, the new cluster's mapping is also not saved until the next allocation in that range of 512 clusters, so acknowledged writes can be lost at a restart. [read] (re-check L2 other 4)
- The race was not run. Upstream issue 3113 shows the same assert and was closed in 2024 as not reproduced. Longhorn issue 14353 describes the same failure; it was fixed only in Longhorn's fork. Upstream review 29555, "never write an extent page over md page 0", makes the freeze wait on each thread until that thread's allocation for the blob is complete; it adds 134 lines. When it was read on 2026-12-04 it had status NEW, last updated 2026-12-02. [web] (re-check L2 other 4; lvol-features Q2a; patches C5, UPSTREAM-open-changes)
- A drain avoids it. If all host IO on the lvol has drained before `bdev_lvol_snapshot`, nothing can insert after the swap: the write that caused an allocation runs only after its insert has completed, and a clone's copy-on-write allocates in the clone, never in its snapshot. Inflate, decouple, resize and set-parent take a lock that makes snapshot return "busy". [inferred] (patches C5; integration could-not-break)
- The drain must cover every writer. A hold at the top of a volume does not drain a background writer below it, such as a clone fill. A snapshot delete needs the same drain, because it rewrites the clone's extent pages outside the queue that orders updates of one page. A module may quiesce only its own bdevs, and a quiesce has no timeout, so the drain belongs in a pass-through above the lvol. [inferred] (integration snapshot-vs-clone-writer; patches C5)

### External snapshot clones, inflate, shallow copy, set-parent

- `bdev_lvol_clone_bdev` makes a thin lvol whose unallocated clusters read from another bdev, an external snapshot. That bdev is opened read-only, so nothing in the process may hold it for writing. It is found by its UUID, which must not change. Its size must be a whole number of clusters, and its block size must divide the store's. [read] (lvol-features Q3a)
- If the external bdev is missing at load, the lvol gets no IO at all, not even to clusters already copied. Only examine attaches it when it appears, so with auto-examine off the agent must examine its name. If it goes away later, the lvol module only logs it: reads of clusters not yet copied and copy-on-writes fail, and nothing marks the lvol. [read] (lvol-features Q3b)
- `bdev_lvol_inflate` allocates every unallocated cluster and removes the parent. `bdev_lvol_decouple_parent` copies only what the direct parent owns and stays thin. For an external snapshot clone both do the same: every cluster is copied from the external bdev, holes too, and the lvol ends thick. For a clone of a snapshot, inflate allocates holes without a copy. [checked] (lvol-features Q4; re-check L2.4)
- The copy runs one cluster at a time on the app thread while IO goes on; snapshot, resize and delete return "busy" meanwhile. The RPC answers at the end, with no progress report, throttle or cancel. Nothing resumes after a restart; a new call skips clusters already allocated. Before copying, the call checks that enough clusters are free for all of them and fails otherwise. [checked] (lvol-features Q4; re-check L2.4)
- Shallow copy copies the clusters that one read-only lvol itself owns to the same offsets of another bdev, which must be at least as large. It runs one cluster at a time on the app thread. A second RPC reports copied and total clusters, kept in memory only; there is no cancel, throttle or resume. Its purpose is to rebuild a snapshot stack in another store, layer by layer. [read] (lvol-features Q5)
- `bdev_lvol_set_parent` then links the layers: it makes a thin lvol the clone of a snapshot of the same size in the same store. `bdev_lvol_set_parent_bdev` makes it an external snapshot clone. Neither looks at data. [read] (lvol-features Q6)
- Upstream tests shallow copy and set-parent with one test of about 100 lines; Longhorn uses them. [read] (layering L15)
- Against dm-clone this lacks skipping of holes, a thin result, throttle, pause, cancel, progress, resume, and handling of a lost source. A write that covers a whole cluster still copies it first. One lvol has one external snapshot, so for a striped volume the source and the copy need the same stripe layout. The source needs a stable UUID and no writer. [inferred] (lvol-features Q7)
- No RPC returns an lvol's allocation map. Only the lvol bdev answers "seek data" and "seek hole", and there clusters held by a snapshot look like holes. So the map does not cross an NVMe-oF hop or a raid. The target offers the NVMe command Get LBA Status only if the application registers its own handler. [read] (lvol-features Q10)

### Thick lvols

- Creating a thick lvol writes metadata only and clears nothing. It takes the lowest free clusters: contiguous on a fresh store, spread over holes later, which costs nothing on SSD. Delete zeroes the metadata pages first and then clears the clusters, so a crash in between leaves them uncleared. [checked] (lvol-features Q8a; lvol-core Q2b; re-check L1.3)
- Grow is online and tells the users of the bdev. Shrinking an open lvol fails, but only after its clusters were released, so never shrink a side in use. The read-only flag cannot be cleared, so it cannot serve as a fence (a way to cut a CN off from a side). [read] (lvol-features Q8b)
- An lvol's bdev name is its UUID, which SPDK chooses; the alias is store/name. Names are up to 63 characters, store names must be unique in the process, and sizes are given in MiB and rounded up to a cluster. [read] (lvol-features Q8b)
- One store per disk with one lvol per side is what Mayastor and Longhorn use, and upstream tests it under NVMe-oF. With 1 GiB clusters a 4 TiB disk has about 4,096 metadata pages, so a DN restart after a crash scans little. [inferred] (layering could-not-break)

### Memory

- An open blob takes 16 bytes of RAM per cluster of its logical size, allocated or not: 4 MiB per TiB at 4 MiB clusters, 16 MiB at 1 MiB. Snapshots count, nothing is paged out, and all lvols of a loaded store are open. [checked] (lvol-core Q5b; lvol-features Q1c)
- In one skeptic's example node of 256 volumes at 1 MiB clusters, the blob maps take about 420 MiB, and as much again for each snapshot. [estimate] (layering L6)
- Each store has a channel (SPDK's per-thread IO handle) on every thread that does IO to it: with NVMe-oF, every poll-group thread, plus the app thread. Each channel sets aside those 512 request slots: 92 or 96 KiB by two readers' counts. For 1,024 stores on nine threads that is 0.8 to 0.85 GiB. [estimate] (layering L6; integration channels-and-connections)

### Upstream state and tests

- Reviews 29555, 29556, and 29524 with 29525 had status NEW, last updated between 2026-11-17 and 2026-12-02, when one reader read them on 2026-12-04 through a tool that summarises web pages. Nobody read them again; the integration skeptic advises reading each review's state again before taking it. None is in 26.09: the tree still has the assert, the early mapping and the serial scan. No upstream change was found for zero-on-allocate, a no-space status, a growth reserve or an unload without writes. [web] (patches UPSTREAM-open-changes; integration patch-list-incomplete)
- The blobstore code had about a dozen merged fixes in the last 18 months, so a branch needs regular rebases. [read] (patches UPSTREAM-open-changes)
- These changes cannot live in an out-of-tree module. The blobstore has no hook at allocation, load or unload. The lvol bdev module keeps its store list, examine path and status mapping private. Its changes can be patches in the branch, or an out-of-tree copy of that module of about 3,400 lines on the public lvol library plus one internal header; the copy would also free the RPC design and the thread placement, but must then be kept up whole. The stock lvol module always puts its own `blob_bdev` under a store, so a custom device layer cannot be slipped in. Nothing in this area needs a change in the bdev layer or the NVMe-oF target. [read] (patches FORK-boundary)
- 26.09 is not a long-term-support (LTS) release. By policy only January releases are LTS, but in 2025 there was no 25.01 and 25.05 served as the LTS. The LTS on 2026-12-04 was 26.01, which lacks two fence calls that arrived in 26.05. The readers advise developing on 26.09, pinning 27.01 when it is out, and reading these facts again there. [checked] (integration lts-pin; prior-art re-check P9)
- Upstream has about 100 blobstore unit cases, with power failure during snapshot create and delete, an unclean shutdown, and grow. [read] (lvol-features Q12)
- Upstream lacks six kinds of test [read] (re-check L1 other 4 and 5; lvol-core Q1b; lvol-features Q11e, Q12; re-check L2 other 4; ops OPS-11):
  1. a base that keeps data after unmap, because its test devices zero on unmap;
  2. a device failure inside a cluster allocation;
  3. a second write into a cluster whose mapping is in flight;
  4. a test that reproduces the snapshot race (upstream closed issue 3113 as not reproduced);
  5. large devices with many threads: the functional tests use small memory or file devices, mostly on one thread;
  6. dnv's nesting. An lvol store on a mirror is tested once, on SPDK's own raid1 over two local files. The nearest test to a stack of raid1 over NVMe-oF members that are lvols exists because of a use-after-free crash in raid1 during NVMe-oF controller failures (issue 3703).
- One skeptic adds two paths that upstream barely tests: an unclean load at every failover, and repeated online growth. [inferred] (layering L15)
- Two upstream issues report that an lvol store on SPDK's own raid1 hangs. Issue 3710: deleting a thin lvol on raid1 hung because bdev IO resources ran out; it was closed on 2025-09-04 with a fix. Issue 3940: creating an lvol store on raid1 over aio disks hangs now and then; it was open when read on 2026-12-03 (since 2026-09-29), with a fix proposed on 2026-11-27. The two were among eight issues that a title search for raid1 found. The reader advises checking that the release that gets pinned carries the fix for 3940. [web] (prior-art f1)

### Facts that matter only for options that are set aside

- Set aside (multi-active, decision 1). The NVMe-oF target and the raid module each take an exclusive claim on a bdev, so an lvol cannot be a namespace and a raid member in one process, nor a namespace in two subsystems. The bdev layer also has shared-writer claims, which no module in the tree uses. [checked] (lvol-core X1; lvol-features Q11a; nvmf re-check N1.5; module-api Q2-facilities-1)
- Set aside (multi-active, decision 1). A volume snapshot across several CNs would need a pause on all of them. No ticket per command can pass through an lvol: only the offset, the length and the buffers do. [read] (lvol-features Q2b, X1; re-check L1 other 6)
- Set aside (a DN drive with a volatile cache, decision 2). A flush path would need flush support in the lvol bdev, `blob_bdev` and the blobstore, in the mirror, and the option `enable_flush` of bdev_nvme; hosts would have to be told there is a write cache. [read] (lvol-core Q1c and work list; mirror-needs Q1-io-types)
- Set aside (SPDK's built-in raid1, decision 4). It has no resync and reads from the member with the fewest reads outstanding, so two reads of one metadata page can differ. The need for equal legs stays for the custom mirror. Two hang reports for an lvol store on raid1 are under "Upstream state and tests". [read] (lvol-features Q11e; re-check L1 other 4)

## What this means for the design

### The patch list, in its final form

The list is for an lvol store on the CN above the mirror. It follows the integration skeptic's corrected list, with the sizes of the patches reader. All patches are in `lib/blob`, `lib/lvol` and `module/bdev/lvol`.

| Class | Patch | Size, without tests | Upstream |
|---|---|---|---|
| Unavoidable | Zero-on-allocate, with no skip for whole-cluster writes, as one switch for the process | about 70 lines: 30 in the blobstore, 40 for the option | none found |
| Unavoidable | No acknowledgement of a write into a new cluster before its mapping is durable | about 190 lines | review 29556, open |
| Unavoidable | A growth reserve apart from the ratio | 60 to 70 lines | none found |
| Unavoidable | A distinct no-space status in the lvol bdev | about 5 lines | none found |
| Unavoidable | A close that tolerates a failing base, and an unload that abandons the store | 60 to 100 lines | none found |
| Advised | The guard for the snapshot race | 134 lines | review 29555, open |
| Advised | A load RPC and an unload RPC outside examine, with a result, a retry and options | load: 60 to 80 lines; unload not sized | none found |
| Advised only if a measured takeover needs it | The batched unclean scan | about 1,160 lines | reviews 29524 and 29525, open |
| Optional | A metadata page counter in `bdev_lvol_get_lvstores` | about 15 lines | |
| Optional | The 32-bit fix of the page count | 1 line | |
| Optional | An option for the request slots per channel | not sized | |
| Not needed | A fail flag in the blobstore, if the module under the store fails for good | 40 to 60 lines | |
| Not needed | A chosen metadata thread; flush plumbing; any `bdev_nvme` patch | | |
| Not needed | Queueing inside the blobstore when full, and passing an NVMe status up through an lvol: the module on top of the volume does both | | |
| Not needed | An owner or epoch record in the super block: the mirror's own metadata can hold it | | |

- The sizes are the readers' estimates, without tests, except those of the three upstream reviews, which were read on the web. The first four unavoidable patches come to about 350 lines; the close fix adds 60 to 100. [estimate] (patches LIST, UPSTREAM-open-changes; integration teardown-dirty-blob)
- Read each upstream review's state again before taking it: it was read once, on 2026-12-04. [web] (integration patch-list-incomplete)
- The classes are the corrected ones. Three unavoidable patches carry a condition. The second-write patch is needed if dnv states that acknowledged means durable. The stack tells hosts there is no write cache, so hosts never flush and every acknowledgement must already be durable. The other choice is to write the gap down. The growth reserve is needed only if a slice must grow past the limit set at its creation; the other choices are slices of at most 32,728 clusters, or a high ratio with a longer scan. The close fix is needed unless a process exit is the accepted way to drop one slice. [inferred] (integration patch-list-incomplete, teardown-dirty-blob; layering L10; patches C9, LIST)
- The batched scan pays only for large shared pools, by one skeptic's reasoning. For pools of one volume a ratio of 10 to 25 cuts the pages with no patch. [inferred] (layering L4)
- A private read-ahead of the scan's linear part would be about 100 to 150 lines and change no API. The reader advises taking the upstream review instead, if a measurement asks for a faster scan. [read] (patches C2-batched-scan)
- The same corrected list names two conditional patches outside the lvol code. The NVMe-oF target accepting the ANA state "change" is needed only for hosts whose kernel fails IO at once when every path is ANA-blocked, as mainline at 7.4-rc5 does (Linux 7.0 and 7.3 queue such IO; which release first carries the new rule is not known), and only if removing those hosts from the cntlr being demoted is not wanted. Two quiesce fixes in the bdev layer are needed only if quiesce is used under live IO. The details are in `topics/03` (the target), `topics/04` (quiesce) and `topics/05` (the Linux host). [read] (integration "Changes the skeptic recommends", ana-kernel-dependent; spot check S3)
- For thin lvols on DNs one skeptic names two patches, both on the DN: zero-on-allocate and the no-space status; in another place the same skeptic writes "two or three". Opinion 2 counts two. [inferred] (layering L14, L15; opinion 2)
- Round 5 changed this list. Review 29556 is built on review 29555: alone it does not apply to 26.09, and on top of 29555 it applies with no offsets. So the second-write patch brings the guard for the snapshot race with it. [read] (round5 R3 Summary, 2.2; round5 grilling Q13)
- The author settled the three conditions above on 2026-12-05: acknowledged means durable, a process restart is not an acceptable way to drop one store, and the growth reserve is taken (`DECISIONS.md` part 1, rows 8 to 10). [read] (round5 grilling Q2, Q3, Q4, Q25)
- The blobstore prototype planned in round 5 does not carry the table above as it stands. It is built layout-neutral: it carries every patch that an lvol store above the mirror needs, each new behaviour is off unless it is turned on (opt-in), and each bug fix is always on. Its fourteen patches, in order: [read] (round5 grilling, the summary after Q35; the plan for it is `blobstore/docs/blobstore_prototype_plan.md`)
  1. Review 29522: a metadata batch reports the error it gathered, not the status of its last IO (always on).
  2. Review 29555, the guard for the snapshot race (always on).
  3. Review 29556, the second-write patch (always on). 3a, only if a unit test shows the gap: 29555's freeze also waits for unmap frees in flight.
  4. Metadata-save errors reach every waiter, and "no free metadata page" becomes the no-space error (always on).
  5. A failed allocation releases the cluster and the metadata page it claimed (always on).
  6. The lvol library uses its validated copy of the store options (always on).
  7. Zero-on-allocate, and a Write Zeroes to never-written space that completes without allocating, under one switch for the process, a new RPC `bdev_lvol_set_options` (opt-in). Thick lvols are not zeroed; that is documented.
  8. The no-space NVMe status (always on).
  9. The growth reserve, `max_growable_size` given at creation (opt-in), and the fix of the reported `max_growable_size` (always on).
  10. Metadata page counters in `bdev_lvol_get_lvstores`, and the 32-bit fix of the page count (always on).
  11. Abandon mode, in which a store writes nothing more to its base (opt-in on the unload RPC; automatic after a failed load or unload).
  12. The tolerant close, consistent unload error paths, and the fix of the claim failure at create (always on).
  13. Review 29523: strict checks in the unclean load (always on).
  14. A load RPC and an unload RPC, with `force_recover` on the load (opt-in), and the fix for a hot-remove during a load (always on).
- Against the table above, the prototype adds reviews 29522 and 29523, patches 4 to 6, the Write Zeroes that does not allocate (in 7), the fix of the reported limit (in 9), the consistent unload error paths and the fix at create (in 12), and the fix for a hot-remove during a load (in 14). It carries the guard for the snapshot race and the load and unload RPCs, which the table only advises, and the page counter and the 32-bit fix, which the table lists as optional. It leaves out the batched scan, reviews 29524 and 29525 (the unclean scan is measured instead), and the option for request slots; like the table, it has no fail flag and no skip for whole-cluster writes. It does not zero thick lvols, where the facts above say they must be zeroed some other way. [read] (round5 grilling Q4, Q13 to Q15, Q22 to Q30)
- For thin lvols on DNs round 5 worked out no separate list. The same branch can serve a DN, because its new behaviours are opt-in. The main session's reading is that the DNs probably also need the second-write patch, because a DN crash could drop an acknowledged write on one leg; nobody examined it further. [inferred] (round5 grilling Q1)

### The two layouts side by side

| Topic | Lvol store on the CN above the mirror | Thin lvols on the DNs under the mirror |
|---|---|---|
| Unclean load | At a takeover from a dead primary, through the mirror (unless no metadata changed since the store's last clean load) | Nothing to load on the CN. A DN crash means a scan of its whole disk's metadata: about a million pages for 4 TiB at 4 MiB clusters and ratio 100 |
| First write | Three or four round trips to the legs | One round trip; zeroing and copy-on-write are local to the DN |
| Growth limit | Applies to each slice's store | No growth step on the CN |
| A blobstore fault | Costs the volume on all legs | Costs one leg, which the mirror can rebuild |
| Snapshots | One step per slice; the mirror keeps three copies | One per leg; a leg that was out lacks it, and a new leg must get the whole chain |
| Rebuild and scrub | Legs are plain blocks, so rebuild, migration and scrub are exact and also cover data that only a snapshot owns | A scrub through the mirror sees only what the volume's head sees |
| Space | Reserved per pool | Per disk; a full disk shows as leg errors |
| Blob maps in RAM | Once, on the CN | Once per leg, on the DNs |
| A hold under the store | Can only wait | No store above the mirror; below two legs the mirror can answer with a path status and go on in place |
| SPDK patches | Five on the CN, three of them with a condition | Two named, on the DN |

- This comparison is one skeptic's reasoning, with the reviewer's table in opinion 2. [inferred] (layering L1 to L4, L14, could-not-break; opinion 2)

### What the other parts must do

- The module directly under a store (the mirror, or a pass-through on it) must hold IO or fail for good: after its first error it fails every later IO until it is torn down, and it never returns a passing error. It bounds every leg IO in time, because nothing above it has a timeout and a reset does not pass an lvol. It offers Write Zeroes and unmap to the store, of any length or with limits set for their size; without unmap, freed clusters keep their old bytes. It sends Write Zeroes to the legs as a command, not as written zeros. It gives unmap one defined result on all legs: zero writes on the legs, or an "unwritten" state per region that reads as zeros. It does not offer COPY. After an unclean stop it makes the store's metadata region equal on all legs before the load. It never unregisters itself when legs fail, and it releases its base on a remove event. It needs a header on each leg, so that a bare leg never looks like a store, with the data area starting at a multiple of 4 KiB (better 128 KiB), one block size for life, and a size that never shrinks. [inferred] (patches C3, advice; mirror-needs Q1-io-types, Q1-md-page, Q1-errors, Q9-lba0-and-identity; protocol O6; integration teardown-dirty-blob)
- No hold under a store may last across two RPCs. A change of the mirror is one operation inside SPDK, with a deadline and a way back, while the volume is held at the top. [inferred] (module-api Q5-lvstore; integration lower-hold; layering L8 and its schedule "A grow or a leg re-admission")
- A deposed primary stops every leg write in the mirror first, then tears down. The fence at the DNs stays the real protection. A planned handover unloads cleanly before the fence, so that the next load does not scan. [inferred] (integration demotion-still-writes; patches C2, C7)
- The module on top of a volume drains every writer before a snapshot, a snapshot delete, a resize and a set-parent, the clone module's copier included. It holds writes while the store is full, in its own queue, with a deadline and an action at the deadline. On a failed completion from below it holds all IO and reports, and it turns plain failures into a path status for hosts. The target's retry delay is set so that host retries are spaced. [inferred] (patches C3, C4, C5; integration auto-park, quiesce-top-switch, snapshot-vs-clone-writer)
- A read lease cannot sit in the mirror, because a thin lvol answers reads of unallocated clusters without leg IO. It must be one verdict for the whole primary, applied on top of each volume. [inferred] (protocol O7)
- For a snapshot over several slices the control plane records the intent first. After a takeover it deletes an unfinished snapshot on every slice. [inferred] (layering schedule "A snapshot of a striped volume tears")
- The agent starts every SPDK process with auto-examine off. It examines only devices that this node owns, after the fence, and never a name whose bdev does not exist yet; it also examines the bdev of an external snapshot by name. It reads the result of each load, polls free clusters, notices lvol bdevs that vanish, and rebuilds the exports after a base returns. It gives each store a unique name, records the lvol UUIDs that SPDK chooses, never shrinks a side in use, and copes with RPCs that block for a long copy. While loads go through examine, it starts no change of objects on a node during a load, or gives successors new names. [inferred] (lvol-core Q7b, Q9a; lvol-features Q3b, Q8b, work list; patches C6; integration load-via-examine)
- Until a load RPC exists, the module under a store is the load handle: create it and examine it to load, delete it to unload, create it again to retry a failed load. [inferred] (patches C6)
- With zero-on-allocate in place the mirror can learn which regions are in use from the IO it sees. A write-zeroes or a full write of a cluster marks it used. An unmap of a whole cluster marks it free. [inferred] (patches C1-cost, advice)
- Settings: auto-examine off; clear method "none" when creating CN stores once zero-on-allocate is in (it saves an unmap of the whole device), while lvols keep the default unmap on delete so that the mirror sees the releases; a ratio near 10 with the growth reserve patch, set from the blobs and snapshots expected; small `dmrsl` and `wzsl` on subsystems that face hosts; `poll_groups_mask` to keep the app thread's core free. [inferred] (patches advice; layering L4)
- Cluster size: 1 MiB, dnv's default block today, makes zeroing and copy-on-write four times cheaper than 4 MiB. It gives four times the metadata pages, scan work and RAM. And the size to which a small slice can grow from any start without the patch, 32,728 clusters, is then about 32 GiB instead of 128 GiB. On DNs use large clusters. [inferred] (patches C1-cost; lvol-features Q8a; layering L10)
- A store that starts at an eighth of its final size with ratio 10 has pages for 1.25 % of its final cluster count, because the page count is fixed at creation. A fully written lvol of the final size needs one extent page per 512 clusters, about 0.2 % of that count. So the pages cover about six blobs that each own every cluster, such as an lvol and its snapshots. No reader stated this; it is computed for this brief from the page rules under "The unclean load". [estimate] (re-check L2.1, L2.2; patches C2-batched-scan, C8)
- Several slices add one allocation in flight per IO thread per store, and spread a volume over more DNs. They do not reduce the pages that the one app thread must handle at a takeover. They multiply stores, channel memory and grow steps, and a snapshot then takes one step per slice. At 10 GbE the three-leg fan-out limits host writes to about 0.4 GB/s per port, below what one allocation chain allows (computed). [inferred] (layering L6, L7; integration scan-sum-on-app-thread)
- Tests to own first: the six kinds that upstream lacks. Then a teardown under failure, which must need no process restart and write nothing to a leg. Then a whole-node takeover, with its total time, the RPC delays and the first-write delays of healthy pools measured. [inferred] (patches advice; integration "Changes the skeptic recommends")

## Corrections

| First said | Corrected to | Where the correction is |
|---|---|---|
| The write that triggers an allocation is "never acknowledged before its mapping is on the device". (lvol-core Q1a) | True only when the metadata writes succeed. On error paths the write is acknowledged with no mapping on the base. | re-check L1.1 |
| "Several stores load concurrently, so small slices cost the time of the largest one." (patches C2-read-counts) | All stores load on the one app thread. Their reads overlap, but the thread's work per page adds up over all stores. | integration scan-sum-on-app-thread; layering L4 |
| Zero-on-allocate may skip the zero step when the first write covers the whole cluster. (lvol-core work list; draft R6) | The skip is not safe. The mapping is persisted before the data, so a crash leaves a mapped cluster with old bytes. | patches C1-cost; integration zero-skip-unsafe; protocol O8 |
| A clear method of "write zeroes", or a base whose unmap returns zeros, keeps the zero promise. (lvol-features Q11d; ops OPS-10) | Not complete. Six paths leave old bytes in clusters, and a host unmap never uses the clear method. | patches C1-no-patch-alternative; re-check L1.3 |
| The default leaves "about 2 to 12 percent" of room to grow, "a few percent". (lvol-core risks and summary; opinion 1) | True only for large stores. The room is the rest of the last reserved bitmap page. A store under 32,728 clusters can grow to 32,728 clusters, many times its size. | re-check L2.2; layering L10 |
| One bitmap page covers "about 32,700" or "32,768" clusters. (lvol-features Q9a; patches C8; re-check L2.2 text) | 32,728 clusters: 4,096 bytes less a 5-byte header, times 8. | layering L10; checked while writing, see Growth |
| The recovery makes one serial 4 KiB read per metadata page: "262,144 serial reads" for 1 TiB at 4 MiB clusters. (lvol-core Q4a; lvol-features Q8c) | At least that many. The pages of one blob's extent table are read as one batch, still one page per IO, and some pages are read twice. | re-check L2.1 |
| Every failover of a slice owner is an unclean load. (lvol-features Q8c and summary) | Unless no metadata changed since the store was last loaded clean. In use, a store is normally unclean on disk. | re-check L2.1 |
| A blob whose extent page lists a cluster that the scan did not mark ends the whole load. (layering schedule "The resync source changes") A cluster that the scan sees free and the blob's open sees owned is later given to a second volume. (lvol-features Q11e) | The open of that blob fails and the load goes on without it, so its lvol is missing. One cluster gets two owners only if the store serves writes and a later load reads the other version of the page. | re-check L2 other 1; protocol schedule 9; read in the tree for this brief: `lib/blob/blobstore.c` lines 864-867 and 9408-9431 |
| The store's metadata reserve is "chosen at creation for the largest planned size". (draft R8) | In stock code that reserve is the ratio. It multiplies the metadata region and the unclean scan by the same factor. | layering L10; integration scan-sum-on-app-thread |
| The snapshot race needs "a volume that already has a parent, or two threads allocating in the same 512-cluster range". (lvol-features Q2a) | Two exact ways, both with an extent page that already exists: copy-on-write on a clone (also an external snapshot clone), with one thread; or an insert that waits behind another operation on the same extent page. | re-check L2.3 |
| Holding and draining the volume at its top avoids the snapshot race. (draft R7; patches C5) | True for host IO only. A writer below the hold still allocates and must be drained too. | integration snapshot-vs-clone-writer |
| The core patches are four: zero-on-allocate, an unclean load in large reads, a fail-stop state, a no-space status. (draft R7; lvol-core Q9b for the fail-stop) | The list above. Three were missing: the second-write gap, the growth reserve, the tolerant close. The guard for the snapshot race, also named as missing, is advised. The fail-stop state is not needed if the module below fails for good. The large-read scan is only for a measured need. | integration patch-list-incomplete; patches C3; layering L4, L10 |
| A tolerant close and an abandon-unload are optional. (patches LIST) | Unavoidable, unless a process restart is the accepted way to drop one slice. Without them a deposed CN cannot release a slice that has a dirty blob. | integration teardown-dirty-blob |
| When the base is removed, the store is unloaded; its writes fail and the error is tolerated. (lvol-core Q9a) | Only when no blob is dirty. A dirty blob keeps its lvol counted as open, and the store is never unloaded until the process restarts. Only the error code EIO is tolerated. | patches C7; integration teardown-dirty-blob |
| On removal the store is unloaded and "left unclean". (mirror-needs Q1-errors) | Only if the base fails the unload's writes. A base that still takes writes gets the three bitmaps and the super block with clean=1. | patches C7; integration demotion-still-writes |
| Loading through `bdev_examine` needs no patch. (patches C6, LIST) | It works, but examine ties all slices of a node together during a load. A load RPC and an unload RPC are advised. | integration load-via-examine |
| With an error mode at the top and the teardown after it, a deposed primary never writes. (draft R3) | The store's unload still writes three bitmaps and the super block if the legs can be written. Only the fence at the DNs prevents that. | integration demotion-still-writes |
| The pass-through can hold IO between a store and its mirror while the mirror is re-created. (author message 2; draft R3, R8) | Under a store a hold can only wait: nothing has a timeout, and an error would harm the store. Growth needs no hold at all. | module-api Q5-lvstore; integration lower-hold, growth-needs-no-hold; layering L8 |
| "Reset on an lvol always fails." (lvol-features Q11c; patches C9-other) | It succeeds with no effect if the lvol's IO drains within 5 s, and fails if not. It never reaches the base. | ticket-plumbing T1.4 |
| "A bdev takes one exclusive claim." (lvol-features summary) | True for the claims that the NVMe-oF target and the raid module take. The bdev layer also has shared-writer claims, which no module in the tree uses. | nvmf re-check N1.5; module-api Q2-facilities-1 |
| Only January releases are long-term-support releases. (integration lts-pin) | That is the policy. In 2025 there was no 25.01, and 25.05 served as the LTS. | prior-art re-check P9 |
| When metadata pages run out, writes fail with the same no-space error as a full store. (patches C2-batched-scan, C4) | Only a write that needs a new extent page. A metadata save that finds no free page is reported as success, so a write can be acknowledged and its mapping lost at a restart. | round5 R1 P2.1; round5 checks; `CORRECTIONS.md` H1 |
| A dirty blob's failed close keeps the lvol counted as open. (patches C7; integration teardown-dirty-blob) | True, and the blobstore has freed the blob: the lvol library keeps a pointer to freed memory, which a retried close or `bdev_lvol_get_lvols` reads. | round5 R2 2.1, 2.4; round5 checks; `CORRECTIONS.md` H2 |
| A first write into a fresh range of 512 clusters, a snapshot or a resize that fails as the base starts to fail leaves a dirty blob. (integration teardown-dirty-blob) | Only when the base fails before the store's first metadata write since its load, when the extent-page step of a resize fails, or on "no memory". A snapshot never does. | round5 R2 2.3; `CORRECTIONS.md` H3 |
| An unload that fails with any error but EIO leaves the store loaded. (patches C7) | It leaves the store orphaned: the lvol library has freed its state, the blobstore keeps the base claimed, and nothing can retry. | round5 R2 2.5; `CORRECTIONS.md` H4 |
| The growth limit is reported as `max_growable_size`. (re-check L2.2) | Only at ratio 100 or more. Below it the report is too low. | round5 R1 P4.3; `CORRECTIONS.md` H5 |
| Review 29556 and the guard for the snapshot race, review 29555, are separate patches. (integration patch-list-incomplete) | 29556 is built on 29555 and does not apply without it. | round5 R3 2.2; round5 grilling Q13; `CORRECTIONS.md` H6 |
| Capacity Exceeded, "which Linux maps to its no-space error". (patches C4) | After up to five retries on the same path, because a bdev module cannot set the do-not-retry bit. | round5 R1 P2.3; `CORRECTIONS.md` H7 |

## Not checked, estimated, or to be measured

- Nothing was built or run. The second-write window, the snapshot race, the error paths of an allocation and the teardown with a dirty blob were found by reading. None was reproduced.
- The zero-on-allocate patch is not written. Two readers read its place in the code.
- All load times are estimates; none was measured. They assume 100 microseconds per serial read through the mirror (round 3), 0.2 to 0.3 milliseconds per read (round 1), or 2 to 5 microseconds (one skeptic) or 3 to 5 microseconds (the other) of app-thread work per page, summed over all stores of the process.
- For a few large stores the serial reads of the largest store still set the load time. For many small stores the app thread's work sets it. No reader stated this combined rule; it follows from the two kinds of estimate. [inferred] (patches C2-read-counts; integration scan-sum-on-app-thread)
- Mayastor's import time of about three minutes is for 32 MiB clusters on devices of up to 20 TiB, on a fast cloud disk. No figure exists for dnv's sizes, or for a load through a mirror over NVMe/TCP.
- All patch sizes are the readers' estimates. The line counts of the three upstream reviews were read on the web.
- The state of the upstream reviews was read once, through a tool that summarises pages. Whether upstream merges them, and in what form, is not known.
- The channel memory and the copy-on-write rates are computed. The two skeptics' channel counts, 92 and 96 KiB, differ and were not settled.
- Nobody checked which bugs of Longhorn issue 14474 are in the 26.09 tree.
- Nobody examined whether a custom mirror under a store can meet the kind of hang that issues 3710 and 3940 report for SPDK's raid1. The count of bdev IO structures that the deeper stack needs per write is in `topics/04` and `topics/08`.
- One reader found that nothing in the stack splits a 4 KiB metadata page write while the page stays 4 KiB-aligned on the leg (mirror-needs Q1-md-page). Nobody checked that the drives write it atomically, also drives with 512-byte blocks.
- The point that a load skips a blob that fails to open, instead of ending, rests on one reader (re-check L2 other 1) and on this check's reading of the tree at the lines named under "The unclean load". It was not run.
- Thin lvols on DNs were examined by one skeptic, by reasoning. Nobody examined whether the second-write window or the dirty blob case needs a patch there.
- The facts hold for SPDK 26.09.0. They must be read again on the release that gets pinned.
- To measure on the lab: the unclean load of one store through the mirror, at the chosen cluster size, ratio and slice size. A whole-node takeover. The write rate right after a snapshot. A cluster-sized Write Zeroes on the drives and over every hop. `TO_MEASURE.md` has the full list.
- To learn about the drives: whether they write 4 KiB atomically, what they read after deallocate, and whether Write Zeroes is a native command.

## Open questions for the author

The codes in parentheses name the open points of `DECISIONS.md` part 2.

1. Where does thin provisioning live: in an lvol store on the CN above the mirror, or in thin lvols on the DNs? Most of this brief changes weight with that answer. The reviewer's view is in opinion 2. (O1)
2. Does dnv state "acknowledged means durable" for the SPDK data plane? If yes, the second-write patch is required. If no, the gap must be written down. (O12)
3. Which cluster size on the CN: 1 MiB or 4 MiB? How large on the DNs? (O5)
4. Do CSI pools keep starting at an eighth of the volume and growing? If yes, choose between the growth reserve patch, a limit of 32,728 clusters per slice, and a high ratio with a longer scan. Also choose between larger legs in place and more mirrors under one store. (O7)
5. Are snapshots and clones needed in the first release? Must a snapshot keep three copies after a leg is replaced? Does a CSI clone live in its source's pool or in a new pool? (O8)
6. Is holding writes while a store is full needed in the first version, or are early growth and a no-space error enough? (O7)
7. Is a process restart an acceptable way to drop one slice whose teardown is stuck? If not, the close fix must exist before the first failover test. (O13)
8. How many slices per volume, and what are they for? (O6)
9. Do the DN drives write 4 KiB atomically, and do they have a native Write Zeroes command? (decision 2; `TO_MEASURE.md`)
10. May a DN run thin lvols and snapshots, or must it stay a plain server of extents? Is a hard space reservation per pool required? (O1)
11. Which SPDK release is pinned, and which open upstream reviews are carried? (O11)

## Where the evidence is

Paths are relative to `docs/investigation/`. In a pointer, "other 3" means the third bullet under "Other findings of this reader". "could-not-break" means the section "What the skeptic tried to break and could not". A schedule is named by the first words of its title. A short item id such as "patches C1" covers every item whose id starts that way.

- lvol-core = `evidence/round1_spdk_source/lvol-core.md` (items Q1a to Q10, X1, X2, summary, work list, risks)
- lvol-features = `evidence/round1_spdk_source/lvol-features.md` (items Q1a to Q12, X1, summary, work list)
- re-check L1.1 to L1.5, and L1 other 1 to 6 = `evidence/round2_verification/spdk_lvol-write-path.md`
- re-check L2.1 to L2.5, and L2 other 1 to 6 = `evidence/round2_verification/spdk_lvol-load-growth-snapshot.md`
- patches = `evidence/round3_custom_modules/facts_blobstore-patches.md` (items C1 to C9, UPSTREAM-open-changes, FORK-boundary, LIST, advice, risks)
- integration = `evidence/round3_custom_modules/attack_spdk-integration-skeptic.md` (objections by name; the schedule "Demotion with a dirty blob"; "could-not-break"; "Changes the skeptic recommends", which ends with the corrected patch list)
- layering = `evidence/round3_custom_modules/attack_layering-and-shape-skeptic.md` (objections L1 to L16; schedules; "could-not-break")
- mirror-needs = `evidence/round3_custom_modules/facts_mirror-needs.md`
- protocol = `evidence/round3_custom_modules/attack_mirror-protocol-breaker.md` (objections O6 to O8; schedule 9; "could-not-break")
- module-api = `evidence/round3_custom_modules/facts_module-api-and-suspend.md` (Q2-facilities-1, Q4-allowed, Q4-must-handle, Q5-lvstore)
- draft = `evidence/round3_custom_modules/draft_recommendation_R_as_attacked.md` (items R1 to R10; not the advice that was given)
- ticket-plumbing = `evidence/round2_verification/spdk_ticket-plumbing.md` (T1.3, T1.4)
- nvmf re-check = `evidence/round2_verification/spdk_nvmf-fence-and-errors.md` (N1.4, N1.5)
- host-mechanics = `evidence/round2_verification/linux-host-mechanics.md` (H3)
- prior-art = `evidence/round1_context/prior-art.md` (f1, f2)
- prior-art re-check = `evidence/round2_verification/prior-art-recheck.md` (P8, P9)
- ops = `evidence/round1_context/ops-engineering.md` (OPS-09, OPS-10, OPS-11, OPS-15)
- spot check S3 = `evidence/round4_closing_checks/reviewer_spot_checks.md`
- round5 R1 = `evidence/round5_blobstore_prototype/R1_allocation_path.md` (sections P1 to P8; "Where the code disagrees" is its closing list "Where the code disagrees with the investigation")
- round5 R2 = `evidence/round5_blobstore_prototype/R2_teardown_snapshot_load.md` (sections 0 to 7)
- round5 R3 = `evidence/round5_blobstore_prototype/R3_upstream.md`
- round5 grilling = `evidence/round5_blobstore_prototype/grilling_rounds.md` (questions Q1 to Q35, the summary after Q35, and the author's answers word for word)
- round5 checks = the lines that the main session of round 5 read itself, listed in `evidence/round5_blobstore_prototype/README.md`
- opinion 1 = `opinions/opinion_1_original_plan.md`
- opinion 2 = `opinions/opinion_2_custom_modules.md`
- author message 2 = `context/author_messages.md`
- The longer traces of the write path and of the load are in `raw/reader_notes/round1/lvol-core.md` and `raw/reader_notes/round3/blobstore-patches_answers.txt`.
- Related briefs: `topics/01_spdk_raid.md` (SPDK's own raid1), `topics/03_spdk_nvmf_target_and_bdev_nvme.md` (the target, ANA and the conditional target patch), `topics/04_spdk_modules_quiesce_and_operations.md` (own modules, quiesce and the bdev IO pool), `topics/05_linux_host_and_kernel_raid_designs.md` (the Linux host), `topics/06_dnv_today_and_prior_art.md` (Mayastor and Longhorn), `topics/08_custom_mirror_gate_and_layering.md` (the custom mirror, the pass-through and the choice of layout).
- The SPDK tree that was read is `spdk-26.09`. Where this brief says it was read for this brief, the lines named were read again on 2026-12-04 to settle a point.
