# Integration notes (dnv_mirror)

> Carried 2026-12-06 from the mirror's worktree; paths rewritten mechanically to this folder's
> layout, nothing else changed (labels: the note atop [ARCHITECTURE.md](ARCHITECTURE.md)). SPDK paths
> without a prefix mean SPDK's own tree. Superseded by README.md: "Build commands" (marked).

The integration of the parallel implementation (format, io, owner, core,
fill, rpc, build system and test app, VM harness), 2026-12-06. The design
(`mirror/design/`), `ARCHITECTURE.md` and `DESIGN_ISSUES.md` stay the
authority. No design safety rule was weakened: superblock targets, the
start rule, the anchor rule, start all or nothing, exclusion before
acknowledgement, and the frozen write guard. One change makes exclusion
before acknowledgement stricter (item 1 below).

## Status

- `make -j8` (module, app, unit tests): builds with zero warnings
  (debug + ASan + UBSan, `-Werror`). The module also compiles cleanly at
  `-O2` (`DEBUG=0 SAN=0`, compile only). Every `mirror/module/*.c` file passes the
  task's per-file compile check with zero warnings.
- `make check-app`: ok. dnv_tgt has 213 RPC registrations, 14 of them
  dnv_mirror's, plus `dnv_mirror_lease_flag`. `make app WITH_MIRROR=0` also
  links.
- `make unit-run`: all 5 unit tests pass under ASan/UBSan with no leaks:

  | test | result |
  |---|---|
  | format_ut | 21 tests, 2810 asserts |
  | io_ut | 12 tests, 342 asserts |
  | owner_ut | 15 scenario groups |
  | fill_ut | 27 scenarios |
  | dnvtest_ut | 4 tests, 48 asserts |

- Not run: dnv_tgt or anything else that uses SPDK's environment (not
  allowed on the desktop). Nothing has run in a real SPDK process yet.

## Build commands

Superseded by README.md (this section describes the layout before the repackaging).

From `<mirror-worktree>`:

```
make -j8                 # module + app + unit tests
make -j8 module app      # libdnv_mirror.a and build/bin/dnv_tgt
make check-app           # dnv_tgt carries the expected RPCs
make unit-run            # build and run mirror/test/unit/*_ut.c (TMPDIR for dnvtest_ut's journal file)
make app WITH_MIRROR=0   # dnv_tgt without the module
```

The task's per-file compile check, for each `mirror/module/<f>.c`:

```
gcc -std=gnu11 -g -O0 -DDEBUG -Wall -Wextra -Wno-unused-parameter \
  -Wno-missing-field-initializers -Wmissing-declarations -fno-strict-aliasing \
  -Wformat -Wformat-security -D_GNU_SOURCE -fno-common -Werror \
  -fsanitize=address,undefined -fno-omit-frame-pointer -I module \
  -I spdk-26.09/build/include -c mirror/module/<f>.c -o <obj>/<f>.o
```

## Before the integration

Everything already compiled and linked: no undefined or duplicate symbols,
and no signature mismatches. The work below fixes contracts that the
compiler cannot check.

## Changes, and why

1. **Exclusion before acknowledgement, leg being removed**
   (`dnv_mirror_owner.c` `dnv_owner_fail_leg`, header comment).
   - The bug: fill.c's `remove_begin` sets a healthy leg X to REMOVED and
     publishes the leg-set word without it. The remove superblock is
     requested only after an epoch drain.
   - A write that read the old word (X healthy) and failed only on X sent
     a report with a reply. The owner answered EXCLUDING with gen 0, so the
     write was acknowledged at its old decided generation, while the
     durable superblock still named X healthy.
   - After a crash before the remove superblock was durable, a start could
     take X as the resync source and copy its old data over the write that
     had been acknowledged.
   - The fix: for a REMOVED leg the owner now answers with the leg-set
     word's decided generation (which the removal raised to the generation
     of the first superblock that carries it).
   - No deadlock: the owner answers at once, the piece then drops its
     epoch count, so the drain and the remove superblock proceed.
   - Covered by `test_removed_leg_gen` in owner_ut.
2. **`no_exclude` in `struct dnv_fail_report`** (header; io.c, owner.c).
   io.c and owner.c both asked for it.
   - io.c sets it on the fire-and-forget reports of a write that failed on
     every healthy leg (DESIGN 5.2 step 8).
   - The owner treats a report as status only exactly when
     `piece == NULL && no_exclude`.
   - This replaces owner.c's guess that any fire-and-forget WRITE_ERROR is
     status only. The status-only path now records the report's own reason.
   - Covered by io_ut (step 8 sets the flag, partial-failure and read-error
     reports do not) and owner_ut.
3. **`dnv_leg_read_sb` takes the caller's buffer** (header; core.c),
   resolving core.c's HEADER-NEEDED request.
   - The header's form read into `leg->sb_buf`, which the superblock writer
     owns. A read there during a superblock write would overwrite the
     superblock being written.
   - New signature:
     `dnv_leg_read_sb(m, slot, void *buf8k, cb, arg)`.
   - Nobody called the old form. The `sb_buf` comment now says that nothing
     ever reads into it.
4. **Data bitmap length** (`dnv_mirror_fill.c`
   `set_data_regions_owner`). rpc.c passes the decoded base64 length, which
   may be longer than `ceil(region_count/8)`, while fill.c required exactly
   that length. fill.c now accepts `>=` and reads only the needed bytes.
5. **Teardown waits for host IO** (`dnv_mirror_core.c`
   `dnv_td_quiesced`).
   - The bdev layer calls destruct once every descriptor is closed, not
     once all IO has ended, so a host piece could still call
     `dnv_equalize_request` (which reads fill.c's state) or send reports
     after `dnv_fill_fini` / `dnv_owner_fini`.
   - The teardown now also waits for `pieces_inflight == 0`. This is bounded
     in DELETING: parked IO fails, owner replies are REFUSED, and leg IO is
     bounded by the deadline.
6. **`dnv_sbw_idle` counts queued callbacks** (`dnv_mirror_owner.c`).
   - `dnv_owner_fini` completes nothing, and a request made while frozen
     gets its -ECANCELED through the owner's deferred `done` list.
   - The teardown waits for `dnv_sbw_idle`, which now also requires `done`
     and `replies` to be empty, so a fill ticket or API op can no longer be
     lost at fini.
7. **Module fini waits for every mirror** (`dnv_mirror_core.c`,
   `async_fini = true`).
   - A create or start frozen by `fini_start` tears down through its owner
     thread after `module_fini` was called.
   - If the owner thread had already exited, the app thread's last message
     to it would abort the process (`spdk_thread_send_msg` to an EXITED
     thread aborts).
   - The module now counts mirror objects (app thread) and exits the owner
     threads and calls `spdk_bdev_module_fini_done()` only when none is left.
8. **dnv_mirror RPCs pending at shutdown** (`dnv_mirror_rpc.c`; public
   `dnv_mirror_rpc_shutdown()` in `include/dnv_mirror.h`;
   `app/dnv_tgt/dnv_tgt.c`). The build agent raised this.
   - SPDK frees its JSON-RPC server when the app stops, but create, start,
     stop and the membership calls may be answered later, during the bdev
     layer's shutdown. Those answers would write to freed memory, and the
     harness treats sanitizer reports as failures.
   - rpc.c now keeps a list of requests waiting for the module.
     `dnv_mirror_rpc_shutdown()` answers each of them with -ESHUTDOWN, and
     every later request at once. The module's late callback then only
     frees its context.
   - dnv_tgt's shutdown callback calls the hook (as a weak symbol) before
     `spdk_app_stop`.
   - Checked with a copy of the rpc agent's harness (three pending calls,
     shutdown, late callbacks, one call after it): each was answered once,
     with no ASan or leak reports. The harness's other 90 requests give
     output identical to before.
9. **`lba_offset` for `dnvtest_io`** (`app/dnv_tgt/dnvtest.c`, `.h`). The
   harness agent asked for it.
   - A read decodes the block at LBA L as the pattern of L - lba_offset
     (runs keyed by the read LBA). A write stamps L - lba_offset.
   - Refused when larger than `offset_blocks`.
   - `mirror/test/harness/checker.py` detects the parameter by itself. Its
     "HEADER-NEEDED" comment is now out of date; that file is not mine to
     edit.
   - Covered by `test_lba_offset` in dnvtest_ut.
10. **Unit tests moved into `mirror/test/unit`.** The other agents' self-checking
    scratch tests lived only in the scratchpad, which a reboot clears. They
    are now `io_ut.c`, `owner_ut.c`, `fill_ut.c` and `dnvtest_ut.c`, with
    fragments `owner_ut.mk`, `fill_ut.mk` and `dnvtest_ut.mk`.
    - They carry an MIT header and the integration assertions.
    - Changes needed to build under `-Werror`: a declaration include, a
      misleading-indentation fix, an optional block dump, and a `$TMPDIR`
      journal path.
    - The rpc agent's harness only prints responses (no self-check), so it
      stays a scratch tool at
      `<scratch>/rpctest/harness.c` (session scratch, not kept).
11. **Header comments**: `dnv_leg_install` / `dnv_leg_close` (an installed
    leg may be taken by any channel once the io_device exists, so close it
    only after a detach or the unregister callback); `dnv_sbw_request`
    (exactly one callback per request; promotion requests after
    `promoting` is set); `dnv_sbw_idle`; `dnv_owner_send` (sending never
    fails in SPDK 26.09).

## Header changes applied (`mirror/module/dnv_mirror_internal.h`, `mirror/module/include/dnv_mirror.h`)

- `struct dnv_fail_report`: added `bool no_exclude` (false from `dnv_fail_report_alloc`).
- `dnv_leg_read_sb(struct dnv_mirror *m, uint8_t slot, void *buf8k, dnv_leg_read_sb_cb cb, void *arg)`.
- Comments: `sb_buf`, `dnv_leg_install`, `dnv_leg_close`, `dnv_sbw_request`,
  `dnv_sbw_idle`, `dnv_owner_send`, `dnv_owner_fail_leg` (REMOVED answer).
- Public: `void dnv_mirror_rpc_shutdown(void);`.
- No HEADER-NEEDED declaration is left in any source file.

## Contracts where files disagreed, and the choice

- **Status-only reports.** The explicit `no_exclude` flag replaces owner.c's
  inference from the reason (see change 2).
- **Data bitmap length.** rpc.c's `>=` is kept; fill.c was adapted (see
  change 4).
- **OUT/FAILING legs that never became members.** ARCHITECTURE.md says
  "FAILING/OUT → out". owner.c writes such a leg as out only if `in_sb`,
  else empty. fill.c's report claims a failed plain add "becomes an out
  member", but no fill.c code depends on that.
  - I kept owner.c's behavior: it matches DESIGN 9.4 (a new leg is a member
    only from its add superblock).
  - It is safe: a HEALTHY leg always has `in_sb`, so only never-member legs
    are affected.
  - After a failed plain add, the leg stays in memory as an attached OUT
    slot. The agent can re-add it (attached, no probe) or remove it by
    UUID. After a restart the slot is empty.
- **Dropped messages.** io.c, owner.c and core.c all handle a failing
  `spdk_thread_send_msg`, and the io agent worried that core.c's
  `dnv_owner_send` drops messages. In SPDK 26.09 the function never
  returns an error: a message that cannot be allocated or queued aborts
  the process inside SPDK (`include/spdk/thread.h:504`,
  `lib/thread/thread.c:1441-1456`). The fallback code is dead but harmless,
  and the concern is moot. Nothing was changed for it.

## Cross-file contracts checked, no change needed

- **Who frees fail reports.** The owner frees fire-and-forget reports.
  Reports with a reply are embedded in the piece and answered exactly once.
- **Who closes legs.** owner.c closes REMOVE'd and removed legs (after a
  detach, and once no superblock IO or reset uses them). fill.c closes its
  rollbacks. core.c closes everything else in `dnv_td_io_device_gone`.
  Each side checks `ch_detaching` / `desc` before detaching, so no leg is
  detached twice.
- **REMOVED → EMPTY.** owner.c makes the leg EMPTY only after the close, so
  no add reuses the slot meanwhile. fill.c's free-slot search requires
  EMPTY.
- **FAILING → OUT, promoting.** Both are set by owner.c on durable.
  fill.c publishes a promoted leg healthy in the request callback, which
  owner.c runs before deriving the next superblock.
- **A promoting leg that becomes unreachable.** fill.c gets
  `dnv_fill_leg_failed` (which marks the loop failed and keeps the ticket)
  and then exactly one -EIO callback (TK_UNDO, barriers held). There is no
  double free.
- **Filling bits.** Only fill.c drops them; owner.c keeps the filling mask
  when it excludes a healthy leg.
- **Writes.** Every leg write goes through `dnv_legio_submit` / the io_wait
  retry, which hold the single frozen/deleting write guard. The only other
  bdev calls are core.c's probe read and the owner's and probe's
  `spdk_bdev_reset`.
- **Threads.** Every `dnv_ch_*`, barrier, leg-set and probe call is made
  on the owner thread. API callbacks run on the app thread.
- **Format.** format.c's assumptions hold in core.c and owner.c: the start
  superblock is written with each leg's UUID, the source is recorded
  through a separate request on a resumed resync, removed slots are
  written EMPTY with a zero UUID, and the FORCED flag is carried.
- **The harness's status bug report.** `dnv_count_unverified` returning 0
  for a NULL `m->unverified` is not a real case: `m->unverified` is always
  allocated before the bdev is registered.

## Doubts and open issues (for the tech lead)

1. **Partly written remove** (format agent).
   - The situation: the removed leg's own REMOVED copy lands but the
     healthy legs' copies do not, and the primary crashes.
   - A start with that leg is then refused (removed), and a start without
     it is refused (MISSING). Only a forced start gets out.
   - Writing the removed leg's own copy only after the remove superblock is
     durable on the healthy legs would avoid this, but it changes the
     superblock targets/sequence of DESIGN 6.3/9.5. I did not change it.
2. **Documents I may not edit** need updates:
   - `ARCHITECTURE.md` "Writes": io.c holds the bucket and epoch counts of a
     partly failed write until every owner reply is in. This is safer than
     the text, which drops the counts when the last leg IO ends.
   - `DESIGN_ISSUES.md` entries:
     - the chunked data-bitmap upload (`offset` / `more`, SPDK's 256 KiB
       request limit and 8192 JSON values);
     - owner.c raising the decided generation when a promotion is
       abandoned, and carrying the FORCED flag;
     - fill.c marking the todo of out and failing legs (not only filling
       ones) when a region is equalized;
     - the REMOVED-leg answer (change 1);
     - `async_fini`;
     - the RPC shutdown hook;
     - the partly written remove (doubt 1).
   - `mirror/test/harness/checker.py`: its HEADER-NEEDED comment is now satisfied.
3. **Hangs that rely on bdev_nvme.** A leg reset that never completes holds
   a probe (and so a create, start or re-add) and the teardown, and with
   `async_fini` also the application's shutdown. This relies on bdev_nvme's
   reset ending (`ctrlr_loss_timeout_sec`, CONTRACTS 4).
4. **Mirrors still being created or started cannot be addressed.**
   `dnv_mirror_find` returns only registered mirrors, so delete and freeze
   by name cannot reach them; freeze by group can. They finish or fail on
   their own (probe deadlines).
5. **Nothing has run in a real SPDK process.** The module tests on the VM
   (mirror/test/harness) are the next step. Expect first-run fixes.
6. **Mocked unit tests.** owner_ut and fill_ut mock the other files and
   SPDK, so they check each file against its contract, not the files
   together. io_ut uses SPDK's simulated threads with fake legs.

# Fix round 1 (2026-12-06)

Six engineers fixed the 27 confirmed findings of `mirror/docs/review/review1.json` in
parallel (owner-io, fill, core, dnvtest, harness, unit), then an integrator
reconciled them. No design safety rule was weakened. Two rules are now
stricter: STOPPED writes nothing, and a forced start needs a fresh term.
Nothing was run in an SPDK process. The VM runs are the next step.

## Status after the round

- `make -j8` (module, app, unit) builds with zero warnings: debug + ASan +
  UBSan with `-Werror`, a clean build from scratch, `-O2` (`DEBUG=0 SAN=0`)
  for the module and app, and the per-file check above for every
  `mirror/module/*.c`.
- `make check-app`: ok. 214 RPC registrations (the new `dnvtest_read_raw`
  among them), 14 of them dnv_mirror's.
- `make unit-run`: all 6 unit tests pass under ASan/UBSan, with no leaks:

  | test | result |
  |---|---|
  | concurrency_ut (new) | 13 tests, 2037 asserts |
  | dnvtest_ut | 12 tests, 3253 asserts |
  | fill_ut | 39 scenarios |
  | format_ut | 22 tests, 2913 asserts |
  | io_ut | 16 tests, 480 asserts |
  | owner_ut | 19 scenario groups |

- Harness: every `.py` parses, `test_module.py --list` (18 tests) and
  `test_nvmf.py --list` (7) import, and `sbdecode.py --selftest` passes.

## What changed, by finding

Module:
- `stopped-state-not-write-forbidden`, `stopped-not-write-forbidden` (x2),
  DESIGN_ISSUES 18. Header: `dnv_writes_forbidden` includes STOPPED.
  - core.c sets STOPPED before `dnv_sbw_cancel_all`.
  - owner.c: every write path goes through the guard, and `sbw_start`
    asserts it. A deadline excludes a leg only in RUNNING/STOPPING once the
    writer is set up; in other states it records the failure and resets the
    leg.
  - io.c's park poller fails parked IO in every write-forbidden state.
- `DESIGN_ISSUES 11` (removed leg's own copy), owner.c:
  - The remove superblock goes to H - X only.
  - Once it is durable, `owner_write_tombstone` writes one copy to X: the
    durable superblock with X's slot REMOVED and X's leg UUID, at slot
    gen mod 2. Its failure is ignored. Then X is detached and closed, and
    its slot becomes EMPTY.
  - `dnv_sbw_idle` and `owner_close_progress` wait for the copy in flight.
  - A freeze before durable means no copy is ever written.
  - This resolves doubt 1 above (partly written remove).
- `sbw-wedge-no-freeze`, DESIGN_ISSUES 17.
  - owner.c stamps `sbw.busy_since` in `sbw_start`, every attempt.
  - core.c's lease poll loses the lease in two cases: a write has been in
    flight for a lease plus a deadline, or writes have been held (decided
    generation above `durable_gen`) for a whole lease with no superblock
    becoming durable.
  - `sb_stuck` is now also true after either condition has lasted a
    deadline.
- `start-vs-lease-loss-race` (core.c): the registry refuses a mirror whose
  lease is already lost, and every create/start step checks the lease flag
  (-EPERM).
- `forced-start-reused-term-outranked`, DESIGN_ISSUES 15.
  - format.c refuses a forced start unless its term is larger than every
    term on the given legs (-ESTALE), and core.c's messages say why.
  - fill.c's `mop_probed` refuses a re-add whose own superblock key is not
    below `sbw.durable` (-ESTALE).
- `saved-map-trusted-after-foreign-lineage`, DESIGN_ISSUES 16.
  - core.c sets `leg->map_bound` to the saved-map key at a clean start, and
    drops the map of a given leg that is not older.
  - fill.c's probed re-add drops the map (compare) when the probed key is
    not below the bound.
  - fill.c clears the bound at promotion, at remove, when it empties the
    slot, and when it installs a new leg.
- `clean-resume-ignores-recorded-source` (core.c): a resumed resync uses the
  source from the positions block, else from S, if that slot is healthy;
  otherwise the lowest healthy slot. The source is then recorded with a
  superblock.
- `leg-desc-published-without-release`: core.c stores `leg->desc` with
  RELEASE, last in `dnv_leg_install` and on close. io.c's `dnv_leg_desc()`
  loads it with ACQUIRE everywhere.
- `detach-zeroes-n_reads-assert-abort` (io.c): a detach no longer zeroes
  `n_reads`.
- `reset-from-above-completes-with-io-in-flight-when-frozen` (io.c): a reset
  from above completes only at `pieces_inflight == 0`, in every state
  (DESIGN 5.5).
- `equalize-before-source-change-durable`, DESIGN_ISSUES 14 (fill.c,
  `eq_restart_agrees`).
  - An equalize may raise its barrier, run a piece, take the one-leg
    shortcut or clear bits only when two things hold: `durable_gen` is at
    least the leg-set word's decided generation, and, during a resync, its
    source is the recorded one or the durable superblock's lowest healthy
    slot.
  - A freeze or stop aborts the wait, and the bits stay set.
- `replace-step2-refused-when-old-failing` (fill.c): replace step 2 waits
  and retries while X is FAILING, busy or filling (X's fill is stopped).
  - It removes X only while Y is healthy. The replace ends with a logged
    reason only in terminal cases.
  - A Y that goes down right after its add superblock is now removed
    (DESIGN 9.6).
- `scrub-mismatch-on-unverified-region` (fill.c): scrub re-checks
  unverified|failmark under its drained barrier.
- `rollback-close-during-reset` (fill.c): a rollback never closes Y or
  empties its slot while `resetting` is set.
- `status-contact-times-not-in-lease` (rpc.c): `lease.legs` =
  `[{"slot", "ms_since_contact"}]` for the healthy legs.
  `legs[].ms_since_contact` is kept.

Test application (dnvtest.c/.h):
- `verify-cannot-detect-post-crash-back-in-time`:
  - verify `record` appends `V` lines, which act as fixed floors.
  - The checker works with versions (seeds), per-block floors and a
    failed-seed set.
- `crash-test-drops-p1-live-violations`: verify replays the load's `R`
  lines offline and reports `journal_violations` and samples.
- `no-write-zeroes-unmap-coverage`:
  - The load takes `wz_pct` and `unmap_pct`, journaled as
    `I ... z|u`, `Z` and `U`.
  - The checker rules are: zeros after Z; anything older after U, which
    never sets a floor.
- `journal-partial-last-line`: a cut last line is ignored and reported as
  `journal_partial_tail`. A recording verify first closes it with `!`, and
  later replays skip such lines (`journal_torn_lines`).
- `verify-unknown-acked-hides-garbage`: garbage is always a violation unless
  an Unmap explains it. The `assume_zero` load option writes an `A` line.
- `journal-appended-across-runs`: the load truncates its journal unless
  `append`.
- New RPC `dnvtest_read_raw` (1 to 16 blocks, base64).

Harness:
- t01/t04: they read the surviving leg's superblock right after the
  acknowledgement.
- t08: reads the remove superblock and the removed leg's own copy.
- t09: checks the source change on the legs themselves.
- t11: forces with term 2 after a refused term-1 force.
- t13: checks that nothing is written after the freeze.
- t15: the load uses Write Zeroes and Unmap.
- New t16 (start superblock failure), t17 (anchor rule) and t18
  (superblock targets after every change, including the
  tombstone-after-durable order).
- NVMe-oF primary crash: checks the live load before the kill, then two
  recording verifies (during a slow resync, then after it). The deposed
  primary also does two recording verifies.
- `sbdecode.py` decodes superblocks read with `dnvtest_read_raw`.

Unit tests: new `concurrency_ut.c`, which runs the real io.c, owner.c and
format.c on SPDK's simulated threads with mocked leg bdevs. It checks the
DESIGN 14 rules and the superblock invariants for every acknowledged write
and every superblock copy. Each engineer also added tests for their own
findings (see their reports).

## Integrator changes

- `mirror/module/dnv_mirror_internal.h`, comments only:
  - `DNV_RUN_STOPPED` and `dnv_legio_submit`: STOPPED writes nothing.
  - `DNV_LEG_REMOVED`: when it becomes EMPTY.
  - `desc` and `dnv_leg_install`: the RELEASE/ACQUIRE publication.
  - `map_bound`: who clears it.
  - `sb_stuck`: its wider meaning.
  - `dnv_owner_report_deadline`: run states.
  - `dnv_sbw_idle`: also false while the removed leg's own copy is being
    written.
  - `dnv_api_create`/`dnv_api_start`: -EPERM on a lost lease, and a forced
    start needs a fresh term.
- `mirror/module/dnv_mirror_format.h`, comments only: `DNV_START_REFUSE_TERM` and
  the `dnv_start_decide` doc block cover the forced-start term rule.
- `mirror/module/dnv_mirror_fill.c`: the comment in `remove_drained_cb` still said
  the removed leg is a target of the remove superblock; it is corrected.
  Comment only.
- `python/README.md` and the `dnv_mirror_start` docstring in
  `python/dnv_rpc.py` document three things: the forced-start term rule,
  the re-add -ESTALE, and `lease.legs` / `sb_stuck`.
- No module code change was needed. concurrency_ut found no defect in io.c
  or owner.c, and its author caught 18 deliberately broken mutants.

## Cross-file checks (no change needed)

- **Tombstone after durable vs fill.c and core.c.**
  - fill.c's remove ticket gets its callback when H - X is durable, while X
    is still REMOVED. X becomes EMPTY only after its own copy and the
    close, so no add can reuse the slot meanwhile; the free-slot search
    needs EMPTY.
  - A re-add of X while it is still attached fails the claim. The attached
    path refuses a REMOVED slot.
  - `remove_begin` already took X's todo and cleared `map_bound`. The copy
    uses X's `sb_buf`, which no later generation targets, since X is
    REMOVED and never healthy.
  - A second durable superblock while the copy is in flight does nothing.
    After the copy, a durable superblock finds `ch_detaching` set, and
    `owner_close_leg` is idempotent.
  - The copy does not set `sbw.busy` and does not bump `sbw.writes`, so
    neither the lease check nor harness t13's `sb_writes` check sees it.
  - core.c's stop waits for `dnv_sbw_idle` before every round, which now
    counts the copy. An orderly superblock is written only if no write
    started since that idle point (otherwise -EAGAIN), so it never overlaps
    a copy. Teardown waits for `dnv_sbw_idle` too.
  - The harness waits until X leaves the status (after the close) before
    it reads X's copy (t07, t08).
- **map_bound.** core.c sets it only for OUT member legs that get a saved
  map at a clean start. fill.c reads it only in `mop_probed`, before the
  install. The install of a re-added leg keeps it; only new legs clear it.
  It is cleared at promotion, remove and slot reset.
- **Lease wedge check vs `sbw.busy_since`.**
  - owner.c stamps it in `sbw_start`, for ordinary and orderly writes and
    every retry, with `spdk_get_ticks()`, the clock core.c reads.
  - `busy` is cleared in `sbw_write_done` on every path, the forbidden one
    included. Retries of a stuck writer are covered by the existing
    `stuck_seen` timer.
  - core.c's fallback for `busy_since == 0` only matters in unit tests.
- **Equalize durability wait vs the decided generation.**
  - Every place that raises the decided generation also causes a
    superblock that brings `durable_gen` up to it:
    `dnv_owner_publish_legset` on a shrinking mask (from
    `dnv_owner_fail_leg`, which requests a superblock, and from
    `remove_begin`, which requests one after its epoch drain), and
    `owner_bump_decided` (marks the writer dirty).
  - Every in-memory source change requests a superblock:
    `dnv_resync_source_lost`, and `dnv_start_running` when the source
    differs from the start superblock's.
  - So a wait always ends, or the lease runs out (stuck writer, wedged
    drain: held-writes check) and the freeze aborts it.
  - No deadlock with barriers. A waiting equalize holds only its own
    drained bucket. Writes parked on a barrier hold no epoch counts, so a
    remove's epoch drain is not blocked. A promotion that cannot raise that
    bucket waits for the equalize, which does not depend on the promotion.
  - An unclean start sets the leg-set generation equal to the durable one
    and records the source in the start superblock, so the primary-crash
    test's first verify is not stalled.
- **Re-add key check (-ESTALE).** A leg that left the healthy set never
  holds a key at or above a later durable key:
  - an exclusion or retry writes a new generation without it;
  - an abandoned promotion is followed by a newer superblock;
  - a forced start's left-out legs have an older term.
  So no legitimate re-add is refused (t11's re-add after the term-2 force
  passes).
- **dnvtest interface vs the harness.**
  - RPC names match: `dnvtest_io`, `_io_status`, `_close`, `_read_raw`,
    `_load_start`/`_status`/`_stop`, `_verify`.
  - Parameter names match: `wz_pct`, `unmap_pct`, `assume_zero`, `append`,
    `record`, `lba_offset`, `timeout_ms`.
  - Result keys match: `journal_violations`, `journal_violation_samples`,
    `journal_partial_tail`, `journal_errors`, `recorded`,
    `violation_samples`, `samples`, `unexpected`, `unreadable` and the rest.
  - The status keys the harness reads (`counters.equalized_regions`,
    `sb_writes`, `resync.unverified`, `legs[].missed_regions`, `sb_stuck`,
    `lease`) are all written by rpc.c.

## Doubts and follow-ups (for the tech lead)

1. **DESIGN 14 rule 6 and the removed leg's own copy.**
   - owner.c may start the next generation (to H - X) while X's own copy of
     the durable generation is still in flight. This is a literal overlap
     of two superblock writes.
   - It is harmless: the two never share a leg, and X is no target of any
     later generation. concurrency_ut allows exactly this overlap and
     still forbids two copies in flight to one leg.
   - Serializing would hold exclusions (and so writes) for up to a deadline
     behind a write whose result is ignored.
   - Kept as is. DESIGN_ISSUES 11 should say so.
2. **Documents I may not edit:**
   - `ARCHITECTURE.md` "Owner" and "Membership": the remove superblock
     targets N only; the removed leg's own REMOVED copy follows as a
     one-shot write.
   - `ARCHITECTURE.md` "Reset from above": drop "(or the mirror froze)".
   - `DESIGN_ISSUES.md` 11: now implemented (not "fix pending"), plus the
     rule-6 note.
   - `CONTRACTS.md` 5 / `DESIGN.md` 7.4: a forced start takes a fresh term
     from etcd.
   - Top `Makefile`: add `rpc_dnvtest_read_raw` to `CHECK_APP_RPCS` (it is
     registered; checked with nm).
3. **Replace behavior changes.**
   - If the mirror stops or freezes, or Y goes down, while X waits to be
     removed, the replace ends with an ERRLOG and both legs stay members.
     The agent must remove X.
   - The result is only logged, because the RPC answers when the fill
     starts. An optional replace-state field in the status was not added.
4. **Equalizes now wait for durability.** Reads of an unverified region stay
   parked while any exclusion or source change is not yet durable: one
   superblock write, or until the lease runs out if the writer is stuck.
5. **`sb_stuck`** stays true after a freeze that happened while writes were
   held.
6. **A tombstone IO that never ends** (its reset never completes) holds stop
   and teardown. This is the same reliance on bdev_nvme as doubt 3 above.
   It holds no host write and does not trip the lease check.
7. **map_bound** stays set after a successful check until promotion. An
   abandoned promotion whose add superblock reached the leg makes a later
   probed re-add do a compare instead of a catch-up. That costs speed only,
   never safety. Clearing the bound after the check would avoid it; not
   done (optional).
8. **concurrency_ut limits.** It runs simulated threads on one OS thread,
   so interleavings inside one function (between two atomics) are not
   covered; that needs a real multi-threaded or model-checking harness.
9. **Harness notes for the VM run:**
   - t18(f) sets `deadline_ms` 8000 and holds the remove superblock write
     with error-bdev `pending`.
   - t17 freezes lease group (gA, term 1) for good.
   - The t01/t04 superblock read follows the acknowledgement by one RPC.
     With malloc legs a slightly early acknowledgement could still pass; a
     delay bdev would close that.
10. **Next step:** module tests (18) and NVMe-oF tests (7) on the VM with
    this build. Expect first-run fixes in the new harness tests.
