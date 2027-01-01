# The model of the superblock and start rules

`sbmodel.py` explores every interleaving of a small system and checks that
the mirror's superblock and start rules (`../DESIGN.md` sections 6 and 7)
never lose an acknowledged write and never let a read go back in time. It
needs only Python 3.

```
python3 -B sbmodel.py              # the design's rules, every configuration
python3 -B sbmodel.py --mutants    # also each deliberately broken variant
python3 -B sbmodel.py --config two-legs-takeovers --mutant start-retry --trace
python3 -B sbmodel.py --config two-legs --limit 0   # a full run (see below)
```

`-B` keeps Python from writing a `__pycache__` folder next to the script.

`make check` in the dataplane folder ([README.md](../../../README.md), section 3) runs the model
on the three configurations that finish below the default state limit, `two-legs-takeovers`,
`one-leg-replaced` and `two-legs-one-replaced` (Results, below), each of which must end with an
`ok:` line, and, as a negative control, the mutant `any-start` on `two-legs`, which the model must
catch; `make check-model` runs that part alone, in about two minutes. The limit stays the
default: a change of the rules that blows one of those state spaces up stops at the limit
without an `ok:` line and fails the check. The larger configurations run by hand, as above.

## What it models

- **Legs**: each has a superblock (term, generation, healthy set, orderly
  flag), its data, the term its DN admits (the fence), and whether it is
  up.
- **Data**: one block. A leg's data is the set of write ids that landed on
  it, so a lost write stays visible even after later writes.
- **Primaries**: one per term. A new term is elected while the old primary
  may still run. Only the newest term's agent fences legs and starts.
- **Every step is separate**: a host write lands leg by leg; a superblock
  lands leg by leg; any primary can crash between steps; legs go down and
  come back; fences happen one leg at a time.
- **The rules as designed**: the start rule; a start that is all or
  nothing; superblocks written to every leg they name healthy; exclusion
  before acknowledgement; the last healthy leg never failed; the anchor
  rule; equalize before reads after an unclean start; re-add with a copy
  after the earlier writes ended; replace as add then remove; an orderly
  stop; the lease (below).
- **The lease**, without time: a primary freezes when it can reach no leg
  of its healthy set, and a new primary opens its gate only when every older
  primary has crashed, frozen or stopped. That is what "wait one lease after
  the last fence" buys, and what a new primary that skips the wait in a
  planned handover (`../CONTRACTS.md` 5, item 6) must establish. Its
  evidence covers every older primary because no agent stops a mirror in
  order under a term it has not served
  ([docs/DECISIONS.md](../../../docs/DECISIONS.md) row 151).

## What it checks

| Check | Meaning |
|---|---|
| P1 | A read returns every acknowledged write |
| P2 | A read returns every write that an earlier read returned |
| I1 | When a start completes, every healthy leg holds every acknowledged write |
| A1 | A write that an older primary acknowledges after a newer one started is on every leg of the newer one's healthy set |
| I3 | Once a newer primary has completed its start, no older running primary can reach a leg of its healthy set (so it can only freeze) |

## What it leaves out

Timing (the lease is modelled as above), regions (one block), the data
bitmap and the blobstore, the forced start (which may lose writes by
design), the scrub, and the concurrency inside one SPDK process (`DESIGN.md`
section 14 covers that; unit tests must check it).

It checks safety only, not progress: a state from which no start can ever
pass is not a violation here. The failure cases F15 to F20 of
`REQUIREMENTS.md` all lie in these parts: fills and equalizes of regions,
the removed leg's own copy (a start blocked for ever), a hung superblock
IO, the forced start, and saved maps. Their rules change none of the
rules the model checks. The remove writes the removed leg's own copy
only after the remaining legs have the remove; the model writes both at
once, leg by leg in any order, so that order is among the ones it
explores. It does not model the overlap in which the removed leg's copy
is still in flight while the next superblock goes to the remaining legs;
that is harmless because the two writes never share a leg (`DESIGN.md`
9.5).

## Configurations and bounds

| Configuration | Legs | Writes | Legs going down | Crashes | New terms | Re-adds | Other |
|---|---|---|---|---|---|---|---|
| `two-legs` | 2 | 2 | 2 | 1 | 2 | 1 | orderly stop |
| `three-legs` | 3 | 2 | 2 | 1 | 1 | 1 | orderly stop |
| `three-legs-two-takeovers` | 3 | 1 | 2 | 1 | 2 | 1 | |
| `two-legs-takeovers` | 2 | 1 | 1 | 0 | 2 | 1 | |
| `one-leg-replaced` | 1, plus a spare | 2 | 1 | 1 | 1 | 1 | replace |
| `two-legs-one-replaced` | 2, plus a spare | 2 | 1 | 1 | 1 | 1 | replace |

The design runs use a depth-first search that keeps a 64-bit hash of each
visited state (hash compaction): less memory, a tiny chance that a hash
collision hides a state, and traces that are not the shortest. The mutant
runs use a breadth-first search with full states, which gives the shortest
trace.

Every run stops at a state limit unless `--limit 0` is given: 20 million
states for the depth-first runs and 3 million for the breadth-first runs,
so that no run can take all the memory of a shared machine. Measured: the
depth-first search at its limit (`two-legs`, 20 million states) took 177 s
and peaked at 1.4 GB, about 72 bytes per state; the breadth-first search
at its limit (`remove-no-tombstone` on `two-legs-one-replaced`) took 61 s
and peaked at 1.9 GB. A default `--mutants` run should therefore take
about 15 minutes. The design results below for `two-legs` and
`three-legs` come from runs with `--limit 0`, which at 72 bytes per state
need about 19 GB and 6 GB of memory.

## Results

The results of the rules as `DESIGN.md` states them; the times are those
of one machine.

### The design's rules

Every configuration run to the end passes every check, and the one that
is too large to finish shows no violation in the part explored. "Starts"
counts the starts that completed, "with a leg down" those that completed
while a leg was down, "refused" the states where the newest primary could
reach a leg but the start rule refused, and "takeover reads" the reads
served by a primary after the first.

| Configuration | Result | States | Transitions | Starts (with a leg down) | Refused | Takeover reads | Time |
|---|---|---|---|---|---|---|---|
| `two-legs` | ok | 268,962,623 | 737,689,394 | 5,411,257 (1,223,616) | 5,730,202 | 10,216,722 | 2,618 s |
| `three-legs` | ok | 79,678,260 | 216,582,303 | 961,685 (400,242) | 1,335,006 | 4,155,910 | 717 s |
| `three-legs-two-takeovers` | no violation in the part explored; no complete run (see below) | | | | | | |
| `two-legs-takeovers` | ok | 1,399,708 | 3,990,712 | 104,510 (10,272) | 86,575 | 103,748 | 14 s |
| `one-leg-replaced` | ok | 394,081 | 956,438 | 10,876 (2,714) | 9,931 | 22,494 | 3 s |
| `two-legs-one-replaced` | ok | 7,105,758 | 18,948,850 | 178,176 (63,032) | 231,611 | 490,651 | 62 s |

`three-legs-two-takeovers` has no complete result. A run with `--limit 0`
holds about 48 GiB of memory after 2 h 19 min, without a violation; at
about 100,000 states a second it has then visited several hundred million
states. A smaller variant (one leg going down, no crash) shows no violation
in its first 60 million states (644 s), where it stops at that limit. With
the default limit, a run of this configuration checks its first 20 million
states.

### The mutants

Each mutant breaks one rule. All but one are caught; the states column is
where the breadth-first search found the first violation.

| Mutant | Configuration | Result |
|---|---|---|
| `any-start` | `two-legs` | I3 after 408 states |
| | `three-legs` | I3 after 772 states |
| `quorum-start` | `two-legs` | I3 after 408 states |
| | `three-legs` | I3 after 4,419 states |
| `single-swap` | `one-leg-replaced` | I3 after 3,780 states |
| | `two-legs-one-replaced` | I3 after 23,612 states |
| `early-ack` | `two-legs` | A1 after 2,014 states |
| | `three-legs` | A1 after 15,071 states |
| `no-equalize` | `two-legs` | P2 after 58,823 states |
| | `three-legs` | P2 after 177,467 states |
| `no-fence` | `two-legs` | I3 after 396 states |
| | `three-legs` | I3 after 1,705 states |
| `copy-during-write` | `two-legs` | P1 after 151,058 states |
| | `three-legs` | P1 after 739,958 states |
| `no-anchor` | `one-leg-replaced` | A1 after 27,251 states |
| | `two-legs` | A1 after 1,066,593 states |
| `start-retry` | `two-legs-takeovers` | I3 after 584,790 states (22 steps) |
| `remove-no-tombstone` | `one-leg-replaced` | no violation (complete: 329,198 states) |
| | `two-legs-one-replaced` | no violation in 3,000,000 states (limit) |

`start-retry` needs a 22-step trace. On `two-legs` and `three-legs`, whose
budgets are larger, the breadth-first search reached its 3 million state
limit before that depth without finding it, which is why the configuration
`two-legs-takeovers` exists.

`remove-no-tombstone` is not caught, and is not expected to be: a removed
leg that never got its "removed" superblock still holds the older
superblock that names the leg replacing it as healthy, so the start rule
already refuses a start from that leg alone. The "removed" superblock
(`DESIGN.md` 9.5) stays in the design for operation, not for this
property: it keeps the leg from ever being taken as a member again and
makes its state plain to the agent and to people.

## Two ways for two primaries to serve at once

Without two of the design's rules, two primaries serve at once. The
mutants `no-anchor` and `start-retry` remove them, and the model finds
these traces:

1. **`no-anchor`.** Primary t1 adds a leg. The superblock that adds it
   lands on the new leg but fails on the old healthy leg, because the next
   primary t2 has just fenced it. Retrying without the failed leg leaves t1
   running on the new leg alone, which no old leg records, while t2 starts
   from the old leg. The rule: every new healthy set shares a leg with the
   previous one (`DESIGN.md` 6.4).
2. **`start-retry`.** Primary t2 starts from a superblock that names both
   legs but has reached only one of them. Before t2's own first superblock
   reaches the second leg, a newer owner t3 fences that leg and starts from
   it alone. t2's start then drops that leg and goes on with the first: t2
   and t3 both run. The rule: a start counts only once its first superblock
   is on every leg the newest superblock named healthy; if it fails on one,
   the start fails (`DESIGN.md` 7.2).
