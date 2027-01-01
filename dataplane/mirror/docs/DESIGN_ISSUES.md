# Design issues

The implementation's readings of `mirror/design/`: the places where the design, read on its own,
is unclear, incomplete or not buildable, what the code does there, and why. Each item names the
design's sections it concerns (**Where**), the problem (**Problem**) and the code's choice
(**Chosen**). Where the design states the rule itself, the item names the section and keeps the
reasoning. None of these weakens a rule the model checked (superblock changes, the start rule,
the anchor rule, a start being all or nothing).

Items keep their numbers: the code, the tests and other documents cite them ("DESIGN_ISSUES 11",
"design issue 20"). "DESIGN", "CONTRACTS" and "REQUIREMENTS" are the files of
[mirror/design/](../design/README.md); F1 to F20 are the failure cases of REQUIREMENTS section 5.
SPDK paths without a prefix mean SPDK's own tree.

## 1. Fill during a resync can promote a leg that differs from the others

- **Where:** DESIGN 8.1 (the equalize, step 4) and 9.3 (the copy loop,
  step 2, and promotion), which state the rule below (F15). The model does
  not model regions or fills during a resync.
- **Problem:** after an unclean start, healthy legs may differ in an
  unverified region R. Without the rule, a fill loop copies R to a filling
  leg from "a healthy leg". If R is later equalized (from the resync
  source), the healthy legs change to the source's version, but the filling
  leg keeps the copy it got earlier, and R is then marked verified. After
  promotion, two healthy legs differ in a verified region: one read can
  return a version a later read does not (property P2 of
  [model/README.md](../design/model/README.md), "no read goes back in time").
  The same happens after a source change (8.4) between the copy and the
  equalize.
- **Chosen:** (a) equalizing a region sets that region in the todo bitmap
  of every filling leg, so it is copied again after it became equal (item
  13 widens this to every non-healthy leg that has a todo bitmap);
  (b) a fill that reaches an unverified region equalizes it first, under
  the equalize barrier, before copying or comparing. Promotion still needs
  an empty todo bitmap, so a promoted leg never holds a version that differs
  from the healthy legs in a verified region.

## 2. Which legs a forced start makes healthy

- **Where:** DESIGN 6.3 (the forced start's row: the given legs that S
  calls healthy), 7.2 step 6 ("the given legs that S does not call healthy
  marked out") and 7.4 ("It skips step 4"), which state the reading below.
- **Problem:** a forced start that made every given leg healthy would
  include legs S marks out. Such a leg is stale; if it became the lowest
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

- **Where:** DESIGN 7.2 steps 2 and 3 (a leg with no valid superblock,
  with another array's UUID, or whose own superblock marks it removed is
  refused), which state the reading below.
- **Problem:** a start could instead go on without the refused leg.
- **Chosen:** the whole start is refused and the error names the leg; the
  agent retries without it. This keeps a start all or nothing and never
  makes the mirror decide which legs to use. A given leg whose UUID is not
  in S's member table (its slot was emptied by a remove whose "removed"
  copy did not land) is refused as removed. Two given legs with the same
  leg UUID are refused. The CN agent starts again without every leg the
  start refuses by name as unreadable, with an unread slot (item 25),
  removed or of another array, whatever the leg's role in the group, and
  never drops a leg the answer did not name (`CONTRACTS.md` 5 item 4). It
  passes the group's array UUID (`uuid`), so the leg of another array is
  the one named even when it is the only leg of its array. The start rule
  keeps the retry safe: the legs given without the refused ones must still
  include every leg S calls healthy.

## 4. Leg block size

- **Where:** DESIGN 3.1 and 7.1 step 1, which state the rule below.
- **Chosen:** every leg must have a 4096-byte block size; others are
  refused. The superblock relies on 4 KiB atomic writes, which a 512-byte
  LBA leg does not promise.
- **A 4096-byte leg on a translated 512-byte drive:** AWS's i4i
  instance-store drives offer only 512-byte blocks, so on them each DN puts
  `dnv_blk4k` between the drive and its lvol store
  ([blk4k/design/DESIGN.md](../../blk4k/design/DESIGN.md)).
  The side, and the leg the mirror sees over NVMe/TCP, then have 4096-byte
  blocks and pass this check, but the drive still promises only one
  512-byte block (its AWUPF and NAWUPF are 0). The leg's own Identify
  data says more: its namespace announces one 4096-byte block as the
  atomic write unit, because the target derives it from the physical
  block size, the adapter's 4096 passed up through the store and the
  lvol (DESIGN.md 3.1 there); that announcement is the assumption of
  row 52 below, not the drive's promise (section 9 there). A superblock
  write of such a leg rests on two things: the adapter turns each 4096-byte block into
  exactly one write of eight 512-byte blocks starting on a multiple of
  eight, never split, merged or moved at SPDK's bdev level (DESIGN 3.3
  there; the NVMe driver's own splits below it are its section 4.7); and
  AWS's torn write prevention, the promise that such a 4 KiB write is
  all-or-nothing on these drives ([docs/DECISIONS.md](../../docs/DECISIONS.md)
  row 52). No power-loss or crash-consistency result is claimed on such
  drives (row 52). The drives read
  ([docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md) section 1.1): the
  controller has no SGL support, the namespace NOIOB 0 and one format of
  512-byte blocks, MDTS 128 KiB, and AWS's torn write prevention fields
  (bytes 640 to 647 of the namespace's Identify data) a unit of 128 KiB,
  a granularity of 4 KiB and a boundary of 1 GiB, which no 4 KiB block at
  a multiple of 4096 bytes crosses. With those, the NVMe driver's splits
  do not cut such a write on the DN path: every iovec of a write that
  reaches the adapter starts on a 4 KiB page and is whole 4096 bytes
  long (the target's buffers, cut above the adapter only at multiples of
  4096 bytes), so the split by buffer layout finds nothing to cut, and
  the split at the transfer limit cuts at multiples of 128 KiB from a
  start on a multiple of eight (DESIGN.md 4.7 and 9 there).
  The rule above holds for such a leg as for any other. A reader tells
  such a leg by the adapter's status (`base_block_size` 512, `factor` 8)
  on the DN.

## 5. Create with `wipe` must invalidate slot A

- **Where:** DESIGN 7.1 step 3 (generation 1 goes to slot B), which states
  the rule below.
- **Problem:** with `wipe`, slot A may still hold a valid superblock of an
  old array with a larger key; the leg's superblock would then be the old
  one and every later start would refuse the leg (foreign array).
- **Chosen:** create writes zeros over slot A of every leg before it writes
  generation 1 to slot B; both writes must succeed on every leg.

## 6. Two counts per bucket instead of one

- **Where:** DESIGN 4 (the barrier table), 9.3 and 12 (copy and scrub
  barriers let reads go on) and 14 rule 1, which state the two counts.
- **Problem:** if reads counted in the same counter, a copy barrier that waits
  for the count to reach zero could be starved by a steady stream of
  reads, which keep going under that barrier.
- **Chosen:** separate write and read counts; rule 1 of DESIGN 14 holds for
  each. COPY/SCRUB wait for writes, EQUALIZE for both.

## 7. Unverified marks set by failing writes are kept apart from the start map

- **Where:** DESIGN 4 (the unverified and the failed-write bitmaps), 8.2
  (the data bitmap clears regions), 14 rule 5 (only the owner clears, under
  the barrier), which state the two bitmaps.
- **Problem:** narrowing the unverified map with the data bitmap clears
  many bits without taking each region's barrier; with one map, a write
  that fails on every healthy leg at the same moment could have its mark
  cleared (lost).
- **Chosen:** two bitmaps; marks from failing writes go to a separate map
  that is never narrowed and is cleared only under the equalize barrier.

## 8. A failed write can be seen by a concurrent read and then lost (accepted)

- **Where:** DESIGN 5.2 step 8, 8.3; REQUIREMENTS 6 lists it among the
  costs accepted on purpose.
- **Problem:** a write that fails on every healthy leg may still have landed
  on one of them (for example a write ended by the deadline's reset after
  the DN wrote it). A read issued while that write is in flight can return
  the new data from that leg; the region is then equalized from the source,
  which may hold the old data, and a later read returns the old data. The
  write was never acknowledged, so no acknowledged write is lost, but one
  read saw data a later read does not.
- **Chosen:** as designed; decision row 86 of
  [docs/DECISIONS.md](../../docs/DECISIONS.md) accepts it
  ([open_questions.md](../../open_questions.md) B13). The data checker
  treats a block whose write failed as indeterminate until its next
  successful write.

## 9. Stuck superblock writer retries the same set

- **Where:** DESIGN 6.4, 6.5 ("the mirror holds its writes and its lease
  runs out"), which state the rule below.
- **Chosen:** while stuck, the writer retries the same healthy set (never
  fewer legs) every second until it succeeds or the mirror freezes. A retry
  to the same set is as safe as the first attempt; it lets a transient
  error clear before the lease runs out.

## 10. Smaller readings

- **Lease flag of an unknown group:** `dnv_mirror_lease_flag` and
  `dnv_mirror_lease_valid_until` create the lease object on first use
  (flag 2, not serving: issue 20; expiry 0: issue 23) so the gate can ask
  before or after the mirrors start; objects are never freed (11.2).
- **Resync source in later superblocks:** every superblock carries the
  current source while a resync runs and 255 after it ended; no extra write
  is made when the resync ends (DESIGN 8.5).
- **Orderly stop failure:** the orderly superblock is a single attempt; on
  a failure the stop logic writes the saved maps again (new key) to the
  remaining healthy legs and tries again, as DESIGN 10 says.
- **Saved maps of non-members:** only legs in the durable member table get
  a saved map; a new leg still filling at the stop is not a member and must
  be added again (DESIGN 10).
- **Filling leg at an orderly stop:** its remaining todo regions are saved
  as its missed map, so a later re-add does a catch-up (copy) over them,
  even if the fill was a compare. Correct, possibly more writes (DESIGN 10).
- **Status time of a failure** (a leg's `failure.time`, DESIGN 13, which
  names no clock): wall-clock milliseconds.
- **Remove of a filling leg:** refused (-EBUSY), as DESIGN 9.5 says: a
  remove takes a healthy or an out leg. Replace rolls back its own filling
  leg internally.
- **Data bitmap answers** must carry the current token; an older token is
  refused with -ESTALE, and the agent asks again (DESIGN 13).

## 11. A partly written remove can block every later start

- **Where:** DESIGN 6.3 (the remove's row) and 9.5, which state the order
  below (F16), and 14 rule 6.
- **Problem:** if X's own "removed" copy were written together with the
  remove superblock, a crash after it landed on X but on none of H − X
  would leave a start that is given X refusing it (its own copy says
  removed) and a start without X refusing too (the older superblock on
  H − X still names X healthy). Only a forced start would get out.
- **Chosen:** the removed leg's own copy is written only after the remove
  superblock is durable on H − X (same contents, a second step). A crash
  between the two leaves X with its older superblock, which is no longer a
  member of S, so a start with X refuses it as removed (item 3) and a start
  without X works; the CN agent makes that second start itself, without X
  (item 3). The model's `remove-no-tombstone` result (no violation)
  shows the "removed" copy is not needed for safety, so delaying it cannot
  weaken a checked rule.
- **DESIGN 14 rule 6:** the removed leg's own copy may still be in
  flight while the next generation is written to H − X, the one overlap
  that rule allows. The two writes never
  share a leg and the removed leg never receives a later generation, so the
  overlap is harmless; serializing it would hold exclusions (and host
  writes) behind a write whose result is ignored.

## 12. SPDK's JSON-RPC request limits and the data bitmap

- **Where:** DESIGN 13 (`dnv_mirror_set_data_regions` with a base64
  bitmap), which states the limits and the pieces (`offset`, `more`).
- **Problem:** SPDK's JSON-RPC server reads a request into a fixed 256 KiB
  buffer and allows 8192 JSON values. A 4 TiB mirror with 1 MiB regions has
  a 512 KiB bitmap (683 KiB in base64), which cannot be sent in one call.
- **Chosen:** `dnv_mirror_set_data_regions` also accepts the bitmap in
  chunks (see `python/README.md`); a scrub repair list above 8000 regions
  must be split by the caller.

## 13. Readings of the write path, membership and shutdown

- **A write that failed only on a leg being removed** waits for the remove
  superblock (the leg-set word's decided generation), like any exclusion;
  otherwise it could be acknowledged while the durable superblock still
  names the removed leg healthy (DESIGN 9.5).
- **Counts of a partly failed write** (io.c) are held until every owner
  reply is in, not dropped when the last leg IO ends (DESIGN 5.2 step 7,
  14 rule 8): until the owner has excluded the failed leg it still counts
  as healthy, and an equalize could otherwise read it and copy its old data
  over the write.
- **Equalize marks the todo of every non-healthy leg that has one** (out
  and failing legs too, not only filling ones): a leg excluded while R was
  unverified may hold a version the equalize did not keep (DESIGN 8.1
  step 4).
- **Abandoned promotion:** when the add superblock fails, writes stay held
  until a later superblock (without the leg) is durable, since the failed
  attempt may sit on some old healthy legs naming the leg healthy (DESIGN
  9.3, promotion).
- **FORCED flag** is carried by every later superblock together with the
  forced record (DESIGN 7.4).
- **Never-member legs** (a new leg whose add failed) are written as empty
  slots, never as out members (DESIGN 6.3, 9.4).
- **Shutdown:** the module finishes asynchronously (`async_fini`) after
  every mirror is gone (DESIGN 6.1); `dnv_mirror_rpc_shutdown()`
  (`mirror/module/include/dnv_mirror.h`) answers RPCs still waiting for the
  module before SPDK frees its RPC server, which the design does not cover
  ([INTEGRATION_NOTES.md](INTEGRATION_NOTES.md), "Shutdown").

## 14. Equalize must wait until an exclusion or source change is durable

- **Where:** DESIGN 8.1, 8.3, 8.4 (a lost source is replaced by the lowest
  healthy slot, recorded with a superblock change) and 14 rule 9, which
  state the rule below (F17).
- **Problem:** if the source leg fails and the new source were used at
  once, an equalize could clear a region (and a read return the new
  source's version) before the superblock that excludes the old source is
  durable. After a crash in that window the next start still sees the old source as
  healthy, makes it the source again (7.2 step 6: the lowest healthy slot),
  and equalizes the region back: one read saw a version a later read loses
  (F2). The same holds for an exclusion or removal of any leg with a lower
  slot than the source.
- **Chosen:** an equalize starts (and clears bits) only when the durable
  generation has reached the leg-set word's decided generation, so the
  healthy set it works on is the one a restart would use, and, during a
  resync, only while its source is the one the durable superblock records,
  or else that superblock's lowest healthy slot (`eq_restart_agrees` in
  `dnv_mirror_fill.c`). Reads of the region stay parked meanwhile (one
  superblock write; if the writer is stuck, the lease runs out).

## 15. A forced start needs a strictly larger term

- **Where:** DESIGN 7.2 step 2 (refuse a smaller term), 7.4 (a forced
  start's term is larger than every term on its legs, F19) and 9.3 (the
  re-add's age check), which state the rule below.
- **Problem:** with the same term, a left-out leg can hold a superblock of
  the same term with a larger generation than the forced lineage will
  reach; at the next start it outranks the forced lineage, and writes the
  forced instance acknowledged are lost although the force was meant to
  lose only the left-out legs' writes.
- **Chosen:** a forced start is refused (-ESTALE) unless its term is
  larger than every term on the given legs (the agent takes a fresh term
  from etcd, CONTRACTS 5 item 4). A re-add is refused (-ESTALE) when the
  probed leg's own superblock is not older than the mirror's durable
  superblock.

## 16. A saved missed map is bound to the leg's lineage

- **Where:** DESIGN 3.4 (the conditions for using saved maps) and 9.3,
  which state the rule below (F20).
- **Problem:** after an orderly stop with leg C out, another lineage (an
  operator's forced start from C) can write C. If the conditions checked
  only the healthy legs, a later clean start would load C's saved map, and
  a re-add would catch up only those regions, promoting C with the other
  lineage's data elsewhere.
- **Chosen:** a map loaded at a clean start is used only if the returning
  leg's own superblock is older than the orderly stop's key; otherwise the
  leg's history is unknown and it gets a full compare.

## 17. Held writes make the lease run out even when a superblock IO hangs

- **Where:** DESIGN 6.5, 11.1, which state the rule below (F18).
- **Problem:** if a superblock IO never ends (its leg's reset never
  completes), the writer cannot finish and writes stay parked, but every
  healthy leg still has contact, so by contact alone the lease would never
  be lost.
- **Chosen:** the lease is also lost when a superblock write has been in
  flight for more than a lease plus a deadline, or when writes have been
  held (decided generation above the durable one) for a whole lease.

## 18. Nothing is written after a stop

- **Where:** DESIGN 10 and 11.3, which state the rule below.
- **Chosen:** STOPPED is a write-forbidden state like FROZEN and DELETING; a late
  deadline or probe after an orderly stop cannot write a superblock over
  the orderly-stop superblock.

## 19. A leg is not closed from inside its own reset's callback (SPDK v26.09)

- **Where:** DESIGN 5.7 (a leg past its deadline is reset with
  `spdk_bdev_reset`), 9.1 and `bdev.h` REMOVE (the owner closes the
  descriptor of a leg being removed); the owner file closes a leg once its
  channels are detached and no superblock IO or reset of the file still
  uses it.
- **Problem:** it shows when a leg's controller gives up reconnecting while
  the deadline's reset of that leg runs, for example on a CN cut off from
  every leg (the lab's `takeover` (d) at four slices).
  SPDK v26.09's `bdev_reset_complete()`
  (`spdk-26.09/lib/bdev/bdev.c`) calls the reset's callback and then, if the
  bdev is being removed and no descriptor is open, unregisters the bdev's
  io_device. When the callback itself closed the last descriptor,
  `spdk_bdev_close()` has unregistered it already (the reset was no longer
  in progress), and the second unregister finds no io_device: an assertion
  in a debug build ("io_device ... not found", the process aborts), an error
  line in a release one. A reset callback that runs the close step closes
  the leg there whenever the leg's detach has finished first.
- **Chosen:** the reset callback does not run the close step; the owner
  poller (every 100 us) closes the leg, outside SPDK's reset completion. The
  close comes at most one poll after the callback; it writes nothing, and
  no rule the model checked depends on its moment. `owner_ut`'s
  `test_removed_during_reset` holds it (its mock refuses a close of a leg
  inside that leg's reset callback). The same SPDK sequence would hit any
  module that closes a base descriptor from a reset's callback: `dnv_concat`,
  `dnv_gate` and `dnv_stripe` do not.

## 20. The lease flag's third value: held, but not serving

- **Where:** DESIGN 11.1 and 11.2 (the lease flag), 10 (the agent calls
  `dnv_mirror_stop` only after the gate has drained, the store has
  unloaded and the concat is gone), 13 (the status), CONTRACTS 5 item 6
  (the new primary's wait of one lease and a margin after its last fence
  confirmation) and 6 item 1 (the gate fails host IO once the lease is
  lost), and REQUIREMENTS F10 (a deposed primary answers reads of
  unallocated space without any leg IO).
- **Problem:** a new primary skips that wait on evidence that the old
  primary's stack stopped in order (decision row 139 of
  [docs/DECISIONS.md](../../docs/DECISIONS.md); the start's outcome
  below). A clean start shows that the mirror was stopped in
  order; it does not show that the old node's gates let go.
  `dnv_mirror_stop` checks only the mirror's run state, and the order of
  DESIGN 10 is the agent's duty. A store left loaded over stopped mirrors
  would still answer reads of unallocated space, and with the flag at 0
  its gates would pass them: the F10 hazard the wait guards against.
- **Chosen** (row 139): the flag
  (`mirror/module/include/dnv_mirror.h`, `DNV_MIRROR_LEASE_*`) has three
  values: 0, held, and at least one mirror of the lease object (group and
  term) is RUNNING; 1, lost, for ever; 2, held, but no mirror of
  the object is RUNNING. A new object starts at 2. The flag moves 2 -> 0
  when a mirror of the object enters RUNNING, and 0 -> 2 when the last
  RUNNING one leaves RUNNING for any other state (STOPPING, STOPPED, FROZEN,
  DELETING), so it reads 2 before an orderly stop writes its saved maps and
  superblock. Both moves are a compare-and-swap from the expected value, so
  neither starts from 1; losing the lease is an exchange to 1, from 0 or
  from 2. So when no mirror of a pool runs on a node, the gates given that
  pool's lease there are silent, whatever the node's agent did, and a lost
  lease stays lost. The flag is per pool and term, not per volume: while any
  mirror of the pool runs on the node, it reads 0.
- **Counting:** the mirrors of one object sit on two owner threads, so
  the running count and the 0 <-> 2 moves change together under one mutex
  (the one that guards the list of objects). A loss takes no mutex: it
  comes before a move's compare-and-swap, which then fails, or after it,
  and the flag ends at 1 either way. A mirror counts only while RUNNING:
  every run-state store after the allocation goes through one function on
  the owner thread, which uncounts the mirror before it stores any other
  state and counts it after it stores RUNNING. DELETING is stored from any
  state (a create or start that fails before or after RUNNING, a bdev
  registration that fails after it, delete, destruct), so each mirror
  keeps a "counted" mark, touched only on its owner thread: it is counted
  once when it enters RUNNING and uncounted once, at the first other
  state stored after that.
- **What reads it:**
  - The gate, on every host IO
    ([gate/design/DESIGN.md](../../gate/design/DESIGN.md) 4): 1 fails
    every IO with ANA Inaccessible; 2 fails with ANA
    Inaccessible an IO bound for the base, as with no base, keeps an IO
    that queues (a suspend, a hold) and checks it again at its replay, and
    holds a base error as usual. Its poller's walk of held IO, the answer
    of `dnv_gate_set_lease` and its status `lease.lost` act on 1 only.
    With 2 the gate never completes an IO with success, also not one that
    comes back from the base with success (issue 23). With 0 it also
    compares the clock with the lease's expiry (issue 23).
  - `dnv_lease_lost()` means exactly 1. So a group that is not serving
    still takes creates and starts, and the lease check, which also runs
    while a mirror stops, does not freeze a stopping mirror whose group
    reads 2 (were 2 read as lost, the last mirror of a group to stop would
    freeze itself and never write its orderly-stop superblock). The log
    lines of a lease loss (a mirror's, and a freeze by group's) fire from
    0 and from 2.
  - The status: `lease.held` is true when the flag is not 1, and
    `lease.serving` when the flag is 0. Both come from one
    read of the flag, so the pair never shows a value the flag did not
    have.
- **The start's outcome in the status** (row 139): the
  decision of DESIGN 7.2 step 5 (S has ORDERLY_STOP and every healthy
  leg's own superblock has S's key; a forced start never) is kept for the
  life of the instance and shown as the top-level boolean `clean_start`,
  right after `forced`, in the answers of `dnv_mirror_create`,
  `dnv_mirror_start` and `dnv_mirror_get`: true only for an instance
  whose `dnv_mirror_start` decided clean; false after a create, an unclean
  start and a forced start. It is read from `dnv_start_decide`'s decision,
  which it does not alter. Every
  start writes a superblock with ORDERLY_STOP cleared to every healthy
  leg, or fails, so a clean start shows that the instance that last ran
  the mirror stopped it in order and that nothing started it since; it
  does not say which node or term that instance had. The CN agent
  skips the wait only when every mirror of the pool runs under the new
  term with `clean_start` true, after a fence pass that confirmed every
  leg (`agent/cnagent/serve.go`); a pool's first bring-up (its mirrors
  are created), a takeover (its starts are unclean) and a forced start
  keep it (row 139). In a planned handover the instances behind those clean
  starts are the old primary's, stopped by its release; once the last of
  them stopped, no mirror of the pool runs there, and by the third value
  the old node's gates fail what would reach the store.
- **A freeze by name:** `dnv_mirror_freeze` by name (not by group) of the
  only running mirror of a group moves the group's flag to 2, so a gate
  above it fails an IO bound for the base at once with ANA Inaccessible
  (3/0x02). With the flag left at 0, the IO would reach the frozen mirror
  and fail there (Internal Device Error, 0/0x06, at the gate), and the gate
  would hold it on error until the hold's deadline failed it (3/0x02 by
  default), or, with hold-on-error off, pass 0/0x06 up. A freeze by group
  sets 1. The CN agent freezes only by group, and the mirror harness's freezes
  by name have no gate above them: nothing in the tree depends on the
  0/0x06 answer. Whether to keep it is the owner's choice
  ([open_questions.md](../../open_questions.md) A4).
- **Checked rules:** the flag lives in memory only; nothing of it is
  written to or read from a leg. It touches no superblock change, the
  start rule, the anchor rule, the all-or-nothing start, or the mirror's IO
  path (`dnv_mirror_io.c`). The model's lease ("a new primary
  opens its gate only when every older primary has crashed, frozen or
  stopped", [model/README.md](../design/model/README.md)) is what a
  skipped wait must establish; the third value makes "stopped" hold at
  the old node's gates, in the data plane and not only by the agent's
  order. The agent's evidence (every mirror started clean under the new
  term) shows it for every older primary because the agent never stops
  a mirror in order under a term it has not served
  ([docs/DECISIONS.md](../../docs/DECISIONS.md) row 151).
- **Tests:** the lease objects are in a unit of their own,
  `mirror/module/dnv_mirror_lease.c`, which the CUnit program `lease_ut`
  builds alone. Among its tests: one object per group and term,
  starting at 2; 2 -> 0 -> 2, each mirror counted once; lost is final from
  0 and from 2; two mirrors; a loss against both moves, in forced orders
  and with two owner threads at once; the status's pair, which
  `dnv_lease_status()` in the same unit takes from one read of the flag
  (0: held and serving; 2: held, not serving; 1 or no object: neither),
  in every state and while 16000 losses land under another thread's
  looks, none of which may see a torn pair (`dnv_mirror_core.c`'s status
  calls it).
  The gate's unit test row 5a covers its side. The plumbing through
  `dnv_mirror_core.c` and the RPC has no unit test program; the
  performance kit's case `x_stale_read`, part 3 (every mirror stopped
  under a live gate; [perf/README.md](../../perf/README.md)), is its test
  on a running stack (`lab/dnvlab/hazard.py`). Its expected result: no
  stale read through the old primary after its last mirror stop, while
  its gate, read after the stops, is still active with its base and its
  lease not lost.
- **The design's texts:** DESIGN 11.2 (the flag's three values, the
  object created at 2) and 13 (`lease.serving` and `clean_start` in the
  status), CONTRACTS 5 item 6 (the wait is skipped only on the evidence
  above) and 6 item 1 (the flag 2 fails host IO bound for the base) follow
  this item.

## 21. How late a deposed primary stops serving, and the timers' relations

- **Where:** DESIGN 11.1 and 11.2 (the old primary's gates are silent by
  the time the new one serves, REQUIREMENTS F10), 5.7 (the leg deadline)
  and CONTRACTS 5 item 6 (the new primary opens one lease plus a margin
  after its last fence confirmation). The design gives no relation that
  the leg deadline must keep with the lease.
- **The bounds, from the code:** T is the time at which the old primary
  sent its newest leg IO that succeeded, no later than the last fence
  confirmation (issue 23), and L the lease. Its gates complete nothing
  with success from T + L on, the lease's expiry (issue 23), whatever its
  process does meanwhile. Its flag is set no later than T + L + P + J: P
  the lease check's period, max(L/16, 10 ms) (`dnv_lease_poll` in
  `dnv_mirror_core.c`), and J that poller's lateness, which the code does
  not bound; until then its mirrors run, while its gates already fail host
  IO. The leg deadline D adds to neither.
- **The probe bound:** an idle healthy leg is probed at the first lease
  check after a quarter lease without contact, and a hung probe ends at
  its deadline, which the deadline poller (every 0.1 s, DESIGN 5.7) sees:
  by L/4 + P + D + 0.1 s. That must stay below L, or one probe that hangs
  to its deadline outlives the lease: the leg's contact turns a whole
  lease old before the deadline has acted. With P = L/16 this needs
  D + 0.1 s < 11 L / 16, which is stronger than D < L. A probe that
  succeeds moves the contact only to the time it was sent (issue 23), and
  the next probe goes out only at the first lease check after it has
  ended, so an idle leg whose every probe takes t, more than a quarter
  lease, shows a contact up to 2 t + P + J old just before a probe ends.
  The lease check reads that age only at its own runs, the ones the
  probes go out at: with every run on time it reads at most
  (2 ceil(t / P) - 1) P, and the lateness of each run since the contact
  adds to that. Such a leg keeps the lease while 2 t + P + J < L, that is
  t below 1.875 s at a pool's default timers with J left out. From there
  it can be failed when the runs between are late by P in all, about
  17 ms each at a pool's default timers, and with every run on time it is
  failed once t passes L / 2, at a pool's default timers its 2 s
  deadline. A leg so failed gets DNV_FAIL_LEASE, and when it is a
  mirror's last healthy leg the lease is lost: a contact newer than a
  lease is what the lease needs, and the check found none.
- **The margin** M covers clock rate and network delay (CONTRACTS 5 item
  6): the new primary opens no earlier than T + L + M by its own clock, M
  after the old primary's gates went silent; P and J do not enter it,
  since the gates do not wait for the flag. At a pool's default timers
  (decision row 140) and at the module's fallbacks with the same
  margin, with J left out:

| L / D / M | Gates silent from | Flag set by | New primary opens | D below 11 L / 16 - 0.1 s |
|---|---|---|---|---|
| 4 / 2 / 3 s (a pool's defaults, row 140) | T + 4 s | T + 4.25 s | T + 7 s | 2 s below 2.65 s |
| 10 / 3 / 3 s (the module's fallbacks) | T + 10 s | T + 10.625 s | T + 13 s | 3 s below 6.775 s |

- **Chosen:** the module checks no relation between its timers, and its
  fallbacks for a call that gives none are 10 s and 3 s
  (`DNV_DEFAULT_LEASE_MS`, `DNV_DEFAULT_DEADLINE_MS`). The agent passes the
  pool's values at create and start; the gateway refuses a pool whose timers
  break the timer rule, which holds D + 0.1 s < 11 L / 16 and M >= L / 16 +
  0.5 s (row 140) besides its other checks, and the lab's copy of the rule
  (`timer_problems` in `lab/dnvlab/failover.py`) runs at the start of every
  failover case of the lab and the kit. No checked rule is touched.

## 22. Replace takes `wipe`, as create and add do

- **Where:** DESIGN 9.6 (replace: add Y as in 9.4, then remove X), 9.4
  (add refuses a leg that holds a superblock unless `wipe` is given) and 13
  (the RPC table, which gives `wipe` to create and add only, not to
  replace).
- **Problem:** a recycled side can hold an old superblock (a leg of an
  earlier mirror on the same DN extent). Add's probe refuses such a leg with
  -EEXIST, and a replace without `wipe` inherits the refusal, so an agent
  could replace a leg only onto a side that its own prefill had cleared.
- **Chosen:** `dnv_mirror_replace_leg` takes an optional `wipe` (default
  false) and hands it to the add of the new leg; it changes nothing else of
  the replace. Without `wipe` the refusal over a superblock holds. With it, the
  probe's zeroing of both superblock slots runs as for an add (only when a
  superblock was found, before the leg becomes a write target), so no rule
  the model checked is touched; the model covers replace as add then remove
  and does not model `wipe`. As for add, the stop check and the re-check of
  the old leg run after the zero write: a replace refused there has already
  wiped the new leg. Decision row 84 of
  [docs/DECISIONS.md](../../docs/DECISIONS.md) holds the rule, and the
  CN agent passes `wipe` on every replace (row 133). `wipe` also wipes a
  bdev whose superblock names an out, detached member of the same mirror
  ([open_questions.md](../../open_questions.md) A14).
  `fill_ut`'s `t_replace_wipe` and the harness's module test 29
  (`replace_wipe`) hold it.

## 23. The lease's expiry: contact at the send, and a gate that reads the clock

- **Where:** DESIGN 11.1 (contact), 11.2 (what the gate sees), 13 (the
  status) and 14 rule 7; CONTRACTS 5 item 6 and 6 item 1; REQUIREMENTS F10;
  [gate/design/DESIGN.md](../../gate/design/DESIGN.md) 1 item 8 and 4.
- **Problem:** a lease that ends only when the lease check, a poller,
  sets the flag, with a leg's contact stamped when the success of a leg IO
  is processed, leaves two gaps at any timers:
  1. A host IO already below the gate when the flag is set is not checked
     again. One that needs no leg IO (waiting in the lvol's retry after
     -ENOMEM, in a frozen blob's queue, in the stripe's wait for memory)
     completes with success once what it waits behind ends, as late as the
     flag plus D + 0.1 s; the same when the flag moves to 2 (issue 20).
  2. A whole-process stall of the old primary, with successes waiting in
     its sockets, stamps contact at the stall's end, so its flag is set up
     to a lease and a lease check after that, later than the new primary
     opens: the two primaries overlap.
- **Chosen:**
  - A leg's contact is the tick at which the newest leg IO that succeeded
    was sent: the leg IO carries the tick of its send (the last send after
    -ENOMEM), and its success moves the leg's contact forward to it, never
    back (`dnv_tick_advance`, a compare-and-swap, as IO of one leg
    completes on several threads and out of order). The create's or the
    start's first superblock gives each healthy leg its first contact;
    nothing stamps the time at which a mirror enters RUNNING.
  - Each lease object holds the lease's expiry, `valid_until`: the newest
    contact over the healthy legs of its RUNNING mirrors, plus the
    mirror's lease. The legs and mirrors that count are those of the lease
    check (DESIGN 11.1): legs in the HEALTHY state, so not a leg the owner
    has excluded or is excluding, of mirrors in RUNNING. A mirror moves it
    before it enters RUNNING, so that a gate that sees the flag at 0 sees
    the expiry, and at each lease check while it runs
    (`dnv_lease_publish` in `dnv_mirror_core.c`); it only moves forward
    (`dnv_lease_extend`), whichever mirror's owner thread moves it. The
    gate gets a pointer to it from `dnv_mirror_lease_valid_until`, beside
    the flag.
  - The gate, with the flag at 0, compares `spdk_get_ticks()` with
    `valid_until` when it passes an IO to its base (admission, the end of
    a memory wait, a replay) and when the IO comes back from it; from
    `valid_until` on it fails such IO with ANA Inaccessible (3/0x02), as
    it fails IO on a lost flag. A success from the base completes with
    success only while the flag reads 0 and `valid_until` is ahead, so it
    reads the flag again there: a success under 1 or 2 fails 3/0x02 too.
    A base error under 2 is held as before (issue 20). The expiry is no
    loss: the gate's poller walks nothing for it, `lost` stays false, IO
    that queues waits for its replay, and a later `valid_until` serves
    again.
  - The lease check and the flag stay as they are (DESIGN 11.1, issue 20).
    The status shows the expiry as `lease.valid_for_ms` (DESIGN 13).
- **Why it is safe:** every leg the new primary fences has its last
  contact with the old primary before the DN confirms the fence (the DN
  confirms only once no controller of the old host remains, and IO in
  flight ends before its queue pair goes); the new primary counts its
  wait from its own receipt of every confirmation; and the start rule
  keeps it off healthy legs it did not fence. So the old primary's gates
  complete nothing with success from one lease after a confirmation the
  new primary had received, a margin before it opens, whatever the old
  primary's process does: a stall, late completions and a late lease check
  move none of it. Neither gap is left.
- **What it costs:** per leg IO completion, a compare-and-swap of the
  leg's contact in place of a plain store; per lease check, a look at the
  legs' contacts and at most one compare-and-swap of the expiry; per host
  IO at the gate, with the flag at 0, a read of the expiry (on the flag's
  cache line, written at most once per lease check) and a clock read when
  it goes to the base, and the same with a read of the flag when it comes
  back.
- **What else follows:** a probe's success moves the contact only to its
  send, so an idle leg whose every IO is slow can be failed by the lease
  rule while its IO still end within the deadline (issue 21, the probe
  bound); `ms_since_contact` in the status counts from the send.
- **Checked rules:** none is touched. The contact and the expiry live in
  memory only; no superblock change, start rule, anchor rule or
  all-or-nothing start depends on them. The model's lease ("a new primary
  opens its gate only when every older primary has crashed, frozen or
  stopped", [model/README.md](../design/model/README.md)) holds at the
  deposed primary's gates from its expiry on, before its lease check
  freezes it.
- **Tests:** `lease_ut`'s `test_valid_until`, `test_contact` and
  `test_extend_threads` (the expiry's start at 0, forward only, also from
  four threads at once under a reader; a contact that completions out of
  order never move back); `io_ut`'s `test_write_ok` (the contact of a
  write whose completions are processed 5 ms after its send is the tick
  of the send); `gate_io_ut`'s `test_lease_expiry` and
  `test_lease_at_completion` (rows 5b and 5c of the gate's DESIGN 11);
  the harness's module test 30 (`lease_expiry`): a leg whose reads take
  4.5 s, with an 8 s lease, shows a contact about 4.5 s old right after a
  probe ends and loses the lease, and a read held in a delay bdev between
  a gate and a one-leg mirror when the mirror's lease ends comes back with
  success below and fails 3/0x02 at the gate; on a running stack, the
  performance kit's hazard case `x_stale_read`
  ([perf/README.md](../../perf/README.md)).

## 24. A replace with no deadline

- **Where:** DESIGN 9.6 (Y dropped when the deadline passes before step 2)
  and 13 (the RPC table: `deadline_s`).
- **Problem:** a deadline fixed when the replace starts drops a new leg
  whose copy still goes on, and the agent, which finds the old leg healthy
  and the new one in no slot, starts the replace again, its copy from the
  first region: a copy longer than the deadline (a large leg at a capped
  fill rate, a copy slowed by the hosts' writes) never ends. No deadline
  fixed at the start fits every copy: the fill rate is a cap, not a floor,
  and with no cap there is no rate to bound the copy with.
- **Chosen:** `deadline_s` 0 is no deadline, the copy running to its end:
  the RPC passes 0 on, and the replace's state reads it as none. A Y
  dropped at a deadline is handled as one that failed, so the deadline is
  no rule of safety. Without one, a Y that stops answering still fails by
  its leg deadline (5.7) and is dropped, and the agent ends a replace it no
  longer wants with `dnv_mirror_fail_leg` of Y. The CN agent passes 0 on
  every replace (`replaceDeadlineS`, `agent/cnagent/mirrors.go`); a
  deadline of 1 s or more drops Y as DESIGN 9.6 says.
- **Checked rules:** none is touched. The model covers replace as add then
  remove, with legs that go down at any step, and leaves timing out.
- **Tests:** `fill_ut`'s `t_replace_y_fails` (a replace with no deadline)
  and `t_replace_deadline` (one whose deadline passes); the fake's
  `TestMirrorReplaceDeadline` (`integtest/tgtfake`); the CN agent's
  `TestMirrorsLegStepOnTheFake`, "a long copy goes on to its end"; the
  conformance script `cn_mirror` (`integtest/tgtconform`), whose replace
  passes `deadline_s` 0, on the lane.

## 25. A superblock slot that cannot be read

- **Where:** DESIGN 3.2 (each slot read on its own), 3.4 (no saved map for
  a given leg with an unread slot), 7.1 step 1, 7.2 steps 1, 2 and 8, 7.4,
  9.3, 9.4, 9.6 and 13 (`dnv_mirror_read_superblock`'s `unread`).
- **Problem:** with both slots read by one 8 KiB read, one unreadable 4 KiB
  block would hide a valid superblock in the other slot: the leg would be
  refused as unreadable by every start, forced or not, and nothing could
  start from it. Reading the slots apart lets the other slot be seen, but it
  cannot simply decide for a start no person asked for. The unread slot may
  hold the leg's newest superblock. That superblock can have excluded a leg
  the older one calls healthy, or have made healthy a leg that is not given
  and that alone took the writes afterwards. An ordinary start that trusted
  the older slot would pass the start rule without the latest durable
  superblock (DESIGN 6.4) and could serve, or equalize from, a stale leg.
- **Chosen:** a leg's probe reads slot A, then slot B, a 4 KiB read each with
  the leg deadline (no second read after a deadline). A slot whose read
  fails is unread and counts as a slot with no valid superblock
  (`dnv_sb_pick_slots`); the leg is unreadable only when both fail. An
  ordinary start refuses, naming it (-EIO), a given leg with an unread slot
  that it would keep healthy; it takes such a leg only as one it marks out.
  A forced start keeps such a leg healthy only when it is the one leg it
  keeps healthy, which is a person's decision: the dry run shows the leg's
  `read` as `slot_unread` with the term and generation of the slot it read,
  and `dnv_mirror_read_superblock` names the slot that was not read;
  otherwise it refuses the leg the same way.
  Create, add, the re-add of a leg that is not attached, and replace
  refuse a leg with an unread slot (-EIO) as one whose superblock area
  cannot be read, `wipe` or not; a given leg the start marks out stays
  attached, and its re-add probes nothing (below).
  `dnv_mirror_read_superblock` answers both slots, the unread one marked
  `unread`, and fails only when both reads fail. The lease probe and the
  reads of attached legs keep one 8 KiB read: they test contact.
- **Why a leg the start marks out is safe:** within S's lineage no durable
  superblock newer than S can hide in its unread slot, since such a
  superblock would also be on a leg S calls healthy, and every such leg is
  given and read in full. Another lineage can have put one there: a forced
  start from that leg alone writes its superblocks to that leg only, and
  writes its data there in regions S's saved missed map of the leg does not
  hold. So a given leg with an unread slot gets no saved map (DESIGN 3.4,
  7.2 step 8): its history is unknown, and its re-add, which probes no
  superblock again since the leg stays attached, compares every region of
  the data bitmap. Which lineage the start takes is the floor's matter
  (DESIGN 7.2 step 3a), as for a start that is not given that leg at all.
- **Checked rules:** none is weakened: every refusal of the start rule
  holds for a leg with one unread slot; such a leg is kept healthy only by
  a forced start that keeps it alone, a given set the operator chooses,
  which the model's forced start covers; marked out, it has the unknown
  history of a leg with no map.
- **Tests:** `format_ut`'s `test_sb_pick_slots`, `test_start_slot_unread`
  and `test_sb_answer_unread`; `fill_ut`'s `t_slot_unread_refused`; module
  test 33 (`slot_unread`), whose last step is a clean start given an out
  leg whose unread slot holds a forced start's superblock.

## 26. A retried superblock write never lands on the slot of the durable one

- **Where:** DESIGN 3.2 (generation g in slot g mod 2), 6.2 step 2 and 6.5.
- **Problem:** with generation + 1 for every attempt, a retry after a failed
  attempt goes to the slot of the last durable superblock. After a durable
  g - 1 and an attempt g that reached no leg, the retry g + 1 is written
  over g - 1, while the leg's other slot still holds g - 2; a torn write of
  g + 1 there leaves the leg's newest valid superblock at g - 2. When g - 1
  excluded a leg, a later start sees that leg healthy again. A stuck writer
  repeats the retry every second.
- **Chosen:** the writer takes the lowest generation above every
  generation it has tried whose slot is not the slot of the last durable
  superblock (`dnv_sbw_next_gen`); without a failed attempt the generations
  stay consecutive. `dnv_sbw_planned_gen` stays `last_gen + 1`, a lower
  bound of the generation of the first write that can carry a change made
  now: an exclusion's wait, the leg-set word's decided generation and a
  parked write compare with "at least", and every write that starts after
  the change meets it. The orderly stop, whose saved maps carry the exact
  generation as their key, uses `dnv_sbw_next_gen`.
- **What it does not cover:** a start's first superblock goes to slot
  (S.generation + 1) mod 2 (DESIGN 7.2 step 6). On a healthy leg that does
  not hold S, that can be the slot of the leg's own newest superblock, and
  no single generation avoids the newest slot of every leg. A torn start
  superblock fails the start, which is all or nothing.
- **Checked rules:** none is touched; the model orders superblocks by key
  alone, and a skipped generation keeps the order of the keys.
- **Tests:** `owner_ut`'s `test_retry_keeps_the_durable_slot` (a torn
  retry leaves the durable superblock), and the generations of the retries
  in `owner_ut` and `concurrency_ut`.

## 27. A create zeroes the start of its data area on every leg

- **Where:** DESIGN 7.1 steps 3 and 4 (the create's writes; no first copy),
  which state the rule below, and `CONTRACTS.md` 1 and 5 (what the store
  and the agent may rest on).
- **Problem:** with a create that writes superblocks only, and a read of a
  region served from one leg as it is, legs made on extents another pool
  used give that pool's bytes back, and the first load of a new slice's
  store parses what the legs hold where its super block goes: a stale
  store's super block (the load answers something other than "no valid
  store", and the agent never creates the store), or bytes a tenant wrote
  there that crash the load.
- **Chosen:** the create's first write is one Write Zeroes per leg over the
  first `DNV_MIRROR_CREATE_ZERO_BYTES` (1 MiB) of its data area, or the
  whole data area when it is smaller (`dnv_create_zero_blocks`), before slot
  A is zeroed and generation 1 written. A store's load reads one 4 KiB page
  at offset 0 and stops at a page of zeros, so 4 KiB would do; 1 MiB also
  covers the first cluster at the smallest cluster size (the super block,
  the first mask and metadata pages), equals the data offset's alignment,
  and costs at most 3 MiB per group. A leg that fails it fails the create
  with -EIO before any superblock slot is written, so a leg that carries
  the array's superblock proves the zeroing ended on every leg; the other
  order would leave, after a crash between the two, a mirror that the next
  pass starts with its head not zeroed. A create made again over a create
  that never completed zeroes again and loses nothing: the bdev was never
  registered. A start, an add, a replace and a re-add zero nothing, and the
  value is no field of the on-disk format.
- **What it does not cover:** a member that loses its superblock later
  (not by a read error, which counts as carried) while every other leg
  still shows generation 1 without the orderly stop and the group is not
  recorded created: the agent then creates again, and a store made on the
  mirror loses its head. The agents give a created mirror no such member: a
  disk node never makes an empty side in place of a provisioned one.
- **Checked rules:** none is touched; the model has no data area.
- **Tests:** `format_ut`'s `test_create_zero_blocks`; `core_ut` (the
  create on SPDK's bdev layer: the zeroing natively and emulated, before
  every superblock write, a leg that fails it, and a create refused before
  its writes that writes nothing); module test 37
  (`create_zeroes_data_head`).
