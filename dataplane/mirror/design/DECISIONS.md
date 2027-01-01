# Decisions

The decisions the design rests on, each with its reason and the section
that holds it. The question numbers Q1 to Q26 are stable ids; Q18 and Q19
are part of Q22. After them come the two rules the model requires and the
rules for the parts the model does not cover; none of these changes a
decision of the table.

## Scope

The design uses dnv's lvol store to know which regions hold data, so that
full copies skip empty space, and keeps the map of regions that a missing
leg did not get **in memory only**. It cites only the SPDK 26.09 tree;
anything else it needs is in this folder. For the blobstore it says what
the blobstore must provide, not how to change it.

## The decisions

| Q | Decision, and why | Where |
|---|---|---|
| Q1 | Option A only: one lvol store per slice, above the mirrors, on a concat of mirrors; each leg is a thick lvol on a DN. Thin lvols under the mirror (option B) are out of scope. | REQUIREMENTS 2; CONTRACTS 2 |
| Q2 | `REQUIREMENTS.md` stands alone, and it states the costs of keeping the missed map in memory. | REQUIREMENTS 6 |
| Q3 | A mirror has 1 to 3 legs, plus one during a membership change (4 slots). There is no floor of legs (Q25). | REQUIREMENTS R1; DESIGN 0 |
| Q4 | Membership lives only in the legs' superblocks, with no floor of in-sync legs and no etcd grant through the agent. A start follows the rule of the Linux kernel's md raid: it needs every leg the newest superblock calls healthy, and a superblock that records a leg as not healthy lets a start go on without that leg; the rule extends to 3 legs. Superblock-only membership is safe with one healthy leg only because a start waits for every leg the newest superblock names healthy; a grant, or never going below two legs, is not needed. | DESIGN 7.2; REQUIREMENTS R5 |
| Q5 | The superblocks hold the membership; the control plane keeps the term and the legs' places in etcd and sends them in the primary's request; the agent passes the term to the mirror; the mirror refuses legs that do not match. | DESIGN 3, 7; CONTRACTS 5 |
| Q6 | During the resync after a crash, a region is made equal before a read of it completes, and a change of the resync source is recorded with a superblock. | DESIGN 8 |
| Q7 | A leg that may differ but holds every acknowledged write is compared; an empty leg is copied. | DESIGN 8, 9 |
| Q8 | The missed map is a write-intent bitmap per out leg, in memory. Only an orderly stop saves the maps and the position of a running resync or copy, and a start uses them only if every healthy leg shows that same orderly stop, so that a resync or copy cut short by an orderly stop resumes instead of starting over. | DESIGN 3.4, 10 |
| Q9 | Any leg IO error fails the leg at once while another leg of the mirror is healthy: no retry on that leg and no repair in place. The last healthy leg is never failed: its error goes up (DESIGN 5.2 step 8, 5.3 step 4). A failed read is served from another healthy leg and its region is marked in the leg's missed map. The agent reads the mirror's status, tests the failed leg however it likes and re-adds it when it judges it healthy; the mirror provides the calls: status, re-add, remove and replace. | DESIGN 5.2, 5.3, 9, 13 |
| Q10 | The mirror is specified in full; the parts around it only as contracts. | `CONTRACTS.md` |
| Q11 | An executable model of the superblock and start rules is part of the design. | `model/` |
| Q12 | The mirror has a scrub. | DESIGN 12 |
| Q13 | Small defaults: no write cache and no FLUSH; Unmap and Write Zeroes to every leg, cut at region boundaries; no assembly at examine; out of tree, with its own RPC decoders; owner threads; a region lock; rate caps; no clone features; written from the design, nothing ported; tests with SPDK's unit-test framework and its error bdev. | Throughout |
| Q14 | The concat is a contract, and dnv has its own small concat: SPDK's raid at level concat fails the contract. | CONTRACTS 2 |
| Q15 | A slice grows only by appending mirrors; a mirror never changes size. | DESIGN 1 |
| Q16 | The create call takes the region size. The agent chooses it (for example the store's cluster size, or a multiple of it), and the agent supplies the bitmap of regions that hold data; the design never assumes that a region is a cluster. | DESIGN 3, 8 |
| Q17 | Leg timeouts: bdev_nvme with `timeout_us=0` and `bdev_retry_count=0`; the mirror's own deadline, which ends a stuck IO with `spdk_bdev_reset()`; `ctrlr_loss_timeout_sec > 0`; IP addresses; no NVMe Abort. | DESIGN 5.7; CONTRACTS 4 |
| Q20 | The lease is in the mirror module and pool-wide; a primary that loses it freezes; a new primary waits one lease before it serves, except in the planned handover of CONTRACTS 5 item 6. | DESIGN 11 |
| Q21 | Auto-examine is off; the agent loads the store on the concat by name; nothing is examined. | DESIGN 2; CONTRACTS 5 |
| Q22 | What the mirror relies on from outside is a contract with the DN and the agents: a reset may fail every leg on a controller, and the DN and agent give two guarantees, the fence and re-admission. How many controllers a CN keeps per DN (Q18) and how the DN fences (Q19) are theirs to build; the mirror copes either way. Replace is the mirror's way to move a leg; multipath legs are out of scope (decision row 86). | CONTRACTS 3, 4 |
| Q23 | Membership operations: an add in two steps with the data bitmap; re-add; replace; remove. | DESIGN 9 |
| Q24 | Defaults: the resync order, the overlap at a takeover, the layout of a leg's head, the format version, the superblock keys, the freeze, reads, the lease flag and the scrub. | DESIGN 3, 5, 7, 11, 12 |
| Q25 | What Q4's rule needs: the start rule; one leg is enough to write (no floor, no grant), and the last healthy leg is never failed; a superblock goes to every leg it names healthy; a removed leg gets a "removed" superblock; a replace is an add and a remove, two superblock writes; a takeover waits for a missing leg (a cost of REQUIREMENTS 6); the lease stays. | DESIGN 6, 7, 9; REQUIREMENTS 6 |
| Q26 | A forced start, for the agent or an operator, recorded in the superblock and confirmed by a person. | DESIGN 7.4 |

## Two rules the model requires

The model in `model/` checks the superblock and start rules. Without
either rule below it finds two primaries serving at once. Both narrow what
the mirror does; neither changes a decision above.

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

## Rules for the parts the model does not cover

The model leaves out regions, fills, hung IO, forced starts and saved maps
(`model/README.md`). The rules below cover them. Each narrows what the
mirror may do, or says what the design would otherwise leave open; none
changes a decision above or weakens a rule the model checks.

Each of these is a failure case in `REQUIREMENTS.md`:

1. **Fill during a resync** (F15). A leg filled while a resync runs could
   be promoted holding a version that differs from the healthy legs in a
   verified region. An equalize sets its region in every todo bitmap, and
   a fill equalizes an unverified region before copying it (DESIGN 8.1,
   9.3).
2. **Partly written remove** (F16). If the remove landed only on the
   removed leg, no later start could pass without force. The removed leg's
   own "removed" copy is written only after the remove is durable on the
   other legs (DESIGN 9.5).
3. **Equalize before a source change is durable** (F17). An equalize from
   a new source could be undone by a restart that still calls the old
   source healthy. An equalize runs only on a durable healthy set (DESIGN
   8.1, 8.4).
4. **Hung superblock IO** (F18). Without a rule for it, the lease would
   never run out if a superblock IO never ended while the legs still
   answered. Such a write, or writes held for a whole lease, lose the lease
   (DESIGN 11.1).
5. **Forced start term** (F19). A forced start must use a term larger than
   every term on its legs, and a re-add is refused for a leg whose
   superblock is not older than the mirror's (DESIGN 7.4, 9.3).
6. **Saved map of a leg another lineage wrote** (F20). A saved missed map is
   used only if the leg's own superblock is older than the orderly stop
   (DESIGN 3.4).

The design also states, where it could be read more than one way:

- A forced start makes healthy only the given legs that the newest
  superblock calls healthy, and is refused if there are none; it is always
  unclean (DESIGN 7.4).
- A refused leg refuses the whole start, so a start stays all or nothing;
  so does a leg whose UUID is not in the newest superblock's member table
  (DESIGN 7.2).
- Legs must have 4096-byte blocks (DESIGN 3.1). A create zeroes the first
  1 MiB of every leg's data area first, then slot A, before generation 1
  (DESIGN 7.1); an add with `wipe` zeroes both slots before the leg gets
  any write (DESIGN 9.4).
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
