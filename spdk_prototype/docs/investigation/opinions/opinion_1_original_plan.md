# Opinion 1: the original plan (given 2026-12-04)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../README.md).

This is the answer that was given to the plan of 2026-12-03 (`context/author_messages.md`,
message 1), copied word for word. It was written when the plan still had several active cntlrs.
The author's follow-up set multi-active aside and chose a custom mirror, so parts of this opinion
are now background. Later checks changed a few statements: see `CORRECTIONS.md`.

---

## Opinion

**The move to SPDK is defensible, but the plan as written underestimates it, and I would not build the multi-active part first.** SPDK fixes some real dnv problems. In redundancy and failover, though, stock SPDK 26.09 is weaker than the kernel pieces dnv uses today, and the multi-active layout does not work as drawn. "We can modify the source" is true, but here it means writing a mirror, patching the lvol store and the target, and carrying a fork.

How this was checked: 14 independent readers went through the SPDK 26.09 source, dnv's docs and the ticket spec. A second round re-checked about 40 of their claims against the code; none was overturned, though several were corrected in detail. Linux host behaviour was read in the 7.0 source. Nothing was built or run, so every time and rate below is an estimate.

| Part of the plan | My view | Main reason |
|---|---|---|
| SPDK as the data plane | Reasonable, at a real cost | Removes a handful of kernel limits; brings a fork, C code and a rewrite of the agents |
| Thin lvol for dm-thin | Good, with fixes | Closes the lost-fsync gap; lacks zeroing, flush and fast recovery |
| Thick lvol as the side on a DN | Good | The same shape Mayastor and Longhorn use |
| raid1 with 3 legs | Not as shipped | Less safe than the md RAID1 dnv has now |
| raid1 for dm-clone | Half | Fits leg migration, not clone and transfer |
| Multiple active cntlrs | Advise against for now | Costs more than it gives |
| Ticket spec | Sound idea, wrong fit | Needs a second version and takeover rules nobody has written |
| Standby promotion | Needed, unspecified | The fence and the takeover order are the hard part |

### What SPDK gives you
- **No commit window.** A thin lvol writes its allocation metadata before it submits the data write. That removes the dm-thin window behind the lost fsync that dnv's scope page saw in 14 of 17 lab runs.
- **A real fence.** `nvmf_subsystem_remove_host` disconnects a host and waits until its IO has drained. This replaces the debugfs workaround and is usable on disk nodes.

### raid1 is the biggest gap
As read in `module/bdev/raid`, raid1:
- acknowledges a write when one member of three took it, and keeps running on one member;
- records a failed member only after the write was acknowledged, so a crash in between leaves a stale leg that looks in sync;
- has no bitmap, no resync after a crash and no scrub, so after a CN dies with writes in flight the legs can differ, and the lvol store's metadata sits on that mirror;
- rebuilds a returning leg in full, with progress kept in memory only;
- has no supported way to start when a leg the superblock expects is missing (a CN and a DN lost together).

dnv's md arrays already have the bitmap, the resync, the check and the forced start, so a third leg on stock raid1 is a step back. Mayastor wrote its own mirror, and Longhorn carries raid1 patches in a fork. "We may modify raid1" will in practice mean writing a mirror.

For dm-clone, raid1 fits leg migration only if you add a replace operation, because the member count is fixed. For clone and transfer, the external-snapshot clone (`bdev_lvol_clone_bdev`) is the closer fit.

### Multi-active and the tickets
- **It does not configure as drawn.** SPDK lets a bdev be claimed once, so a slice lvol cannot be both a member of the local raid0 and an export to the other CNs. raid0 also turns every member error into a generic error, which Linux does not fail over on. In practice you would write your own stripe module.
- **It does not add availability.** Every volume is striped over every slice, so the death of any CN that holds a slice pauses the whole pool until a standby takes over. Today only the primary's death does that.
- **It adds cost.** Two thirds of the IO take one more hop. Under CSI a pool has one slice, so the other CNs would only relay. Linux's default path policy is `numa`, which on NVMe/TCP sends everything down one path, so round robin must be set on every host.
- **The ticket spec does not fit.** Its argument holds in its own four-node model, and the problem is real: NVMe 2.1 addresses it and Linux still retries at once. But the spec assumes one node that admits writes, a passthrough relay (SPDK refuses that for a raid0 namespace) and a single disk below. Here it needs one ticket per slice-holding CN in every slot, an epoch per change of holder, admission below the raid0, and changes in about 18 SPDK files by one reader's count.
- **Tickets tax the commonest sync workload.** On Linux a tag comes round only every 16 commands per queue, so a ticket is never fresh. A loop that rewrites one block, such as a database log tail, would be refused once on every write. The retry succeeds only with the spec's `linux` profile and no IO scheduler on the host.
- **Tickets are the smaller half.** Even with the obvious fixes added, a reader who tried to break the design found nine schedules that still lose or corrupt data, three with high confidence. All lie around the tickets: an old holder that is never cut off, stale reads from it, legs that differ after a crash, the order of the takeover steps.

With one active CN per volume you need none of the ticket machinery. The old CN is fenced at the DNs as today, and a host's reconnect can be held until its old connection has drained (`dup_host_policy`; my reasoning from the code, untested). To spread load, put different volumes on different CNs. Mayastor, Longhorn v2 and the Ceph gateway all keep one serving node per volume.

### lvol: what to fix
- **Zeroing.** A thin lvol does not zero a new cluster, so the rest of the cluster shows whatever the legs hold unless unmap really returns zeros. dnv's tenant promise rests on dm-thin doing this.
- **Flush.** None passes an lvol, and hosts are told there is no write cache. Durability then needs drives with power-loss protection, or a flush path you add.
- **Failover time.** After an unclean stop the load reads every metadata page one at a time: 262,144 reads per TiB at the default cluster size, roughly a minute per TiB over the network, at every takeover. Today's pause is about 2 s.
- **Growth.** An lvol store grows only into space reserved at creation (a few percent to 12% by default) and fails writes at once when full.
- **Snapshots.** Two readers traced a race under write load that can overwrite the store's first metadata page. It was not reproduced by running.

### The cost of owning it
- **A fork.** The changes touch SPDK's target, bdev, raid and blob libraries, and SPDK promises no stable internal API across its three releases a year.
- **One process per node.** Its restart or crash stops all IO on that node, where today the kernel keeps serving while dnv's programs restart. CNs must busy-poll, so each burns at least one core.
- **A rewrite.** About 48,000 lines of agent code, their tests and most of the suites are tied to dm, md and nvmet.

### What I would do
1. Run four experiments on stock SPDK first:
   - kill the CN under write load and compare the legs;
   - time a takeover at real size;
   - test the zero promise on legs that held old bytes;
   - measure cores and hugepages at dnv's densities.
2. Build single-active SPDK up to what dnv does today, with the mirror work done to md's level.
3. Add the third leg behind a written durability spec.
4. Consider multi-active last, and only for a measured need.

Two smaller points:
- Base the work on an LTS release. 27.01 is due in January; 26.09 is not one.
- Weigh putting the thin layer under the mirror, as Mayastor and Longhorn do. The CN then holds no lvol store, which removes the slow load at failover; the price is snapshots coordinated across legs.

Questions that would change this opinion:
- What is multi-active for: one volume's throughput, total throughput, or availability?
- Do the DN drives have power-loss protection?
- Does the CSI model stay one pool with one slice per volume?

The readers' notes, with file and line for every claim, are in `<scratch>/review` (session scratch, not kept), which is temporary. I can save them somewhere durable or turn this into a page if you want.

---

Note added when this folder was made: the temporary notes named in the last paragraph are now in
this folder, under `evidence/` and `raw/reader_notes/`.
