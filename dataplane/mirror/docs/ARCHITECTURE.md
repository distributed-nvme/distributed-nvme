# dnv_mirror implementation architecture

How the code of `mirror/module/` realizes `mirror/design/DESIGN.md`. This file is the entry to
`mirror/docs/`: [DESIGN_ISSUES.md](DESIGN_ISSUES.md) gives the readings of the design the code
makes and why, [INTEGRATION_NOTES.md](INTEGRATION_NOTES.md) the contracts between the module's
source files. The design is the authority; this file only fixes the choices the design leaves to
the implementation and the protocols between source files. "DESIGN N" is section N of
`mirror/design/DESIGN.md`; SPDK paths without a prefix (`lib/bdev/bdev.c`) mean SPDK's own
tree.

## Layout

```
mirror/module/                the out-of-tree module (libdnv_mirror.a)
  include/dnv_mirror.h        public C API: dnv_mirror_lease_flag() and the
                              flag's values, dnv_mirror_lease_valid_until(),
                              dnv_mirror_rpc_shutdown()
  dnv_mirror_format.[ch]      on-disk format, start rule, saved maps (pure)
  dnv_mirror_sbjson.c         the answer of dnv_mirror_read_superblock: two
                              slots as JSON (pure)
  dnv_bitmap.h                atomic region bitmap (header-only)
  dnv_mirror_internal.h       shared structs and cross-file functions
  dnv_mirror_io.c             IO path, channels, leg IO, deadlines, parking
  dnv_mirror_owner.c          leg failure, leg-set word, superblock writer,
                              barriers, epoch drain, resets, REMOVE
  dnv_mirror_core.c           module, owner threads, registry, create/start/
                              stop/freeze/delete, bdev, leg probe, lease,
                              status, saved maps at start/stop, the
                              superblock read of any bdev
  dnv_mirror_fill.c           equalize, resync, fills, promotion, add/re-add/
                              replace/remove, data bitmap, scrub, rate limit
  dnv_mirror_lease.c          lease objects: the flag, the expiry, the running count (no
                              SPDK thread or bdev in it; lease_ut builds it alone)
  dnv_mirror_rpc.c            JSON-RPC decoders and handlers (no autogen)
app/dnv_tgt/                  test application (spdk_tgt-like) + dnvtest
python/                       RPC client helpers
mirror/test/unit/             CUnit tests (build host)
mirror/test/harness/          VM scripts: processes, agent stand-in, checker,
                              module tests, NVMe-oF scenarios, mutants, speed
spdk-26.09/                   SPDK v26.09 clone (submodules), build tree
```

Build: `make` at the top builds `build/lib/libdnv_mirror.a`, `build/bin/dnv_tgt` and the unit
tests (`build-rel/` with `VARIANT=release`), linking SPDK from `spdk-26.09/build` through
pkg-config (`spdk-26.09/build/lib/pkgconfig`). The module is compiled against SPDK's installed
headers only (`spdk-26.09/build/include`, DESIGN 16). Unit tests also use SPDK's source headers
(`spdk-26.09/include/spdk_internal/mock.h`) and `spdk-26.09/test/common/lib/` (test-only).

## Threads (DESIGN 6.1)

- **App thread**: RPC handlers; `spdk_bdev_register`/`unregister` (asserted
  by `lib/bdev/bdev.c`). Every `dnv_api_*` call starts here and its callback
  runs here.
- **Owner threads**: `DNV_DEFAULT_OWNER_THREADS` SPDK threads created in
  `module_init`; each mirror is bound to one (round robin). Leg descriptors
  are opened and closed there (`spdk_bdev_close` asserts the opening
  thread), so REMOVE events arrive there. Every control step runs there.
- **Channel threads**: any thread holding a mirror channel. The owner holds
  one too (`m->owner_ch`) and does all its own leg IO through it, so owner
  IO gets the same deadline tracking as host IO.

App → owner → app messaging uses `dnv_api_dispatch` / `dnv_api_done`;
message order between two threads is FIFO, which is what makes a mirror
found on the app thread safe to message (see `dnv_mirror_find`).

## Leg IO (DESIGN 5.7, 5.8, 5.10)

Every leg IO, host or owner, is a `struct dnv_legio` submitted with
`dnv_legio_submit(ch, lio)` on the channel's thread. It is linked into
`ch->legs[slot].inflight` in submit order with its submit tick; the
channel's deadline poller (100 ms) looks at the head of each list and, if
older than `m->deadline_ticks`, calls `dnv_owner_report_deadline` once per
reset (`reset_seq`). The owner resets the leg with `spdk_bdev_reset` (never
NVMe Abort) and, after start, fails it. `-ENOMEM` is retried with
`spdk_bdev_queue_io_wait`. On completion the NVMe status is read with
`spdk_bdev_io_get_nvme_status` for status only. Success moves the leg's
`last_contact` forward to the IO's `submit_tick`, the tick at which it was
sent, never to the tick of the completion (`dnv_tick_advance`; lease,
DESIGN 11.1, DESIGN_ISSUES 23). The submit helper is also the
single place that refuses writes of a frozen, deleting or stopped mirror
(DESIGN_ISSUES 18).

`cb` is never called synchronously from `dnv_legio_submit`.

## Leg-set word, epochs, buckets (DESIGN 4, 14)

- Leg-set word: healthy mask, filling mask, decided generation. Published by
  the owner only (`dnv_owner_publish_legset`, RELEASE); read once per piece
  (ACQUIRE).
- Decided generation: when the healthy mask shrinks, it becomes
  `dnv_sbw_planned_gen()` = `sbw.last_gen + 1`, a lower bound of the
  generation of the first superblock write that can carry the change
  (requests merge into the next write; a write in flight carries
  `last_gen`). The next write's own generation is `dnv_sbw_next_gen()`,
  which is `last_gen + 1`, or `last_gen + 2` when that would go to the slot
  of the durable superblock (after a failed attempt, DESIGN 3.2). Every
  write that starts after the change has a generation at or above the
  planned one and retries only raise generations, so "durable ≥ decided"
  stays the right test.
- Epoch (rule 2): a write reads `epoch`, increments `epoch_count[e & 1]`,
  re-reads `epoch` (undo and retry if it moved), and only then counts in its
  bucket and reads the leg-set word. `dnv_epoch_flip_and_drain` stores the
  new leg-set word first (caller), increments `epoch`, and waits until the
  old parity's count is 0. Flips are serialized.
- **Buckets**: two counts per bucket, `writes` and `reads` (write = write,
  Write Zeroes, Unmap). Rule 1 holds for each: count (SEQ_CST), then read the
  barrier word (SEQ_CST); the owner stores the barrier (SEQ_CST), then reads
  the counts. COPY and SCRUB barriers wait for `writes == 0` only (reads go
  on, so reads cannot starve them); EQUALIZE waits for both. One barrier
  holder per bucket at a time (owner-side, `dnv_barrier_try_raise` fails if
  taken; the loser retries from the owner poller). Nobody waits for a
  barrier while holding another, except promotion, which raises all buckets
  one by one and holds them; the other holders never wait while holding, so
  there is no deadlock.
- A piece that finds a barrier undoes **both** its bucket count and its
  epoch count, parks on `ch->park_barrier`, and when retried (park poller,
  50 µs) starts again from the epoch step and re-reads the leg-set word.
- A read that finds its region unverified undoes its bucket count before it
  parks on `ch->park_equalize` (so the equalize barrier can drain) and calls
  `dnv_equalize_request`; the park poller retries it once both bits are
  clear.

## Unverified regions (DESIGN 4, 8)

Two bitmaps, "unverified" meaning set in either:
- `m->unverified`: set by the owner (all bits at an unclean start, or the
  saved map at a clean start), narrowed by the owner with a data bitmap
  (token 0), cleared by the owner under the equalize barrier. Channels only
  read it, so narrowing (an atomic AND) cannot lose a channel's mark.
- `m->failmark`: set by channels for a region whose write failed on every
  healthy leg (5.2 step 8); cleared by the owner only under the equalize
  barrier. Non-empty only when `no_orderly` is set, so never saved.

## Writes (DESIGN 5.2)

Per piece (one region): run-state check; epoch + bucket count; barrier
check; leg-set read; targets = healthy | filling; for each OUT slot (not in
either mask) whose `todo` pointer is non-NULL, atomic-OR bit R; submit to
every target. A target without a channel on this thread counts as a failed
IO (5.9). Completion of every leg IO:

- filling leg failed: set bit R in its todo (it always has one), count it;
  no report needed (the fill loop handles unreachability).
- healthy legs failed = F (non-empty):
  - **F = every healthy target** (step 8): set R in `m->failmark`, set
    `no_orderly`, fail the piece upward, and send a fire-and-forget report
    (status only; the owner does not fail those legs).
  - **otherwise**: send one report per failed leg, each with a reply
    (`struct dnv_fail_report` embedded in the piece). The owner answers
    each with EXCLUDING(gen) or REFUSED (last healthy leg). When all replies
    are in: any REFUSED → fail upward exactly as step 8 (failmark,
    no_orderly); else wait until `durable_gen ≥ max(decided gen, every
    reply gen)` and complete successfully. Pieces waiting for replies or
    durability sit on `ch->park_durable`; `dnv_ch_release_durable` and the
    park poller re-check them. A piece is freed only after its last reply
    arrived, so no message can reach a freed piece.
- no failure: complete if `durable_gen ≥ decided gen`, else park on
  `park_durable`.

Bucket and epoch counts drop when the last leg IO ended, except for a partly
failed write, which holds them until every owner reply is in (DESIGN_ISSUES
13).
`pieces_inflight` counts every admitted piece until it completes upward
(used by stop, reset-from-above and delete).

Write Zeroes and Unmap: cut at region boundaries by io.c itself; each piece
follows the write rules; the parent completes when every piece ended (any
failed piece fails the parent).

## Reads (DESIGN 5.3)

Run-state check; count in bucket reads; EQUALIZE barrier → park; unverified
→ park + equalize request; pick the healthy leg with a channel and the
fewest `n_reads`; on failure: fire-and-forget report (owner fails the leg
unless last; the region goes into its missed map once it has one), try the
next untried healthy leg (re-reading the leg-set word); error upward only
when none is left.

## Owner: failing legs and the superblock writer (DESIGN 6, 9.1)

`dnv_owner_fail_leg` (see header) is the only place that drops a healthy
leg: todo bitmap allocated and published (RELEASE) before the leg-set word
without the leg (rule 3), state FAILING, `excl_gen = planned gen`, then
`dnv_sbw_request`. The last healthy leg is never failed.

The writer derives each superblock from the in-memory state when the write
starts, so requests merge:
- member entry per slot: HEALTHY → healthy; FAILING/OUT → out if `in_sb`,
  else empty (a leg whose add never became durable, 9.4; INTEGRATION_NOTES);
  FILLING → healthy if `promoting`, else out if `in_sb`, else empty (a new
  leg is not in the member table until its add superblock, 9.4);
  REMOVED → empty in the copies on the healthy legs and **removed** in the
  removed leg's own copy (9.5); EMPTY → empty.
- healthy set N = HEALTHY slots + the promoting slot. Targets = N only. When
  a remove superblock is durable, the removed leg gets its own copy (its slot
  REMOVED) in a separate one-shot write whose failure is ignored, then it is
  detached and closed (DESIGN_ISSUES 11).
- resync source = `m->resync_source` while a resync is active, else 255.
- term/instance of this start, generation `dnv_sbw_next_gen()` (then
  `last_gen` = it), slot `gen % 2`, never the slot of `sbw.durable`,
  written through `m->owner_ch` with the deadline.

Result with F = failed targets in N:
- F empty: durable. Store `sbw.durable`, then `durable_gen` (RELEASE), then
  FAILING → OUT, REMOVED → EMPTY (and the removed leg is detached and
  closed), promoting flags cleared, `in_sb` updated, completed requests'
  callbacks, `dnv_ch_release_durable`. Start the next write if dirty.
- N − F shares a leg with `sbw.durable`'s healthy set: fail each leg of F
  (a promoting leg's request completes with -EIO and fill.c puts it back to
  OUT), retry at once.
- otherwise (anchor rule 6.4, or no leg left 6.5): **stuck**. Nothing is
  dropped; the same set is retried every second; parked writes stay parked;
  the lease check loses the group's lease once the writer has been stuck,
  or writes held, for a whole lease, and the group freezes (11.1;
  DESIGN_ISSUES 9, 17).

The orderly superblock is one attempt (`dnv_sbw_write_orderly`) so that the
stop logic can rewrite the saved maps with the right key before retrying
(DESIGN 10: "the step is repeated on the rest").

## Barriers and loops (DESIGN 8, 9, 12)

All loops run on the owner thread as callback-driven state machines, each
with its own buffers (`spdk_dma_malloc`, per leg, 128 KiB pieces):
- **equalize(R)** (shared by resync, on-demand reads, scrub repair, and
  copies of unverified regions): raise EQUALIZE on bucket(R), drain, read R
  from every healthy leg piece by piece, write the source's data to every
  leg that differs (only differing pieces), then **set R in the todo bitmap
  of every leg that has one** (filling, out and failing legs;
  DESIGN_ISSUES 1 and 13), clear R in `unverified` and `failmark`, lower.
  It raises its barrier, runs a piece or clears bits only while a restart
  would agree with it: `durable_gen` at least the leg-set word's decided
  generation and, during a resync, its source the recorded one or the
  durable superblock's lowest healthy slot (`eq_restart_agrees`,
  DESIGN_ISSUES 14). A read error fails that leg
  (FILL_IO; if it was the source, a new source is picked and recorded,
  8.4) and the region is redone with the remaining legs. With one healthy
  leg no IO is needed.
- **resync**: walk regions set in `unverified | failmark` from region 0 in
  order, at the mirror rate; on-demand equalize requests jump the queue.
- **fill (catch-up / compare / copy)**: per filling leg; walk its todo
  bitmap; raise COPY, drain writes; if R is unverified, equalize it first
  (under the stronger barrier); then copy or compare from a healthy leg;
  clear R in todo; lower. Loop passes until the todo is empty, then promote
  (all buckets COPY, drain, re-check empty, add superblock, publish
  healthy, free todo, lower).
- **scrub**: SCRUB barrier, read every healthy leg, compare, record.
- **rate**: one token bucket per mirror (bytes/s = rate_mib_s, 0 = no cap)
  shared by resync and fills; scrub uses its own rate. On-demand equalize is
  not rate limited.

## Membership (DESIGN 9)

`dnv_leg_probe` opens + claims a bdev and reads its two superblock slots
through a temporary channel, slot A then slot B, each read with the
deadline; a slot whose read failed is unread (`slot_unread`, and
`dnv_sb_pick_slots` decides from the other slot), and create, add, re-add
and replace refuse such a leg with -EIO (DESIGN_ISSUES 25). Re-add: the
probed superblock's leg UUID must name an OUT slot of this array (or the
slot's attached bdev is reused), and its key must be below the durable
superblock's (else -ESTALE, DESIGN_ISSUES 15); a saved missed map is kept
only when that key is also below the leg's `map_bound`, else the leg gets a
compare (DESIGN_ISSUES 16). A re-add of a given out leg reuses its attached bdev unprobed, so the
start gives such a leg no saved map when its own key is not below the
orderly stop's or one of its slots was unread (DESIGN 3.4, DESIGN_ISSUES
25). Add: no valid superblock unless `wipe`; then `dnv_leg_install`,
`dnv_ch_attach_leg`, todo allocated (copy of the missed map for catch-up,
empty otherwise) and published, filling bit published, epoch drain, data
bitmap requested if needed (token, status `data_bitmap.wanted`), loop,
promotion. Replace = add then remove, with the deadline and rollback of
9.6. Remove writes the removed leg its own "removed" copy once the remove
superblock is durable on the remaining legs (DESIGN_ISSUES 11). `wipe` on add
and replace zeroes both superblock slots of a leg that holds one before it
becomes a write target (DESIGN_ISSUES 22).

## Data bitmap (DESIGN 8.2, 9.2)

Token 0: narrows the resync (`unverified &= data`) and is kept as the
scrub's region set. A request (9.2 step 3) issues a fresh token after the
epoch drain; an answer must carry the current token (else -ESTALE) and is
ORed into the todo of every fill waiting for it.

## Create / start / stop / freeze / delete (DESIGN 7, 10, 11)

Create and start probe every leg first, decide (create: geometry with
`dnv_layout_compute`; start: `dnv_start_decide`, then
`dnv_start_layout_check`), install the legs in their
slots, register the io_device, take the owner channel, write the first
superblock through it (all targets must succeed, else everything is closed
and nothing is registered), `dnv_sbw_init`, then on the app thread
`spdk_bdev_register`. Create's first write is a Write Zeroes of the start
of every leg's data area (`dnv_create_zero_data`, `dnv_create_zero_blocks`
blocks from the data offset; DESIGN_ISSUES 27); then it zeroes slot A of
every leg before writing generation 1 to slot B, so an old superblock left
by `wipe` cannot win.

A start's context has `wrote`, set right before the start superblock's
batch is submitted and nowhere else; every failed start answers from
`dnv_core_release` (or, before anything was opened, from `dnv_api_start`),
and its message begins with `DNV_START_UNWRITTEN` exactly while `wrote` is
false (DESIGN 7.2, 13). The refusal texts of the start rule come from one
function, shared with the dry run. The dry run (`dnv_api_start_dry_run`,
app thread) makes `dnv_api_start`'s parameter checks and `dnv_cs_begin`'s
name checks, then reads every leg at once through the read of
`dnv_api_read_superblock` (read-only, no claim, one read per slot, never
reset; a descriptor closes when its read ends, after the answer if it
passed its deadline), with the probe's checks added, and runs
`dnv_start_decide` and `dnv_start_layout_check` with a zero instance. It
makes no mirror object and no lease object.

A fill that stops for want of a readable source (`ROP_ABORT_NOSRC`) records
`m->fill_stop` on the owner before the leg goes down; the status copies it
(DESIGN 9.3, 13).

Stop: STOPPING (new IO fails), wait for `pieces_inflight == 0`, stop loops,
wait for the writer to be idle; if `no_orderly` close without writing;
else write the saved maps (key = the next generation, `dnv_sbw_next_gen()`,
which the orderly write checks again) to every healthy leg,
then `dnv_sbw_write_orderly`; on -EIO/-EAGAIN repeat on the remaining
legs; then STOPPED, a write-forbidden state set before the writer is
cancelled (DESIGN_ISSUES 18); then unregister, detach, close.

Freeze: FROZEN, fail parked IO, cancel the writer, stop loops; delete:
DELETING, the same, then unregister without writing. Bdev destruct (also at
app shutdown) behaves like delete.

Every run-state store after the allocation goes through `dnv_run_state_set`
on the owner thread, which also keeps the mirror's place in its lease
object's running count: counted after the store of RUNNING, uncounted
before the store of any other state (below).

## Lease (DESIGN 11)

`struct dnv_lease` objects (`dnv_mirror_lease.c`), one per lease group and
term, live in a global list for the life of the process; the gate's first
`dnv_mirror_lease_flag` or `dnv_mirror_lease_valid_until` call or the
group's first create or start makes one. Its flag has three values (`DNV_MIRROR_LEASE_*` in
`include/dnv_mirror.h`; DESIGN_ISSUES 20): 0, held and a mirror of the
object is RUNNING; 1, lost, for ever; 2, held but no mirror of the object
is RUNNING, the value of a new object. The running count moves the flag
2 -> 0 and 0 -> 2 by compare-and-swap, under the mutex that guards the list
(the mirrors of one object sit on two owner threads); a loss is an
exchange to 1 without the mutex, so a lost lease stays lost.
`dnv_lease_lost()` means exactly 1: a group that is not serving still takes
creates and starts, and a stopping mirror is not frozen by its own 2.

The lease poller of each mirror (on its owner thread, every
max(lease/16, 10 ms)) checks each healthy leg's `last_contact`: after a
quarter lease without IO it probes (reads the superblock area through the
owner channel); after a whole lease without contact, if the leg can be
excluded it is failed (LEASE), otherwise (last healthy leg, or writer
stuck) the group's lease is lost. The lease is also lost when the writer
has been stuck for a whole lease, when a superblock write has been in
flight for a lease plus a deadline, and when writes have been held
(decided generation above `durable_gen`) for a whole lease (DESIGN_ISSUES
17). A loss sets the flag to 1 and every mirror of the group freezes. A
RUNNING mirror's poller then moves the object's `valid_until` forward to its
healthy legs' newest `last_contact` plus its lease (`dnv_lease_publish`,
`dnv_lease_extend`: compare-and-swap, forward only); `dnv_cs_go_running`
does the same before the mirror enters RUNNING, so that the expiry is set
before the flag can read 0 (DESIGN 11.2, DESIGN_ISSUES 23). A
create or start of a group whose lease is already lost is refused (-EPERM),
at the registry and at every step. The status takes `lease.held` (flag not
1) and `lease.serving` (flag 0) from one read of the flag
(`dnv_lease_status`), and `lease.valid_for_ms` from the expiry.

## Reset from above (DESIGN 5.5)

`reset_io_drain_timeout = SPDK_BDEV_RESET_IO_DRAIN_RECOMMENDED_VALUE`. A
reset that reaches the module waits until `pieces_inflight` is 0 and
completes with success; no leg is reset.
