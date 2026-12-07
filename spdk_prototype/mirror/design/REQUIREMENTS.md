# Requirements for the mirror

> Carried 2026-12-06 with `mirror/design/` (see the note atop [README.md](README.md)); only
> references that left that folder were rewritten (mechanically), nothing else changed.

This file says what the mirror must do for dnv, in its own words, so that
the design can be read without any other document. `DECISIONS.md` records
who decided what. `DESIGN.md` says how the mirror meets each requirement.

## 1. dnv in brief

- **dnv** is a distributed NVMe storage system. **Disk nodes (DNs)** hold
  the drives. **Controller nodes (CNs)** serve volumes to hosts over
  NVMe-oF.
- A **pool** is the unit that serves volumes. Each pool has one **active
  cntlr** (its primary) on one CN, and standby cntlrs on other CNs. Only
  the primary serves IO. Several active cntlrs for one pool are out of
  scope.
- A pool has several **slices**. Each slice has its own thin-provisioning
  store. A CSI volume is spread over the slices of its pool.
- A **leg** is one copy of a mirror's data, on one DN. A mirror's legs are
  on different DNs.
- dnv's control plane keeps its state in **etcd**. An **agent** runs on
  every node and drives the local SPDK process through JSON-RPC. The
  election of a pool's primary happens in etcd, and each new primary gets a
  larger **term**.
- dnv's data plane moves to SPDK 26.09. The kernel data plane is not kept.

## 2. Where the mirror sits

On the primary CN, for each slice:

```
host --NVMe-oF--> gate --> lvol (one lvol store per slice)
                              |
                           concat (dnv's own)
                          /      |       \
                    mirror    mirror    mirror      <- this design
                    /   \      ...
                 leg    leg                         <- bdev_nvme bdevs,
                  |      |                             NVMe-oF to DNs
                 DN1    DN2  (each leg is a thick lvol on the DN)
```

- Thin provisioning lives above the mirror, in one lvol store per slice
  (this is called option A; the other layout, thin lvols under the mirror,
  is out of scope).
- The store sits on a **concat** that joins several mirrors end to end. A
  slice grows by appending a mirror to its concat; a mirror never changes
  size.
- The **gate** is dnv's suspend module. It sits above the lvol bdevs and
  can hold or fail host IO.
- A leg is a namespace that a DN exports over NVMe-oF (TCP). On the DN it
  is a thick lvol. During a migration a leg may be a multipath bdev with a
  path to the old DN and one to the new DN.

## 3. Settled facts the design relies on

1. DN drives have no volatile write cache, so no layer needs a flush path.
   An acknowledged write is durable.
2. The drives write 4 KiB atomically and have a native Write Zeroes.
3. The blobstore under the lvol store is changed in dnv's own SPDK branch,
   so that it provides what `CONTRACTS.md` lists. The mirror itself is an
   out-of-tree module.
4. One active primary per pool. etcd holds the term and where each leg is.
5. Clone features (serving a copy while it is made) are not part of the
   mirror.
6. The mirror is written from this design. Code from the Linux kernel is
   GPL-2.0 and dnv is MIT, so nothing is ported.

## 4. What the mirror must do

**R1. Legs.** A mirror has 1 to 3 configured legs, plus one more while a
membership change runs (4 slots). A one-leg mirror runs the same code.

**R2. Writes.** A write is acknowledged when every healthy leg has it. It
completes only after every leg IO it issued has ended. A leg that is being
filled receives every write too.

**R3. Leg failure.** When a leg IO fails, the leg is failed. The new
healthy set is written to the superblocks of the remaining healthy legs
before the write completes. The mirror goes on with one leg if it must.
The last healthy leg is never failed: an error on it goes up to the host.

**R4. Reads.** A read goes to a healthy leg. If it fails, that leg is
failed (as in R3), the region is marked as missed for that leg, and the
read is served from another healthy leg. The host and the store above,
which never retries a read, see an error only when no healthy leg can
serve it.

**R5. Start.** The agent starts a mirror with an explicit list of legs that
it has fenced. The newest superblock among them (by term, then
generation) decides. Every leg that superblock calls healthy must be in the
list; otherwise the start is refused and the mirror names the missing legs.
A **forced start**, for the agent or an operator only, starts from the
given legs anyway and records that it did.

**R6. Resync after an unclean stop.** After any stop that was not orderly,
the mirror compares all regions that hold data across the healthy legs and
writes only where they differ. Until a region has been compared, a read of
it first makes it equal on all healthy legs. The resync source is recorded
in the superblock; if it is lost, another healthy leg becomes the source,
and that is recorded too.

**R7. Returning legs.** While the primary lives, the mirror keeps, in memory
only, one bitmap per out-of-sync leg of the regions it missed. A returning
leg gets those regions copied (catch-up). A leg with no such map (after an
unclean stop, or a new instance) gets a full compare over the regions that
hold data. An empty or new leg gets a full copy over those regions.

**R8. Orderly stop.** An orderly stop, after the gate and the store above
have drained and unloaded, writes the orderly-stop flag. It also saves each
out-of-sync leg's map and the position of any running resync or copy in a
reserved area at the head of each healthy leg. The next start uses them
only if every healthy leg shows that same orderly stop.

**R9. Membership changes, driven by the agent.** Add, re-add, replace and
remove. A replace keeps the old leg healthy until the new leg is complete.
The mirror provides the calls; the agent decides when to use them (for
example after testing a failed leg).

**R10. Lease and freeze.** A pool-wide lease stops a primary that can no
longer reach its legs. A frozen mirror fails IO at once and writes
nothing, not even a superblock.

**R11. Scrub.** An agent-started compare of the healthy legs over the
regions that hold data, at a set rate, that reports mismatches.

**R12. Bounded leg IO.** Every leg IO has a deadline. A stuck leg IO is
ended by a controller reset of that leg. The mirror never uses NVMe Abort
and never relies on bdev_nvme's IO timeout.

**R13. No surprise assembly.** The mirror never assembles itself when a
leg appears. It claims its legs, and it appears only through the agent's
calls.

**R14. IO types.** Read, write, Write Zeroes and Unmap (cut at region
boundaries), and reset. No flush. The mirror reports no write cache.

**R15. Status.** A status call shows the state of the mirror and of each
leg, failure reasons, missed regions, and resync, copy and scrub progress.

**R16. Rate.** The agent caps the speed of resync, copy and scrub per
mirror.

**R17. Packaging.** Out-of-tree module, linked statically into dnv's SPDK
application, with its own RPC decoders.

## 5. Failure cases the design must survive

Each case is a sequence of events that a naive mirror gets wrong. Each one
names the rule in `DESIGN.md` that handles it. The model in `model/` checks
the superblock and start rules against these and many more interleavings.
F15 to F20 were found while implementing the design, in parts the model
does not cover (regions, fills, hung IO, forced starts, saved maps), and
are covered by tests (`TEST_PLAN.md` 4).

| # | What happens | What must hold | Rule |
|---|---|---|---|
| F1 | The primary crashes while a DN is down. The leg that can be reached says both legs are healthy. | A takeover must not start from that leg alone: the other leg may have gone on alone with newer writes. It waits for the other leg. | Start rule (DESIGN 7.2) |
| F2 | A write lands on some legs only, then the primary crashes. | Legs end up equal, and no read sees the write and later loses it. | Resync with equalize-before-read (DESIGN 8) |
| F3 | A superblock write lands on some legs only. | The newest superblock decides; a start that uses it needs every leg it names. | Start rule; superblock targets (DESIGN 6.3) |
| F4 | A write is stuck inside a DN. The mirror resets the controller, which reconnects; the leg is re-added and caught up; then the stuck write lands over newer data. | A leg is re-admitted only after its DN shows no controller of the old connection. | DN contract G2 (CONTRACTS 3) |
| F5 | A write completes while its copy to a filling leg has not landed; the filling leg is later promoted with old bytes. | A write completes only after every leg IO ended; a failed write to a filling leg marks the region again. | DESIGN 5.2, 9 |
| F6 | A mirror is created again in the same term, and old and new superblocks mix. | Superblock keys are unique: term, a random instance per start, and the generation. | DESIGN 3.2 |
| F7 | A leg was healthy at an unclean stop but absent at the next start, and comes back later. | It gets a full compare, never a catch-up, because nobody knows what it missed. | DESIGN 7.3 |
| F8 | A region is caught up for one returning leg while another leg is still out. | Each out leg has its own missed map, cleared only by its own copy. | DESIGN 4, 9 |
| F9 | The store's metadata is read after a crash from a leg that differs from the others. | A region that may differ is made equal before a read of it completes; the source is recorded. | DESIGN 8 |
| F10 | A deposed primary still has hosts and answers reads of unallocated space from memory, without leg IO. | The new primary serves only one lease after its last fence confirmation; the old one has frozen by then. | Lease (DESIGN 11) |
| F11 | A write fails on every healthy leg at once. | The write fails upward, the region is marked may-differ, and this instance never writes the orderly-stop flag. | DESIGN 5.2 |
| F12 | A DN restarts after confirming a fence. | The old primary stays out: the DN stored the term before confirming. | DN contract (CONTRACTS 3) |
| F13 | The superblock that adds a leg fails on every leg of the old healthy set (found by the model). | The joining leg is not promoted: every new healthy set shares a leg with the previous one. | Anchor rule (DESIGN 6.4) |
| F14 | A start's first superblock fails on a leg (found by the model). | The start fails; it is never retried with fewer legs. | DESIGN 7.2 |
| F15 | A leg is filled while a resync runs; it gets a region that a later equalize changes on the healthy legs (found while implementing). | A promoted leg never differs from the healthy legs in a verified region. | DESIGN 8.1 step 4, 9.3 |
| F16 | A crash lands a remove only on the removed leg, so it says "removed" while the other legs still name it healthy (found while implementing). | A later start still passes. | Remove in two steps (DESIGN 9.5) |
| F17 | The resync source fails; a region is equalized from the new source; the primary crashes before the source change is durable (found while implementing). | No read sees a version that a later read loses. | DESIGN 8.1, 8.4 |
| F18 | A superblock IO never ends (its reset hangs) while every healthy leg still answers (found while implementing). | The lease runs out and the mirror freezes, rather than holding writes for ever. | DESIGN 11.1 |
| F19 | A forced start uses the same term, and a leg it left out holds a superblock of that term with a larger generation (found while implementing). | Writes the forced start acknowledged are not lost at a later start. | DESIGN 7.4 |
| F20 | After an orderly stop with a leg out, another lineage writes that leg; a later clean start loads its saved map (found while implementing). | The leg gets a full compare, not a catch-up from the map. | DESIGN 3.4 |

## 6. Costs accepted on purpose

Most of these follow from keeping the missed-write map in memory only and
from the start rule. They were chosen knowingly (see `DECISIONS.md`):

- Every takeover from a dead primary compares all regions that hold data,
  in every mirror of the pool. On a large pool that takes hours, and during
  it the first read of each region costs a compare.
- A leg that is out when the primary dies gets a full compare when it
  returns, even if it missed little.
- After a primary crash, if a leg that the newest reachable superblock
  calls healthy cannot be reached, the takeover waits for that leg, even
  when the legs it can reach are current. A forced start is the way out,
  and it can lose writes acknowledged only on the missing leg.
- A mirror may run on a single copy.
- A write that fails on every healthy leg may still have landed on one of
  them (for example when the deadline's reset ended it after the DN wrote
  it). A read issued while it is in flight can return the new data; the
  region is then equalized from the source, which may hold the old data,
  and a later read returns that. The write was never acknowledged, so no
  acknowledged write is lost, but one read saw data a later read does not.
  A data checker must treat such a block as unknown until its next
  successful write.

Earlier analysis for dnv advised a durable write-intent map in the first
version and a floor of two in-sync legs with an etcd grant below it. This
design does without both, on purpose.

## 7. Out of scope

- Thin provisioning under the mirror (option B).
- Several active primaries for one pool.
- Clone features, and the DN-side mechanism of a multipath migration.
- How the blobstore, the concat, the gate and the agents are built. The
  design states what each must provide (`CONTRACTS.md`).
