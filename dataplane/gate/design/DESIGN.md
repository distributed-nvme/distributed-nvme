<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_gate: design

`dnv_gate` is the bdev under each exported namespace. It holds, fails and replays host IO, so that
the stack below a namespace can be closed, swapped or lost while the namespace stays (rows 14 and
27 of [docs/DECISIONS.md](../../docs/DECISIONS.md)); its contract is section 6 of
[mirror/design/CONTRACTS.md](../../mirror/design/CONTRACTS.md). It holds IO in a queue of its own:
SPDK's `spdk_bdev_quiesce` is for the registering module only and has no timeout and no cancel
(2), so IO it held could be neither failed nor counted. This file adds the states, the failure
cases and the SPDK facts.

References: `spdk-26.09/<path>:<line>` is SPDK v26.09 (`0bbb7fe4`); [CITATIONS.md](CITATIONS.md)
quotes each one and `make check-citations` checks them. The fork (`blobstore/spdk/`), the mirror,
the concat and `app/dnv_tgt/` are named by file and function. The CN agent that drives the gate is
dnv's Go agent; its rules are the repository's `doc/llm/cnagent.md`. Section 15 lists the design's
working choices, kept as built (decision row 108).

## 0. In short

One gate per exported namespace, at the top of the stack only. It registers at once with its own
size, block size and UUID, so it exists with no base (a standby's namespace) and keeps the namespace
while its base is closed, swapped or lost. A pass-through (template:
`spdk-26.09/module/bdev/passthru/vbdev_passthru.c`) plus: its own queue of held IO, numbered in
arrival order; a count of IO in flight per channel; holds that always carry a deadline and an
action; an age cap of 20 s on every held IO; modes that fail IO with a chosen NVMe status; the lease
flag and the lease's expiry, read on every IO and again when it comes back from the base; a hold on
base errors; a reset that empties the queue. No `spdk_bdev_quiesce`. Reservations are not built
(10).

## 1. Contract

1. **Create** registers the bdev at once: name, UUID, block count, block size (4096 by default;
   volumes expose 4096-byte blocks, row 25). A base is optional.
2. **IO types are fixed at registration** (`spdk-26.09/lib/bdev/bdev.c:8539-8542`): read, write,
   unmap, Write Zeroes, reset. They never depend on the base (passthru asks its base,
   `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:365-370`). No flush: the target answers a flush
   itself when the bdev lacks it (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:705-713`). Hosts get Unmap and
   Write Zeroes only if every namespace bdev of the subsystem has them
   (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:53-62`), so the gate always has them. No abort (15, point 10).
3. **No write cache** (`write_cache` 0, `spdk-26.09/include/spdk/bdev_module.h:441`). The target sets
   the Volatile Write Cache bit if any namespace bdev reports one, and recomputes it only while no
   controller is connected (`spdk-26.09/lib/nvmf/subsystem.c:2216-2236`,
   `spdk-26.09/lib/nvmf/subsystem.c:2769-2770`; CONTRACTS 6 item 2).
4. **Attach** opens and claims a base by name and refuses one that is smaller, has another block
   size, metadata or DIF, reports a volatile write cache, lacks a native IO type it needs, or is a
   gate (6).
5. **Suspend(deadline, action)** stops admitting IO and queues it, waits until the IO in flight on
   every channel has ended, then closes the base, which releases the claim. The action at the
   deadline is "resume on the old base" or "fail the queue with a given NVMe status". A suspend
   without both is refused.
6. **Resume(base)** attaches the same or another base, with attach's checks, and replays the queue
   in arrival order (5.3).
7. **Modes**: `pass`; `fail_all` with a given status type and code; `fail_writes` (0/0x06 unless
   given). The status reaches the host unchanged, because the gate is the namespace's bdev: the
   target copies it into the completion (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:95-101`). No module can
   set DNR (same lines). A gate with no base fails every IO with ANA Inaccessible, whatever the mode.
8. **Lease**: an optional lease group and term. The flag of `dnv_mirror_lease_flag()` and the
   expiry of `dnv_mirror_lease_valid_until()` (`mirror/module/include/dnv_mirror.h`) are read on
   every IO; once the lease is lost, IO completes with ANA Inaccessible (CONTRACTS 6 item 1). While
   the lease is held but no mirror of the group runs on the node (not serving), and once the
   lease's expiry has come, IO bound for the base completes with ANA Inaccessible too, and IO that
   queues waits for its replay (4). An IO that comes back from the base with success completes with
   success only while the flag reads 0 and the expiry is ahead (4).
9. **Hold on error** (row 27), on by default: a base error other than no-space holds the gate with a
   deadline (10 s by default); the failed IO and later IO are queued and the status says why.
   Resume replays them. At the deadline the queue fails with a path status (ANA Inaccessible by
   default). Capacity Exceeded, the stack's no-space status, always passes through.
10. **Reset** is completed by the gate and fails what is queued; it is never passed down (an lvol
    fails every reset: fork, `vbdev_lvol.c`, `lvol_reset()`).
11. **Bounds**: suspend deadlines 1 to 20000 ms; hold-on-error deadlines 1 to 19000 ms; every held IO
    fails with ANA Inaccessible 20 s after it reached the gate, whatever holds follow (5.4); a queue
    limit (5.7). A status RPC (8).

## 2. SPDK facts the design rests on

- A module may hold a bdev IO as long as it likes: the layer times IO out only for a descriptor that
  asked (`spdk-26.09/include/spdk/bdev.h:780-781`), and nothing in `lib/nvmf` asks. A held IO counts
  as outstanding in the layer (`spdk-26.09/lib/bdev/bdev.c:3000-3003`). The layer destroys a bdev
  channel only with no IO outstanding (it asserts so, `spdk-26.09/lib/bdev/bdev.c:4356`) and releases
  the module's channel there (`spdk-26.09/lib/bdev/bdev.c:4347`), whose destroy callback runs later
  (`spdk-26.09/include/spdk/thread.h:720-730`). So held IO can never be completed from a channel's
  destroy callback: the gate fails them before it lets anything go (5.5).
- An IO completes on the thread that submitted it (`spdk-26.09/lib/bdev/bdev.c:8009`). A base IO
  completed with NOMEM is requeued by the base's layer and never reaches the gate's callback
  (`spdk-26.09/lib/bdev/bdev.c:8180-8184`); a reset may not be completed with NOMEM
  (`spdk-26.09/include/spdk/bdev_module.h:384-389`). A base submit that returns -ENOMEM is retried
  with `spdk_bdev_queue_io_wait`, called at once (`spdk-26.09/include/spdk/bdev.h:2283-2284`,
  `spdk-26.09/include/spdk/bdev.h:2297-2298`; passthru
  `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:212`).
- Statuses: `spdk_bdev_io_complete_nvme_status` (`spdk-26.09/lib/bdev/bdev.c:8297-8322`); a base's
  status is copied with `spdk_bdev_io_complete_base_io_status` (`spdk-26.09/lib/bdev/bdev.c:8416-8453`,
  passthru `spdk-26.09/module/bdev/passthru/vbdev_passthru.c:147-164`), and read as an NVMe status,
  FAILED being Internal Device Error and ABORTED Aborted By Request
  (`spdk-26.09/lib/bdev/bdev.c:8345-8357`), or as an AIO errno (`spdk-26.09/lib/bdev/bdev.c:8283-8294`).
  Codes: types (`spdk-26.09/include/spdk/nvme_spec.h:1596-1603`), Internal Device Error and Aborted
  By Request (`spdk-26.09/include/spdk/nvme_spec.h:1615-1616`), Capacity Exceeded
  (`spdk-26.09/include/spdk/nvme_spec.h:1651`), path statuses
  (`spdk-26.09/include/spdk/nvme_spec.h:1747-1756`). The fork's lvol turns a full store into Capacity
  Exceeded and every other error but -ENOMEM into FAILED (fork, `vbdev_lvol.c`, `lvol_op_comp()`).
- The target fails IO itself in an inaccessible ANA state, before the bdev
  (`spdk-26.09/lib/nvmf/ctrlr.c:5240-5248`, `spdk-26.09/lib/nvmf/ctrlr.c:4220-4232`).
- Reset: the layer freezes every channel and aborts its own queued IO
  (`spdk-26.09/lib/bdev/bdev.c:7192-7212`, `spdk-26.09/lib/bdev/bdev.c:4711-4730`), sends the reset at
  once when `reset_io_drain_timeout` is 0 (`spdk-26.09/lib/bdev/bdev.c:7172-7180`,
  `spdk-26.09/include/spdk/bdev_module.h:662-679`), aborts new IO until the module completes it
  (`spdk-26.09/lib/bdev/bdev.c:3745-3746`, `spdk-26.09/lib/bdev/bdev.c:8160-8165`), and does not ask
  whether the bdev supports reset (`spdk-26.09/lib/bdev/bdev.c:7280-7299`). The target resets every
  namespace bdev when a host's controller reset or shutdown has not finished after 10 s
  (`spdk-26.09/lib/nvmf/ctrlr.c:1276-1305`, `spdk-26.09/lib/nvmf/nvmf_internal.h:54`).
- Without the ABORT type, `spdk_bdev_abort` returns -ENOTSUP (`spdk-26.09/lib/bdev/bdev.c:7832-7834`)
  and the host's Abort is answered "not aborted" (`spdk-26.09/lib/nvmf/ctrlr_bdev.c:1058-1065`, preset
  at `spdk-26.09/lib/nvmf/ctrlr.c:4169`).
- `spdk_bdev_quiesce` is for the registering module only and has no timeout or cancel
  (`spdk-26.09/lib/bdev/bdev.c:11189-11192`, `spdk-26.09/include/spdk/bdev_module.h:1899-1916`).
- Claims (`spdk-26.09/include/spdk/bdev_module.h:173-203`): a claim taken on a descriptor is released
  when it closes (`spdk-26.09/include/spdk/bdev_module.h:239-258`, `spdk-26.09/lib/bdev/bdev.c:9375-9377`);
  `READ_MANY_WRITE_ONE` lets claimless readers open (`spdk-26.09/include/spdk/bdev_module.h:186-187`);
  a claim of another type is refused (`spdk-26.09/lib/bdev/bdev.c:9827-9832`), and a
  `READ_MANY_WRITE_ONE` claim also while the bdev has another descriptor open for writing
  (`spdk-26.09/lib/bdev/bdev.c:9663-9678`), such as dnvtest's cached write descriptor. A claimed bdev
  refuses a new writer (`spdk-26.09/lib/bdev/bdev.c:8949-8952`). Close on the opening thread
  (`spdk-26.09/include/spdk/bdev.h:574-579`, `spdk-26.09/lib/bdev/bdev.c:9419`); REMOVE arrives there
  and the owner must close (`spdk-26.09/include/spdk/bdev.h:510-514`).
- `spdk_for_each_channel` visits channels one at a time and runs its completion on the starting
  thread (`spdk-26.09/include/spdk/thread.h:783-799`); a non-zero status ends the walk
  (`spdk-26.09/include/spdk/thread.h:838-844`); a thread's channel is looked up when the walk
  reaches it, and the next thread is chosen then (`spdk-26.09/lib/thread/thread.c:2655-2673`,
  `spdk-26.09/lib/thread/thread.c:2751-2770`). A channel is put on its own thread
  (`spdk-26.09/include/spdk/thread.h:720-730`); getting a channel where one exists returns it with
  one more reference (`spdk-26.09/include/spdk/thread.h:705-718`).
- Pools: 65535 bdev IOs (`spdk-26.09/lib/bdev/bdev.c:42`); iobuf 8192 small and 1024 large buffers
  (`spdk-26.09/lib/thread/iobuf.c:14-15`), 4 KiB aligned (`spdk-26.09/lib/thread/iobuf.c:16`), from
  which the target takes data buffers (`spdk-26.09/lib/nvmf/transport.c:932`); TCP allows 128 queues
  of 128 per controller (`spdk-26.09/lib/nvmf/tcp.c:41-43`).
- Target pauses: removing a namespace needs a paused subsystem
  (`spdk-26.09/lib/nvmf/subsystem.c:2247-2250`), and a pause for a namespace waits for its IO
  (`spdk-26.09/lib/nvmf/nvmf.c:2079-2101`, `spdk-26.09/lib/nvmf/nvmf.c:2146-2152`). The listener-ANA
  RPC pauses with nsid 0 (`spdk-26.09/lib/nvmf/nvmf_rpc.c:1136-1137`,
  `spdk-26.09/lib/nvmf/subsystem.c:4565-4566`), which marks no namespace, so a hold does not block it.

## 3. Objects and threads

- **The gate** lives on the gate thread, the app thread (`spdk-26.09/include/spdk/thread.h:243`),
  where RPCs run. Only it changes the state (5), opens and closes bases and runs the gate poller
  (5.4). Besides geometry, state, mode, base, hold, options, lease and counters it keeps a
  **published** record under an `spdk_spinlock` (`spdk-26.09/include/spdk/thread.h:1057-1071`), which
  a new channel copies: base descriptor, `admit` (`PASS` or `QUEUE`), mode, the pointers to the
  lease flag and to the lease's expiry, `hold_ok`, `end_status` (4), and the generation of the
  last resume's R1, which a channel takes at its create only (5.2). Atomics shared by all
  threads: `next_seq`, `queued`, the drain count (5.1).
- **A channel** (one per thread that has the gate open: the target's poll groups, the app thread) is
  touched only on its own thread. It holds copies of the published fields; `base_ch` (NULL without a
  base); `inflight`, the IO at the base, including a FIFO `retry` of IO that wait for an
  `spdk_bdev_io` after -ENOMEM (one wait entry per channel; while `retry` is not empty, later base
  submits of the channel go behind it; it is never failed, as a wait entry cannot be cancelled); a
  `draining` mark (5.1); a FIFO `queue` and a `replay` list of held IO; the age poller (5.4);
  counters. It is created like passthru's (`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:440-445`),
  from the published record. Its destroy callback finds `queue`, `replay` and `retry` empty (2): it
  asserts and logs, and completes nothing.
- **Per IO** (`get_ctx_size`, `spdk-26.09/include/spdk/bdev_module.h:101`): `seq`, the arrival tick
  (`spdk_get_ticks`, `spdk-26.09/include/spdk/env.h:620`), a list link, the wait entry. Far smaller
  than the mirror's, as section 9 of the folder's README asks.
- **Publish, then walk.** A change that channels must see is written to the published record first,
  then pushed with `spdk_for_each_channel`; the RPC answers in the walk's completion. A channel that
  exists when the walk starts is visited; one created later reads the new value at create
  (`spdk-26.09/lib/thread/thread.c:2655-2673`). So "set_mode returned" means that no channel admits
  under the old mode.
- **Sequence.** An IO that enters a queue takes `seq = next_seq++` (atomic, on the slow path only).
  Held IO were all outstanding at the host at once, so their order means nothing to the host; the
  gate keeps it anyway, so that a replay is deterministic and testable (5.3).

## 4. The IO path (on the channel's thread)

The lease flag (1.8) has three values (issue 20 of the mirror's
[DESIGN_ISSUES.md](../../mirror/docs/DESIGN_ISSUES.md)): 0, held and serving (a mirror of the lease
group and term runs on this node); 1, lost, for ever; 2, held but not serving (no mirror of the
group and term runs here). The gate reads any other value as lost. The lease also has an expiry,
`valid_until`, a tick of `spdk_get_ticks()` that only moves forward: the send time of the newest
successful leg IO of the group's running mirrors plus their lease (the mirror's DESIGN.md 11.2 and
issue 23). With the flag at 0 the gate compares the clock with it, inline, when it passes an IO to
its base and when the IO comes back; it does not wait for the mirror's lease check to set the flag.
Each check reads the flag once and compares it with 0, and with 0 reads the expiry and the clock:
one more atomic read, of the flag's cache line, and a clock read. With 2 the gate never completes an
IO with success: it fails an IO bound for the base, as with no base, keeps an IO that queues for its
replay, and fails with 3/0x02 a success that comes back from the base. The expiry is not a loss: it
fails IO bound for the base, as 2 does, and IO that comes back from the base, a success or an error,
and leaves queued IO to its replay; it may move on again. So nothing completes with success at the
gate once the lease ended or the flag left 0, also not an IO that was below the gate then (one that
needs no leg IO, waiting in the store). A freeze by name of the group's only running mirror also
leaves the flag at 2, so the gate fails IO bound for the base at once rather than holding it on the
mirror's error (open_questions.md A4).

A reset goes to 5.6. Every other IO records its arrival tick, then is admitted in this order:

1. The lease. Lost (1): complete 3/0x02 (ANA Inaccessible). Not serving (2), or 0 with the expiry
   come (now >= `valid_until`): an IO that does not queue (step 4) completes 3/0x02, as with no
   base (step 2); one that queues goes on to steps 3 and 4, and its replay admits it again.
2. No base: an IO that does not queue (step 4), on a channel with no `base_ch` or whose base
   drains (`no_base`, `releasing`), completes 3/0x02 whatever the mode (1.7; 15, point 7).
3. The mode fails it (`fail_all`: every IO; `fail_writes`: write, unmap, Write Zeroes): complete
   with the mode's status. The mode comes before the queue, so that nothing queues in a demote
   (15, point 4).
4. `admit == QUEUE`, or the channel holds IO of its own (base completion, step 5): queue it with a
   new `seq`, or, over the limit, complete it with the hold's fail status (5.7).
5. Submit to the base (`inflight++`). -ENOMEM puts it in `retry`, and an IO leaving `retry` checks
   steps 1 to 3 again, as an IO bound for the base (not serving fails it). Any other submit error is
   handled as a base error.

Base completion (`inflight--`, then the drain check of 5.1): a success completes with success
while the flag reads 0 and the expiry is ahead, else with 3/0x02 (lost, not serving, or the expiry
come). No-space (0/0x81 Capacity Exceeded, or an AIO error -ENOSPC) completes with the base's
status. Any other error, in this order:

1. Lease lost (1), or 0 with the expiry come: 3/0x02. Not serving (2) does not fail it here: steps
   2 to 5 apply as usual, so a hold queues it and its replay checks the flag again.
2. The mode fails it: the mode's status.
3. Hold-on-error off: the base's status, unchanged.
4. `hold_ok` clear: `end_status`.
5. Otherwise the IO is queued with a new `seq` (it keeps its arrival tick), and the channel holds
   every later IO behind it at once (its own hold, step 4) until its held IO are gone; it sends
   "hold" to the gate thread (5.2). An IO over the queue limit completes at once (5.7) and gives
   the channel no hold of its own, since nothing held there would end it; the message goes
   anyway. A walk that finds nothing held on a channel clears its own hold too.

`hold_ok` says that a base error may start or join a hold. Attach and resume set it; every release
(5.5) clears it, in the walk that fails the queue, and sets `end_status` to that release's status.
So an IO that fails at the base after a release never queues: a queue there would have no deadline
and no poller, and its channel would hold every later IO for ever. For the same reason a "hold"
message is never dropped while the IO it reports may stay queued (5.2). A replayed IO is admitted
again (steps 1, 2, 3 and 5): the lease and the mode of the moment of replay apply. It is bound for
the base, so a flag of 2, or of 0 with the expiry come, fails it with 3/0x02, and a flag of 0 with
the expiry ahead lets it through.

## 5. States

| State | Base | Channels | Left by |
|---|---|---|---|
| `no_base` | none | PASS; IO fails 3/0x02 (4, step 2) | attach, delete |
| `active` | open, claimed | PASS | suspend, a hold (5.2), REMOVE, delete |
| `held` | open; IO in flight runs on | QUEUE | resume, suspend, deadline, REMOVE, delete |
| `suspending` | open, draining | QUEUE | drain done (`suspended`), deadline, delete |
| `suspended` | closed | QUEUE | resume, deadline, delete |
| `resuming` | the new base open; a different old one draining | QUEUE until R3 (5.3) | R3 (`active`); a deadline while the old base drains |
| `releasing` | open, draining | PASS, no `base_ch` | drain done (`no_base`) |

Delete runs a release and then the unregister; the status shows `deleting` meanwhile. One
transition at a time: in `suspending`, `resuming` and `releasing`, suspend, resume and attach get
-EBUSY; delete and shutdown take over a running drain and wait for a running `resuming` (bounded by
its deadline, 5.4). A suspend in `held` replaces the hold's deadline and action. `get`,
`set_options`, `set_mode` and `set_lease` are always allowed; `set_mode` also completes the held IO
that the new mode fails, in its walk (15, point 4).

### 5.1 Suspend and drain

From `active` or `held`. Check the deadline (1 to 20000 ms) and the action (a fail action needs a
status other than success); record them; state `suspending`; publish `base = NULL` and `admit =
QUEUE`. One walk: each channel sets QUEUE and `draining`; a channel with `inflight == 0` puts
`base_ch` at once, one with IO at the base adds 1 to the drain count and puts `base_ch` when its
last IO ends, then sends "drained" to the gate thread. The walk never waits on a channel, so the
drains overlap. The count starts at 1 for the walk itself, which the walk's completion drops. When
the count reaches 0, on the gate thread, the gate closes the base (the claim goes with it), the
state becomes `suspended` and the suspend RPC answers. Each drain has a number, and a "drained"
message of an earlier drain is ignored (5.4). `#ifdef DNV_MUTANT_GATE_EARLY_RELEASE` puts and closes
without waiting.

### 5.2 Hold on error

A "hold" message from a channel, in `active`: state `held`, reason `error` with the first error's
status, type and range; deadline now + `hold_deadline_ms`; action fail 3/`hold_sc`; a walk sets
QUEUE on every channel; the gate poller runs. The base stays open and the IO in flight runs on:
its failures queue too, its successes complete.

During `resuming` the message is kept and acted on when the resume ends, if the IO failed after the
resume's R1 visited its channel (one that failed before is in the replay already), or on a channel
created after R1 started (R1 never collects its queue); a replayed IO mostly fails after R3 has
visited its channel, so the mark is the resume's R1, not R3. To tell them apart, R1 publishes a new
generation when it starts (3); R1's visit sets it on a channel, a channel created later copies it at
its create, and no other walk touches it, so a channel that another walk visits before R1 does
still reports the old one. A message carries its channel's generation and counts only if R1 has
started and the generation is the new one. So the IO in flight at an old base that fail during its
drain (a resume onto another base) or during a call-off (5.4), before R1 starts, start no hold after
the resume: R1 collects them with the rest.

During an attach's walk the message is kept too and acted on when the walk ends: the walk gives the
channels their base one by one, and an IO it let through may fail before it ends. In any other state
it only updates the counters and the first error.
`#ifdef DNV_MUTANT_GATE_ERROR_UP` passes the error up instead of queueing it.

### 5.3 Resume and replay

From `held` or `suspended`. Every resume also ends a mode that a hold-on-error deadline set (5.4);
in `active` after such a deadline that is all it does, and it takes no other base. The base is the
one given, or the old one (a `suspended` gate reopens it by name and requires the same UUID). A new
base goes through attach's checks (6) first, the mode included, as the resume will leave it (a
read-only base needs `fail_writes` or `fail_all` after R1 has ended a hold deadline's `fail_all`;
15, point 15): on refusal the RPC fails and the gate stays as it was, with its queue, its old base
and its deadline (`#ifdef DNV_MUTANT_GATE_NO_GEOMETRY` skips the geometry checks). Only then, if a
`held` gate gets a different base, is the old base drained and closed as in 5.1; the new one is
already open and claimed. Then:

- R0, if the base was closed or changed: publish it; a walk gives each channel its `base_ch`.
- R1 collect: R1 publishes a new generation (5.2); a walk sets it on each channel, moves the
  channel's `queue` to its `replay` list and copies its `seq` values
  into a gate array (walk calls never overlap, `spdk-26.09/include/spdk/thread.h:783-799`). It takes
  one more reference on each channel that has IO to replay (`spdk_get_io_channel` on its thread,
  `spdk-26.09/include/spdk/thread.h:705-718`), so that the channel stays while runs are sent to it.
- R2 dispatch: the gate sorts the array by `seq` into runs (consecutive `seq` on one channel) and
  sends one run at a time to its channel's thread, which re-admits (4) its `replay` IO up to the
  run's last `seq` and acks once each of them is at the base or completed (an IO waiting for memory
  delays the ack). The next run goes after the ack. So the base receives the held IO strictly in
  arrival order, at two thread messages per run. An IO the run no longer finds (failed by a reset or
  by the age cap) is skipped.
- R3 flip: a walk; each channel re-admits what queued since R1, in order, sets PASS and drops R1's
  reference.

State `active`; the RPC answers with the count replayed. IO arriving during the replay keeps its
order per channel only (15, point 5). `#ifdef DNV_MUTANT_GATE_REPLAY_UNORDERED` makes R1 take each
queue last-first.

### 5.4 Deadlines and the age cap

While a hold exists (`held`, `suspending`, `suspended`, and `resuming` while it drains an old base),
the gate poller runs on the gate thread every 10 ms. It acts on the gate's state, so that no
deadline depends on a message that must reach a channel, and it is the only thing that fires
actions (`#ifdef DNV_MUTANT_GATE_NO_DEADLINE` never fires them). At the deadline:

| State | Action resume | Action fail(s) |
|---|---|---|
| `suspending` | call the drain off: publish the base; a walk clears `draining` and gives `base_ch` back where it was put (the descriptor is still open); R1-R3; the suspend RPC answers -ETIMEDOUT (a removed base: release with 3/0x02, 15 point 14) | release with s (5.5): the queue fails with s, the drain goes on, then `no_base`; the suspend RPC answers -ETIMEDOUT |
| `suspended` | reopen the old base (by name, same UUID, attach's checks), R0-R3; if that fails, release with 3/0x02 | release with s |
| `held` | - | a walk fails the queue with 3/`hold_sc` and sets PASS; mode `fail_all(3/hold_sc)`, marked as set by the deadline; base kept; `active` until `set_mode` or `resume` (15, points 3 and 13) |
| `resuming`, draining a different old base | the resume fails with -ETIMEDOUT: the new base is closed, the old one's drain called off as above, and the `held` row applies | |

**The age cap.** Every held IO keeps its arrival tick (4). A channel that holds IO runs an age
poller on its thread, every 100 ms, which fails with 3/0x02 each IO of its `queue` and `replay` that
reached the gate 20 s ago or more, whatever holds came after: a suspend during a hold, a hold again
after a replayed IO failed again, a REMOVE. So the host, whose IO timeout is 30 s (row 27), never
times out an IO the gate holds, and an IO left in the gate by a host connection that went away
waits 20 s at most (15, point 6).

The gate poller also reads the lease flag: once the lease is lost (1), a walk fails every held IO
with 3/0x02 at once. It walks once; `set_lease` arms it again. The state stays; the agent demotes
(9). Not serving (2) starts no walk: the held IO stay queued, bounded by the hold's deadline and the
age cap, and the replay checks each again (4).

### 5.5 Release, base removal, delete, shutdown

- **Release(s)** is the internal step behind a fail action, a REMOVE without hold-on-error, delete
  and shutdown: publish `base = NULL`, `hold_ok` clear and `end_status = s`; one walk sets PASS,
  fails each channel's `queue` and `replay` with s and starts the drain of 5.1 (or lets a running
  one go on); state `releasing`; when the drain count reaches 0, close; `no_base`. With the base
  closed already (`suspended`) there is nothing to drain. IO arriving meanwhile gets 3/0x02 (4,
  step 2).
  There is no detach RPC: the agent releases a base with `set_mode fail_all`, then a suspend with a
  fail action (9; 15, point 4).
- **REMOVE** of the base (on the gate thread, 2): in `active` or `held`, with hold-on-error, a
  suspend with reason `base_removed`, deadline `hold_deadline_ms` and action fail 3/`hold_sc`;
  without, a release with 3/0x02. In `suspending` and `releasing` the drain already leads to the
  close. During `resuming` it is acted on when the resume ends (a REMOVE of an old base being drained
  needs nothing). Either way the descriptor is closed once drained, so the base's unregister can end.
- **Delete** is refused with -EBUSY while the gate is claimed, that is while it is a namespace (15,
  point 12; the check is a write open of the gate, which a claimed bdev refuses, 2). Otherwise:
  release with 3/0x02 (a suspend still waiting for its drain is answered -ECANCELED), then
  `spdk_bdev_unregister`; destruct returns 1 and unregisters the
  io_device; its callback frees and calls `spdk_bdev_destruct_done`; the RPC answers then. The queue
  is failed before the unregister, so that openers with IO held in the gate can close. A destruct
  that the bdev layer starts by itself (at shutdown it unregisters every unclaimed bdev) runs the
  same release first.
- **Shutdown**: `dnv_gate_rpc_shutdown()`, in the public header `module/include/dnv_gate.h`, runs on
  the app thread from `dnv_tgt`'s shutdown callback before `spdk_app_stop()`, declared weak there as
  `dnv_mirror_rpc_shutdown()` is (`app/dnv_tgt/dnv_tgt.c`, `dnv_tgt_shutdown()`). It answers every
  gate RPC still waiting (a suspend on a drain, a resume, a walk) with -ESHUTDOWN while the RPC
  server exists, refuses later ones, and releases every gate with 3/0x02 (after a running
  `resuming`), so that the target's shutdown, which waits for the namespaces' IO, does not wait for
  a deadline. The bases close when their drains end; destruct does the rest.

### 5.6 Reset

`reset_io_drain_timeout` stays 0, so a reset reaches the gate at once, even while IO is held. The
channel sends it to the gate thread; a walk fails every channel's `queue` and `replay` with ABORTED
(the layer's own convention); then the reset completes with success on its own thread. It does not
wait for IO at the base, which is bounded below (the mirror's leg deadline). The state stays: a hold
goes on with an empty queue, and R2's remaining runs find nothing. So a host's controller reset
during a hold releases the queue after the target's 10 s if the host's admin queue is still
connected then (2); otherwise the deadline or the age cap does.

### 5.7 Queue limit and memory

`queued` counts the gate's held IO (limit 1024 by default, 1 to 65535). An IO that would exceed it
completes at once with the hold's fail status (the suspend's s when its action is fail, else
3/`hold_sc`) and counts in `overflowed`; it is never handed back with NOMEM (15, point 2). A held IO
keeps its bdev IO and its data buffer, reads too, since the target takes the buffer before it
submits. IO of 128 KiB take large iobuf buffers, of which a process has 1024 by default (2), as many
as the default limit. A lab case that sizes the pools for the gates' limits passes
`iobuf_set_options` at start-up (the lab's `--cn-iobuf-large` and `--cn-iobuf-small`); otherwise a
CN keeps SPDK's pools. What a held busy volume does to the pools of the other volumes is not
measured ([open_questions.md](../../open_questions.md) C2).

## 6. Attach checks and claims

Open on the gate thread with an event callback, then check: block size equal to the gate's; no
metadata and no DIF; at least the gate's block count (a larger base is fine: the gate exposes its
own size); no volatile write cache (`spdk_bdev_has_write_cache`, `spdk-26.09/include/spdk/bdev.h:928`;
15, point 11); the native types in the base's registered bitmap
(`spdk-26.09/include/spdk/bdev_module.h:450`): read, write, unmap and Write Zeroes for a read-write
attach, read for a read-only one, because the public check says yes to Write Zeroes for any bdev that
writes and the base's layer would emulate it with writes (`spdk-26.09/lib/bdev/bdev.c:4133-4140`,
`spdk-26.09/lib/bdev/bdev.c:6923-6937`); not a `dnv_gate` (a gate over a gate could loop). A
read-write attach claims `READ_MANY_WRITE_ONE` (claim name `dnv_gate`); the close releases it.

A read-only attach (`read_only`) opens read-only and takes no claim: the transfer gate reads the
origin's stripe while the origin's parked gate keeps its claim (9; 2). It requires mode
`fail_writes` or `fail_all` (for a resume, the mode the resume ends with, 5.3), and `set_mode pass`
is refused while the base is read-only; a write or Write Zeroes on a read-only descriptor would
fail with -EBADF anyway (`spdk-26.09/lib/bdev/bdev.c:6290-6292`,
`spdk-26.09/lib/bdev/bdev.c:6894-6896`).

No buffer alignment is declared (`required_alignment` 0): it is fixed at registration, before any
base. The target takes data buffers from iobuf, whose buffers are 4 KiB aligned (2); below the gate
the lane's AIO legs bounce others themselves (concat DESIGN 7).

## 7. Statuses

| Case | Status (sct/sc) |
|---|---|
| no base; lease lost; lease not serving or its expiry come, an IO bound for the base or a success back from it (4); age cap | 3/0x02 ANA Inaccessible |
| `fail_all(s)` | s, as given (any but success) |
| `fail_writes`: write, unmap, Write Zeroes | as given; 0/0x06 Internal Device Error by default |
| suspend action fail(s): the queue at the deadline | s |
| hold-on-error deadline; REMOVE with hold-on-error, at its deadline | 3/`hold_sc`, 0x02 by default |
| over the queue limit | the hold's fail status (5.7) |
| base error after a release (`hold_ok` clear) | that release's status |
| delete, REMOVE without hold-on-error, shutdown: the queue | 3/0x02 |
| reset: the queue | ABORTED, 0/0x07 at the host |
| base error, hold-on-error off | the base's status, unchanged |
| base no-space (0/0x81; AIO -ENOSPC) | unchanged, always |
| host Abort | "not aborted" (2) |

## 8. RPCs

Runtime calls registered with `SPDK_RPC_REGISTER` (`spdk-26.09/include/spdk/rpc.h:118-121`), named
`rpc_dnv_gate_*` and decoded by the module, as the mirror's are. Errors: -EINVAL (parameters,
geometry, a call the state does not allow), -ENODEV (no such gate or base), -EEXIST, -EPERM (claim),
-EBUSY (a transition runs; delete while claimed), -ETIMEDOUT (5.4), -ECANCELED and -ESHUTDOWN
(5.5), -ENOTSUP (`set_lease` in a build without the mirror, 14).

1. `dnv_gate_create` `{"name":"g-v1","uuid":"…","num_blocks":262144,"block_size":4096,"base":"v1",
   "hold_on_error":true,"hold_deadline_ms":10000,"hold_sc":2,"queue_limit":1024,
   "lease_group":"pool1","lease_term":7}`; only `name` and `num_blocks` are required; `base`
   attaches read-write; the UUID is generated if not given; `lease_group` and `lease_term` go
   together, as in `set_lease` → `"g-v1"`.
2. `dnv_gate_delete` `{"name"}` → `true`, after destruct.
3. `dnv_gate_attach` `{"name","base","read_only"?}`, from `no_base` → `true`.
4. `dnv_gate_suspend` `{"name","deadline_ms":10000,"action":"resume"}` or
   `{"name","deadline_ms":5000,"action":"fail","nvme_sct":3,"nvme_sc":2}` → `{"queued":n,"drain_ms":t}`
   once the base is closed.
5. `dnv_gate_resume` `{"name","base"?,"read_only"?}` → `{"replayed":n}`.
6. `dnv_gate_set_mode` `{"name","mode":"pass"|"fail_all"|"fail_writes","nvme_sct"?,"nvme_sc"?}`
   (a status is required for `fail_all`) → `true` once every channel has it.
7. `dnv_gate_set_lease` `{"name","lease_group","lease_term"}` or `{"name","clear":true}` →
   `{"lost":bool}`.
8. `dnv_gate_set_options` `{"name","hold_on_error"?,"hold_deadline_ms"?,"hold_sc"?,"queue_limit"?}` →
   `true`; for later holds.
9. `dnv_gate_get` `{"name"?}` → a list of:

```json
{"name":"g-v1","uuid":"…","block_size":4096,"num_blocks":262144,"state":"held",
 "mode":{"mode":"pass","by":"rpc"},"base":{"name":"v1","uuid":"…","read_only":false},
 "queued":37,"in_flight":5,"queue_limit":1024,
 "hold":{"reason":"error","since_ms":1200,"deadline_in_ms":8800,"action":"fail","nvme_sct":3,
         "nvme_sc":2,"error":{"nvme_sct":0,"nvme_sc":6,"io_type":"write","offset_blocks":4096,
         "num_blocks":8,"count":3}},
 "hold_on_error":{"enabled":true,"deadline_ms":10000,"sc":2},
 "lease":{"group":"pool1","term":7,"lost":false},
 "counters":{"suspends":4,"holds":1,"replayed":912,"failed_deadline":0,"failed_age":0,
             "failed_reset":0,"overflowed":0}}
```

`in_flight` is summed by a walk, so the answer is asynchronous (null for a gate whose delete has
unregistered its io_device, which no walk may reach); `hold` is null without a hold; the
mode's `by` is `rpc` or `hold_deadline`. Nothing goes into the saved configuration, as with the
mirror. The implementation adds a few fields for diagnosis: `attaching` (an attach's walk runs),
`removed` in a base (REMOVE seen), `old_base` (the base a resume drains), `closed_base` (the base a
suspended gate closed and a resume reopens), and the counters `failed_lease` and `failed_release`.
`bdev_get_bdevs` shows the same object with `in_flight` null. `lost`, in the status's `lease` and in
the answer of `set_lease`, is true for a lost lease (flag 1) only: a lease that is not serving reads
false, and the gate's status says nothing more of it (the mirror's status has `lease.serving`).

## 9. How the CN agent uses it

The calls of the CN agent, by procedure; why each procedure runs so is the agent's (the repository's
`doc/llm/cnagent.md`, CN49 to CN57).

- **Primary bring-up or takeover:** `create` with the pool's hold and the queue limit (or the
  standby's gate is already there), `set_lease` {pool, term}, `attach` {the volume's stripe, or its
  lvol with one slice}; the listener goes ANA optimized one lease and the pool's margin after the
  new primary's own receipt of the last fence confirmation (`lease_waited`), or at once when every
  leg of the pool is confirmed at the term and every mirror of the pool runs under it with
  `clean_start` true (`lease_skipped`, a planned handover; the CN agent's serve step,
  `agent/cnagent/serve.go`, decision rows 139 and 150). The old primary stopped its mirrors in
  order, which it does only under a term it served (decision row 151); with none of them running
  its flag reads 2, so its gates fail what would reach its store whatever its agent does (4; the
  mirror's [DESIGN_ISSUES.md](../../mirror/docs/DESIGN_ISSUES.md) 20 says what that evidence
  shows). Between `set_lease` and the start of the first mirror the flag reads 2 too, which changes
  nothing: the gate has no base yet.
- **Standby:** `create` without base and without lease, with the primary's UUID and size (a Linux
  host turns off a path whose size differs from the other paths'); the listener is inaccessible.
- **Planned handover**, on the old primary (decision row 153). The hold: the listener stays
  optimized; per gate `suspend` {20000, fail 3/0x02}, the gate's longest deadline, which queues new
  IO, drains the IO in flight and closes the base, its mode unchanged; then the store unloads clean
  and the rest of the stack goes. The flip, once the new primary serves: the listener goes ANA
  inaccessible, then per gate `set_mode fail_all` 3/0x02, which fails the queue at once, so that the
  hosts retry on the new path; the gate ends with no base at its suspend's deadline. No moment has
  every path inaccessible.
- **Deposed primary:** `dnv_mirror_freeze` {lease_group, term} sets the flag to 1 (mirror,
  `dnv_mirror_core.c`, `dnv_api_freeze()`), and gates fail IO from the next IO on; then the listener
  inaccessible and per gate the release: `set_mode fail_all` 3/0x02, then `suspend` {deadline, fail
  3/0x02}, which drains the IO in flight and closes the base while nothing queues, since the mode
  fails new IO; the gate fails IO with ANA Inaccessible from then on (by its mode, then as
  `no_base`). Then `bdev_lvol_unload_lvstore` with `abandon`. A standby's request with no release
  releases its gates the same way.
- **Park:** listener ANA inaccessible, `set_mode fail_all` 3/0x02; the CN agent then drains the
  writes in flight with `suspend` {10000, resume} and `resume` {} before it reports the park
  (`agent/cnagent/gates.go`); unpark in reverse.
- **Read-only level:** `set_mode fail_writes`.
- **Snapshot barrier:** `suspend` {10000, resume} on every gate that reads the origin; per slice a
  snapshot; `resume` {}; then per slice the clone of the hidden snapshot.
- **Repoint** (a namespace moved to another volume): `suspend` {10000, resume}, which drains the old
  base and queues new IO, then `resume` onto the new base, which replays the queue there.
- **Transfer:** park the origin, or use a snapshot volume; then a second gate on the origin's
  stripe: `create`, `set_mode fail_writes`, `attach` {read_only}, in this order (6), exported in a
  second subsystem.
- **Hold on error:** each pass reads `dnv_gate_get`; a gate `held` on its base is resumed (`resume`
  {}), which replays its queue; one whose base keeps failing holds again, and its rows count
  against the primary's health, by which the worker fails the pool over. After the deadline (mode
  `fail_all` by `hold_deadline`) the next pass sets the level's mode again.
- **Rules while a gate holds IO:** no `nvmf_subsystem_remove_ns`, no host removal, no ANA group
  change (they pause for the namespace's IO, 2); setting the listener's ANA state is fine. The gate
  does not know the lease length, so the gateway keeps a pool's lease plus its hold below the host's
  30 s (the timer rule, decision row 27): the default 4 s lease and 10000 ms make 14 s, and 19000 ms,
  the gate's maximum, suits a lease of up to 10 s. After a hold's deadline the host gets a path
  status while the listener may still be optimized; the target's retry delay (`nvmf_set_crdt`)
  would space the host's retries, which no role's start-up config sets (the lab sends it only when a
  case asks, `--cn-crdt`). Teardown: release the gate (`set_mode`, then `suspend` with a fail
  action) before the stack below goes; remove the namespace only when the gate holds nothing; then
  `delete`.

## 10. Reservations: not built

Reservation commands are handled in the target and never reach a bdev: they are checked against IO
(`spdk-26.09/lib/nvmf/ctrlr.c:5254-5258`) and executed on the subsystem thread
(`spdk-26.09/lib/nvmf/ctrlr.c:5320-5328`). The custom hooks (`spdk-26.09/include/spdk/nvmf.h:1702-1726`)
cover persistence only and return synchronously. Two routes for later:

1. **A passthrough subsystem** (`spdk-26.09/include/spdk/nvmf.h:228-229`): every IO command reaches
   the namespace bdev as a raw NVMe command (`spdk-26.09/lib/nvmf/ctrlr.c:5280-5283`,
   `spdk-26.09/lib/nvmf/ctrlr_bdev.c:965-971`). The gate would offer the NVMe IO type (a create
   option, since types are fixed at registration), decode read, write, Dataset Management and Write
   Zeroes itself, and answer reservation commands after the control plane confirms them on every
   cntlr.
2. **A patch to `lib/nvmf`**: an asynchronous hook in the reservation path, keeping the bdev
   interface.

The hook point in the gate is its submit path (4), the one entry for every host command.

## 11. Unit tests

Two CUnit programs in `test/unit/`, `gate_io_ut.c` and `gate_ctl_ut.c`, built by `mk/unit.mk` with
ASan and UBSan, with no hugepages, and run by `make unit-run` with a recorded count each. Each
includes the module sources it tests and SPDK's simulated threads
(`spdk-26.09/test/common/lib/ut_multithread.c:38-172`; thread 0 is the app thread, 1 to 3 hold
channels), with time moved by `spdk_delay_us` (`spdk-26.09/test/common/lib/test_env.c:545-548`), as
the concat's tests do. The base is a fake io_device: it records the order of submits, completes
each with the status the test picks, refuses a submit with -ENOMEM on request, and can fire REMOVE.
`dnv_mirror_lease_flag` and `dnv_mirror_lease_valid_until` are stubs that return a flag and an
expiry the test sets (the expiry never comes unless a test moves it).

| # | Program | Test | Checks |
|---|---|---|---|
| 1 | io | types | the five IO types (not flush, abort, compare, NVMe IO); no write cache; no base: 3/0x02 in every mode, also while a release drains |
| 2 | io | pass | each type forwarded unchanged; base statuses (FAILED, 0/0x81, a path status) copied with hold-on-error off; no-space (0/0x81, AIO -ENOSPC) passed without a hold with it on, also while `held` |
| 3 | io | nomem | -ENOMEM: retry through the wait entry; later IO of the channel behind it; the retried IO checks the lease and the mode again |
| 4 | io | modes | `fail_all` exact; `fail_writes` passes reads and fails write, unmap and Write Zeroes with 0/0x06 or the given status; `set_mode` answers only after every channel has it; held IO the new mode fails complete in its walk; `set_mode pass` refused on a read-only base |
| 5 | io | lease | none; held; lost at submit, while queued (the poller), before a replay; a base error after the loss |
| 5a | io | not serving | the flag 2: every type that does not queue fails 3/0x02 and never reaches the base, also an IO leaving the memory wait; 0 serves again; IO queued during a suspend stays queued, and the replay fails it while the flag is 2 and passes it in order once it is 0; a base error under 2 is held and later IO queue behind it; the poller does not walk on 2 and does once the flag is 1; `set_lease` and `dnv_gate_get` say `lost` false |
| 5b | io | lease expiry | the flag 0 and the expiry: served before it; an IO at the base when it comes gets 3/0x02, a success and a base error alike, and no hold starts; after it every type fails 3/0x02 and never reaches the base, also an IO leaving the memory wait; `dnv_gate_get` says `lost` false; IO queued during a suspend stays queued (no walk), the replay fails it while the expiry is past and passes it in order once the expiry moved on; a later expiry serves again; a gate without a lease reads none |
| 5c | io | lease at completion | an IO at the base when the flag moves to 1 or to 2 gets 3/0x02 for its success, whatever its type, though the expiry is ahead; 0 serves again |
| 6 | io | hold | a base error: `held`, the IO and later IO on every thread queued, reason and first error in the status; resume replays the failed IO first; an IO that fails after R3 with the resume running, also on a channel created after R1 started: `held` again |
| 7 | io | after a release | hold-on-error off: the base's status; an IO that fails at the base after a release (a fail action, a delete) gets the release's status and its channel stays PASS; a base error in mode `fail_all` gets the mode's status |
| 8 | io | reset | held IO on three threads ABORTED; the reset succeeds on its own thread and never reaches the base; state kept; a reset during R2 |
| 9 | io | queue limit | the IO over the limit fails at once with the hold's fail status (a suspend's s, else 3/`hold_sc`); counter; a base error over the limit leaves its channel no hold of its own, so it passes again after the hold |
| 10 | io | age cap | an IO held, replayed, failing again and held again fails 3/0x02 20 s after its arrival though the second hold's deadline is later; the same across a suspend during a hold |
| 11 | ctl | create | geometry; parameter refusals; UUID given or generated; a register that fails after registering: the base released, no second unregister, the layer's destruct frees the gate |
| 12 | ctl | attach | refusals: smaller, another block size, metadata, a write cache, no native Write Zeroes, a gate, a claim conflict, read-only in mode `pass`; success gives every channel a base channel, also one created later; a base error during the walk: `held` once it ends |
| 13 | ctl | suspend drain | three threads: held IO not submitted; the close only after the last IO in flight; the RPC after the close; claim released; a channel created while `suspending` or `suspended` queues and has no base channel |
| 14 | ctl | replay order | IO interleaved on three threads reach the base in `seq` order, also with -ENOMEM inside a run; IO arriving during the replay follow every held IO of their channel; a channel whose replay IO a reset failed during R2 is skipped and kept until R3 |
| 15 | ctl | another base | from `suspended`: refused when smaller (queue intact), accepted when equal; from `held`: the new base opened and checked before the old one drains; a refusal leaves `held`, the old base open and the queue intact; an IO of the old base that fails during its drain is replayed with the rest, no new hold |
| 16 | ctl | deadline resume | from `suspending` with a stuck drain: base kept, base channels back, a late "drained" message ignored; an IO that fails during the call-off is replayed, no new hold; from `suspended`: reopened, UUID checked, a mismatch releases with 3/0x02 |
| 17 | ctl | deadline fail | from `suspending`: the queue gets s, the close after the last IO in flight, RPC -ETIMEDOUT; from `suspended`: `no_base`, later IO 3/0x02 |
| 18 | ctl | hold deadline | the queue fails 3/`hold_sc`, mode `fail_all` by `hold_deadline`, base kept; `resume` and `set_mode pass` each end it; a deadline during a `resuming` that drains the old base; a resume onto a read-only base refused while it would end in `pass` |
| 19 | ctl | limits | no action, no deadline, 0 and 20001 ms refused; `hold_deadline_ms` 0 and 19001 refused; a success status refused; `queue_limit` 0 and 65536 refused |
| 20 | ctl | REMOVE | in `active` with hold-on-error: a suspend with reason `base_removed`, the close after the drain, the deadline fails 3/`hold_sc` (`hold_sc` 3, not a release's 3/0x02); without: release with 3/0x02; during `resuming`: acted on after it |
| 21 | ctl | delete | refused while claimed; during a hold the queue fails 3/0x02 before `spdk_bdev_unregister`; during `suspending` it takes over the drain; a destruct the layer starts; every destroy callback finds its lists empty |
| 22 | ctl | shutdown | a waiting suspend and resume answered -ESHUTDOWN; queues failed 3/0x02; later RPCs refused; no hold starts afterwards |
| 23 | ctl | status | the JSON of `dnv_gate_get` in each state, also between a delete's io_device unregister and its end (`in_flight` null, no walk); the parameter errors of each RPC, `lease_group` and `lease_term` alone among them |

## 12. Mutants

Each is an `#ifdef DNV_MUTANT_<NAME>` block in `module/`, built by `make mutants` as
`dnv_tgt_<name>` and run by `mirror/test/harness/run_mutants.py` against its catcher cases of the
lane suite `gate` (13), which are in-process cases (15, point 9). Each is caught (7 CAUGHT of 7).
The unit tests of the last column fail too when built with the define.

| Mutant | Breaks | Lane catcher | Unit test |
|---|---|---|---|
| `gate_early_release` | the base closed before the IO in flight ended (5.1) | `drain_stuck` | 13 |
| `gate_replay_unordered` | the queue replayed out of order (5.3) | `replay_order` | 14 |
| `gate_no_deadline` | a hold with no deadline (5.4) | `deadline_resume`, `deadline_fail` | 16, 17 |
| `gate_write_leak` | fail-writes lets a write through (4) | `modes` | 4 |
| `gate_no_lease` | no lease check (4): the gate reads no flag, neither lost nor not serving, and no expiry | `lease_loss` | 5, 5a, 5b, 5c |
| `gate_error_up` | an error passed up while hold-on-error is on (5.2) | `hold_on_error` | 6 |
| `gate_no_geometry` | resume without the geometry check (5.3) | `resume_geometry` | 15 |

## 13. Lane tests (suite `gate`)

`test/lane/test_gate.py`, run by `scripts/vm-run.sh gate` through `python/dnv_lane.py`. One
`dnv_tgt` with the module layout (cores 0-1, so two poll groups besides the app thread). The base
chain: an AIO file, a one-leg mirror `m0`, an error bdev `EE_m0` (failures, NVMe statuses and
pending IO, `spdk-26.09/module/bdev/error/vbdev_error.c:374-382`, released by
`bdev_error_resume_pending`, `spdk-26.09/module/bdev/error/vbdev_error_rpc.c:159`), a passthru `pt0`;
a swap makes a second passthru `pt1` over `EE_m0` (same data, another bdev). Every bdev of the chain
reports no write cache: the mirror none (mirror, `dnv_mirror_core.c`), the error bdev and the
passthru their base's (`spdk-26.09/lib/bdev/part.c:581`,
`spdk-26.09/module/bdev/passthru/vbdev_passthru.c:674`). The gate is `g0`, with 4096-byte blocks and
the chain's size.

- **In-process cases** drive IO with `dnvtest_io` on `g0` (async while it waits in the gate), which
  reports `nvme_sct` and `nvme_sc` exactly; `dnvtest_io` has an op `reset` (`spdk_bdev_reset`, in
  `app/dnv_tgt/dnvtest.c`). dnvtest must not hold a write descriptor on a bdev the
  gate attaches read-write (`dnvtest_close` first, 2). They are the mutant catchers.
- **Host cases** export `g0` over NVMe/TCP on 127.0.0.1:4420, in a subsystem with ANA reporting (an
  NQN per case, the namespace added before any host connects, the listener optimized), to the
  lane's kernel NVMe/TCP host with native multipath (`nvme connect` with its own host NQN; the
  namespace found by the subsystem NQN in sysfs). A journaled host load,
  `test/lane/hostload.py`, runs worker threads with O_DIRECT on the namespace's block device, each on
  its own LBA stripe and one IO at a time, writing and reading dnvtest's block pattern and appending
  dnvtest's journal lines (`app/dnv_tgt/dnvtest.h`, "Block pattern" and "Journal"); each read is
  checked at once against the stripe's model (the last acknowledged write, or one that failed
  since). After the load the host reads the whole range once more and checks it the same way, and
  `dnvtest_verify` reads the range through `g0` in the target and checks the journal. Each host case
  disconnects its own subsystem, and only it, in a finally block (the WSL2 lane shares its kernel
  with other distros); after a failure it first sets `fail_all` 3/0x02, so that the disconnect does
  not wait for IO held in the gate.

Each case prints `DNV-RESULT gate.<case> PASS|FAIL`. The recorded cases, in order:

| Case | Kind | Checks |
|---|---|---|
| `no_base` | in-process | created without base: IO 3/0x02; attach, IO passes; the demote (`set_mode fail_all` 3/0x02, `suspend` {1000 ms, fail 3/0x02}) answers with `pt0` unclaimed, IO gets 3/0x02, `no_base` after the deadline; attach again, `set_mode pass`, IO passes |
| `attach_refused` | in-process | a smaller one-leg mirror, a 512-byte bdev, one with metadata, a malloc bdev (a write cache, `spdk-26.09/module/bdev/malloc/bdev_malloc.c:957`), another gate, read-only in mode `pass` (-EINVAL); a missing bdev (-ENODEV); a mirror's leg and `pt0` while dnvtest holds it open for writing (-EPERM): each refused, the gate unchanged, the bdev unclaimed |
| `drain_stuck` | in-process | a write pending in `EE_m0`: the suspend stays unanswered and `pt0` claimed until `bdev_error_resume_pending`; then the suspend answers |
| `replay_order` | in-process | `hold_on_error` off; one write failure injected in `EE_m0` (`bdev_error_inject_error`, one write); suspend; writes a, then b, from one thread to two LBAs; resume: a gets the injected 0/0x06, b succeeds; `hold_on_error` on. The error bdev fails the first write it is sent, so the replay's order decides which; two writes to one LBA would depend on the order in which both, in flight together, land below the gate |
| `deadline_resume` | in-process | suspend {3 s, resume}, a write queued, no RPC: the write succeeds after about 3 s, state `active` |
| `deadline_fail` | in-process | suspend {2 s, fail 3/0x00}: the queued writes get exactly 3/0x00; `no_base`; later IO 3/0x02 |
| `modes` | in-process | `fail_all` 0/0x06 exactly; `fail_writes`: reads pass, write, unmap and Write Zeroes get 0/0x06, the data is unchanged; `pass` again |
| `lease_loss` | in-process | `hold_on_error` off; `set_lease`; a suspend holds a write; `dnv_mirror_freeze` by group: the held write fails 3/0x02 at once (the gate poller), the state stays; after a resume IO fails 3/0x02 at once, `holds` unchanged; `hold_on_error` on, the same. With it on from the start, an IO let through to the frozen mirror would be held and fail 3/0x02 at the hold's deadline, the status this case expects |
| `hold_on_error` | in-process | one injected failure on a write: `held` with the error, a later read queued; resume; both succeed. Twice with `hold_deadline_ms` 3000 and no resume: the queue fails 3/0x02, mode `fail_all` by `hold_deadline`, base kept; `set_mode pass` ends it, then `resume` |
| `no_space` | in-process | an injected 0/0x81 reaches `dnvtest_io` unchanged, no hold |
| `queue_limit` | in-process | limit 8, 12 writes queued: 4 fail at once with the hold's fail status (3/0x02), 8 succeed after the resume; again under a suspend {fail 3/0x00}: the IO over the limit get 3/0x00 |
| `resume_geometry` | in-process | resume onto a smaller one-leg mirror (no write cache, so only the geometry check refuses it) refused, still `suspended` with its queue; resume {pt0} works |
| `reset` | in-process | a `dnvtest_io` reset during a hold: held IO 0/0x07, the reset succeeds, the hold stays, the resume is clean |
| `shutdown_held` | in-process | `dnv_tgt` stopped while a suspend holds IO: it exits within 10 s with no sanitizer report |
| `host_suspend_resume` | host | the size, 4096-byte format, VWC 0, the gate's UUID and an optimized path at the host; under the load, 5 rounds of suspend {10 s, resume}, 2 s, resume {}: `queued` > 0 seen, at most one host IO per worker ends while suspended, `pt0` unclaimed while suspended; no host error; verify: lost 0, back_in_time 0; the gate failed no IO itself |
| `host_suspend_swap` | host | as above, 3 rounds; while suspended the passthru is deleted and the other made (`pt0`, `pt1`, `pt0`, `pt1`); resume onto it |
| `host_hold_on_error` | host | three injected errors under the load (a write failure, an Unrecovered Read Error on a read, a path status on a write): `held` with that error, resume; no host error; verify clean |
| `host_reset` | host | `nvme reset` at the host 1 s into a suspend {14 s, resume} under the load: the target's reset (10 s) or the deadline ends the hold, the host's reset completes, the controller is live, the gate resumes at its deadline; verify clean. 14 s is meant to fall after the target's 10 s and, by the timeouts read (not measured), before the host stops waiting for the controller to disable, so that an old copy of a write and the copy the host sends again after its reconnect are never at the base together |

What the cases cover: suspend, swap and resume under load (`host_suspend_resume`,
`host_suspend_swap`); each deadline action (`deadline_resume`, `deadline_fail`, `hold_on_error`);
park and fail-writes (`modes`); no-base (`no_base`); lease loss (`lease_loss`); hold-on-error
(`hold_on_error`, `host_hold_on_error`); every mutant caught (12). The flag's 2 (not serving) is
not a case of this suite: unit test 5a checks it, and on a running stack the performance kit's
hazard case `x_stale_read` (`lab/dnvlab/hazard.py`, part 3). Nor is the lease's expiry: unit tests
5b and 5c check it, and on a running stack the mirror harness's module test 30 (`lease_expiry`: a
read below the gate when the lease ends fails 3/0x02) and `x_stale_read`, part 1.

## 14. Files and build

`module/dnv_gate.c` (the bdev module, create, attach, states, deadlines, release, delete, destruct),
`module/dnv_gate_io.c` (channels, the IO path, walks, replay, the age poller),
`module/dnv_gate_rpc.c` (RPCs, status JSON, shutdown), `module/dnv_gate_internal.h`,
`module/include/dnv_gate.h` (`dnv_gate_rpc_shutdown()`); `test/unit/gate_io_ut.c`,
`test/unit/gate_ctl_ut.c`, their shared fakes and the `Makefile` around `mk/unit.mk` (with the
mirror's include folder in `UT_MOD_CFLAGS`); `test/lane/test_gate.py`, `test/lane/hostload.py`.

Built like the concat: `build/lib/libdnv_gate.a`, linked into `dnv_tgt` and every mutant with
`--whole-archive`; the top `Makefile` gives the module the mirror's include folder
(`MOD_EXTRA_INC_gate`). The gate refers to `dnv_mirror_lease_flag` and
`dnv_mirror_lease_valid_until` weakly, as `dnv_tgt` does the first, so that a build without the
mirror links; `set_lease` then answers -ENOTSUP. The top `Makefile` lists the module in
`DNV_NEW_MODULES` and sets `CHECK_APP_RPCS_gate := 9`,
`CHECK_APP_BDEV_MODULES_gate := dnv_gate`, `DNV_MUTANTS_gate` (the seven of 12),
`UNIT_EXPECT_gate_io_ut := 13` and `UNIT_EXPECT_gate_ctl_ut := 13`; `dnv_tgt.c` makes the weak call
of `dnv_gate_rpc_shutdown()`, with the include folder of `dnv_gate.h`. The cases of 13 are in
`LANE_CASES` of `scripts/vm-run.sh`, the lane folder in `scripts/stage-files.txt`, the gate's rows
in `run_mutants.py` (module `gate`, suite `gate`), the nine calls in `python/dnv_rpc.py`, and the
`reset` op in `dnvtest_io`. `make check-citations` covers `design/`.

## 15. Working choices

Where no decision row speaks, the design takes these choices; row 108 keeps them as built. Each is
the conservative option.

1. **`fail_writes` fails with 0/0x06 Internal Device Error by default**, a status that names no
   path, so a host with another path does not retry the write there; each `set_mode` call may give
   another status.
2. **An IO over the queue limit fails at once** with the hold's fail status. It is never handed back
   with NOMEM, which would make the bdev layer hold it outside the gate's count, deadlines and age
   cap.
3. **After a hold-on-error deadline** the queue fails with the path status (ANA Inaccessible by
   default); the gate keeps its base and stays in `fail_all` with that status until the agent calls
   `set_mode` or `resume`. It neither releases the base nor serves again by itself.
4. **No detach RPC.** A release (a demote, a deposed primary) is `set_mode fail_all` (ANA
   Inaccessible), then a suspend with a fail action, which drains the IO in flight and releases the
   base; nothing queues meanwhile, because the mode is applied before the queue (4) and `set_mode`
   also fails the held IO that the new mode fails. A planned handover's hold is a suspend with a fail
   action alone, which queues until the flip's `set_mode fail_all` (9). The RPCs are these verbs only: create, delete,
   attach, suspend, resume, set_mode, set_lease, set_options (hold-on-error, queue limit), get.
5. **Replay order.** The IO held when a resume starts reaches the base strictly in arrival order, by
   a global sequence number (5.3); IO arriving during the replay keeps its order per channel only.
   The host had all of them outstanding at once, so it cannot see either order; the strict one
   makes replays testable.
6. **Timers** (row 27): suspend deadlines 1 to 20000 ms; hold-on-error deadlines 1 to 19000 ms,
   10000 by default (with a lease of up to 10 s, the lease plus the longest hold stays below the
   host's 30 s; a pool's lease is 4 s by default); and every held IO fails with ANA Inaccessible 20 s after it
   reached the gate, whatever holds follow (a suspend during a hold, a hold again after a replayed
   IO failed, a REMOVE). The cap also bounds how long a command of a lost host connection (a TCP
   drop, a reset that gave up) can wait in the gate and then land after newer writes the host sent
   again. The host-facing target narrows that window with the duplicate-host policy
   `restrict_per_listener` (`spdk-26.09/lib/nvmf/subsystem.c:3008-3018`), which refuses the host's
   reconnect while its old controller lives: every `dnv_tgt` starts with it, from its role's start-up
   config (decision row 147). A pool's timers keep the timer rule (decision row 140).
7. **No base means ANA Inaccessible, always.** A fail action's own status goes only to the IO
   queued at its deadline (and to an IO that fails at the base after it, 4); IO after that gets
   3/0x02 whatever the mode, and the action does not change the mode. Delete, a REMOVE without
   hold-on-error and shutdown fail the queue with 3/0x02 too, so a host with another path retries
   there.
8. **Hold on error is on by default** (row 27: "The gate holds IO on errors from below (other than
   no-space) with a default deadline of 10 s"). No-space (Capacity Exceeded, or an AIO -ENOSPC)
   always passes through.
9. **The mutant catchers are in-process lane cases** (`dnvtest_io` on the gate, exact statuses), not
   the kernel host: the Linux host retries a generic error and would hide `gate_error_up`. The host
   cases check that the host sees no error and that nothing is lost or reordered.
10. **Abort is not advertised** (the IO types are fixed, 1.2): a host's Abort of a held command is
    answered "not aborted" (2). The command ends by a resume, a deadline, the age cap or a reset.
11. **A base that reports a volatile write cache is refused**, as the concat refuses such a member
    (concat DESIGN 13, point 6): the gate reports none, so above it an acknowledged write counts as
    durable. In the stack the base is an lvol or a stripe, which report none; the lane's bases sit
    on a one-leg mirror for that reason (13).
12. **`dnv_gate_delete` is refused with -EBUSY while the gate is claimed**, that is while it is a
    namespace. The CN agent removes the namespace first, which it may do only while the gate holds
    nothing (9); otherwise a delete would make the target hot-remove the namespace under its hosts.
13. **A hold's deadline does not overwrite the agent's mode.** If the agent set `fail_all` (for
    example during a demote), the deadline fails the queue and keeps that mode. Otherwise the
    deadline's `fail_all` remembers the mode before it, and the resume that ends it restores that
    mode (`fail_writes` on a read-only gate stays `fail_writes`), rather than `pass`.
14. **A removed base is never resumed on.** When the base was removed during a suspend whose action
    is resume, the deadline releases with 3/0x02 instead of calling the drain off onto it; a
    suspended gate's reopen fails anyway, since the bdev is gone.
15. **A resume onto a read-only base is refused while it would end in mode `pass`.** A resume ends
    the `fail_all` a hold's deadline set and restores the mode before it (point 13); if that mode is
    `pass`, the read-only base would be served in a mode that `set_mode` refuses for it (6), and
    every write would fail at submit and hold the gate. The agent sets `fail_writes` or `fail_all`
    first, as for an attach; the gate does not keep the deadline's `fail_all` by itself.
