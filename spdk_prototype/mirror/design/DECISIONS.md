# Decisions

> Carried 2026-12-06 with `mirror/design/` (see the note atop [README.md](README.md)); only
> references that left that folder were rewritten (mechanically), nothing else changed.

The design was settled with dnv's author in four rounds of questions on
2026-12-05 and 2026-12-06. Each question came with a recommended answer;
"Agree" accepts it. The author's answers are quoted word for word. The last
section lists two rules that the model found while the design was written;
they follow from the author's choices and do not change them.

## The brief

Write a new mirror design in this folder. Use dnv's lvol store to know
which regions hold data, so that full copies skip empty space, and keep the
map of regions that a missing leg did not get **in memory only**. Make sure
it works for dnv. Cite only the SPDK 26.09 tree; put anything else the
design needs into this folder. For the blobstore, say what it must provide,
not how to change it.

## Round 1

| Q | Question (short) | Recommended | Author's answer | Outcome |
|---|---|---|---|---|
| Q1 | Option A only: one lvol store per slice above the mirror, legs are thick lvols on DNs? | Yes | "Option A, we would create a concat device on top of multiple mirror bdevs, then the lvs is on the concat bdev." | Option A, with the store on a concat of mirrors. |
| Q2 | A self-contained REQUIREMENTS file, and the costs of the in-memory map stated? | Yes | "Agree." | `REQUIREMENTS.md`. Its floor-and-grant item was later replaced (Q4, Q25). |
| Q3 | 1 to 3 legs plus one during a change; floor m = min(2, n)? | Yes | "Agree." | Leg counts kept; the floor was dropped by Q25. |
| Q4 | Below the floor: hold writes and ask the agent for an etcd grant? | Yes | "Could we don't ask the agent, just write the healthy status to the superblock of the healthy legs? After the healthy status is on all the helathy legs, we allow the following writes. Does it work?" | Asked again (rounds 2 and 3). |
| Q5 | Membership truth: etcd holds legs, term and grants; superblocks hold the in-sync set? | Yes | "Simialr as Q4, could we write these information to the on disk superblock?" | Asked again (round 2). |
| Q6 | Reads during the resync after a crash: make a region equal before a read of it completes; switch the source with a superblock record? | Yes | "Agree." | DESIGN 8. |
| Q7 | Compare for legs that hold every acknowledged write; copy for empty legs? | Yes | "Agree." | DESIGN 8, 9. |
| Q8 | Orderly stop writes clean-stop; the in-memory map is not saved? | Yes | "About the in-memory map, do you mean the write intented bitmap? If yes, should we write it to the disk? Maybe the mirror is doing a resync, then we run a graceful shutdown, and when we restart the mirror, it could resume the resync instead of redo from start." | Asked again (round 2). |
| Q9 | Read errors: retry on another leg, repair media errors in place? (revised: rewrite, keep the leg if the rewrite works) | Yes | "I suggest to do not retry, just set it as failed, the agent will query the mirror status and know a leg is failed, then the agent will test the failed leg, when the agent believes the leg is healthy again, it will re-add it to the mirror, so the mirror just need to provide the control plane APIs to support these operations." | Asked again (round 2). |
| Q10 | Specify the mirror in full, and the other parts as contracts? | Yes | "Agree." | `CONTRACTS.md`. |
| Q11 | An executable model of the label and start rules, run before the design is done? | Yes | "Agree." | `model/`. |
| Q12 | A scrub in v1? | Yes | "Agree." | DESIGN 12. |
| Q13 | Small defaults (no write cache, no FLUSH; Unmap and Write Zeroes to every leg cut at region boundaries; no examine assembly; out-of-tree with own RPC decoders; owner threads; region lock; rate caps; no clone features; not ported; test plan with SPDK's unit tests and error bdev)? | Yes | "Agree." | Throughout. |

## Round 2

| Q | Question (short) | Recommended | Author's answer | Outcome |
|---|---|---|---|---|
| Q4 again | Superblock-only works with two or more healthy legs, not with one. Options: (a) grant through the agent, (b) superblock only and a start waits for every leg the newest superblock names, (c) never below two. | (a) | Not answered in this round. | Asked again (round 3). |
| Q5 again | Membership on the superblock; the agent passes the term and keeps leg addresses in etcd; the mirror refuses mismatched legs. | Yes | "Agree." | DESIGN 3, 7. |
| Q8 again | Yes, it is a write-intent bitmap, per out leg, in memory. At an orderly stop only, save the maps and the resync or copy position; use them only if every healthy leg shows the same orderly stop. | Yes | "Agree." | DESIGN 10. |
| Q9 again | Fail the leg at once on any error; serve the failed read from another leg; mark the failed region in the leg's missed map; the mirror offers status, re-add, remove and replace. | Yes | "Agree." | DESIGN 5.3, 9, 13. |
| Q14 | The concat as a contract. | Yes | "Agree." | CONTRACTS 2. |
| Q14 revised | SPDK's raid concat fails the contract; dnv needs its own small concat. | Yes | "Agree." | CONTRACTS 2. |
| Q15 | Growth only by appending mirrors; a mirror never changes size. | Yes | "Agree." | DESIGN 1. |
| Q16 | Region = cluster size; the used set reaches the mirror through the agent. | Yes | "Don't assume a region is the cluster size, the mirror create rpc will provide it, just assume the agent will provide a reasonable region size, e.g. equal to the cluster size, or multiple times of the cluster size, then the agent will also provide a correct bitmap to indicate which region has data." | The create call takes the region size; the agent supplies the bitmap of regions with data. DESIGN 3, 8. |
| Q17 | Leg timeouts: `timeout_us=0`, `bdev_retry_count=0`, the mirror's own deadline and `spdk_bdev_reset()`, `ctrlr_loss_timeout_sec > 0`, IP addresses, no abort. | Yes | "Agree." | DESIGN 5.7; CONTRACTS 4. |
| Q18 | One controller per CN–DN pair. | Yes | "A bit confuse, is it something the mirror should consider?" | Folded into Q22. |
| Q19 | The fence contract with the DN. | Yes | "Same as Q18, why we discuss this in the mirror desigion?" | Folded into Q22. |
| Q20 | The lease in the mirror module, pool-wide; freeze; the new primary waits one lease. | Yes | "Agree." | DESIGN 11. |
| Q21 | Auto-examine off; the agent examines only the concat. | Yes | "Agree." | DESIGN 2; CONTRACTS 5. |

## Round 3

| Q | Question (short) | Recommended | Author's answer | Outcome |
|---|---|---|---|---|
| Q4 (still open) | (a) grant, (b) superblock only, (c) never below two. | (a) | "Follow the simialr rule as the linux kernel dm raid: A, B are two legs of a mirror, each leg's superblock record all healthy legs. E.g. A records both A and B are healthy. When we create a mirror, if only A is available, the mirror module reject to build it. If A records A is healthy B is unhealthy, then the mirror allow to create the mirror with only A. We can extend this rule to 3 legs." | Option (b), md's rule. DESIGN 7.2. |
| Q22 | What the mirror relies on from outside: a reset may fail every leg on a controller; two guarantees from the DN and agent. | Yes | "A leg might be a nvmeof multipath devcie in the leg migration, would it impact this question?" | Asked again (round 4). |
| Q23 | Membership operations: two-step add with the bitmap; re-add; replace; remove. | Yes | "Agree." | DESIGN 9 (replace corrected by Q25). |
| Q24 | Defaults: resync order, takeover overlap, leg head layout, format version, superblock keys, freeze, reads, lease flag, scrub. | Yes | "Agree." | DESIGN 3, 5, 7, 11, 12. |

## Round 4

| Q | Question (short) | Recommended | Author's answer | Outcome |
|---|---|---|---|---|
| Q25 | What Q4's rule needs: the start rule; one leg is enough to write (the floor and the grant are dropped; the last healthy leg is never failed); superblock writes go to every leg they name healthy, a removed leg gets a "removed" superblock, a replace is two writes; the takeover-wait cost; the lease stays. | Yes | "Agree." | DESIGN 6, 7, 9; REQUIREMENTS 6. |
| Q22 again | Yes, a multipath leg adds conditions: fence both DNs; no failover inside the leg; a reset hits both DNs; the migration must keep every acknowledged write across the switch. Replace is the mirror's own way to move a leg. | Yes | "Agree." | CONTRACTS 3. |
| Q26 | A forced start for the agent or an operator, recorded in the superblock, with a person's confirmation. | Yes | "Agree." | DESIGN 7.4. |

Final answer to the summary of the whole design: "Agree, write it".

## Found by the model while writing

The model in `model/` checks the superblock and start rules. On its first
runs it found two holes in the rules as first written. Both are closed by
narrowing what the mirror does; neither changes an answer above.

1. **Anchor rule.** A primary adds a leg; the superblock that adds it fails
   on every leg of the old healthy set (for example because a new primary
   has just fenced them) but lands on the new leg. Retrying without the
   failed legs would leave the new leg as the only healthy leg, recorded on
   no old leg, and a start from the old legs would not see it: two
   primaries would serve. Rule: every new healthy set shares at least one
   leg with the previous one; a joining leg is never promoted on its own.
   (Model mutant `no-anchor`.)
2. **A start is all or nothing.** A start's first superblock must land on
   every leg the newest superblock named healthy. If it fails on one, the
   start fails and is never retried with fewer legs. Otherwise a start can
   build on a superblock that was never on all of its legs, while a newer
   owner starts from a leg that never saw it. (Model mutant `start-retry`.)

## Found while implementing and testing

A first implementation of this design was built and tested on 2026-12-06.
It found the gaps below. The author asked for the fixes to be written into
the design ("Write the fixes into mirror-design/"). Each fix narrows what
the mirror may do, or says what the design left open; none changes an
answer above or weakens a rule the model checks.

Gaps, each now a failure case in `REQUIREMENTS.md`:

1. **Fill during a resync** (F15). A leg filled while a resync runs could
   be promoted holding a version that differs from the healthy legs in a
   verified region. An equalize now sets its region in every todo bitmap,
   and a fill equalizes an unverified region before copying it (DESIGN 8.1,
   9.3).
2. **Partly written remove** (F16). If the remove landed only on the
   removed leg, no later start could pass without force. The removed leg's
   own "removed" copy is now written only after the remove is durable on
   the other legs (DESIGN 9.5).
3. **Equalize before a source change is durable** (F17). An equalize from
   a new source could be undone by a restart that still calls the old
   source healthy. An equalize now runs only on a durable healthy set
   (DESIGN 8.1, 8.4).
4. **Hung superblock IO** (F18). The lease never ran out if a superblock IO
   never ended while the legs still answered. Such a write, or writes held
   for a whole lease, now lose the lease (DESIGN 11.1).
5. **Forced start term** (F19). A forced start must use a term larger than
   every term on its legs, and a re-add is refused for a leg whose
   superblock is not older than the mirror's (DESIGN 7.4, 9.3).
6. **Saved map of a leg another lineage wrote** (F20). A saved missed map is
   used only if the leg's own superblock is older than the orderly stop
   (DESIGN 3.4).

Corrections and readings of text that was wrong or open:

- A forced start makes healthy only the given legs that the newest
  superblock calls healthy, and is refused if there are none; it is always
  unclean (DESIGN 7.4).
- A refused leg refuses the whole start, so a start stays all or nothing;
  so does a leg whose UUID is not in the newest superblock's member table
  (DESIGN 7.2).
- Legs must have 4096-byte blocks (DESIGN 3.1). A create with `wipe` zeroes
  slot A first (DESIGN 7.1); an add with `wipe` zeroes both slots before
  the leg gets any write (DESIGN 9.4).
- Separate write and read counts per bucket, so reads cannot starve a copy
  barrier; a separate failed-write bitmap, so narrowing the resync cannot
  clear a mark a failing write has set (DESIGN 4, 14).
- A partly failed write keeps its counts until the owner has excluded the
  failed legs; a failed promotion holds writes until a superblock without
  the leg is durable; a stuck superblock writer retries the same set
  (DESIGN 5.2, 9.3, 6.5).
- The data bitmap may come in pieces, because of SPDK's JSON-RPC request
  limits (DESIGN 13). A stopped mirror writes nothing, and a stop whose
  write fails on the last healthy leg ends without the orderly-stop flag
  (DESIGN 10).
- Parked IO gives back its counts, or a parked read would hold up the
  equalize it waits for; one barrier per bucket, and no loop waits for a
  barrier while holding another, except promotion (DESIGN 5.2, 5.3, 14).
- A resumed resync keeps its recorded source while that leg is healthy; an
  equalize also waits until its source is the one a restart would use
  (DESIGN 7.2, 8.1). A create or start whose lease is already lost is
  refused (DESIGN 11.1).
- Which thread does what in SPDK (DESIGN 6.1), shutdown without a stop
  (DESIGN 10), replace outcomes (DESIGN 9.6), the scrub skipping unverified
  regions (DESIGN 12), and the waits that rely on every bdev_nvme reset
  ending (CONTRACTS 4).
- A write that fails on every healthy leg may be seen by a concurrent read
  and then undone by the equalize; it was never acknowledged, and this is
  accepted (REQUIREMENTS 6).
