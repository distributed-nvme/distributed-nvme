# Design issues

> Carried 2026-12-06 from the mirror's worktree; paths rewritten mechanically to this folder's
> layout, nothing else changed (labels: the note atop [ARCHITECTURE.md](ARCHITECTURE.md)). SPDK paths
> without a prefix mean SPDK's own tree.

Places where `mirror/design/` is unclear, incomplete or not buildable as
written, with what the implementation does. None of these weakens a rule
the model checked (superblock changes, the start rule, the anchor rule, a
start being all or nothing). Ordered by importance.

## 1. Fill during a resync can promote a leg that differs from the others (gap)

- **Where:** DESIGN 8 (resync, equalize-before-read) and 9.3 (copy loop,
  promotion). The design does not say how the two interact; the model does
  not model regions or fills during a resync.
- **Problem:** after an unclean start, healthy legs may differ in an
  unverified region R. A fill loop copies R to a filling leg from "a healthy
  leg". If R is later equalized (from the resync source), the healthy legs
  change to the source's version, but the filling leg keeps the copy it got
  earlier, and R is now marked verified. After promotion, two healthy legs
  differ in a verified region: one read can return a version a later read
  does not (P2, "no read goes back in time"). The same happens after a
  source change (8.4) between the copy and the equalize.
- **Chosen:** (a) equalizing a region sets that region in the todo bitmap
  of every filling leg, so it is copied again after it became equal;
  (b) a fill that reaches an unverified region equalizes it first, under
  the equalize barrier, before copying or comparing. Promotion still needs
  an empty todo bitmap, so a promoted leg never holds a version that differs
  from the healthy legs in a verified region.

## 2. Which legs a forced start makes healthy

- **Where:** DESIGN 6.3 table ("Forced start | the legs given | the legs
  given") versus 7.2 step 6 ("the given legs that S does not call healthy
  marked out") and 7.4 ("It skips step 4").
- **Problem:** read literally, 6.3 would make every given leg healthy,
  including legs S marks out. Such a leg is stale; if it became the lowest
  healthy slot it would be the resync source and its old data would be
  copied over newer data.
- **Chosen:** a forced start only skips the rule of step 4; step 6 still
  applies. The healthy set is (given legs) ∩ (S's healthy set); healthy
  slots of S that were not given become out and are recorded in the forced
  record. If no given leg is healthy in S, the forced start is refused
  (`DNV_START_REFUSE_NO_HEALTHY`). A forced start is always treated as
  unclean (resync, saved maps ignored), since the missing legs' superblocks
  cannot be checked.

## 3. "Refuse a leg" at start refuses the whole start

- **Where:** DESIGN 7.2 step 2 ("Refuse a leg with no valid superblock, with
  another array's UUID, or whose own superblock marks it removed").
- **Problem:** it is not said whether the start goes on without that leg.
- **Chosen:** the whole start is refused and the error names the leg; the
  agent can retry without it. This keeps a start all or nothing and never
  makes the mirror decide which legs to use. A given leg whose UUID is not
  in S's member table (its slot was emptied by a remove whose "removed"
  copy did not land) is refused as removed. Two given legs with the same
  leg UUID are refused.

## 4. Leg block size

- **Where:** DESIGN 3.1 ("the same block size (4096)") and 7.1 step 1
  ("the same block size").
- **Chosen:** every leg must have a 4096-byte block size; others are
  refused. The superblock relies on 4 KiB atomic writes, which a 512-byte
  LBA leg does not promise.

## 5. Create with `wipe` must invalidate slot A

- **Where:** DESIGN 7.1 step 3 (generation 1 goes to slot B).
- **Problem:** with `wipe`, slot A may still hold a valid superblock of an
  old array with a larger key; the leg's superblock would then be the old
  one and every later start would refuse the leg (foreign array).
- **Chosen:** create writes zeros over slot A of every leg before it writes
  generation 1 to slot B; both writes must succeed on every leg.

## 6. Two counts per bucket instead of one

- **Where:** DESIGN 4 (one count of IOs in flight per bucket), 9.3 and 12
  (copy and scrub barriers let reads go on).
- **Problem:** if reads count in the same counter, a copy barrier that waits
  for the count to reach zero can be starved by a steady stream of reads,
  which keep going under that barrier.
- **Chosen:** separate write and read counts; rule 1 of DESIGN 14 holds for
  each. COPY/SCRUB wait for writes, EQUALIZE for both.

## 7. Unverified marks set by failing writes are kept apart from the start map

- **Where:** DESIGN 4 ("unverified bitmap"), 8.2 (the data bitmap clears
  regions), 14 rule 5 (only the owner clears, under the barrier).
- **Problem:** narrowing the unverified map with the data bitmap clears
  many bits without taking each region's barrier; a write that fails on
  every healthy leg at the same moment could have its mark cleared (lost).
- **Chosen:** two bitmaps; marks from failing writes go to a separate map
  that is never narrowed and is cleared only under the equalize barrier.

## 8. A failed write can be seen by a concurrent read and then lost (accepted)

- **Where:** DESIGN 5.2 step 8, 8.3.
- **Problem:** a write that fails on every healthy leg may still have landed
  on one of them (for example a write ended by the deadline's reset after
  the DN wrote it). A read issued while that write is in flight can return
  the new data from that leg; the region is then equalized from the source,
  which may hold the old data, and a later read returns the old data. The
  write was never acknowledged, so no acknowledged write is lost, but one
  read saw data a later read does not.
- **Chosen:** as designed (no change). The data checker treats a block
  whose write failed as indeterminate until its next successful write.

## 9. Stuck superblock writer retries the same set

- **Where:** DESIGN 6.4, 6.5 ("the mirror holds its writes and its lease
  runs out").
- **Chosen:** while stuck, the writer retries the same healthy set (never
  fewer legs) every second until it succeeds or the mirror freezes. A retry
  to the same set is as safe as the first attempt; it lets a transient
  error clear before the lease runs out.

## 10. Smaller readings

- **Lease flag of an unknown group:** `dnv_mirror_lease_flag` creates the
  lease object on first use (flag 0) so the gate can ask before or after
  the mirrors start; objects are never freed (11.2).
- **Resync source in later superblocks:** every superblock carries the
  current source while a resync runs and 255 after it ended; no extra write
  is made when the resync ends.
- **Orderly stop failure:** the orderly superblock is a single attempt; on
  a failure the stop logic writes the saved maps again (new key) to the
  remaining healthy legs and tries again, as DESIGN 10 says.
- **Saved maps of non-members:** only legs in the durable member table get
  a saved map; a new leg still filling at the stop is not a member and must
  be added again.
- **Filling leg at an orderly stop:** its remaining todo regions are saved
  as its missed map, so a later re-add does a catch-up (copy) over them,
  even if the fill was a compare. Correct, possibly more writes.
- **Status time of a failure:** reported as wall-clock milliseconds.
- **Remove of a filling leg:** refused (-EBUSY); the design allows healthy
  or out legs. Replace rolls back its own filling leg internally.
- **Data bitmap answers** must carry the current token; an older token is
  refused with -ESTALE, and the agent asks again.

## 11. A partly written remove can block every later start (gap; fixed)

- **Where:** DESIGN 6.3 ("Remove healthy leg X: written to H − X, and X with
  its own slot marked removed"), 9.5. Found by the format agent while
  turning the model's situations into unit-test rows.
- **Problem:** if the remove superblock lands on X (its own "removed" copy)
  but on none of H − X before a crash, a start that is given X refuses it
  (its own copy says removed) and a start without X refuses too (the older
  superblock on H − X still names X healthy). Only a forced start gets out.
- **Chosen:** the removed leg's own copy is written only after the remove
  superblock is durable on H − X (same contents, a second step). A crash
  between the two leaves X with its older superblock, which is no longer a
  member of S, so a start with X refuses it as removed (item 3) and a start
  without X works. The model's `remove-no-tombstone` result (no violation)
  shows the "removed" copy is not needed for safety, so delaying it cannot
  weaken a checked rule.
- **Note on DESIGN 14 rule 6:** the removed leg's own copy may still be in
  flight while the next generation is written to H − X. The two writes never
  share a leg and the removed leg never receives a later generation, so the
  overlap is harmless; serializing it would hold exclusions (and host
  writes) behind a write whose result is ignored.

## 12. SPDK's JSON-RPC request limits and the data bitmap

- **Where:** DESIGN 13 (`dnv_mirror_set_data_regions` with a base64
  bitmap).
- **Problem:** SPDK's JSON-RPC server reads a request into a fixed 256 KiB
  buffer and allows 8192 JSON values. A 4 TiB mirror with 1 MiB regions has
  a 512 KiB bitmap (683 KiB in base64), which cannot be sent in one call.
- **Chosen:** `dnv_mirror_set_data_regions` also accepts the bitmap in
  chunks (see `python/README.md`); a scrub repair list above 8000 regions
  must be split by the caller.

## 13. Readings made during implementation and integration

- **A write that failed only on a leg being removed** waits for the remove
  superblock (the leg-set word's decided generation), like any exclusion;
  otherwise it could be acknowledged while the durable superblock still
  names the removed leg healthy.
- **Counts of a partly failed write** (io.c) are held until every owner
  reply is in, not dropped when the last leg IO ends (DESIGN 5.2 step 7):
  until the owner has excluded the failed leg it still counts as healthy,
  and an equalize could otherwise read it and copy its old data over the
  write.
- **Equalize marks the todo of every non-healthy leg that has one** (out
  and failing legs too, not only filling ones): a leg excluded while R was
  unverified may hold a version the equalize did not keep.
- **Abandoned promotion:** when the add superblock fails, writes stay held
  until a later superblock (without the leg) is durable, since the failed
  attempt may sit on some old healthy legs naming the leg healthy.
- **FORCED flag** is carried by every later superblock together with the
  forced record.
- **Never-member legs** (a new leg whose add failed) are written as empty
  slots, never as out members.
- **Shutdown:** the module finishes asynchronously (`async_fini`) after
  every mirror is gone; `dnv_mirror_rpc_shutdown()` answers RPCs still
  waiting for the module before SPDK frees its RPC server.

## 14. Equalize must wait until an exclusion or source change is durable (gap, found by review)

- **Where:** DESIGN 8.1, 8.3, 8.4 ("picks the lowest healthy slot as the new
  source, records it with a superblock change, and goes on").
- **Problem:** if the source leg fails, the new source is used at once. An
  equalize can then clear a region (and a read return the new source's
  version) before the superblock that excludes the old source is durable.
  After a crash in that window the next start still sees the old source as
  healthy, makes it the source again (7.2 step 6: the lowest healthy slot),
  and equalizes the region back: one read saw a version a later read loses
  (F2). The same holds for an exclusion or removal of any leg with a lower
  slot than the source.
- **Chosen:** an equalize starts (and clears bits) only when the durable
  generation has reached the leg-set word's decided generation, so the
  healthy set it works on is the one a restart would use. Reads of the
  region stay parked meanwhile (one superblock write; if the writer is
  stuck, the lease runs out).

## 15. A forced start needs a strictly larger term (gap, found by review)

- **Where:** DESIGN 7.2 step 2 (refuse a smaller term), 7.4.
- **Problem:** with the same term, a left-out leg can hold a superblock of
  the same term with a larger generation than the forced lineage will
  reach; at the next start it outranks the forced lineage, and writes the
  forced instance acknowledged are lost although the force was meant to
  lose only the left-out legs' writes.
- **Chosen:** a forced start is refused unless its term is larger than
  every term on the given legs (the agent takes a fresh term from etcd).
  A re-add is refused when the probed leg's own superblock is not older
  than the mirror's durable superblock. CONTRACTS 5 (the agent) should say
  that a forced start takes a fresh term from etcd.

## 16. A saved missed map is bound to the leg's lineage (gap, found by review)

- **Where:** DESIGN 3.4 (conditions for using saved maps check only the
  healthy legs), 9.3.
- **Problem:** after an orderly stop with leg C out, another lineage (an
  operator's forced start from C) can write C. A later clean start loads
  C's saved map, and a re-add catches up only those regions, promoting C
  with the other lineage's data elsewhere.
- **Chosen:** a map loaded at a clean start is used only if the returning
  leg's own superblock is older than the orderly stop's key; otherwise the
  leg's history is unknown and it gets a full compare.

## 17. Held writes make the lease run out even when a superblock IO hangs

- **Where:** DESIGN 6.5, 11.1.
- **Problem:** if a superblock IO never ends (its leg's reset never
  completes), the writer cannot finish, writes stay parked, but every
  healthy leg still has contact, so the lease would never be lost.
- **Chosen:** the lease is also lost when a superblock write has been in
  flight for more than a lease plus a deadline, or when writes have been
  held (decided generation above the durable one) for a whole lease.

## 18. Nothing is written after a stop

- STOPPED is a write-forbidden state like FROZEN and DELETING; a late
  deadline or probe after an orderly stop cannot write a superblock over
  the orderly-stop superblock.
