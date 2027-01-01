# Test plan

What must be tested before the mirror is trusted, and how. The mirror's
tests follow it: the unit tests in `mirror/test/unit/` (section 3), and
the module tests, NVMe-oF scenarios and mutant builds of the harness in
`mirror/test/harness/` (sections 4 to 6), whose README maps each test to
its item here and adds module tests 28 to 37. A multipath leg is out of
scope ([docs/DECISIONS.md](../../docs/DECISIONS.md) row 86): a leg moves by
the mirror's replace (5.7). One item is not tested as written: the full
stack (5.8), for which the harness runs a stand-in, an lvol store directly on one
mirror, while the lab (`lab/`) tests the full stack. The harness's other
gaps are [open_questions.md](../../open_questions.md) B18.

## 1. Where

- **On the build host:** build SPDK with the mirror and run the unit tests.
  No SPDK program runs there.
- **On a test VM:** the module tests, in one SPDK process with local bdevs;
  and real SPDK processes for NVMe-oF: one or more target processes that
  play the DNs, and initiator processes with the mirror that play the
  primary CN (two, for takeovers), over TCP. Faults that need the network
  (silent DN, dropped connections) are injected here.

## 2. The model

`python3 -B model/sbmodel.py --mutants` must report no violation for the
design's rules and a violation for each mutant that breaks a safety rule
(see `model/README.md`; `remove-no-tombstone` is expected to pass). Run it
again whenever the superblock or start rules change. Its scenarios are also
the source for the table-driven unit tests of the start rule.

## 3. Unit tests

SPDK's unit-test framework (CUnit, with SPDK's mocks and its simulated
threads) for the parts that need no IO:

- Superblock encode and decode, CRC, the slot of each generation, choosing
  the valid newest slot, refusing a larger major version, the fork check.
- The answer of `dnv_mirror_read_superblock` (`DESIGN.md` 13): the reason
  of each slot that does not decode, a slot whose read failed (`unread`),
  and the whole JSON object of a valid and an invalid slot, always both
  slots in slot order; the choice of a leg's superblock when one slot was
  not read.
- The start rule, from a table of cases: every leg present; a healthy leg
  missing; the newest superblock on one leg only; a removed leg passed; a
  leg whose UUID is not in the newest superblock's member table; two legs
  with the same UUID; a smaller term; a start whose first superblock fails
  on a leg (the start fails). Beside the table: the expected array UUID (a
  leg of another array named whatever the other legs carry); a leg with a
  slot that was not read, kept healthy only by a forced start that keeps it
  alone; the floor of the group's last forced start; the layout checks the
  start and its dry run share.
- The forced start: its healthy set (the given legs the newest superblock
  calls healthy); refused with a term that is not larger than every term
  on its legs; refused when no given leg is healthy in it; always unclean.
- Each kind of superblock change and its targets (`DESIGN.md` 6.3), the
  anchor rule, the retry after a partial failure (never in the slot of the
  durable superblock, so a torn retry leaves it), and a remove's two
  writes with a crash between them.
- A re-add refused for a leg whose superblock is not older than the
  mirror's; a re-add, an add and a replace refused for a leg with a slot
  that was not read; a fill whose last healthy leg cannot be read stops
  and records where.
- Saved-map area encode and decode, and every reason to ignore it,
  including an out leg whose superblock is newer than the orderly stop.
- Create with `wipe` over legs whose slot A holds an old array's
  superblock with a larger key.
- The create's zeroing of the start of the data area (`DESIGN.md` 7.1
  step 3): how much (`format_ut`, `dnv_create_zero_blocks`), and the create
  itself on SPDK's real bdev layer over RAM legs (`core_ut`, which
  includes `dnv_mirror_core.c` and SPDK's `bdev.c` and polls the module's
  owner threads): the first 1 MiB of every leg's data area zeroed and the
  next block kept, the Write Zeroes before every superblock write, the
  same through the bdev layer's emulation for legs without Write Zeroes, a
  leg that fails it (-EIO and its text, no superblock written, nothing
  registered), and a create refused before its writes writing nothing.
- The concurrency rules (`DESIGN.md` 14) on simulated threads: barrier
  handshake with separate write and read counts, epoch drain,
  bitmap-before-mask, durable-before-release, writes parked until a
  generation is durable, a partly failed write keeping its counts, parked
  IO holding no counts, and an equalize waiting for a durable set. SPDK's
  simulated threads all run on one OS thread, so they never interleave
  between two atomics of one function; that needs a multi-threaded stress
  test or a model of the atomics.

## 4. Module tests (one SPDK process, local bdevs)

Legs are malloc bdevs, each behind SPDK's `error` bdev
(`bdev_error_create`, `bdev_error_inject_error`). It can fail IO, return a
chosen NVMe status, corrupt data, or hold IO until a reset or a resume; on
a reset it aborts the IO it holds
(`spdk-26.09/module/bdev/error/vbdev_error.c:174-176`), which is how a stuck
leg IO and the mirror's deadline can be tested without a network. Its data
corruption, however, writes at byte 0 of its base, not at the IO's offset
(`spdk-26.09/module/bdev/error/vbdev_error.c:399`); to make legs differ,
write one leg directly while no mirror holds it. SPDK's `delay` bdev slows
a leg, which a test needs to see an acknowledgement that comes too early:
on RAM-backed legs a superblock is durable within microseconds.

Each test writes a known pattern through the mirror, injects a fault, and
checks the data and the mirror's status afterwards:

1. Write failure on one leg: the leg is excluded before the write completes;
   the next superblock no longer calls it healthy; its missed map has the
   region.
2. Write failure on every healthy leg at once: the write fails upward, the
   region is unverified, the next read equalizes it, and an orderly stop
   then writes no orderly flag.
3. Read failure: the read is served from another leg; the leg is failed;
   its region is marked.
4. Held IO past the deadline: reset, exclusion, and completion of the held
   write's parent.
5. Re-add with a map: only the missed regions are copied; writes during the
   copy reach the filling leg; a write that fails on it marks its region
   again; promotion.
6. Re-add without a map and add of an empty leg: the agent's data bitmap is
   asked for after the drain; compare and copy.
7. Replace, with Y failing halfway (rollback) and with the deadline passing.
8. Remove: the removed leg's own superblock marks it removed; a start that
   is given it refuses it.
9. Unclean start: every region unverified; reads of unverified regions are
   equalized first; the data bitmap narrows the resync; source loss and the
   recorded source change.
10. Orderly stop and clean start: no resync; saved maps reloaded; each
    reason to ignore them falls back to a full compare.
11. Refused start (a healthy leg missing) and forced start.
12. Freeze: IO fails at once and no further write reaches any leg (check
    with the error bdev's counters or a pass-through that counts writes).
13. Lease loss: every leg of a mirror held, the lease runs out, every mirror
    of the group freezes, and the lease flag reads lost.
14. Scrub: an injected corruption on one leg is found and reported; repair
    equalizes it.
15. Data checking under load with the data checker (section 8), while
    faults are injected at random. Mix in Write Zeroes and Unmap.
    bdevperf's and fio's verify are not enough: they cannot tell that a
    read went back in time, nor check after a crash.
16. Start superblock failure (F14): the start superblock fails on one leg;
    the start fails, registers nothing, and that leg keeps its older
    superblock; a second start passes.
17. Anchor rule (F13): with the old healthy leg failing every write, a
    re-added leg is never promoted; writes stay held and the mirror
    freezes; a start from the joining leg alone is refused.
18. Superblock targets: after every kind of change, read the superblock
    back from every leg and check it against `DESIGN.md` 6.3, including
    the removed leg's own copy coming after the remove is durable.
19. Acknowledgement waits for the exclusion: with the surviving leg slowed
    (SPDK's `delay` bdev), a write that failed on the other leg completes
    only after the exclusion superblock is durable.
20. Equalize during a fill (F15): a region that differs is equalized while
    another leg is out or filling; that leg gets the region again, and is
    never promoted with a different version.
21. Partly written remove (F16): crash after the remove superblock is
    durable but before the removed leg's own copy; a start without the leg
    passes, and a start given it refuses it.
22. Source change, then crash (F17): fail the resync source; no region is
    equalized from the new source until the change is durable; crash in
    that window and check that no read went back in time.
23. Hung superblock write (F18): a pass-through bdev that never ends a
    superblock write, nor the reset; the lease runs out and the mirror
    freezes.
24. Forced start term and lineage (F19): a forced start with the same term
    is refused; a re-add of a leg whose superblock is newer than the
    mirror's (written by another lineage) is refused.
25. Saved map of a leg another lineage wrote (F20): after an orderly stop
    with a leg out, force a start from that leg alone with a newer term and
    write to it; then start the mirror cleanly from its other legs with a
    still newer term and re-add the leg: it gets a full compare, not a
    catch-up from its saved map.
26. Create with `wipe` over the legs of an old array, and an add with
    `wipe` of a leg that holds a newer superblock (one whose re-add was
    refused): a crash during its fill must not start from it.
27. A fill under a steady read load on the same regions finishes (reads do
    not starve a copy barrier).

The harness adds module test 37 for the create's zeroing (`DESIGN.md` 7.1
step 3): legs holding a pattern over the first 272 blocks of their data
area read zeros in the first 256 after a create and the pattern after them,
the mirror reads zeros in its first 1 MiB, and a create refused for want of
`wipe` leaves the pattern. A zeroing that fails is not tested there (malloc
has Write Zeroes, which the error bdev does not fail); `core_ut` and the
repository's conformance script `cn_test_mirror_zero` (an aio leg without
Write Zeroes under an error bdev) test it.

## 5. NVMe-oF tests on the VM

Target processes export malloc or lvol namespaces over TCP; the initiator
process runs the mirror with bdev_nvme legs set as in `CONTRACTS.md` 4. The
targets run with `dup_host_policy=restrict_per_listener` and
`allow_any_host` off.

1. **Primary crash.** Kill the initiator during writes. A second initiator
   (the next term) fences every leg with `nvmf_subsystem_remove_host`,
   starts the mirror, and checks that every acknowledged write is there and
   that no block reads older than a value read before.
2. **Takeover with a DN down.** Stop one target, crash the primary; the start
   is refused and names the leg; restart the target; the start passes.
3. **Silent DN.** Drop the DN's packets (firewall) without closing the
   connection: deadline, reset, exclusion, and no thread stalls. Restore it:
   the agent re-adds the leg; catch-up.
4. **Stuck write and re-admission.** Hold a write inside a target (an
   `error` bdev under the namespace on the DN), let the mirror reset and
   reconnect; check that the reconnect is refused until the held write is
   released or aborted, and that the leg holds the newest data after the
   catch-up.
5. **Deposed primary.** Leave the old primary running but fenced; check that
   it freezes within one lease and writes nothing more, and that the new
   primary opens only after one lease.
6. **Planned handover.** Orderly stop on one initiator with a leg out, start
   on another: no resync, catch-up from the saved map.
7. **Replace across DNs**.
8. **Full stack**: lvol store on the concat on mirrors; crash during
   allocations; the store's load after an unclean stop with regions being
   equalized; the data bitmap from the store's used clusters.
9. **Speed:** the items in `DESIGN.md` 17.

## 6. Mutant builds

A test that never fails proves little. For each rule below, build the
module once with a compile-time switch that breaks only that rule, and run
the tests that should catch it against that build:

| Broken rule | `DESIGN.md` | Mutant |
|---|---|---|
| Reads wait for the equalize | 8.3 | `no_equalize` |
| Acknowledge only after the exclusion is durable | 5.2 step 7 | `early_ack` |
| The anchor rule | 6.4 | `no_anchor` |
| A start is all or nothing | 7.2 step 7 | `start_retry` |
| The start rule | 7.2 step 4 | `any_start` |
| Writes mark the missed maps of out legs | 5.2 step 4 | `no_todo_mark` |
| The epoch drain before a fill | 9.2 | `no_epoch_drain` |
| A frozen mirror writes nothing | 11.3 | `no_freeze_guard` |
| The exclusion superblock | 9.1 | `no_exclude_sb` |
| An equalize sets the todo bitmaps | 8.1 step 4 | `equalize_no_todo` |
| The removed leg's own copy comes after the remove | 9.5 | `tombstone_first` |

`make mutants` builds them; the harness's `run_mutants.py` runs each
against the tests that should catch it. The tests catch every one but the
epoch drain, which in this code the per-region copy barrier also covers
([open_questions.md](../../open_questions.md) B14). The drain stays: the
design does not rely on how one implementation orders its barriers.

## 7. Done means

- The model passes and its mutants fail.
- Every unit and module test passes, with sanitizers (ASan, UBSan) in a
  debug build.
- The NVMe-oF scenarios pass on the VM several times in a row, and the data
  checker never reports a lost acknowledged write or a read going back in
  time.
- Every mutant build is caught by a test, or shown harmless with a reason
  written down.

## 8. The data checker

The module and NVMe-oF tests need a checker that knows every write it
sent, survives a crash of the process that sent them, and can tell a read
that went back in time. The test RPCs of `dnv_tgt` (`dnvtest_*`, in
`app/dnv_tgt/`) and the harness's `checker.py` are that checker; bdevperf
and fio cannot do this.

- **A journal.** The load appends a line before each write, Write Zeroes
  or Unmap (which blocks, which version), a line after it (done or
  failed), and a line for each block it read with the version it saw. The
  versions come from a seeded pattern, so a block's content tells which
  write it holds. A kill can cut the last line short; the checker ignores
  a torn last line.
- **A verify** reads every block of the range and checks it against the
  journal: a block holds the newest acknowledged version or a newer one
  still in flight at the crash; zeros after a Write Zeroes; after an Unmap
  any older version (an Unmap never sets a floor); a block whose write
  failed is unknown until its next successful write
  (`REQUIREMENTS.md` 6); anything else, including garbage, is a violation.
  A fresh mirror on fresh legs may be declared all zeros, so that a block
  never written must read zeros.
- **No read back in time.** A recording verify adds the version it read for
  each block to the journal as a floor; a later verify fails any block
  that reads older than its floor. The load's own read lines are checked
  the same way, offline, so a stale read seen by a process that was then
  killed still fails the test.
- **Two verifies after a takeover:** one while regions are still
  unverified (every read equalizes its region first), one after the
  resync ends.
- **Superblocks read from the legs.** Tests read both superblock slots of
  every leg with raw reads and decode them with an independent decoder, to
  check what the mirror wrote (`DESIGN.md` 6.3) rather than what its status
  says.
