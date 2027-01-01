# Integration notes (dnv_mirror)

The contracts between the module's source files (format, io, owner, core, fill, rpc), and
between the module, `dnv_tgt` and the harness, that the compiler cannot check; the choice the code
makes where two files could read a contract differently; and the limits that follow. The design
(`mirror/design/`), [ARCHITECTURE.md](ARCHITECTURE.md) and [DESIGN_ISSUES.md](DESIGN_ISSUES.md)
are the authority. No contract here weakens a safety rule of the design: superblock targets, the
start rule, the anchor rule, start all or nothing, exclusion before acknowledgement, and the
frozen write guard. "DESIGN N" is section N of `mirror/design/DESIGN.md`; SPDK paths without a
prefix mean SPDK's own tree.

## Build

The commands are in [../README.md](../README.md), "Build" and "Tests".

- `make` builds the module, `dnv_tgt` and the unit tests. Every `mirror/module/*.c` is compiled
  with the folder's warning flags and `-Werror` (`WERROR=1`, the default; [mk/dnv.mk](../../mk/dnv.mk)):
  in the debug variant at `-O0` with ASan and UBSan, in the release variant at `-O2`.
- `make check-app`: `dnv_tgt` registers the 15 `dnv_mirror_*` RPCs and dnvtest's eight
  (`CHECK_APP_RPCS` in the top `Makefile`, `dnvtest_read_raw` among them), and carries
  `dnv_mirror_lease_flag`. `make app WITH_MIRROR=0` links `dnv_tgt` without the module: it
  declares the public functions it calls weak, as the gate does its two (`dnv_mirror_lease_flag`,
  `dnv_mirror_lease_valid_until`).
- `make unit-run` runs the nine CUnit programs of `mirror/test/unit/` among the folder's 21
  (`UT="..."` picks some), under ASan and UBSan in the debug variant, with no leak; `dnvtest_ut`
  writes its journal file under `$TMPDIR`. `owner_ut`, `fill_ut`, `dnvtest_ut`, `core_ut` and
  `tgt_probe_ut` name the module files they build and the SPDK libraries they link in
  `owner_ut.mk`, `fill_ut.mk`, `dnvtest_ut.mk`, `core_ut.mk` and `tgt_probe_ut.mk` beside them;
  `core_ut` includes SPDK's `lib/bdev/bdev.c` and `dnv_mirror_core.c` and polls the module's
  owner threads itself. `dnvtest_ut` and `tgt_probe_ut` test the app's code (`dnvtest.c`,
  `dnv_tgt_probe.c`), which they include.
- The declarations shared by the module's files are in `mirror/module/dnv_mirror_internal.h`,
  the public ones in `mirror/module/include/dnv_mirror.h`.

## Failure reports and exclusion

- **A leg being removed** (`dnv_owner_fail_leg` in `dnv_mirror_owner.c`, and its header
  comment). fill.c's `remove_begin` sets a healthy leg X to REMOVED and publishes the leg-set
  word without it; the remove superblock is requested only after an epoch drain. A write that
  read the old word (X healthy) and failed only on X sends a report with a reply. For a REMOVED
  leg the owner answers with the leg-set word's decided generation, which the removal raised to
  the generation of the first superblock that carries it, so the write is acknowledged only once
  a superblock that no longer names X healthy is durable (DESIGN_ISSUES 13). An answer of
  generation 0 would acknowledge it at its old decided generation while the durable superblock
  still names X healthy, and after a crash before the remove superblock is durable a start could
  take X as the resync source and copy its old data over the acknowledged write. No deadlock: the
  owner answers at once, the piece then drops its epoch count, so the drain and the remove
  superblock proceed. `owner_ut`'s `test_removed_leg_gen` holds it.
- **Status-only reports** (`no_exclude` in `struct dnv_fail_report`, false from
  `dnv_fail_report_alloc`; io.c, owner.c). io.c sets it on the fire-and-forget reports of a
  write that failed on every healthy leg (DESIGN 5.2 step 8). The owner treats a report as
  status only exactly when `piece == NULL && no_exclude`, and records the report's own reason;
  any other fire-and-forget report (a read error, for example) fails the leg unless it is the
  last healthy one. `io_ut` checks that step 8 sets the flag and that partial-failure and
  read-error reports do not; `owner_ut` checks the owner's side.
- **Who frees fail reports.** The owner frees fire-and-forget reports. Reports with a reply are
  embedded in the piece and answered exactly once; a piece is freed only after its last reply
  arrived.
- **A promoting leg that becomes unreachable.** fill.c gets `dnv_fill_leg_failed` (which marks
  the loop failed and keeps the ticket) and then exactly one -EIO callback (TK_UNDO, barriers
  held). There is no double free.
- **Filling bits.** Only fill.c drops them; owner.c keeps the filling mask when it excludes a
  healthy leg.

## The superblock writer and the legs

- **`dnv_leg_read_sb(m, slot, void *buf8k, cb, arg)`** (header; core.c) reads into the
  caller's buffer. `leg->sb_buf` belongs to the superblock writer: a read there during a
  superblock write would overwrite the superblock being written, so nothing ever reads into it.
- **`dnv_sbw_request`** calls its callback exactly once per request; a promotion requests its
  superblock after `promoting` is set.
- **`dnv_sbw_planned_gen` and `dnv_sbw_next_gen`** (header; owner.c). `dnv_sbw_planned_gen` is
  `sbw.last_gen + 1`, a lower bound of the generation of the first write that can carry a
  change made now; its users compare with "at least" (an exclusion's `excl_gen`, the leg-set
  word's decided generation, a parked write's wait), and every write that starts after the
  change has that generation or a larger one. `dnv_sbw_next_gen` is the exact generation of the
  next write: one more is skipped when `last_gen + 1` would go to the slot of `sbw.durable`
  (after a failed attempt; DESIGN 3.2, DESIGN_ISSUES 26). Only `sbw_start` and the orderly stop
  (the saved maps' key in core.c and the check in `dnv_sbw_write_orderly`) use the exact one; no
  code compares a generation for equality with `last_gen + 1`. `owner_ut`'s
  `test_retry_keeps_the_durable_slot` holds the rule, `concurrency_ut` the generations of a
  retry.
- **OUT/FAILING legs that never became members.** owner.c writes such a leg as out only if
  `in_sb`, else as an empty slot: a new leg is a member only from its add superblock (DESIGN
  9.4). Only never-member legs are affected, since a HEALTHY leg always has `in_sb`. After a
  failed plain add the leg stays in memory as an attached OUT slot; the agent can re-add it
  (attached, no probe) or remove it by UUID. After a restart the slot is empty.
- **Who closes legs.** owner.c closes REMOVE'd and removed legs (after a detach, and once no
  superblock IO or reset uses them; never from inside a reset's callback, DESIGN_ISSUES 19).
  fill.c closes its rollbacks. core.c closes everything else in `dnv_td_io_device_gone`. Each
  side checks `ch_detaching` / `desc` before detaching, so no leg is detached twice.
  `dnv_leg_install` / `dnv_leg_close`: an installed leg may be taken by any channel once the
  io_device exists, so it is closed only after a detach or the unregister callback.
- **`leg->desc`** is stored with RELEASE, last in `dnv_leg_install` and on close; io.c's
  `dnv_leg_desc()` loads it with ACQUIRE everywhere. A detach leaves `n_reads` as it is.
- **REMOVED → EMPTY.** owner.c makes the leg EMPTY only after the close, so no add reuses the
  slot meanwhile; fill.c's free-slot search requires EMPTY.
- **FAILING → OUT, promoting.** Both are set by owner.c on durable. fill.c publishes a promoted
  leg healthy in the request callback, which owner.c runs before deriving the next superblock.
- **Writes.** Every leg write goes through `dnv_legio_submit` or its io_wait retry, which hold
  the single write guard (`dnv_writes_forbidden`: STOPPED, FROZEN, DELETING; DESIGN_ISSUES 18);
  owner.c's `sbw_start` asserts it. The only other bdev calls are core.c's probe read and the
  owner's and the probe's `spdk_bdev_reset`. core.c sets STOPPED before `dnv_sbw_cancel_all`. A
  deadline excludes a leg only in RUNNING or STOPPING once the writer is set up; in other states
  it records the failure and resets the leg. io.c's park poller fails parked IO in every
  write-forbidden state.
- **Threads.** Every `dnv_ch_*`, barrier, leg-set and probe call is made on the owner thread.
  API callbacks run on the app thread.
- **Format.** format.c's assumptions hold in core.c and owner.c: the start superblock is written
  with each leg's UUID, the source is recorded through a separate request on a resumed resync,
  removed slots are written EMPTY with a zero UUID, and the FORCED flag is carried.
- **Probes and unread slots** (DESIGN_ISSUES 25). core.c's probe reads slot A and slot B with a
  read each and sets `slot_rc`, `slot_unread` (exactly one read failed), `read_rc` (both failed,
  or a read past its deadline) and `pick_rc` (`dnv_sb_pick_slots`, which zeroes an unread slot).
  Every user of a probe tests `read_rc != 0 || slot_unread` before it reads `pick_rc` or `sb`
  (core.c's create, fill.c's `mop_probed`), except the start, which keeps `slot_unread` in
  `ctx->sl`. `dnv_start_decide` refuses a leg with an unread slot only when the start would keep
  it healthy, unless a forced start keeps it alone; `dnv_start_maps_done` gives such a leg no
  saved map (`dnv_start_given_history_unknown`), since the re-add of an attached leg probes
  nothing again. `dnv_leg_read_sb_into` and the lease probe keep one 8 KiB read: they test
  contact, and an IO error there fails the leg as any does.
- **The start's answer.** A failed start answers from `dnv_core_release` with
  `DNV_START_UNWRITTEN` before its message exactly while the context's `wrote` is false;
  `dnv_start_write_sb` sets it right before `dnv_batch_go`, the only place a start submits a leg
  write. `dnv_api_start`'s own early answers carry the prefix too. The RPC handler's parameter
  refusals (-32602) carry none. The dry run shares `dnv_start_decide`, `dnv_start_layout_check`
  and the refusal texts with the start, so the two cannot differ in a rule.
- **The fill's last stop** (`m->fill_stop`, owner thread). fill.c sets it in
  `fill_region_done` on `ROP_ABORT_NOSRC`, before `fill_leg_down` (which may drop a replace's
  new leg), with the filling leg's bdev name, the lowest slot of `r->bad` that is still healthy,
  the region, the wall time and the count; nothing clears it within the instance.
  `dnv_mirror_status_fill` copies it; `fill_ut`'s `t_fill_stop_no_source` holds it.

## Shutdown

The design covers the module's asynchronous finish (DESIGN 6.1) and a teardown that waits for
the work host IO started (DESIGN 10); the RPC hook is the implementation's (DESIGN_ISSUES 13).

- **Teardown waits for host IO** (`dnv_td_quiesced` in `dnv_mirror_core.c`). The bdev layer
  calls destruct once every descriptor is closed, not once all IO has ended, so a host piece
  could still call `dnv_equalize_request` (which reads fill.c's state) or send reports after
  `dnv_fill_fini` / `dnv_owner_fini`. The teardown waits for `pieces_inflight == 0`. This is
  bounded in DELETING: parked IO fails, owner replies are REFUSED, and leg IO is bounded by the
  deadline.
- **`dnv_sbw_idle` counts queued callbacks** (`dnv_mirror_owner.c`). `dnv_owner_fini`
  completes nothing, and a request made while frozen gets its -ECANCELED through the owner's
  deferred `done` list. `dnv_sbw_idle`, which the teardown waits for, requires `done` and
  `replies` to be empty, and no removed leg's own copy in flight, so no fill ticket or API op is
  lost at fini.
- **Module fini waits for every mirror** (`dnv_mirror_core.c`, `async_fini = true`). A create
  or start frozen by `fini_start` tears down through its owner thread after `module_fini` was
  called; a message to an owner thread that has exited would abort the process
  (`spdk_thread_send_msg` to an EXITED thread aborts). The module counts mirror objects (app
  thread), and exits the owner threads and calls `spdk_bdev_module_fini_done()` only when none
  is left.
- **dnv_mirror RPCs pending at shutdown** (`dnv_mirror_rpc.c`; the public
  `dnv_mirror_rpc_shutdown()` in `include/dnv_mirror.h`; `app/dnv_tgt/dnv_tgt.c`). SPDK frees
  its JSON-RPC server when the app stops, but create, start, stop and the membership calls may
  be answered later, during the bdev layer's shutdown; those answers would write to freed
  memory, and the harness treats sanitizer reports as failures. rpc.c keeps a list of requests
  waiting for the module; `dnv_mirror_rpc_shutdown()` answers each of them with -ESHUTDOWN, and
  every later request at once. The module's late callback then only frees its context.
  `dnv_tgt`'s shutdown callback calls the hook (a weak symbol) before `spdk_app_stop`.
- **Messages do not fail.** io.c, owner.c and core.c handle a failing `spdk_thread_send_msg`,
  and core.c's `dnv_owner_send` has a fallback for a dropped message. In SPDK 26.09 the function
  never returns an error: a message that cannot be allocated or queued aborts the process inside
  SPDK (`spdk-26.09/include/spdk/thread.h:504`, `spdk-26.09/lib/thread/thread.c:1441-1456`). The
  fallback code is dead but harmless.

## Equalize, re-add and saved maps

- **Equalize waits for a durable set** (`eq_restart_agrees` in `dnv_mirror_fill.c`,
  DESIGN_ISSUES 14). An equalize may raise its barrier, run a piece, take the one-leg shortcut or
  clear bits only when `durable_gen` is at least the leg-set word's decided generation and,
  during a resync, its source is the recorded one or the durable superblock's lowest healthy
  slot. A freeze or stop aborts the wait, and the bits stay set. The wait always ends, or the
  lease runs out: every place that raises the decided generation also causes a superblock that
  brings `durable_gen` up to it (`dnv_owner_publish_legset` on a shrinking mask, from
  `dnv_owner_fail_leg`, which requests a superblock, and from `remove_begin`, which requests one
  after its epoch drain; and `owner_bump_decided`, which marks the writer dirty); every
  in-memory source change requests a superblock (`dnv_resync_source_lost`, and
  `dnv_start_running` when the source differs from the start superblock's); a stuck writer or a
  wedged drain loses the lease (DESIGN_ISSUES 17), and the freeze aborts the wait. An unclean
  start sets the leg-set generation equal to the durable one and records the source in the start
  superblock, so the first reads after it are not stalled.
- **No deadlock with barriers.** A waiting equalize holds only its own drained bucket. Writes
  parked on a barrier hold no epoch counts, so a remove's epoch drain is not blocked. A
  promotion that cannot raise that bucket waits for the equalize, which does not depend on the
  promotion.
- **The forced start's term** (DESIGN_ISSUES 15). format.c refuses a forced start unless its
  term is larger than every term on the given legs (`DNV_START_REFUSE_TERM`, -ESTALE), and
  core.c's messages say why.
- **The re-add's key check** (-ESTALE). fill.c's `mop_probed` refuses a re-add whose own
  superblock key is not below `sbw.durable`. No legitimate re-add is refused, because a leg that
  left the healthy set never holds a key at or above a later durable key: an exclusion or retry
  writes a new generation without it; an abandoned promotion is followed by a newer superblock;
  a forced start's left-out legs have an older term (module test 11's re-add after the term-2
  force passes).
- **`map_bound`** (DESIGN_ISSUES 16). core.c sets `leg->map_bound` to the saved-map key, at a
  clean start, only for OUT member legs that get a saved map, and drops the map of a given leg
  that is not older. fill.c reads it only in `mop_probed`, before the install, and drops the map
  (compare) when the probed key is not below the bound. The install of a re-added leg keeps it;
  fill.c clears it at promotion, at remove, when it empties the slot and when it installs a new
  leg.
- **A resumed resync's source** (core.c): the source from the positions block, else from S, if
  that slot is healthy; otherwise the lowest healthy slot. The source is then recorded with a
  superblock (DESIGN 7.2 step 8).
- **Replace, step 2** (fill.c): it waits and retries while X is FAILING, busy or filling (X's
  fill is stopped), and removes X only while Y is healthy. A Y that goes down right after its add
  superblock is removed (DESIGN 9.6). The replace ends with a logged reason only in terminal
  cases (below, "Known limits").
- **Rollback** (fill.c): a rollback never closes Y or empties its slot while `resetting` is set.
- **Scrub** (fill.c): it re-checks `unverified | failmark` under its drained barrier (DESIGN 12).
- **Data bitmap length** (`set_data_regions_owner` in `dnv_mirror_fill.c`). rpc.c passes the
  decoded base64 length, which may be longer than `ceil(region_count/8)`; fill.c accepts a
  length at least that and reads only the bytes it needs.
- **Reset from above** (io.c): it completes only at `pieces_inflight == 0`, in every state
  (DESIGN 5.5).

## The lease and the stuck writer

- **`sbw.busy_since`** is stamped by owner.c in `sbw_start`, for ordinary and orderly writes
  and every retry, with `spdk_get_ticks()`, the clock core.c reads. `busy` is cleared in
  `sbw_write_done` on every path, the write-forbidden one included. Retries of a stuck writer are
  covered by the `stuck_seen` timer. core.c's fallback for `busy_since == 0` matters only in unit
  tests.
- **Two more ways to lose the lease.** core.c's lease poll loses it, besides lost contact and
  a writer stuck for a whole lease, in two more cases (DESIGN_ISSUES 17): a
  superblock write has been in flight for a lease plus a deadline, or writes have been held
  (decided generation above `durable_gen`) for a whole lease with no superblock becoming
  durable. The status's `sb_stuck` is also true after either condition has lasted a deadline.
- **A lost lease at create or start** (core.c): the registry refuses a mirror whose lease is
  already lost, and every create/start step checks the lease flag (-EPERM).
- **The removed leg's own copy and the lease.** The copy does not set `sbw.busy` and does not
  bump `sbw.writes`, so neither the lease check nor the harness's `sb_writes` checks see it.

## The removed leg's own copy

DESIGN 9.5, DESIGN_ISSUES 11 (`owner_write_tombstone` in `dnv_mirror_owner.c`):

- The remove superblock goes to H - X only. Once it is durable, owner.c writes one copy to X:
  the durable superblock with X's slot REMOVED and X's leg UUID, at slot gen mod 2. Its failure
  is ignored. Then X is detached and closed, and its slot becomes EMPTY. A freeze before durable
  means no copy is ever written.
- `dnv_sbw_idle` and `owner_close_progress` wait for the copy in flight.
- fill.c's remove ticket gets its callback when H - X is durable, while X is still REMOVED. X
  becomes EMPTY only after its own copy and the close, so no add can reuse the slot meanwhile.
- A re-add of X while it is still attached fails the claim; the attached path refuses a REMOVED
  slot.
- `remove_begin` takes X's todo and clears `map_bound`. The copy uses X's `sb_buf`, which no
  later generation targets, since X is REMOVED and never healthy.
- A second durable superblock while the copy is in flight does nothing. After the copy, a
  durable superblock finds `ch_detaching` set, and `owner_close_leg` is idempotent.
- core.c's stop waits for `dnv_sbw_idle` before every round, which counts the copy. An orderly
  superblock is written only if no write started since that idle point (otherwise -EAGAIN), so
  it never overlaps a copy. Teardown waits for `dnv_sbw_idle` too.
- The next generation (to H - X) may start while X's copy of the durable generation is still in
  flight: a literal overlap of two superblock writes, the one DESIGN 14 rule 6 allows. The two
  never share a leg and X is no target of any later generation; `concurrency_ut` allows exactly
  this overlap and still forbids two copies in flight to one leg. Serializing would hold
  exclusions (and so writes) for up to a deadline behind a write whose result is ignored.
- The harness waits until X leaves the status (after the close) before it reads X's copy
  (module tests 7 and 8).

## The status

- `lease.legs` is `[{"slot", "ms_since_contact"}]` for the healthy legs; `legs[].ms_since_contact`
  is there too.
- The status keys the harness reads (`counters.equalized_regions`, `sb_writes`,
  `resync.unverified`, `legs[].missed_regions`, `sb_stuck`, `lease`) are all written by rpc.c.
- `dnv_count_unverified` returns 0 for a NULL `m->unverified`, which does not happen:
  `m->unverified` is always allocated before the bdev is registered.
- For a client, [python/README.md](../../python/README.md) states the forced start's fresh term
  and the re-add's -ESTALE, `lease.legs` and `sb_stuck`; the `dnv_mirror_start` docstring in
  `python/dnv_rpc.py` states the forced start's term.

## dnv_tgt's test RPCs and the harness

`app/dnv_tgt/dnvtest.c` and `dnvtest.h` (the journal's format and rules) on one side, the
harness's `checker.py` on the other ([../test/harness/README.md](../test/harness/README.md),
"Data checking"):

- **Names match.** The RPCs: `dnvtest_io`, `_io_status`, `_close`, `_read_raw`,
  `_load_start`/`_status`/`_stop`, `_verify`. Their parameters: `wz_pct`, `unmap_pct`,
  `assume_zero`, `append`, `record`, `lba_offset`, `timeout_ms`. Their result keys:
  `journal_violations`, `journal_violation_samples`, `journal_partial_tail`, `journal_errors`,
  `recorded`, `violation_samples`, `samples`, `unexpected`, `unreadable` and the rest.
- **`lba_offset`** (`dnvtest_io`): a read decodes the block at LBA L as the pattern of
  L - lba_offset (runs keyed by the read LBA), and a write stamps L - lba_offset; refused when
  larger than `offset_blocks`. It lets the harness read a leg block as the mirror block it holds.
  `checker.py` detects the parameter by itself. `dnvtest_ut`'s `test_lba_offset` holds it.
- **The journal and verify.** A verify with `record` appends `V` lines, which act as fixed
  floors; the checker works with versions (seeds), per-block floors and a failed-seed set, so a
  read that goes back in time across a crash fails. Verify replays the load's `R` lines offline
  and reports `journal_violations` and samples. The load takes `wz_pct` and `unmap_pct`,
  journaled as `I ... z|u`, `Z` and `U`: zeros are expected after Z, anything older after U,
  which never sets a floor. A cut last line is ignored and reported as `journal_partial_tail`; a
  recording verify first closes it with `!`, and later replays skip such lines
  (`journal_torn_lines`). Garbage is always a violation unless an Unmap explains it; the
  `assume_zero` load option writes an `A` line. The load truncates its journal unless `append`.
- **`dnvtest_read_raw`** reads 1 to 16 blocks of a bdev and answers them in base64; the
  harness's `sbdecode.py` decodes superblocks read with it.

## The unit tests of the contracts

- `owner_ut` and `fill_ut` mock the other files and SPDK, so they check each file against its
  contract, not the files together; their assertions are the contracts above.
- `io_ut` runs io.c on SPDK's simulated threads with fake legs.
- `concurrency_ut` runs the real io.c, owner.c and format.c on SPDK's simulated threads with
  mocked leg bdevs. It checks the rules of DESIGN 14 and the superblock invariants for every
  acknowledged write and every superblock copy, and allows exactly one overlap of superblock
  writes (a removed leg's own copy, above).

## Known limits

- **Hangs that rely on bdev_nvme.** A leg reset that never completes holds a probe (and so a
  create, start or re-add), a removed leg's own copy, stop and teardown, and with `async_fini`
  also the application's shutdown. A removed leg's own copy that never ends holds no host write
  and does not trip the lease check. All of this relies on bdev_nvme ending every reset
  (`ctrlr_loss_timeout_sec`, CONTRACTS 4).
- **Mirrors still being created or started cannot be addressed by name.** `dnv_mirror_find`
  returns only registered mirrors, so delete and freeze by name cannot reach them; freeze by
  group can. They finish or fail on their own (probe deadlines; DESIGN 13).
- **A replace that cannot finish.** If the mirror stops or freezes, or Y goes down, while X waits
  to be removed, the replace ends with an ERRLOG and both legs stay members; the agent must remove
  X (DESIGN 9.6). The result is only logged, because the RPC answers when the fill starts; the
  status has no replace-state field.
- **Equalizes wait for durability.** Reads of an unverified region stay parked while any
  exclusion or source change is not yet durable: one superblock write, or until the lease runs
  out if the writer is stuck.
- **`sb_stuck`** stays true after a freeze that happened while writes were held.
- **`map_bound`** stays set after a successful check until promotion. An abandoned promotion
  whose add superblock reached the leg makes a later probed re-add do a compare instead of a
  catch-up. That costs speed only, never safety; clearing the bound after the check would avoid
  it.
- **`concurrency_ut`** runs simulated threads on one OS thread, so interleavings inside one
  function (between two atomics) are not covered; that needs a real multi-threaded or
  model-checking harness.
- **The harness on malloc legs.** The superblock read of module tests 1 and 4 follows the
  acknowledgement by one RPC; malloc legs make the exclusion superblock durable within
  microseconds, so a slightly early acknowledgement could still pass. Module test 19
  (`ack_waits_for_exclusion`) puts a delay bdev under the surviving leg to close that
  ([../test/harness/README.md](../test/harness/README.md), "Known limits").
- **Harness settings to know:** module test 18 (f) sets `deadline_ms` 8000 and holds the remove
  superblock write with the error bdev's `pending`; module test 17 loses the lease of group
  (gA, term 1) for good.
