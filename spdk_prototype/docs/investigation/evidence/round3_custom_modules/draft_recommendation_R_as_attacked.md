# The draft recommendation "R" that the three skeptics attacked

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

**This draft is NOT the advice that was given.** The reviewer wrote it on 2026-12-04, before answering the author's follow-up message, and handed it to three skeptics to break. They broke several parts of it. The corrected design is in `topics/08_custom_mirror_gate_and_layering.md`; the list of what changed is in `CORRECTIONS.md`. The draft is kept because the attack reports quote its item numbers (R1 to R10).

---

THE REVIEWER'S DRAFT RECOMMENDATION "R" (attack it; it is not yet given to the author)

Accepted from the author: one active cntlr (the primary) per pool, multi-active out of scope. Drives on disk nodes have no volatile write cache, so a completed write is durable. Under CSI a volume is striped over several slices. Custom out-of-tree bdev modules are preferred; a small SPDK fork is acceptable where core code must change. Nothing of the kernel data plane has to be kept.

R1 Process model. One data-plane program per node: dnv's own application linking a pinned SPDK LTS release plus dnv's modules, started with --wait-for-rpc and bdev auto-examine off. The Go agent is a separate process driving it over JSON-RPC. Nothing assembles by itself: every object is created by an RPC that carries its full configuration; objects are immutable; a change is made by holding IO above, destroying the object and creating its successor (the device-mapper way: suspend, load a new table, resume).

R2 Layering, kept from dnv: thin provisioning above the mirror.
  Disk node: disk bdev -> one lvstore with large clusters (the size of a dnv extent) -> one thick lvol per side -> NVMe-oF namespace.
  Controller node, primary only: bdev_nvme legs -> dnv_mirror (one per slice, three legs) -> dnv_switch -> lvstore (one thin lvol per volume) -> dnv_stripe (one per volume, over that volume's lvols in all slices) -> dnv_switch -> NVMe-oF namespace. Standbys hold no mirror and no lvstore.

R3 dnv_switch, the author's suspend/resume pass-through. One base bdev. States: active; held (new IO queued, in-flight IO drained, then the base descriptor and its claim released); error (IO completed at once with a configured NVMe status). RPCs: hold, attach another base, resume, set error. Built on spdk_bdev_quiesce() of its own bdev. Holds are short, well under the host's 30 s IO timeout; for long work the namespace goes ANA inaccessible so that the host queues. Uses: on top of each volume (snapshot barrier across slices, park, read-only, demotion: error mode first and teardown after, so a deposed primary never writes while it dismantles its stack); between a slice's lvstore and its mirror (swap in a re-created mirror or a larger device without unloading the lvstore).

R4 dnv_mirror. Immutable configuration at creation: the legs, each with a role (in-sync, rebuilding, absent), the owner's term and the expected label generation. No superblock-driven assembly.
  Label: a reserved area at the head of every leg holding array id, leg id, term, generation, the in-sync set, a clean-stop flag and the region bitmap (one state byte per region: unwritten, clean, dirty, needs-sync). Labels are ordered by (term, generation).
  Write: (1) if the region is not dirty, make the dirty state durable on every in-sync leg first; (2) send the write to every in-sync leg and to a rebuilding leg; (3) acknowledge when every in-sync leg succeeded. If an in-sync leg fails or exceeds its deadline: stop using it for reads and writes at once, write the label with generation+1 and the reduced in-sync set to every remaining in-sync leg, and only then acknowledge. The in-sync set never falls below two of three: if it would, the write is not acknowledged, IO is held, the state is reported, and after a bound IO fails. Going down to one leg needs an explicit grant from the control plane.
  Dirty bits are cleared lazily when a region has had no write for a while, and never while any configured leg is out or rebuilding, so the bitmap is the delta for a returning leg.
  Read: from any in-sync leg, except that after an unclean start reads of needs-sync regions go only to the resync source. A read error is repaired from another leg under a range lock; one media error does not eject the leg.
  Start, always by RPC and after fencing: from the set R of legs whose disk nodes confirmed the fence, at least two. The in-sync-labelled leg with the highest (term, generation) in R is the source. Argument: every in-sync set ever recorded has at least two of the three legs, so R intersects the latest set, so that leg holds every acknowledged write. Other legs of R with the same label join as in-sync once their dirty regions are resynced from the source; legs with older labels are rebuilt from the bitmap when it still covers their absence, otherwise in full. After an unclean stop every dirty region becomes needs-sync.
  Background work: resync, rebuild (the bitmap is the progress and survives restart), scrub; throttled; serialised with host IO per region.
  Fast path without locks: region state read with one atomic load, in-flight counts kept per SPDK thread; state changes go through one mirror thread that batches bitmap writes.
  Membership changes (drop, add or replace a leg; grow) are done by re-creating the mirror under a hold of the dnv_switch above it.
  Design source: the ideas of Linux md raid1 and its bitmaps, including the lockless bitmap, written from scratch and not ported, because that code is GPL-2.0 and dnv is MIT.

R5 Fencing and authority. etcd holds for each slice the owner, a term that grows at every change of owner and at every restart of the owner's data-plane program, and the legs. A disk node admits exactly one term per side: the host NQN a controller node presents contains the term, the side's export allows exactly that NQN, and switching removes the old NQN with drain and waits for the confirmation. The label on the legs, not etcd, is the truth about which legs are in sync, so a leg failure does not wait for etcd; the agent reports label state and the worker schedules repairs. Takeover: new term in etcd; fence on each disk node; the new primary starts each mirror from two or three confirmed legs; resync runs in the background; lvstores are loaded; stripes, switches and namespaces are built; ANA goes optimized. If some leg could not be fenced because its disk node is unreachable, the new primary waits a read-lease time before its first acknowledgement, and a primary that has had no contact with two of its three legs for that time stops serving reads.

R6 Zeros for the tenant promise: patch the blobstore to zero a newly allocated cluster (skipped when the first write covers the whole cluster), which is what dm-thin does for dnv today; no reliance on what a drive returns after unmap. The mirror passes write zeroes natively to the legs.

R7 Core patches in a small fork: blobstore zero-on-allocate; an unclean load that reads the metadata region in large reads (failover time); a fail-stop state after a metadata write error; a distinct status when the lvstore is full so the switch can hold IO while the slice grows. No patch to the NVMe-oF target. The blobstore's snapshot race is avoided by holding and draining the volume at its top switch before any snapshot, which a consistent snapshot across slices needs anyway.

R8 Growth. A slice grows by enlarging its three legs on their disk nodes and re-creating the mirror at the larger size under a hold (new regions start unwritten), then bdev_lvol_grow_lvstore; the lvstore's metadata reserve is chosen at creation for the largest planned size.

R9 Clone and migration. Moving a leg to another disk node is a mirror re-creation with the new leg as a rebuilding member, then a second re-creation without the old leg: copy first, switch after. Clone and transfer between pools use a separate dnv_clone module (one-way fill from a read-only source into a thin lvol, its region map kept in a small lvol of the same lvstore), sharing the region and copy code with the mirror.

R10 Order of work: dnv_switch and dnv_stripe first; then the mirror, specified as a state machine and checked with a model or simulator before coding, with unit tests that inject a fault at every step; then the takeover procedure; clone last.
