# Open questions

Everything still unresolved in the prototype, in four sections, each with its own id letter:

- **A. Decisions for the owner:** choices the prototype leaves open; the code does what an entry's
  **Today** says until the owner chooses.
- **B. Known limits and defects:** what the prototype, or the stock SPDK it builds on, does wrong or
  does not cover, and why it is left as it is.
- **C. Work not done:** runs, tests and features the prototype does not have, each with what it
  would take.
- **D. Product design questions:** questions about the product that the prototype answers only for
  itself, or not at all.

Entries are numbered inside their section: A1, A2, and so on. Other documents cite an entry as
`open_questions.md B4`; inside this file an entry is cited by its id alone. Ids are stable: an id
that is missing is not an entry. Each entry stands alone: what the prototype does today, why it
matters, the options for A and D (with a recommendation where there is one), what it would take
for C, and where it lives in the tree.

## A. Decisions for the owner

Each entry is a choice the prototype leaves open. The code does what **Today** says until the owner
chooses.

### A1. The lease-skip gap: a clean start does not prove that every older primary has stopped

- **Today:** a new primary's CN agent skips the lease wait on evidence (`lab/dnvlab/cn.py`, step
  13, `start_evidence`): after a fence pass that confirmed every leg of the pool, every mirror of
  every slice runs under the new term and reports `clean_start` true. A mirror reports
  `clean_start` true when its `dnv_mirror_start` decided clean (`mirror/design/DESIGN.md` 7.2 step
  5: the newest superblock carries ORDERLY_STOP and every healthy leg's own superblock has its
  key; a forced start never). Every start writes a superblock with ORDERLY_STOP cleared to every
  healthy leg, or fails. So a clean start proves that the instance that last ran the mirror
  stopped it in order and that nothing started it since. It does not say which node or which term
  that instance had, so it does not prove that the primary before that instance has lost its
  lease. Once no mirror of a pool runs on a node, that node's lease flag reads "not serving" and
  its gates fail IO bound for the base (`mirror/docs/DESIGN_ISSUES.md` 20); this holds only on the
  node whose mirrors stopped. Two paths defeat the evidence:
  1. **Two hops.** Primary A serves term 1, is cut off from its legs and stays alive. B takes over
     under term 2: it fences, its starts are unclean, and it waits. While B still waits, the
     worker hands the pool from B to C. B's release (`CnAgent.release`, the orderly teardown)
     stops every mirror in order with `dnv_mirror_stop`; a release does not check whether its
     term was served. C starts every mirror clean under term 3, skips the wait and opens about 1
     to 2 s after B's fence, while A can still answer reads with zeros until its own lease flag is
     set, up to about one lease after B's fence.
  2. **The same term.** Before term 2 is served, B stops its own mirrors in order and starts them
     again: the pool's level drops to `no_redund` and back (the sweep ends a mirror with
     `dnv_mirror_stop` whenever this CN is the pool's primary at the held term, served or not), or
     a slice is re-stacked. The next start under term 2 is clean, and B skips the wait while A
     can still answer zeros.

  No lab or kit flow takes either path. Neither path is closed: the skip rule is built as
  `docs/DECISIONS.md` row 139 states it.
- **Why it matters:** this is the hazard the wait guards against (`mirror/design/REQUIREMENTS.md`
  F10). A deposed primary that is still alive answers a read of a thin volume's unallocated
  cluster with zeros from memory, with no leg IO, so the DN fence does not stop it. If a new
  primary acknowledges a write of that cluster before the old primary's lease flag is set, a host
  that still has a path to the old primary reads zeros after its write completed. The old flag is
  set by the old primary's last leg completion plus the lease, the lease check's period and that
  poller's lateness (`mirror/docs/DESIGN_ISSUES.md` 21), so the window runs from the new primary's
  open to about one lease after the fence: a few seconds at the lab's lease of 4 s.
- **Options:**
  - The module reports `clean_start` only when the key term of the decided-clean newest
    superblock (S.term) is below the start's term. Closes path 2 only, also for a mirror stopped
    by hand.
  - The agent records in its term file that an unclean, created or forced start was seen under
    the term, and never skips for that term. Closes path 2 only, also for a restarted agent.
  - The agent never stops a mirror in order while its held term is not served: it ends the mirror
    with `dnv_mirror_delete`, which writes nothing, so that the next start is unclean and waits.
    Closes both paths for the agent; a stop by hand still needs the module's check.
  - Leave the rule as it is, with the gap open.
- **Recommendation:** the third (the agent never stops a mirror in order under a term that is not
  served), optionally with the first for mirrors stopped by hand.
- **Where:** `lab/dnvlab/cn.py` (`start_evidence` and step 13; `CnAgent.release`, `_teardown`,
  `_end_mirror` and the sweep; the term file's `served` mark); `mirror/module/dnv_mirror_core.c`
  (`clean_start`); `mirror/design/DESIGN.md` 7.2 and 10; `mirror/docs/DESIGN_ISSUES.md` 20 and 21;
  `docs/DECISIONS.md` rows 139 and 142; feature row R28; the kit's hazard case `x_stale_read`
  (`lab/dnvlab/hazard.py`; `perf/README.md` working choice 82), whose part 3 shows the "not
  serving" flag at the old node and whose parts take neither path.

### A2. The leg-operation cases make their pool at metadata ratio 100

- **Today:** the lab makes slice stores at metadata ratio 10 (`sizes.MD_RATIO`; `docs/DECISIONS.md`
  row 138), but the leg-operation cases (`lab/dnvlab/flows_m6.py`) make their pool at ratio 100
  (`flows_m6.M6_RATIO`, with `MAX_DG` 31), whatever the lab's `--md-ratio` says. At ratio 100 the
  pool's metadata mirror is 32 MiB in four regions; at ratio 10 it would be one 8 MiB region. No
  other lab case pins its ratio (the kit's `x_unclean` sweeps ratios 10, 25 and 100 on its own).
  `lab/tests/unit/test_flows_m6.py` and `test_flows.py` pin the value.
- **Why it matters:** at ratio 10 the cases in which a metadata leg misses some regions, or is
  copied region by region, would test less. At ratio 100 these cases run their slice stores at a
  ratio no other lab case uses.
- **Options:**
  - Keep ratio 100 for these cases: a test flow asking for its own ratio.
  - Let them follow ratio 10 and rewrite their expectations.
- **Recommendation:** keep ratio 100; at ratio 10 the cases would cover the metadata mirror's
  region paths less.
- **Where:** `lab/dnvlab/flows_m6.py` (`M6_RATIO`, `MAX_DG`); `lab/dnvlab/sizes.py` (`MD_RATIO`);
  `lab/README.md`; `docs/fullstack/FEATURE_MAP.md` section 5, "Fast-failover working choices" 7;
  `docs/DECISIONS.md` row 138.

### A4. A freeze by name of a group's only running mirror makes a gate above it fail IO at once

- **Today:** `dnv_mirror_freeze` by name (not by group) of the only running mirror of a lease
  group leaves no mirror of the group RUNNING, so the group's lease flag moves to 2 ("held, not
  serving"), and a gate above it fails an IO bound for the base at once with ANA Inaccessible
  (3/0x02). With the flag left at 0, the IO would reach the frozen mirror and fail there with
  Internal Device Error (0/0x06 at the gate), and the gate would hold it on error until the hold's
  deadline failed it (3/0x02 by default), or, with hold-on-error off, pass 0/0x06 up. A freeze by
  group sets the flag to 1 (lost). The lab freezes only by group, and the mirror harness's freezes
  by name have no gate above them: nothing in the tree depends on the 0/0x06 answer.
- **Why it matters:** a caller that freezes one mirror by name and expects the gate to hold IO on
  the mirror's error sees an immediate ANA Inaccessible instead.
- **Options:**
  - Accept the 3/0x02 answer (the code today).
  - Keep the 0/0x06 answer for a freeze by name, a change of the flag rule of
    `mirror/docs/DESIGN_ISSUES.md` 20.
- **Where:** `mirror/module/dnv_mirror_lease.c`; `mirror/module/include/dnv_mirror.h`
  (`DNV_MIRROR_LEASE_*`); `gate/design/DESIGN.md` 4; `mirror/docs/DESIGN_ISSUES.md` 20;
  `docs/DECISIONS.md` row 139; `docs/fullstack/FEATURE_MAP.md` section 5, "Fast-failover working
  choices" 8.

### A5. Part 1n of the hazard case `x_stale_read` rests on timing

- **Today:** part 1n is the negative run of the hazard case: after an unclean takeover with the
  old primary alive, the new primary's agent is built with a margin of minus the lease, so it
  opens at once, and the part holds only if the check reports the stale read. Parts 1 and 1n make
  their pool with a lease of 15 s (`hazard.part_lease_ms`, `LONG_LEASE_MS`). The old primary's
  flag cannot be set before its last leg completion plus that lease; idle legs are probed every
  quarter lease, so the flag can be set as early as about 11.25 s after the fence. A new primary
  whose bring-up and write take longer shows no stale read, and the part fails; its record shows
  why (the write's completion against the old primary's last zeros). On the 2-vCPU machine of
  `perf/layouts/tiny-2cpu.json` the write landed about 2.8 s after the fault, and the old primary
  answered zeros until about 11.5 to 14.3 s.
- **Why it matters:** on a slower machine the part, and with it the kit's matrix `failover`, can
  fail although the stack behaves as designed.
- **Options:**
  - Keep the 15 s lease for part 1n.
  - Give part 1n a longer lease.
- **Where:** `lab/dnvlab/hazard.py` (`part_lease_ms`, `LONG_LEASE_MS`, `run_part`);
  `perf/dnvperf/extended.py`; `perf/README.md` working choice 82; `docs/DECISIONS.md` row 142.

### A6. Two leg-operation checks have little headroom at the 2 s leg deadline

- **Today:**
  1. `lab.data_leg_replace` (a), parity item P-40: delay bdevs under the metadata legs hold every
     metadata write for the pool's leg deadline less 0.5 s (`flows_m6.p40_hold_us`,
     `P40_BELOW_US`), 1.5 s at the 2 s deadline. Whether the replace answered before the held
     write completed (the "sharp" answer) is recorded, not asserted; with the shorter hold it is
     less likely to be seen.
  2. `lab.leg_deadline` (c), parity item P-15: every leg of both mirrors is cut for 1.0 s, and the
     longest pause must stay below the leg deadline. Loopback TCP retransmits at 0.2, 0.6 and
     1.4 s, so a 1 s cut stalls about 1.5 s (1.51 s measured at a 3 s deadline), about 0.5 s below
     the 2 s deadline. A cut that missed the 1.4 s retransmit would stall about 3 s and fail the
     legs.
  On the lane (debug stage) at the 2 s deadline: `lab.data_leg_replace` (a) gives the sharp
  answer (the replace answered while a write was still held), and `lab.leg_deadline` (c)'s longest
  pause is 1,506 ms, about 0.5 s under the deadline.
- **Why it matters:** the second check can fail on timing alone; the first shows less of P-40 than
  the parity item asks.
- **Options:**
  - Assert the sharp answer of P-40.
  - Give these cases' pool a longer leg deadline.
  - Keep both as they are.
- **Where:** `lab/dnvlab/flows_m6.py` (`p40_hold_us`, `_ldl_c`); `docs/fullstack/PARITY.md` P-15
  and P-40; `docs/DECISIONS.md` row 140; `docs/fullstack/FEATURE_MAP.md` section 5, "Fast-failover
  working choices" 6.

### A7. A takeover of several pools builds and fences them one pool after the other

- **Today:** a CN that takes over several pools in one converge pass builds them in turn: all of
  a pool's slices, its stripes and its gates (steps 1 to 12, the pool's fence first), then the
  next pool. It opens the pools that must wait after the pass has built every pool, each at its
  own deadline, earliest first. A pool's lease wait counts from its own last fence confirmation,
  so the second pool's fence comes after the first pool's build and the second pool opens later.
  The lab's promotion checks read this order per pool (every store, then the stripes, then the
  gates). Measured on the lane with a 10 s lease in `lab.takeover` (d), where two of three pools
  move: the second moved pool paused its hosts about 20 s against about 15 s for the first at one
  slice (19.5 to 20.5 s), and 22.5 to 23.8 s at four slices.
  With the 4 s lease, on the lane (debug stage): the first moved pool paused the host process
  10.9 s and the kernel host 9.2 s, the second 13.6 s and 13.2 s, at one slice; 11.2 s and 10.0 s,
  then 14.1 s and 13.6 s, at four slices; the pool that stayed paused under 0.6 s.
- **Why it matters:** the last pool's pause grows with the number of pools a CN takes over and
  with their slices; a product CN may take over many pools at once.
- **Options:**
  - Converge the pools in parallel.
  - Fence every pool before building any (this changes the order at one slice too).
  - Keep one pool after the other.
- **Where:** `lab/dnvlab/cn.py` (the converge pass; step 13's deferred opens);
  `lab/dnvlab/flows_m5.py` (`_takeover_d`); `docs/fullstack/FEATURE_MAP.md` section 5, the
  working choices for several slices, 9.

### A8. The failover cases' pause guard does not grow with the slice count

- **Today:** each failover case asserts that the hosts' pause stays within its guard
  (`failover.pause_guard_s`, `flows_m5.pause_guard`): the kernel host's IO timeout (30 s on the
  lane, Linux's `nvme_core.io_timeout` default) plus the time the case itself holds the failover.
  The guard is the same at one slice and at four. Measured on the lane with a 10 s lease, at four
  slices: `lab.takeover` (d)'s second moved pool paused 22.5 to 23.8 s against the 30 s guard
  (19.5 to 20.5 s at one slice); `lab.deposed_primary` (b)'s held window was 73 to 78 s (21.6 to
  24.3 s at one slice) and the kernel host's longest IO there 175 to 181 s, inside the guard of
  30 s plus the case's own time, while the SPDK host process failed IO for its last 88 to 89 s
  (`bdev_nvme` fails IO once every path has been ANA Inaccessible for the target's ANATT, 10 s).
  With the 4 s lease, on the lane (debug stage): `lab.takeover` (d)'s second moved pool paused
  13.6 s at one slice and 14.1 s at four, against the 30 s guard; `lab.deposed_primary` (b)'s
  held window was 24.3 s at one slice and 74.2 s at four, and the kernel host's longest IO there
  57.6 s and 169.9 s, inside its guard of 30 s plus the case's own time (80.7 s and 192.7 s).
- **Why it matters:** with more slices or pools a correct run can reach the guard; a guard that
  stretches would also let a slower failover pass.
- **Options:**
  - Stretch the guard with the slice count.
  - Keep it fixed.
- **Where:** `lab/dnvlab/failover.py` (`budget`, `pause_guard_s`, `pause_problems`);
  `lab/dnvlab/flows_m5.py` (`pause_guard`).

### A9. A one-slice pool is fenced once per leg, a pool of several slices once per DN

- **Today:** for a pool of several slices the CN agent calls the DN's fence once per DN and pass,
  for the DN's first provisioned leg of the pool, and every leg on that DN takes the DN's answer
  (its confirmation time, or its failure); the DN fences every leg subsystem of the pool it lists
  in that one call. For a pool of one slice the calls stay one per leg. The confirmation times,
  the rows, the `fence_confirmed` event and the lease wait are the same either way. A call per leg
  costs each DN a listing of the pool's leg subsystems and a controller read of each, per leg:
  quadratic in the legs per DN (8 per DN and pool at four slices, about 10 s a pass on the lane
  for a pool with nothing to do), enough at four slices to overrun `lab.auto_grow`'s bound of
  4 x 90 s and to fill much of `lab.takeover` (d)'s pause with fence calls. Over several slices a
  DN whose fence fails is not called again in that pass for its other legs; the calls per leg of
  a one-slice pool retry it once per leg, each up to the fence's 120 s bound.
- **Why it matters:** two fence paths for one rule; at one slice the cost is small (at most a leg
  per DN and group: two while the slice has one data group, against 8 at four slices), but the
  one-slice path is not the one the larger pools take.
- **Options:**
  - Fence once per DN and pass at one slice too.
  - Keep one call per leg at one slice.
- **Where:** `lab/dnvlab/cn.py` (step 5, the fence; `_parallel_ok`); `lab/dnvlab/dn.py`
  (`DnAgent.fence`); `docs/fullstack/FEATURE_MAP.md` section 5, the working choices for several
  slices, 20 and 21.

### A10. The DN side waits a fixed 60 s for a store load

- **Today:** the CN agent waits for a store load at least 60 s plus 1 ms per metadata page
  (`lab/dnvlab/cn.py`, `store_load_timeout`; `docs/DECISIONS.md` row 64). Two other loads go over
  clients with a fixed 60 s timeout: the DN agent's load of its own store at a DN's start
  (`lab/dnvlab/dn.py`) and the kit's load of a store an earlier case left on a drive
  (`perf/dnvperf/stacks/common.py`, `clear_stale_store`). A DN store keeps SPDK's ratio 100: on a
  3.75 TB drive it has about 3.58 million metadata pages (one per 1 MiB cluster). At the serial
  scan's 0.11 to 0.14 ms a page (measured on the AWS machine) its dirty load takes minutes; every
  lvol store load takes the batched scan, which is faster, but no dirty load of a DN store that
  size has been measured.
- **Why it matters:** a dirty DN store needs a DN process that died with its store loaded (a
  crash, an interrupted run); a normal teardown deletes the stores. After such an end, the DN
  agent's load, or the kit's load at the next case's bring-up, can end in a TimeoutError that
  fails the bring-up.
- **Options:**
  - Extend the store-load rule (60 s plus 1 ms per page) to the DN agent's load and the kit's
    `clear_stale_store`.
  - Keep 60 s on the DN side.
- **Where:** `lab/dnvlab/dn.py`; `perf/dnvperf/stacks/common.py` (`clear_stale_store`);
  `lab/dnvlab/cn.py` (`store_load_timeout`, `STORE_LOAD_BASE_S`, `STORE_LOAD_PAGE_S`);
  `lab/dnvlab/rpc.py`; `docs/DECISIONS.md` row 64.

### A11. Five chain-corruption tests for upstream review 29523 are not in the fork

- **Today:** fork change 25 carries upstream review 29523 (`blob: validate metadata during dirty
  recovery`) unchanged, with its own unit tests, which leave some of its new -EILSEQ branches of
  the dirty load untested. Five cases would cover them, each a 2-page or longer metadata chain
  corrupted with its CRC computed again: a chain page id from another blob; a wrong
  `sequence_num`; a root `next` at or past `md_len`; a root `next` that points at a page already
  claimed (itself); an extent table's `page_idx` at or past `md_len` (only in the configurations
  with an extent table). With the
  serial scan, each makes the dirty load fail with -EILSEQ (-84), with no blobstore and nothing
  written, in each of `blob_ut`'s five configurations. The tests are not in the tree. The batched
  scan, which every lvol store load takes (fork changes 61 and 62), has -EILSEQ checks of its own
  that these cases were not run against.
- **Why it matters:** a regression in 29523's validation would go unnoticed by the unit tests.
- **Options:**
  - Add the five as a test-only fork change in `blob_ut`.
  - Leave them out.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (the dirty load's replay);
  `blobstore/spdk/test/unit/lib/blob/blob.c/blob_ut.c`; `blobstore/README.md`, the change table,
  fork changes 25, 61 and 62.

### A12. The lineage rule is too broad and too narrow

- **Today:** before the CN agent removes a leg whose re-add the mirror refused with -ESTALE and
  adds it again with `wipe`, it reads the leg's superblock; a forced-start record that no
  confirmation names holds the leg (a pending row, the event `lineage_held`) until a person
  confirms it (`lab/dnvlab/legs.py`, `forced_record`; `docs/DECISIONS.md` row 90). The mirror
  copies a forced-start record into every later superblock it writes, those of legs added with
  `wipe` included (`sbw_derive()` in `mirror/module/dnv_mirror_owner.c`). So the rule is too
  broad: after any forced start of a group, every later -ESTALE re-add of a leg of that group waits
  for a person. It is also too narrow: a leg that another forced start wrote, back after the pool
  took a newer term while it was away, holds a key older than the mirror's durable one, so the
  mirror does not refuse its re-add (`mop_probed()` in `mirror/module/dnv_mirror_fill.c`); it runs
  a full compare and overwrites that lineage's writes, and no one is asked. A leg refused for
  another reason that the agent answers by a remove and an add (-EINVAL "no usable superblock",
  -ENOTSUP, -EPERM, -ENOENT) is wiped without its superblock being read. What tells a
  foreign leg is a record that differs from the mirror's own, which `dnv_mirror_get` does not
  report (only `forced`, a boolean).
- **Why it matters:** the rule holds legs it need not hold, and lets through a leg of another
  lineage whose writes are then lost without a confirmation.
- **Options:**
  - Keep the rule, with this limit recorded (the code today).
  - The mirror reports its own record and refuses a leg that holds another, whatever the key
    order: a change of the mirror's design, through `mirror/docs/DESIGN_ISSUES.md`.
- **Where:** `lab/dnvlab/legs.py` (`forced_record`); `mirror/module/dnv_mirror_owner.c`
  (`sbw_derive()`); `mirror/module/dnv_mirror_fill.c` (`mop_probed()`); `docs/DECISIONS.md` row
  90; feature row R7 (step 5); `docs/fullstack/FEATURE_MAP.md` section 5, the lineage rule's
  working choices 1 to 4; `lab.md_forced_start` and `lab.data_forced_start` (c).

### A13. A crash inside a snapshot merge can leave clusters that the snapshot and its clone share

- **Today:** a snapshot delete that merges the snapshot into its one clone, with an extent table,
  rewrites the clone's extent page in place (`delete_snapshot_update_extent_pages()` in
  `blobstore/spdk/lib/blob/blobstore.c`) before the clone's metadata sync. A crash between the two
  leaves the clone's root page naming the snapshot as its parent while its extent page already
  maps the snapshot's clusters. The load then keeps the snapshot (`bs_examine_clone()`,
  `bs_update_corrupted_blob()`): the snapshot stays with its full map, and the clone maps some of
  the snapshot's clusters as its own (in the unit test, 10 clusters instead of 5). Stock SPDK
  v26.09 has the same code. Fork change 60 fixes the crash after the clone's sync, not this one.
  The campaign's `merge_kill` does not reach this window; the unit test
  `blob_delete_snapshot_power_failure_own_clusters` reaches it in the extent-table
  configurations and does not assert the clone's cluster count in that branch.
- **Why it matters:** a write through the clone to such a cluster changes the snapshot's data,
  and a later delete of the clone frees clusters the snapshot still maps. A retried delete of the
  snapshot would clear those entries as equal to the clone's and leave both consistent.
- **Options:**
  - Fix it in the fork: the load's recovery undoes the in-place rewrite.
  - Record it as a known limit.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`delete_snapshot_update_extent_pages()`,
  `bs_examine_clone()`, `bs_update_corrupted_blob()`); `blob_ut`'s
  `blob_delete_snapshot_power_failure_own_clusters`;
  `docs/upstream/21-blob-delete-recovery-leaks-snapshot-clusters.md` ("Also"); `blobstore/README.md`,
  fork change 60; `lab/dnvlab/campaign.py` (`merge_kill`).

### A14. `wipe` on a replace or an add can wipe an out, detached member of the same mirror

- **Today:** `dnv_mirror_replace_leg` and `dnv_mirror_add_leg` with `wipe` wipe a bdev whose
  superblock says it is an out, detached member of the same mirror (`mop_probed()` in
  `mirror/module/dnv_mirror_fill.c`; `find_attached_by_name()` skips detached legs). The member's
  slot then stays out with no device for good. Without `wipe`, the refusal says "pass wipe to
  overwrite it". No data is lost: the slot was out. The lab's agent cannot reach it: it re-adds a
  member, and it replaces onto a new side, although it passes `wipe` on every create, add and
  replace (`docs/DECISIONS.md` row 133).
- **Why it matters:** an agent or a person that replaces or adds onto such a bdev turns a member
  that could come back into a slot that never can.
- **Options:**
  - Refuse it even with `wipe` when the superblock is this mirror's and names a member slot: a
    change of the mirror's design.
  - Leave it as it is.
- **Where:** `mirror/module/dnv_mirror_fill.c` (`mop_probed()`, `find_attached_by_name()`);
  `mirror/docs/DESIGN_ISSUES.md` 22; `fill_ut`'s `t_replace_wipe`; `docs/DECISIONS.md` rows 84 and
  133.

### A15. Posting the upstream drafts

- **Today:** `docs/upstream/` holds 21 drafts for SPDK's issue tracker, each checked against
  upstream master as read on 2026-12-16, the data-integrity defects first (drafts 1 to 6).
  Nothing is posted and no patch is offered. Drafts 15 and 16 say at their top why they are not to
  be posted as they stand: 15 has no backtrace, and master reports 16's window as
  `reconnect_is_delayed`, so 16 is not a bug there. Open reviews on SPDK's Gerrit and existing
  GitHub issues have not been searched for duplicates.
- **Why it matters:** upstream master read on 2026-12-16 was 27.01-pre; a fix that lands before
  SPDK 27.01 is released can be in the release dnv would pin next.
- **Options:**
  - Post the drafts as they stand, the data-integrity ones first, after a search for duplicates.
  - Post them with patches where the fork has a fix.
  - Keep them unposted.
- **Recommendation:** post before SPDK 27.01 is released, the six data-integrity drafts first
  (`docs/DECISIONS.md` row 78).
- **Where:** `docs/upstream/README.md` and drafts 01 to 21; `docs/DECISIONS.md` rows 78 and 116;
  the drafts' gaps: C14.

### A16. Two AWS runs

- **Today:** the AWS figures in `docs/MEASURED_VALUES.md` come from one machine
  (`perf/layouts/aws-stage-a.json`) with a 10 s lease waited at every failover, metadata ratio 100
  and the serial scan: a planned handover of 13.5 s and a takeover of 70.8 s. The tree's failover
  settings (a 4 s lease, a 2 s leg deadline, the wait skipped on evidence, ratio 10, the batched
  scan) have run only on the lane and on a 2-vCPU machine; that a failover takes under 10 s on
  real hardware is arithmetic from the measured phases (C1). `x_resync` has no figure with these
  settings. The kit and the lab bring a whole stack up on one machine described by a machine
  layout; placing one role per machine, with faults on each machine's interfaces, is not built
  (C3).
- **Why it matters:** each run answers what the lane and one box cannot:
  1. **A short session on one machine**, `x_failover`, `x_resync` and `x_unclean` on the measured
     layout: the failover pause and the dirty-load time on real drives with the tree's settings.
  2. **A run on several machines** (a host, two CNs and three DNs, each an i4i.2xlarge, in one
     placement group; two sessions: bring-up with a first reading of each question, then the
     measurements):
     - whether the socket zero-copy stall is specific to loopback (a dirty load and queue-depth-1
       reads across a real NIC, zero copy on and off; D5);
     - the connection count at scale with a term per pool, which takes one `bdev_nvme`
       controller per leg (an estimate gives 30,720 TCP connections on the example node):
       connections, memory and poller CPU on a CN, and the takeover time, as pools are added (D4);
     - failure detection over a real network: SPDK's initiator acts on no missed keep-alive, the
       lab resets its own sockets with `ss -K` (lane-only), and a clone's hydrate call probes its
       source with a 10 s timeout (`clones.SRC_KATO_S`);
       the cuts of `lab.host_cut`, `lab.takeover` (d), `lab.clone_source` (c) and
       `campaign.dn_cut`, with drops on real interfaces (D6);
     - a host on a 7.4 kernel, if an image with one exists (C4);
     - the failover time with the DNs on other machines, against the 10 s target.

     It needs the kit and the lab to place one role per machine first, and three changes to the
     guard rails: an ingress rule that admits the run's own security group between roles, the
     placement group tagged and in the nothing-left check, all six machines in one zone.
- **Options:**
  - Both runs.
  - The short session only.
  - Neither.
- **Where:** `perf/aws/README.md` (the procedure of a run, its guard rails and its cost formula);
  `perf/README.md`; `perf/layouts/aws-stage-a.json`; `docs/MEASURED_VALUES.md`.

### A17. The lab's SPDK host process can abort at its shutdown

- **Today:** an SPDK process used as an NVMe-oF host (`bdev_nvme` controllers) aborts in its
  shutdown with "spdk_for_each_channel: could not find io_device" and "Assertion `false' failed",
  an assertion of the debug build (`spdk-26.09/lib/thread/thread.c:2699-2701`; a release build
  logs the error and completes the iteration with -ENODEV), when a `bdev_nvme_get_io_paths` RPC
  arrives after the module's fini. The caught stack: `rpc_bdev_nvme_get_io_paths`
  (`spdk-26.09/module/bdev/nvme/bdev_nvme_rpc.c:1800`) calls `spdk_for_each_channel()` on
  `g_nvme_bdev_ctrlrs`, the poll groups' io_device that `bdev_nvme_fini_done()` has already
  unregistered; the RPC handler does not check that the module is finishing
  (`bdev_nvme_get_transport_statistics` iterates the same io_device). In the lab the RPC can come
  from a host check's path sampler (`lab/dnvlab/hostcheck.py`, `PathSampler`), which polls
  `bdev_nvme_get_io_paths` every second: a phase that fails before its `end()` leaves its sampler
  running, and since every case's host process listens on the same socket, a sampler left running
  past its case would poll the later cases' host processes into their stops. So the lab stops
  every path sampler at the World's close, before any process stops, and `SpdkHost.close` waits
  up to 15 s (`DETACH_GONE_S`) until no detached controller is listed, so no lab RPC reaches a
  host process while it stops. The race in SPDK itself is not fixed: any client that sends one of
  those two RPCs while the process stops can trip it. The process runs with ASan's
  `handle_abort=1`, so an abort prints its stack (`lab/dnvlab/world.py`), and an assert line in a
  process's log fails the run (`SANITIZER_RE` of `scripts/vm-run.sh`, `ASSERT_RE` of
  `mirror/test/harness/spdk_proc.py`).
  With the sampler stopped at the World's close, the lab at one and at four slices and the
  campaign meet no such abort on the lane.
- **Why it matters:** a lab case whose flow passed fails at its teardown if any RPC of that kind
  lands in the window; upstream SPDK has the race in any application that serves those RPCs.
- **Options:**
  - Keep it as it is: the lab sends no such RPC during a stop, and the race stays recorded.
  - Report it upstream: draft 15's notes name the trigger and the caller, but its text to post
    describes a stop right after a detach as the cause and must be rewritten around the RPC
    arriving during the stop first (C14).
  - Patch it: a check in the two RPC handlers that the module is finishing. `module/bdev/nvme` is
    not part of the fork; a patch there would be a new fork change outside lib/blob and lib/lvol.
- **Recommendation:** keep the lab as it is and report the race upstream with the stack.
- **Where:** `lab/dnvlab/hostcheck.py` (`HostCheck.begin`, the sampler's stop at the World's
  close); `lab/dnvlab/host.py` (`SpdkHost.close`, `DETACH_GONE_S`); `lab/dnvlab/world.py` (the host
  process's `asan_extra`); `scripts/vm-run.sh` (`SANITIZER_RE`);
  `mirror/test/harness/spdk_proc.py` (`ASSERT_RE`);
  [docs/upstream/15-bdev-nvme-detach-then-stop-assert.md](docs/upstream/15-bdev-nvme-detach-then-stop-assert.md);
  the drafts' gaps: C14.
- **Reproducer:** a client that polls `bdev_nvme_get_io_paths` on an SPDK host process with
  controllers attached, while the process is stopped with SIGTERM: the abort shows when a poll lands
  after the module's fini (in the lab without the sampler's stop at the World's close, a failed
  phase makes every later host process's stop a candidate).

## B. Known limits and defects

What the prototype does wrong or does not cover today, and why it is left as it is. Stock SPDK
defects first, then the prototype's own limits, its test gaps, and its harmless messages.

### B1. Six failure paths of stock snapshot, clone and snapshot delete stay unfixed

- **Today:** stock v26.09 mishandles a failed metadata write (an IO error on the store's device)
  during a snapshot create, a clone create or a snapshot delete in eleven ways (upstream draft 17).
  Fork change 6 fixes the draft's items 1, 2, 3, 5, 6 and 7, and fork change 59 its item 4 (a clone
  create that ignores a failed create). Six failure paths of the same family stay unfixed: the
  draft's items 8 to 11, as stock has them, and two that only the fork's own code reaches; a crash
  form of the first is the seventh point:
  - a snapshot delete rewrites the clone's extent page in place, with the clusters of both blobs,
    before the clone's metadata sync, and does not undo it when that sync fails: after a reload
    the clone maps the snapshot's cluster as its own, a write to the clone changes the snapshot's
    data, and a delete of the clone frees a cluster the snapshot still maps (draft item 8);
  - the error of that in-place write is ignored: the delete goes on, deletes the snapshot and
    returns 0 while the clone's mapping of the cluster is not on disk; after a reload the data the
    clone read through the snapshot is gone and the cluster leaks (draft item 9);
  - after a failed snapshot create, the leftover snapshot (`SNAPSHOT_IN_PROGRESS`) still names
    the extent pages of the blob it was taken of; once that blob frees or rewrites one of them,
    every later dirty load fails whole with -EILSEQ, and a clean load skips the leftover without
    removing it (draft item 10);
  - a dirty load decrements the free cluster count for every mapped cluster, also when its bit is
    already set, so when two blobs map one cluster the count stays too low (more -ENOSPC, wrong
    free-space reports) until a clean load recomputes it (draft item 11);
  - under the fork's close rule (a failed close other than -ENOMEM still frees the blob, fork
    change 7), a failed close of an unfinished snapshot during the load's recovery hands the freed
    blob to `spdk_bs_iter_next()`: a use after free during the load
    (`bs_delete_corrupted_close_cb()`); stock's failed close does not free the blob, so this is
    not established on stock;
  - a snapshot delete whose last sync fails and whose delete then fails too can leave the
    snapshot's root page on disk naming clusters the clone owns (two failures in a row: a state
    after fork change 6's fix of the draft's item 7; on stock one failure gives item 7);
  - a crash between the in-place rewrite of the first path and the clone's metadata sync leaves
    the same outcome without any IO error (upstream draft 21; a decision: A13).
- **Why it matters:** each of the six needs an IO error on the store's device (for example every
  leg of the metadata mirror failing a write) during an operation that dnv's flows use: snapshots,
  clones, and merges, which are snapshot deletes. The first two corrupt or lose data silently
  (two blobs share a cluster, or an acknowledged mapping is lost); the third leaves a store that
  no longer loads after an unclean shutdown. The consistency campaign's scenario `md_error` (one failed
  metadata write at a snapshot, a clone, a merge and an allocation) does not reach these windows.
  They stay unfixed; one that a test reproduces is fixed in the fork (decision row 18).
- **Where:** [docs/upstream/17-blob-snapshot-clone-failure-paths.md](docs/upstream/17-blob-snapshot-clone-failure-paths.md)
  (items 8 to 11), [docs/upstream/21-blob-delete-recovery-leaks-snapshot-clusters.md](docs/upstream/21-blob-delete-recovery-leaks-snapshot-clusters.md);
  `blobstore/spdk/lib/blob/blobstore.c` (`delete_snapshot_update_extent_pages()`,
  `bs_load_replay_md_parse_page()`, `bs_delete_corrupted_close_cb()`); fork changes 6, 7 and 59;
  `docs/DECISIONS.md` row 18.

### B2. A store creation that fails late leaves the base bdev's descriptor open

- **Today:** when `spdk_lvs_init()` fails after `spdk_bs_init()` succeeded (the super blob's
  create, open, set_super, sync_md or close fails), `exit_error_lvs_req()` calls back first, then
  calls `spdk_bs_destroy()` and ignores its result. With the super blob still open the destroy
  refuses with -EBUSY; on a failing base the super block's write zeroes fail. Either way the
  blobstore is orphaned and the base's write descriptor stays open for ever. Stock lib/lvol; the
  fork keeps it. A fix would close the super blob first, call back only after the destroy
  completes, and abandon and unload the blobstore if the destroy fails.
- **Why it matters:** it is the likely end of a hot-remove during a store's creation on a base
  that fails IO, such as a lost NVMe-oF path: the base's unregister then never completes.
- **Where:** `blobstore/spdk/lib/lvol/lvol.c` (`exit_error_lvs_req()`);
  [docs/upstream/10-lvol-create-failure-orphans-blobstore.md](docs/upstream/10-lvol-create-failure-orphans-blobstore.md);
  `docs/DECISIONS.md` row 18.

### B3. A load sizes the metadata channel's buffers before it reads the super block

- **Today:** a load creates the blobstore's metadata channel before it reads the super block, and
  sizes the channel's two extent-page buffers (`new_cluster_page`, `release_cluster_page`) by the
  md page size of the load's options: the largest of 4 KiB, the device's physical block and the
  option, which lib/lvol's load never sets. The load then takes the store's md page size from the
  super block. With a store made with a larger md page (`bdev_lvol_create_lvstore -s`, up to
  64 KiB, on a bdev with 4 KiB physical blocks), every extent page written from those buffers
  overflows them on the heap: a cluster allocated or freed by IO on the metadata thread, which
  shares the channel (an inflate or a decouple through lib/lvol, a hydrate of a clone). Channels
  of other threads are made after the load, with buffers of the right size. Stock v26.09 has the
  same code (`spdk-26.09/lib/blob/blobstore.c:3696` and `:5030`); the fork keeps it. The fork's
  `md_size` tests avoid it by passing the md page size to their loads; no test reproduces it.
- **Why it matters:** a heap overflow on every cluster allocation through that channel. The
  prototype makes its stores with 4 KiB md pages and nothing passes `-s`, so it is not reached; with
  a larger md page the hydrate of a clone, which runs on the metadata thread, would reach it.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`bs_alloc()`, `bs_parse_super()`);
  [docs/upstream/02-blob-md-channel-page-buffers.md](docs/upstream/02-blob-md-channel-page-buffers.md);
  `docs/DECISIONS.md` row 77.

### B4. Five more stock lib/blob defects that dnv's flows do not reach

- **Today:** stock v26.09 has each of these; the fork keeps them:
  - **A snapshot does not swap the arrays' lengths.** `bs_snapshot_swap_cluster_maps()` swaps
    the cluster and extent page arrays of a blob and its new snapshot, not their recorded lengths.
    A blob made smaller and not yet synced keeps an array longer than its cluster count; after a
    snapshot it records that length for the snapshot's shorter array, and its next metadata write
    sorts, clears and releases the entries past its cluster count, beyond the end of the array.
    lib/lvol writes the metadata right after a resize (`lvol_blob_resize_cb()`), so an lvol does
    not reach it; a direct caller of lib/blob does.
  - **Inflate and decouple skip a cluster.** `bs_inflate_blob_touch_next()` moves to the next
    cluster before the step; when the channel has an allocation in flight,
    `bs_allocate_and_copy_cluster()` queues the step behind it, and re-executed it is a read of
    length 0 that completes at once without allocating. An inflate then leaves a thick blob with
    an unmapped cluster (a debug build asserts on a read of it); a decouple leaves the cluster
    unmapped with the parent changed, so it reads the grandparent's data or zeros. The fork's
    hydrate looks at the same cluster again after each step and has a unit test for this case.
  - **A split op takes an esnap channel before the frozen check.**
    `blob_request_submit_op_split()` starts its sequence, and `bs_sequence_start_blob()` takes,
    and creates if missing, the thread's channel to the external snapshot before the op's pieces
    meet the frozen check. The lvol bdev sends unmaps and Write Zeroes that cross a cluster this
    way. While an esnap clone's back device changes (set parent, set external parent, esnap
    hotplug) or a snapshot of an esnap clone runs, such an op on a thread the sweep has passed
    leaves a channel on the destroyed device that nothing destroys, and the source bdev's
    unregister waits for it. The fork's detach of an external parent clears the esnap flag before
    its sweep and avoids it.
  - **A freeze does not wait for reads in flight to an external snapshot.** Stock
    `blob_freeze_io()` waits for nothing in flight; the fork's waits for cluster allocations and
    frees only. A read of an esnap clone's unallocated cluster submitted before the freeze may
    still use its channel when the sweep puts that channel and the device is destroyed. Every
    change of an esnap clone's back device has this window, the fork's detach too.
  - **`spdk_bs_free_io_channel()` drops the thread's esnap channels.** Before it puts the channel,
    it destroys every channel to an external snapshot that the thread's blobstore channel holds,
    for every blob, while that channel is shared by every user on the thread: a read in flight on
    that thread to another esnap clone's external snapshot loses its channel. lib/lvol calls it
    after inflate, decouple and shallow copy.
- **Why it matters:** memory written past an array's end, a thick blob with a hole or a clone
  reading the wrong data, a bdev unregister that never completes, and two uses after free. dnv's
  flows reach none: they call neither inflate, decouple, set parent, set external parent nor
  shallow copy; a degraded lvol has no bdev and so no host IO when its external snapshot comes
  back; a snapshot of a volume that still hydrates waits for the clone's detach (decision row
  72); the agent detaches an external parent only while every gate that can read the lvol is
  suspended (decision row 71); the fork's lvol hydrate gives its channel back with
  `spdk_put_io_channel()` (fork change 52). A port that adds one of those operations, or a direct
  caller of lib/blob, meets them.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c`;
  [docs/upstream/03-blob-inflate-decouple-skip-cluster.md](docs/upstream/03-blob-inflate-decouple-skip-cluster.md),
  [docs/upstream/04-blob-snapshot-array-lengths.md](docs/upstream/04-blob-snapshot-array-lengths.md),
  [docs/upstream/07-blob-split-op-esnap-channel-before-frozen-check.md](docs/upstream/07-blob-split-op-esnap-channel-before-frozen-check.md),
  [docs/upstream/08-blob-freeze-ignores-esnap-reads-in-flight.md](docs/upstream/08-blob-freeze-ignores-esnap-reads-in-flight.md),
  [docs/upstream/09-blob-free-io-channel-drops-esnap-channels.md](docs/upstream/09-blob-free-io-channel-drops-esnap-channels.md);
  `docs/DECISIONS.md` rows 71, 72 and 77.

### B5. Five other stock defects of lib/blob, lib/lvol and the lvol bdev

- **Today:** stock v26.09 has each of these; the fork keeps them:
  - a thick blob grown while a persist of it is in flight: when that persist succeeds,
    `blob_mark_clean()` copies the grown state into `clean`, the queued persist skips the extent
    page phase, and the growth and its data are gone after a load;
  - `spdk_lvol_open()` answers its own allocation failure with a NULL lvol, and the examine's
    `_vbdev_lvs_examine_finish()` dereferences it (the fork retries an open that fails for lack of
    memory, but not this NULL case);
  - `lvs_load()`'s three failures before it calls `spdk_bs_load()` (invalid options, -EINVAL; a
    failed allocation of the request or of the store, -ENOMEM) and `spdk_lvs_grow()`'s two -ENOMEM
    returns call back without destroying the `bs_dev`: the base bdev's descriptor leaks;
  - an unload of a store (a hot-remove of its base) does not see a store rename in flight: the
    rename then uses the freed store, or the unload leaves the blobstore loaded (the fork's
    `spdk_lvs_unload()` retries a blobstore -EBUSY, which changes the second outcome, not the
    first);
  - inflate and decouple take their channel's next allocation before the ops queued behind the
    previous one run, so a host write that needs an allocation on that channel waits for the
    whole operation (the fork's hydrate had the same pattern; fork change 55 makes it take turns
    with the writes).
- **Why it matters:** lost data of a thick blob, a NULL dereference at examine, a leaked
  descriptor that blocks the base's unregister, a use after free, and a write stall. dnv's lvols
  are thin, and its flows rename no store and call neither inflate nor decouple; the second needs
  an allocation failure, the third invalid load options or an allocation failure.
- **Where:** [docs/upstream/05-blob-thick-resize-during-persist.md](docs/upstream/05-blob-thick-resize-during-persist.md),
  [docs/upstream/11-bdev-lvol-open-calloc-failure.md](docs/upstream/11-bdev-lvol-open-calloc-failure.md),
  [docs/upstream/12-lvol-load-enomem-leaks-bs-dev.md](docs/upstream/12-lvol-load-enomem-leaks-bs-dev.md),
  [docs/upstream/13-bdev-lvol-rename-during-removal.md](docs/upstream/13-bdev-lvol-rename-during-removal.md),
  [docs/upstream/19-blob-inflate-decouple-hold-back-writes.md](docs/upstream/19-blob-inflate-decouple-hold-back-writes.md).

### B6. Shutdown paths of the lvol bdev still use a freed lvol

- **Today:** during shutdown, the close of a store's last open lvol bdev unloads the store, and
  `spdk_lvs_unload()` frees every lvol of the store before it calls back. Fork changes 47 to 49
  close three paths: a failed unload, and a failed close other than -ENOMEM, complete the bdev's
  destruct with 0 and log the error (SPDK's `spdk_bdev_finish()` takes a destruct error for a
  failed unregister: it logs the bdev's name, which a failed unload has freed, and removes the
  bdev from its list a second time), and a `bdev_lvol_delete` that arrives once the module's fini
  started is refused with -ESHUTDOWN. Left: an unregister whose callback holds the lvol and that
  ends in the shutdown unload of the store still uses the lvol that unload freed, for a delete
  already in flight when the fini starts (`_vbdev_lvol_destroy_cb`, which after an unload error
  calls `spdk_lvol_destroy()` on the freed lvol) and for
  `_create_lvol_disk`'s unregister when the bdev's alias cannot be added
  (`_create_lvol_disk_destroy_cb`, `_create_lvol_disk_unload_cb`). lib/bdev is not changed:
  `bdev_finish_unregister_bdevs_iter()` still removes a bdev from its list a second time when any
  other module's destruct reports an error during `spdk_bdev_finish()`. A full fix leaves the
  unload to those callers, which changes who unloads a store at shutdown.
- **Why it matters:** a heap use after free and a corrupted bdev list in a process that is
  shutting down; a crash there can lose the other stores' clean unloads, so that their next load
  is dirty. An agent avoids these paths when it unloads its stores before it stops the process
  (decision row 83).
- **Where:** `blobstore/spdk/module/bdev/lvol/vbdev_lvol.c`; fork changes 47, 48 and 49;
  [docs/upstream/14-bdev-lvol-shutdown-unregister.md](docs/upstream/14-bdev-lvol-shutdown-unregister.md);
  `docs/DECISIONS.md` row 83; `docs/fullstack/FEATURE_MAP.md` section 5.

### B7. SPDK's error bdev writes its corrupted copy at byte 0

- **Today:** in SPDK v26.09 the error bdev's `corrupt_data` on a write does not flip a byte of
  that write: it writes the corrupted copy at byte 0 of the bdev it wraps
  (`spdk-26.09/module/bdev/error/vbdev_error.c`, `vbdev_error_submit_request()`), and completes a
  failed copy with status 0. Under a mirror leg the leg misses the write (its blocks keep their old
  bytes) and its superblock slot A gets the corrupted copy. `lab.scrub` part (b) keeps the
  injection (one leg still differs from the others in one region) and checks both effects: slot A
  holds no valid superblock (for a host write, exactly the host's block with the byte flipped),
  the leg's newest superblock is still the mirror's, and after the repair every leg holds the
  other legs' copy. The error bdev, a test tool, is not changed.
- **Why it matters:** a test that uses `corrupt_data` to make one copy differ gets a missed write
  and a damaged superblock slot, not a flipped byte; a test that checks only one effect can pass
  for the wrong reason.
- **Where:** `lab.scrub` (`lab/dnvlab/flows_m6.py`); `docs/fullstack/FEATURE_MAP.md` section 5,
  working choice 27 of the leg cases;
  [docs/upstream/06-bdev-error-corrupt-data-write-offset.md](docs/upstream/06-bdev-error-corrupt-data-write-offset.md).

### B8. `bdev_nvme` reads "enabled" during a reconnect, and the leg step can re-add too early

- **Today:** the CN agent's leg step re-adds an out leg once `bdev_nvme_get_controllers` lists its
  controller in state `enabled` (`lab/dnvlab/legs.py`). After a failed reset, SPDK v26.09's
  `bdev_nvme` clears `resetting` and starts an asynchronous disconnect, which clears the
  controller's failed flag, before it sets `reconnect_is_delayed`: in that moment the state reads
  `enabled` (SPDK's master reports the window as `reconnect_is_delayed`). A probe that lands there
  re-adds the leg; the re-add's fill fails at its first write and the leg goes out again with its
  missed map; the next leg steps read the controller reconnecting and wait; a later one, after the
  reset succeeds, re-adds it, with the data intact. The lab's fill check measures a fill started
  again from its last start and holds each earlier start to what it missed. The probe stays as
  designed (decision row 94).
- **Why it matters:** a misread costs one failed fill and its error lines, and no time: a member
  leg is re-added at the first pass that reads the controller enabled, as it would have been; a
  joining leg is removed at that pass and added at the next. The misread adds a remove and an add
  whose fill fails or which is refused. A steadier sign (`enabled` on two reads a pass apart)
  would delay every re-add. `lab.leg_deadline` part (e) can meet the window.
- **Where:** `lab/dnvlab/legs.py`; `docs/fullstack/FEATURE_MAP.md` section 5, working choice 8 of
  the leg cases;
  [docs/upstream/16-bdev-nvme-enabled-during-reconnect.md](docs/upstream/16-bdev-nvme-enabled-during-reconnect.md)
  (not a bug to post: master fixes it); `docs/DECISIONS.md` row 94.

### B9. The used-cluster set leaves out an unmap's cluster in a blob without an extent table

- **Today:** `spdk_bs_get_used_clusters()` (and the RPC `bdev_lvol_get_lvstore_used_clusters`)
  includes the metadata region, every cluster a blob maps, every cluster claimed by an allocation
  or still held by a release whose metadata is not on disk, and the cluster of a failed insert
  once a metadata write that maps it was submitted. One exception leaves out a cluster that the
  metadata on disk may still map: a blob without an extent table
  (`spdk_blob_opts.use_extent_table` false) releases a cluster that an unmap frees before its
  metadata is written.
- **Why it matters:** a data bitmap built from the set could leave out such a cluster, and a leg
  filled with that bitmap would lack the cluster's data once a reload maps it again. An lvol's
  blob always has an extent table, so dnv's stores do not meet it; a direct caller of lib/blob
  with such blobs does.
- **Where:** `blobstore/spdk/include/spdk/blob.h` (`spdk_bs_get_used_clusters()`); fork changes 35
  and 58; `mirror/design/CONTRACTS.md` section 1, item 1.

### B10. The batched scan can fall back to the serial scan without a log line

- **Today:** every lvol store load that recovers takes the batched scan (`recovery_qd` 16, fork
  changes 61 and 62; no switch). It falls back to the serial scan when an allocation fails or a
  buffer's size would overflow. Four of its fall-backs, all before the scan starts, log nothing:
  the batched context cannot be allocated, the metadata region has length 0, the scan buffer's
  size would overflow, or the scan buffers cannot be allocated. The other fall-backs log "Falling
  back to serial blobstore recovery: <reason>"; a failed allocation of the page summaries turns
  off the summary replay with a notice; a failed read or invalid metadata fails the load.
- **Why it matters:** a load that falls back silently is correct but takes the serial scan's time,
  one metadata page read at a time, and nothing says so. Only a check that wants the batched
  path's own lines sees it: the kit's `extended.batched_problems` wants each "Performing recovery
  on blobstore" line followed by one "Starting batched blobstore recovery" and one "Batched
  blobstore recovery completed" line, not only no fall-back line.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`bs_load_replay_md_batched()`,
  `bs_recovery_batched_fallback()`); `perf/dnvperf/extended.py` (`batched_problems`);
  `perf/README.md` working choice 83; `docs/DECISIONS.md` row 137.

### B11. About 45 direct loads in `blob_ut` run one recovery mode only

- **Today:** in `blob_ut`, every dirty load through its load helpers (`ut_bs_dirty_load()` and the
  `md_size` and grow tests' helpers: 288 loads in 24 tests over five configurations) runs a second
  time in the other recovery mode, serial or batched, over a copy of the device, and the two must
  rebuild the same masks, free clusters and device. About 45 other direct `spdk_bs_load()` calls,
  mostly upstream's power-failure and dirty-recovery tests, run one mode only and are not audited.
- **Why it matters:** a difference between the two scans that only those tests' states would show
  is not caught by the unit tests.
- **Where:** `blobstore/spdk/test/unit/lib/blob/blob.c/blob_ut.c`; fork changes 63 and 65.

### B12. Two lease limits: IO already below the gate, and a stalled old primary

- **Today:** a deposed primary's lease flag is set no later than T + L + P + J: T is when it
  processed its last successful leg completion (no later than the last fence confirmation), L the
  lease, P the lease check's period, max(L/16, 10 ms), and J that poller's lateness, which the code
  does not bound. The new primary opens no earlier than T + L + M (M the margin). At the defaults
  (lease 4 s, leg deadline D 2 s, margin 3 s) the flag is set by T + 4.25 s, the new primary opens
  at T + 7 s, and a stall of the old primary of up to M - P = 2.75 s is tolerated. Two limits hold
  at any timers:
  1. **IO already below the gate when the flag is set is not checked again.** Leg-free IO waiting
     there (the lvol's retry after -ENOMEM, a frozen blob's queue, the stripe's wait for memory)
     still completes, with success, once what it waits behind ends: behind a write hung on a
     filling leg, as late as the flag + D + 0.1 s (2.1 s at the defaults). The same holds when the
     flag moves to "held, not serving". Closing it would add a second read of the flag to every
     IO's completion.
  2. **The flag is set by a poller, and contact is stamped when a completion is processed**
     (`dnv_legio_done()`), not when the IO was sent. A whole-process stall of the old primary that
     ends later than M - P after the last fence confirmation, with successful completions waiting
     in its sockets, stamps contact at the stall's end; its flag is then set up to L + P + J after
     that, and the two primaries can overlap.
- **Why it matters:** the first lets a deposed primary complete a host command that needs no leg
  IO after its lease is lost; the second lets two primaries serve at once after a long stall of
  the old primary's whole process, which is the hazard the lease wait guards. The module checks
  no relation between its timers; the lab's timer rule (`timer_problems()`, run at the start of
  every failover case of the lab and the kit) holds D + 0.1 s < 11 L / 16 and
  M >= L/16 + 0.5 s.
- **Where:** `mirror/docs/DESIGN_ISSUES.md` 21; `mirror/module/dnv_mirror_core.c`
  (`dnv_lease_poll()`), `mirror/module/dnv_mirror_io.c` (`dnv_legio_done()`);
  `lab/dnvlab/failover.py` (`timer_problems()`); `docs/DECISIONS.md` row 141.

### B13. A failed write can be seen by a concurrent read and then lost

- **Today:** a write that fails on every healthy leg may still have landed on one of them (for
  example a write ended by the deadline's reset after the DN wrote it). A read issued while that
  write is in flight can return the new data from that leg; the region is then equalized from the
  source, which may hold the old data, and a later read returns the old data. The write was never
  acknowledged, so no acknowledged write is lost, but one read saw data a later read does not. The
  mirror's data checker treats a block whose write failed as indeterminate until its next
  successful write. Two sets of smaller readings are accepted as they are too: choices the design
  left open (for example that the failure time in the status is wall-clock milliseconds), and
  readings made during the implementation, among them the shutdown behaviour, which
  `mirror/design/IMPLEMENTATION.md` and `mirror/docs/INTEGRATION_NOTES.md` ("Shutdown") describe.
- **Why it matters:** a host that reads during a failed write may see data that later disappears;
  a checker that counted it as a lost write would report a false loss.
- **Where:** `mirror/docs/DESIGN_ISSUES.md` 8, 10 and 13; `mirror/design/DESIGN.md` 5.2 step 8
  and 8.3; `docs/DECISIONS.md` row 86.

### B14. The mutant `no_epoch_drain` is not caught

- **Today:** the mirror's mutant `no_epoch_drain` (a fill does not wait for the epoch drain after
  it publishes the filling bit, `mirror/design/DESIGN.md` 9.2 step 2) is caught by no test. It is
  judged equivalent: the fill's per-region copy barrier drains every in-flight write of the region
  before the region is copied, and the todo bitmap is published before the filling bit, so the
  drain does not change what a promoted leg holds in this implementation. The mutant runner marks
  it expected-equivalent, so MISSED is its expected verdict, and its catcher
  (`load_with_faults`) still runs as a check that it breaks nothing else. The drain stays in the
  design.
- **Why it matters:** the drain has no test that fails without it. A change that weakens the copy
  barrier would leave the drain as the only guard, untested; and a run in which the mutant turns
  CAUGHT passes without notice.
- **Where:** `mirror/test/harness/run_mutants.py` (`no_epoch_drain`); `docs/DECISIONS.md` row 86.

### B15. The lineage hold is only a pending row

- **Today:** before it removes a leg whose re-add was refused -ESTALE and adds it again with
  `wipe`, the CN agent reads the leg's superblock; a forced-start record that no confirmation
  names holds the leg: a pending row naming the record, the event `lineage_held`, nothing
  written, until a person confirms the wipe of that leg with that record
  (`Record.confirm_lineage_wipe`). Nothing else in the lab knows that the leg is held: a replace
  or a leave of the held leg, or its DN's side delete once the record drops the leg, still
  destroys its data with no confirmation. In the lab only tests do these.
- **Why it matters:** `main`'s worker repairs by itself, so a port needs the hold in the worker's
  repair as well, or a repair destroys the lineage a person was asked to judge.
- **Where:** `lab/dnvlab/legs.py` (`forced_record()`), `lab/dnvlab/model.py`
  (`confirm_lineage_wipe()`); `lab.md_forced_start` and `lab.data_forced_start` part (c);
  `docs/fullstack/FEATURE_MAP.md` R7 and section 5, working choice 3 of the lineage rule;
  `docs/DECISIONS.md` row 90.

### B16. Limits of clone and transfer

- **Today:**
  - A failover of the source pool in mid-clone (P-76) is shown by a planned handover of the source
    pool (`lab.clone_source`), not by a kill of its primary.
  - The transfer's namespace has nsid 1, where `main` gives it the origin's index. Nothing in the
    lab depends on it: the transfer's subsystem holds one namespace.
  - A new primary's hydrator may start before its term's lease wait (the CN agent's step 13), as
    the store's dirty load also writes before it; the DN fence protects both, and the lease wait
    gates only the host-visible serving (step 14).
  - A clone whose source was missing when its store loaded is no base until the source is back:
    no gate attach, no hydration, and its detach is refused (decision row 135).
  - While a clone of a transfer is not detached, the record does not refuse the removal of the
    transfer's namespace alone (`remove_namespace`), the delete of the source pool, or a cntlr
    added later to either pool (`add_cntlr` takes the lowest free slot; the clone's `paths` and
    the transfer's `hosts` are fixed when they are recorded, so a new cntlr has no path to the
    source and is not admitted). The lab's flows do none of these.
  - During a clone, a host discard of a cluster not copied yet frees nothing and is not
    remembered: the hydration copies the cluster later, and it reads the source's bytes (the
    accepted difference (18) from `main`).
- **Why it matters:** a port must enforce what the record does not, and a kill of the source
  pool's primary in mid-clone is covered only through the path a planned handover takes.
- **Where:** `lab/dnvlab/clones.py`, `lab/dnvlab/model.py`; `docs/fullstack/FEATURE_MAP.md` R23 to
  R25, section 4 difference (18), section 5, working choices 8 and 16 of clone and transfer;
  `docs/fullstack/PARITY.md` P-76; `docs/DECISIONS.md` row 135.

### B17. No keep-alive probe of a clone's source while no hydrate call runs

- **Today:** SPDK's initiator acts on no missed keep-alive and the CN has no command timeout, so
  the agent's hydrate call is the keep-alive probe of a clone's source: its connection times out
  at `clones.SRC_KATO_S` (10 s, SPDK's keep-alive timeout). With no answer and nothing of the
  call's range mapped meanwhile, the agent aborts its own process's connections to every path of
  the source (`source_reset`); with some of it mapped it records `source_slow` and resets nothing.
  No probe runs while no hydrate call does: the hydration held, the level `no_clone` or below,
  has-data clusters not known yet, or nothing left to copy.
- **Why it matters:** a source that goes silent while no call runs is noticed only at the next
  hydrate call; until then nothing resets its connections.
- **Where:** `lab/dnvlab/clones.py` (`SRC_KATO_S`); `docs/fullstack/FEATURE_MAP.md` R23 step 5a;
  `lab.clone_source` part (c); `docs/DECISIONS.md` row 73.

### B18. Gaps of the mirror harness's tests

- **Today:**
  - `mirror/design/TEST_PLAN.md` 4.23 (a hung superblock write) is tested only through the
    lease's rule on writes held for a whole lease (module test 23, `hung_superblock_write`). Its
    other rule, a superblock write in flight for a lease plus a deadline, needs a reset that
    never ends, which no stock bdev gives (a hold bdev in `dnv_tgt` would be new code); it is not
    tested.
  - Module test 25 (`saved_map_other_lineage`) checks the fill's mode and its count of compared
    regions only when the status reports them: an empty mode, or no `compared_regions` counter,
    passes those two checks. The data bitmap's request, the filling state at it and the equal
    legs are always checked.
  - Module test 27 (`fill_under_read_load`) runs a load that only reads (`write_pct` 0), so its
    journal holds no write of its own and its verify accepts any older seed or zeros. What it
    shows is that each fill ends while the reads run; the content is checked by the legs'
    compare and the pattern's verify at its end.
  - Module test 29 (`replace_wipe`) and `lab.data_leg_replace` part (e) check only that the new
    leg's superblock names the mirror after the replace, which the promotion would make true even
    without the zeroing. `fill_ut`'s `t_replace_wipe` pins the zeroing (both slots zero before the
    fill); a check of both slots while the new leg fills would race the fill.
  - The harness's tests run on malloc legs in one machine, over loopback; the lab covers the full
    stack.
- **Why it matters:** a regression in the hung-write rule, a lineage's saved map, a fill's data
  under reads or the replace's zeroing can pass the harness.
- **Where:** `mirror/test/harness/test_module.py` (tests 23, 25, 27 and 29),
  `mirror/test/harness/README.md` ("Tests 21-27"); `mirror/test/unit/fill_ut.c`
  (`t_replace_wipe`); `mirror/design/TEST_PLAN.md` 4.23.

### B19. The lvol bdev's RPC handlers have no unit test

- **Today:** `vbdev_lvol_ut` compiles `vbdev_lvol.c` but not `vbdev_lvol_rpc.c`, so no RPC handler
  of the lvol bdev module has a unit test, the fork's among them: the `md_size` parameter of
  `bdev_lvol_create_lvstore` and the `md_size` field of `bdev_lvol_get_lvstores` (fork change 34),
  `bdev_lvol_get_lvstore_used_clusters` (36), `bdev_lvol_get_allocated_clusters` (39),
  `bdev_lvol_hydrate` and `bdev_lvol_detach_parent_bdev` (53). `make lint-rpc` checks the schema,
  the CLI, the documentation and the decoders, not which value a handler passes on or reports. The
  unit tests cover everything below the handlers (for the two cluster RPCs, the paging helpers
  too); the F-suite scripts `md_size.sh`, `used_clusters.sh`, `allocated_clusters.sh` and
  `esnap_hydrate_detach.sh` cover these handlers on the lane.
- **Why it matters:** a handler that passes on or reports a wrong value is found only by a lane
  run, not by `make unit-run`.
- **Where:** `blobstore/spdk/module/bdev/lvol/vbdev_lvol_rpc.c`;
  `blobstore/spdk/test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut.c`; `blobstore/spdk/test/lvol/dnv/`.

### B20. The stock stack's raid superblock can outlive a failed case

- **Today:** the performance kit's stock stack makes SPDK's raid1 with a superblock, which sits on
  each leg. Its teardown deletes the raid with SPDK's `clear_sb`, in a step of its own that runs
  even after an earlier step failed, which clears the superblock on every leg in the raid. A leg
  out of the raid at that moment (a case that failed while degraded), a clear that failed (SPDK
  only logs it) or a CN that died leaves one behind, and no later bring-up can clear it: SPDK's
  examine assembles a raid only from bdevs whose uuids its superblock lists, and each case's legs
  have new ones. On real drives the next stock-type case whose legs land at the same place
  (`stock_forklvol` right after `stock`, the next bring-up in `x_cores_stock`'s sweep) is then
  refused at its raid ("File exists"); a later one can come up if a case in between wrote over the
  leg's first block. Image disks made fresh for each World do not keep it. Clearing each leg's
  first block before every raid create (through an lvol store made and deleted on the leg, or an
  NVMe Write Zeroes) would cover these paths; it is not done (decision row 66), and it would need
  a test against real SPDK with a planted superblock.
- **Why it matters:** on drives, one stock case that ends abnormally can make the next stock-type
  case fail; a stock failure in a run is to be read together with what follows from it.
- **Where:** `perf/dnvperf/stacks/stock.py`; `perf/README.md` working choice 75;
  `docs/DECISIONS.md` row 66.

### B21. `dnv_blk4k` neither counts nor bounces a write the NVMe driver could cut

- **Today:** a write that SPDK's NVMe driver would cut by its buffer layout (on a controller
  without SGL support, an iovec boundary inside the IO that is neither on a 4 KiB page of memory
  nor at a multiple of 4096 bytes of the IO) is neither counted nor bounced by the adapter. The
  adapter's design note argues from SPDK's code that on the DN path and on the raw case's adapter
  rows every iovec of a write that reaches the adapter starts on a 4 KiB page and is a whole number
  of 4096 bytes long, so the buffer-layout split never fires there (and could cut only at a
  multiple of 4096 bytes if it did); the transfer-limit split cuts at multiples of 256 base blocks
  from a start on a multiple of 8; and NOIOB 0 means no stripe split: every 4 KiB block reaches the
  drive inside one command. The argument is made for the AWS instance-store controller (no SGL
  support, PRP lists only, NOIOB 0, MDTS 5 = 128 KiB, one format of 512-byte blocks); its 4 KiB
  memory page is implied by the kernel's 128 KiB limit at MDTS 5. The drive's torn-write
  prevention boundary (NTWPB, 1 GiB) never falls inside a 4096-aligned block; the adapter declares
  none, so a write larger than 4 KiB may cross it, which the adapter's 4 KiB promise does not
  cover.
- **Why it matters:** a user of the adapter with other buffers, or a controller with other limits,
  is outside the argument: a cut inside a 4 KiB block would break the 4 KiB atomicity the adapter
  promises, and nothing would show it. A counter in the status of writes whose inner iovec
  boundaries are off a page or off a multiple of 4096 bytes would show it; a bounce buffer for
  such writes (a copy on the data path) would prevent it. Neither is built (decision row 62).
- **Where:** `blk4k/design/DESIGN.md` 4.7, 9 and section 14, point 9; `blk4k/module/dnv_blk4k_io.c`;
  `docs/DECISIONS.md` row 62.

### B22. Two defects of the performance kit's plan and preflight

- **Today:**
  - `perf/run_perf.py --plan` counts one event of each kind of `x_failover` in its time estimate
    and its `reps` column, where the case runs `timing.reps` of each (3 on the AWS template,
    `aws-reduced` included), each a writer of three runtimes. The estimate is short in other
    steps too (a rebuilding copy larger than the volume, the capped copies, the stock stack's
    full copy at its degraded step, md's check under md's default ceiling, the snapshot
    measurements' pause writer, `dnv_base`'s catch-up copy): on the AWS layout these add about
    0.7 h to both `aws-full` and `aws-reduced`. It stays as written; on the lane its allowances
    are generous (the cases take about a third of it), and on `tiny-2cpu.json` it is generous
    all the same.
  - The preflight's `ok` line for the layout (`scripts/vm/preflight.sh`) drops the leading "/" of
    an absolute `--layout` given without `--stage`: it strips the stage's path from the layout's,
    and with no stage that prefix is "/". The check itself reads the right file.
- **Why it matters:** a session's time checks must use measured times, not the estimate; the
  preflight's line names a wrong path.
- **Where:** `perf/run_perf.py`; `perf/README.md` working choices 47 and 80;
  `scripts/vm/preflight.sh`.

### B23. Limits of the AWS measurements

- **Today:** the figures measured on AWS (`docs/MEASURED_VALUES.md`) come from one i4i.metal box
  with every process on it, NVMe/TCP over loopback. Every stock and dnv point ran once, with no
  error bars (the failover case keeps three events of each kind; the unclean-load tool three
  repetitions per point). High queue depths reach the drives' own write ceiling, AWS's 220,000
  random-write IOPS per drive, where the SPDK stacks' random writes at queue depth 128 stand; no
  read from one drive reached the read ceiling of 400,000. The drives were new and far from full
  (the first written whole once, the others only as far as the cases wrote). The kernel stack has
  no core set: its work runs in kernel threads nobody pins, so the stacks are compared by the
  box's CPU time per IO and by latency, not by throughput on equal cores. SPDK's pollers look
  fully busy to the operating system (the table's "CN busy" column holds the true share).
  `dnv_blk4k` is under every SPDK stack and under none of the kernel's (the raw case's adapter
  rows show what it costs). The drives have 512-byte blocks: the kernel stack's volumes have
  512-byte blocks and the SPDK stacks' 4096, and every measured IO is at least 4 KiB.
  The drives lack Write Zeroes, so zeroing a new cluster writes real zeros. 4 KiB atomicity rests
  on AWS's torn-write prevention, not on the drive's standard fields: the run supports no
  crash-consistency claim. The failover and dirty-load figures were taken with a 10 s lease, a
  3 s leg deadline and the serial scan at metadata ratio 100, not with the prototype's defaults
  (a 4 s lease, a 2 s leg deadline, the batched scan, ratio 10).
- **Why it matters:** no figure includes the cost of a real network; a difference smaller than the
  unknown run-to-run spread cannot be read; failover and dirty-load times at the defaults are not
  measured on that hardware.
- **Where:** `perf/aws/README.md` section 15; `docs/MEASURED_VALUES.md`.

### B24. Latent defects of the build and test scripts

- **Today:** none affects a gate; most are latent or need a deliberate unusual setting.
  - A `-j` in an inherited `MAKEFLAGS` environment variable is overridden by the injected
    `-j$(JOBS)`: with `MAKEFLAGS=-j2` in the environment, `make` still runs `JOBS` jobs at once.
    `JOBS=` and a `-j` on the command line work as documented.
  - The nm audit passes a binary without `spdk_bs_init` as "no lvol stack", even where the fork's
    stack is expected. A stripped binary falls back to `nm -D`. No binary is stripped, and
    `make check-app` covers `dnv_tgt`.
  - For the mirror harness's suites, the verdict in `summary.txt` is the harness's exit status
    plus the sanitizer scan, with no count check: a run with `--only`, a wrong `--repeat`, and
    `no_epoch_drain` turning CAUGHT all pass it.
  - A case reported twice counts by its last line. Only a stock stage, which accepts exit status
    1, could hide a FAIL this way, and no script reports a case twice.
  - The run's own ssh messages (for example `Connection to <host> closed by remote host.`) can
    reach `out.log` and the 40-line fallback in `summary.txt`. These are build-host files;
    `make check` would catch a machine name or address before a commit.
  - The check of `DNV_VM_DIR` accepts some odd values, for example a folder under `/var/lib` or
    `/opt`; `scripts/vm/clean.sh` does not compare `--vm-dir` with the marker's `vm_dir`.
  - In `scripts/stage.sh` the copy loop of a glob entry returns 1 when its last match is not a
    regular file, which stops the script without a message. Every glob entry matches regular
    files only.
  - In `scripts/stage.sh` the `test/` rule is a string test, and the leak check does not follow
    symbolic links. Each stage holds 5 relative links, all SPDK's own (in
    `spdk-26.09/scripts/pkgdep/`).
  - A sanitizer runtime that the build host cannot resolve ("not found") is silently not copied
    into the stage, and the stage's binary classification lacks the nm audit's `nm -D` fallback.
    The test machine's preflight `ldd` still reports the missing library.
  - An `f-<name>` script whose cases are not listed in `FSUITE_CASES` always fails;
    `issue3113_md0_race.sh` prints no `DNV-RESULT` line, so it runs through the `run` command. On
    stock stages, exit status 1 is accepted for every script.
  - The leak check of `scripts/stage.sh` uses `grep -rI`, so a NUL byte in a staged text file would
    hide a host-path leak in that file.
  - The lab's `failover.handover()` waits, after the promotion, until the old primary's released
    gates read `no_base` (`released_gates`, at most the release deadline and 2 s): an RPC error on
    the old CN in that wait fails the handover although it was good, one slow RPC can run past the
    bound by the client's timeout, and a gate still suspended at the bound ends the wait without a
    log line (`settle_s` near the bound is the only sign).
- **Why it matters:** each can mislead a run's verdict or let a leak through in a setting the
  scripts do not expect; none changes a result the scripts report today.
- **Where:** `Makefile`; `scripts/nm-audit.sh`; `scripts/vm-run.sh` (`summarize`);
  `scripts/lib/common.sh` (`dnv_check_vm_dir`); `scripts/vm/clean.sh`; `scripts/stage.sh`;
  `lab/dnvlab/failover.py` (`handover`, `released_gates`).

### B25. Latent defects of the mirror harness's plumbing

- **Today:**
  - `scripts/vm-run.sh --env DNV_RESULTS_DIR=...` redirects the harness's results away from the
    folder that is collected: the results then stay on the test machine, and `summary.txt` falls
    back to the end of `out.log`. On the build host `DNV_RESULTS_DIR` is the collection folder;
    on the test machine the wrapper sets it for the harness; the two meet only through a
    deliberate `--env`.
  - Under `scripts/vm-run.sh` the harness's results folder lies outside the stage, so the
    `run_dir` fields of `summary.json` stay absolute (`/var/tmp/dnv-spdk-prototype/runs/...`). The
    harness's README says so, but the docstring of `display_path` in
    `mirror/test/harness/common.py` ("results files keep no absolute path") claims too much.
  - After the re-exec under sudo, the `SUDO=()` lines of `mirror/test/harness/run_all.sh` are
    dead code, and sudo prints "'-E' is ignored" for `sudo -E`, which is harmless: the `DNV_*`
    values are passed through `env`.
- **Why it matters:** a redirected run loses its collected results; the docstring misleads a
  reader about what the results files hold.
- **Where:** `scripts/vm-run.sh`; `mirror/test/harness/common.py` (`display_path`);
  `mirror/test/harness/run_all.sh`.

### B26. Gaps of the portability check

- **Today:**
  - The only generic home path it looks for is the Linux home folder prefix. It misses
    home-relative forms (`~/...`, `$HOME/...`), the root user's home, and macOS and Windows homes
    (`/Users/...`, `/mnt/c/Users/...`). Run-time user or host names are not patterns: they would
    match ordinary words such as "dev" or "build".
  - Reference-style Markdown links, `href` and `src` attributes, and link targets that contain
    parentheses are not checked. The tree has none.
  - It reads the working copy, not the staged content, so a leak that is staged while the
    working copy is clean passes; `make check` in a fresh clone reads the committed content.
  - Its own three files are exempt from the generic home-folder and private-address rules; they
    are still scanned for the original login, subnet and machine names.
  - Escaped forms (`\/`, `%2F`), UTF-16 and compressed content are not decoded. The tree has none.
  - A misspelt section name in `scripts/check_portable.conf` silently disables its rule, and a
    glob that matches nothing is not reported.
  - Citations are checked only against `spdk-26.09/`. After `scripts/bootstrap.sh --release-only`
    (which creates only `spdk-26.09-rel/`), `make check` skips every citation with a note.
- **Why it matters:** a leak in one of these forms, or a broken link of these kinds, passes
  `make check`.
- **Where:** `scripts/check_portable.py`; `scripts/check_portable.conf`.

### B27. Harmless messages

- **Today:**
  - The mirror's speed item 5 (`replace_copy`) ends "Cannot allocate memory" with the default leg
    size on a machine with 2048 hugepages, so a full speed run exits 1 (VERDICT FAIL); it is
    measured with `--only 5 --replace-leg-mb 256`.
  - gcc 15 prints a note about `-mavx10.1` on every compile that uses SPDK's own `-mno-avx10.1`
    flag. The flag is SPDK's, and `-Werror` is not affected.
  - The git of Ubuntu 26.04 prints "warning: refs/tags/v26.09 ... is not a commit!" when the
    bootstrap clones the tag. The bootstrap checks the commit id.
  - Debug information inside the ELF files holds the build host's compile paths. Stages are
    otherwise free of host paths.
  - `make check` stops with status 2 when git fails for any reason other than "not a git
    repository", for example in a clone owned by another user, as in a root-owned container
    mount. There, `git config --global --add safe.directory <path>` lets it run.
- **Why it matters:** none signals a defect; each looks like one to a first reader.
- **Where:** `README.md` sections 3 and 4; `mirror/README.md`;
  `mirror/test/harness/test_speed.py`; `scripts/bootstrap.sh`; `scripts/check_portable.py`.

## C. Work not done

Runs, tests and features the prototype does not have. Each entry says what it would take.

### C1. The failover times with today's settings are not measured on real hardware

- **Today:** The lab and the kit run with a lease of 4 s, a leg deadline of 2 s, a lease margin
  of 3 s, the slice stores at metadata ratio 10 and the batched dirty scan (fork changes 61 and
  62). The kit's failover cases run on the lane (`x_failover`, `x_resync` and `x_unclean` in the
  lane matrix; `x_failover`, `x_unclean` and the hazard case `x_stale_read` in the matrix
  `failover`) and on a 2-vCPU machine (`perf/layouts/tiny-2cpu.json`); there their numbers are
  discarded. The failover times measured on real drives were taken with a lease of 10 s, the
  serial scan and ratio 100, on one i4i.metal over loopback with the kernel host: a planned
  handover paused the host 13.5 s (12.4 s of it the lease wait) and a takeover after a `kill -9`
  70.8 s (most of it the dirty load of the store's 528,332 metadata pages)
  (`docs/MEASURED_VALUES.md`). With today's settings the same phases give, by arithmetic and not
  by a measurement, about 1.1 s for a handover (the bring-up alone: the lease wait is skipped on
  evidence) and about 7.3 s for a takeover (about 0.34 s to the fence, then the lease and the
  margin, 7 s), with the dirty load of that layout's slice at ratio 10 (53,226 pages, read in
  chunks) expected well inside that wait. The steady-state cost of the lease change is not
  measured either: by reading the code, it adds nothing to a per-IO path but one instruction on
  the gate's queue path, and the batched scan changes only load and recovery code.
- **Why it matters:** "a failover pause under 10 s on real hardware" rests on that arithmetic.
  The figures also leave out the time a worker needs to notice a dead primary (C12): the kit
  promotes the standby right after the kill.
- **What it would take:** `x_failover`, `x_resync` and `x_unclean` with today's settings on a
  machine with real drives, and the kit's headline cases there for the steady state, against the
  measured table; whether to run it is a decision (A16). With the DNs on other machines, the lab
  and the kit must first place one role per machine (C3).
- **Where:** `perf/dnvperf/matrix.py` (the matrices), `perf/dnvperf/extended.py` (the failover
  rows and their checks), `perf/README.md`, `docs/MEASURED_VALUES.md`; the timers:
  `docs/fullstack/FEATURE_MAP.md` section 1, `lab/dnvlab/model.py`; `docs/DECISIONS.md` rows 139
  and 140 (the arithmetic).

### C2. What was never measured

- **Today:** the prototype's measured figures are in `docs/MEASURED_VALUES.md`: one AWS i4i.metal box
  (real drives, every role a process on the one box, NVMe/TCP over loopback, the release build, a
  lease of 10 s, the serial dirty scan, one run per point), a 2-vCPU VM (a lease of 4 s and the
  batched scan, no real drive, functional runs whose times do not carry over), emulated devices on
  two test VMs, and pass-or-fail results of the WSL2 lane. The design asked for these measurements,
  and none of those setups made them:
  - **Failover and the store on real hardware.**
    - The planned handover, the takeover and the resync after a takeover (`x_resync`) with the 4 s
      lease, the 2 s leg deadline and the batched scan, on real drives (C1); the batched dirty load
      has been timed only on the 2-vCPU VM (0.167 s for 6,140 metadata pages).
    - A whole-node takeover: the dirty load of every slice's store on the one app thread, at 256
      volumes and at the chosen cluster size, metadata ratio and slice size; its total time, the RPC
      latency, and the first-write latency of the healthy pools meanwhile.
    - A block-by-block compare of every leg after the primary is killed under write load, on real
      drives (the AWS resync case equalizes regions and compares nothing; the lane's cases compare).
    - A deposed primary torn down while faults are injected under the store during first writes or
      during a snapshot, with and without a held gate, without one write reaching a leg.
    - `main`'s failover on the same box: the kit's kernel stack has no failover, which needs
      `main`'s agents. A resync with an all-ones bitmap (a full compare): the lab answers a mirror's
      start with the token-0 bitmap only. md's bitmap resync of the kernel stack: it needs a crash
      of the box.
  - **Leg failure.**
    - A DN's process stopped with `SIGSTOP` under IO, and when the mirror gets its IO back, with (a)
      `transport_ack_timeout` plus the mirror's own deadline and `spdk_bdev_reset()`, and (b) legs
      attached through the C API with a short admin timeout.
    - A controller reset plus reconnect to a healthy DN: its time, and the error burst it causes on
      every other leg of that DN.
    - How `TCP_USER_TIMEOUT` behaves on the test kernel, and when kernel TCP gives up without it.
    - Rebuild and resync throughput over a real network, and for a 1 TiB leg (a full copy is at best
      about 15 minutes on 10 GbE, computed).
    - A DN restart at scale: 256 mirrors with a leg on one DN, each taking its leg back.
    - The first write into a map block not yet dirty, over NVMe/TCP, for the chosen region and
      map-block sizes.
    - The cost of the lease's leg probes at 256 pools times their slices times three legs, and a
      lease length that fits it.
  - **Hosts.**
    - What a held busy volume does to the bdev IO pool and the buffer pools of other volumes; holds
      on host kernels other than the lane's and the AWS box's 7.0.
    - A planned handover seen by a host with the 7.4-rc5 multipath rule (IO fails at once when no
      path is usable; C4).
    - The IO scheduler of each path device (`nvmeXcYnZ`), and every host rule the design relies on,
      on the distribution kernel itself.
    - Whether a Linux host keeps its device when a namespace is removed and added again, with the
      same NSID and identifiers, under one subsystem pause.
    - The Identify data a host sees from the primary and each standby during a rolling upgrade (the
      firmware revision) and during a resize (the size).
    - The race between an IO-queue Connect and host removal: it should end in an RPC timeout, never
      in a false success.
    - The app thread's load with thousands of `bdev_nvme` controllers and admin queues, and the cost
      of frequent subsystem pauses and ANA log builds with many namespaces and hosts.
  - **The store.**
    - A power cut at every step of snapshot create and snapshot delete, and inside an allocation with
      a second write into the new cluster in flight; 4 KiB write atomicity under a power cut, through
      the mirror and NVMe-oF onto drives of 512-byte blocks. The lane kills processes; AWS cannot cut
      power (C5).
    - What a read after deallocate returns on a drive that makes a promise (the AWS drives make none,
      `dlfeat` 0); the time of a Write Zeroes of 1 MiB and of 16 MiB on a drive with a native one
      (the AWS drives have none).
    - The cn agent suite's isolation case itself, on a base whose unmap leaves the data in place.
    - The fill rate of a volume that grows as it fills (the kit grows no slice).
    - After a metadata write error: what the store does with further IO, partial or slow base
      failures, and the rule that the layer below latches its first error.
    - First writes that cover a whole cluster, and first writes over more than one CN channel.
  - **The node.**
    - Idle and loaded CPU and hugepage memory at dnv's limits (1024 sides on a DN, 256 cntlrs on a
      CN), with the pool sizes set on purpose.
    - The whole stack with `--no-huge`.
    - SPDK v26.09's out-of-tree passthru example built against an installed SPDK.
    - `spdk_bdev_unquiesce()` from a thread other than the one that quiesced (the gate does not use
      quiesce).
  - **The mirror's rules.**
    - A model of the mirror's rules that also covers the region map, timing, imperfect fencing and
      the lease; `sbmodel.py` covers the superblock and start rules without time. It would settle
      whether the one-leg grant must be renewed at each term.
    - Crash-and-compare runs with faults drawn at random over a run, and with a power cut.
  - **The AWS figures themselves.** A second sample of every stock and dnv row (each point ran
    once: no error bars; B23), and any figure over a real network between machines (C3).
  - **Only if several active cntlrs are taken up again (D8):** a host test of the ticket
    assumptions (the tag walk at queue depth 1; the two refusal statuses injected, the retry's
    path, queue, tag, count and final error); independent targets with one subsystem NQN, all
    optimized, under Linux round robin on every supported kernel; the refusal rate in count-only
    mode on real commit workloads; a model check of the ticket argument and a data oracle; a
    relay-to-owner link reset while the counter's low 32 bits are above 2^31; whether an NVMe/TCP
    loopback inside one SPDK process works reliably, and its cost per IO.
- **Why it matters:** every performance figure rests on one box over loopback with a 10 s lease, a
  3 s leg deadline and the serial scan, and the failover times of today's defaults rest on a 2-vCPU VM and
  arithmetic. Node sizing, the lease length at scale, a whole-node failover time, a host support
  statement and any crash-consistency claim need the measurements above; without a power cut the
  prototype supports no crash-consistency claim.
- **What it would take:** on AWS, the matrix `failover` and `x_resync` on the measured layout
  (`perf/layouts/aws-stage-a.json`) with the release build, and the matrix `aws-full` for repeated
  headline points; a run on several machines over a real network, which needs layouts that place
  one role per machine; owned hardware for the power cuts; new lab cases for the leg, host and
  scale items (a DN stopped under IO, a controller reset, a namespace re-added, a 7.4 host, 256
  pools); a lab hook for the full-compare bitmap; a growing slice in the kit; an extended model.
- **Where:** `docs/MEASURED_VALUES.md`; the kit (`perf/dnvperf/matrix.py`, `perf/aws/README.md`); the
  lab (`lab/dnvlab/`); `mirror/design/model/README.md`; `mirror/design/DESIGN.md` section 17;
  `docs/DECISIONS.md` rows 52 (4 KiB atomicity on AWS's torn write prevention), 100 (a 7.4 host
  before a support statement) and 107 (a power cut needs owned hardware).

### C3. The lab and the kit run every role on one machine

- **Today:** A lab World starts every process (two CNs, three or four DNs, the SPDK host) on one
  machine; a case that cuts one process gives each its own loopback address (`--addrs`,
  `lab/dnvlab/world.py`). The kit brings up each stack on one machine described by one
  machine-layout file (`perf/dnvperf/layout.py`). The faults act on that machine's own network:
  nftables drops by address and port, and TCP resets of the machine's own connections with
  `ss -K` (`lab/dnvlab/faults.py`: `reset_kernel_conns`, `reset_process_conns`). NVMe/TCP never
  crosses a real NIC, so no measured figure includes a real network (`docs/MEASURED_VALUES.md`).
- **Why it matters:** Some questions only a run with the roles on separate machines answers:
  whether the socket zero-copy stall is specific to loopback (D5); the connection count, memory
  and poller CPU on a CN as pools are added, with the term per pool (D4); failure detection over
  a real network, where SPDK's initiator acts on no missed keep-alive and the lab stands in for a
  broken path by resetting the host's own sockets (D6); and the failover times with the DNs on
  other machines (C1).
- **What it would take:** a layout that places each role on a machine of its own (a host, two
  CNs, three DNs), the lab's World and the kit's stacks started across those machines, and faults
  on each machine's real interfaces: drops on real interfaces for the cuts of `lab.host_cut`,
  `lab.takeover` (d), `lab.clone_source` (c) and `campaign.dn_cut`. Whether to run it is a
  decision (A16).
- **Where:** `perf/dnvperf/layout.py`, `perf/README.md` ("The machine layout"),
  `lab/dnvlab/world.py`, `lab/dnvlab/faults.py`, `lab/README.md`, `perf/aws/README.md`.

### C4. No host on a Linux 7.4 kernel is tested

- **Today:** When every path of a namespace is ANA Inaccessible and its controllers are live,
  Linux 7.0 queues the IO without limit, and Linux 7.3 has the same rule; mainline at 7.4-rc5,
  read on 2026-12-04, fails the IO at once. Which release first carries the new rule is not
  known. A planned handover produces exactly that state: every path is inaccessible from the old
  primary's release until the new primary's listener is optimized (the bring-up when the lease
  wait is skipped; about 8 s on the lane when the handover waits). The lab requires the kernel host
  to fail no IO there (`lab.planned_handover`). The host kernels tested are the lane's and the
  AWS box's (7.0.0-1021-aws).
- **Why it matters:** On a host with the 7.4-rc5 rule a planned handover fails the host's IO at
  once instead of pausing it. No statement of supported host kernels can be made without the test;
  which kernels dnv supports, and whether it manages hosts, is a product question (D1).
- **What it would take:** one test with a host on a 7.4 kernel, before any support statement: a
  planned handover seen by that host (`lab.planned_handover`, or `x_failover`'s handovers).
  Whether an AWS image with a 7.4 kernel exists is not known. Two remedies are named for hosts
  with the new rule, neither tried: a small target patch so that SPDK can report the ANA state
  "change", or removing the hosts from the cntlr being demoted so that their controllers are
  reconnecting.
- **Where:** `docs/DECISIONS.md` row 100; `lab/dnvlab/flows_m5.py` (`planned_handover`);
  `docs/MEASURED_VALUES.md` (the planned handover seen by a host); feature row R16 (ANA).

### C5. No real power cut is made

- **Today:** No test cuts power. The kit has no power-cut case (a reboot would end the kit's own
  process); AWS cannot cut a machine's power, and `sysrq-b` only resets it. The nearest test is
  the campaign's scenario `all_kill`: every CN and DN process killed at once, all restarted, the
  same cntlr promoted again, judged by the campaign's oracle (`lab/dnvlab/campaign.py`;
  `docs/fullstack/FEATURE_MAP.md` 6.43).
- **Why it matters:** A process kill loses what the processes held in memory, and everything a
  drive acknowledged stays. A power cut also tests the drives' promises that the design rests on:
  no volatile write cache (`docs/DECISIONS.md` row 2) and a 4 KiB write that lands whole or not
  at all (the acceptance check of a DN's drive, feature row R1). No power-loss or
  crash-consistency result is claimed for any drive.
- **What it would take:** owned hardware whose power can be cut under load, then the checks the
  campaign's oracle makes after a kill: the journals (no acknowledged write lost, no read back in
  time), a raw compare of every leg, `bsinspect.py` on the stores' metadata.
- **Where:** `docs/DECISIONS.md` row 107; `lab/dnvlab/campaign.py` (`all_kill`),
  `lab/dnvlab/oracle.py`; `perf/aws/README.md`.

### C6. Faults the consistency campaign does not inject

- **Today:** The campaign (the suite `campaign`, thirteen scenarios in `lab/dnvlab/campaign.py`;
  `docs/fullstack/FEATURE_MAP.md` 6.43, "Not in the campaign") does not inject: a delay bdev as a
  fault (it uses one only to time a kill); packet drops between a host and a CN; SIGSTOP of a DN;
  faults during a planned handover or a gate swap; a damaged metadata page; the long leg cuts and
  the soak-like faults; any soak. The lab's leg cases hold only the short forms:
  `lab.leg_deadline` delays one DN's side by 1 s (no leg fails) and by 5 s (the leg goes out by
  its deadline), and cuts every leg of both mirrors for 1.0 s (part c); `campaign.dn_cut` cuts
  every DN from the primary for one lease and 5 s. A hidden snapshot with no clone that
  `campaign.snapshot_kill` or `campaign.merge_kill` finds at the load is recorded with what its
  `is_snapshot` reads, not asserted (the GC deletes it by name).
- **Why it matters:** Each fault left out has an expected outcome in the parity list that no case
  checks:
  - P-67: on an unloaded store, one metadata page damaged by hand on the legs: the strict dirty
    load refuses it and nothing is served (`force_recover` does not load damaged metadata either).
  - P-15: every leg of one group cut from the primary for 2 s (on loopback TCP retransmits at 0.2,
    0.6, 1.4 and 3.0 s, so a 2 s cut stalls about 3 s, past the 2 s leg deadline) and for 8, 20
    and 60 s: no acknowledged write lost (the journal) and `bsinspect.py` clean after recovery,
    with a record of what the host saw, the mirror's state (it never fails its last healthy leg),
    the lease loss at 4 s and the freeze, the gate's hold and status, and the time to recover by a
    takeover with a dirty load.
  - P-13: a delay below the check timeout, a small loss and a token bucket on a leg, held for a
    soak, where `main` expects nothing to react.
- **What it would take:** a scenario per fault in `lab/dnvlab/campaign.py`, judged by the
  campaign's oracle (the journals, a raw compare of every leg, `bsinspect.py`, the cluster
  owners); for the damaged page, a step that overwrites one metadata page on the metadata legs of
  an unloaded store; for the hidden snapshot with no clone, an assertion of what `is_snapshot`
  must read.
- **Where:** `lab/dnvlab/campaign.py`, `lab/dnvlab/oracle.py`, `lab/dnvlab/flows_m6.py`
  (`leg_deadline`); `docs/fullstack/PARITY.md` P-13, P-15, P-67; `docs/fullstack/FEATURE_MAP.md`
  6.43, R22, R30.

### C7. The abort of a cross-pool live migration is not run

- **Today:** `lab.live_migration` (`flows_m10.live_migration`; `docs/fullstack/FEATURE_MAP.md`
  R25 and 6.41) runs a migration to its end: the destination pool's subsystem under the source's
  NQN and serial, its namespace with the source's nsid, uuid and nguid, cntlid slots disjoint
  from the source's, one head at the kernel host with a path into each pool, and after the
  source's park and the destination's unpark the host's IO through the destination with no host
  action. The abort that
  R25 describes has no flow and no case: before any host write through the destination, unpark
  the origin and delete the destination's volume, losing nothing.
- **Why it matters:** The abort is `main`'s way out of a migration that has to stop, and P-77
  claims it is lossless; nothing checks that claim.
- **What it would take:** an abort flow in the lab (the origin unparked, the destination's volume
  and namespace deleted) and a case that starts a migration, aborts it before any host write
  through the destination, and checks that the host's journaled load verifies through the origin
  and nothing of the destination is left.
- **Where:** `lab/dnvlab/flows_m10.py` (`live_migration`); `docs/fullstack/FEATURE_MAP.md` R25
  ("On failure"), 6.41; `docs/fullstack/PARITY.md` P-77.

### C8. Checks not run: the F-suite on the release variant, and three parity checks

- **Today:**
  - The regression runs the F-suite on the debug stage only (`scripts/regression.sh`:
    `--rounds 1 fsuite`). Its 24 cases of fork changes 43, 45 and 54 have never run on the
    release variant, and no F-suite case has run there with the batched scan (fork changes 61
    and 62).
  - Three checks of the parity list that no lab case makes: P-03 (b), `bsinspect.py` on a new
    store: the metadata region beyond the used pages reads zeros; P-29's negative control: the
    isolation check of `lab.host_io` run once with zero-on-allocate off, where it must fail;
    P-30's `bsinspect.py` and IO statistics: after an allocation storm and a snapshot, every
    metadata page inside concat member 0 and the first data cluster at `md_size / cluster`, and
    `bdev_get_iostat` showing the data mirrors' writes only in their own ranges and the metadata
    mirror receiving the metadata writes.
  - Two parts of parity checks the lab makes only in part: P-34's discard through the stripe runs
    at four slices only (two slices: not run); P-64's restart of the lab alone and restart of a
    CN's `dnv_tgt` are covered by other cases, each with one pool, not with the three pools of
    `lab.takeover` (d).
- **Why it matters:** A release build runs with other timing and without the sanitizers' checks;
  the F-suite's dirty-load and hot-remove cases are where the batched scan's timing matters.
  P-03 (b) and P-30 are the store-level halves of checks whose other halves run
  (`lab.pool_create_delete`, `flows.model_problems`); without P-29's negative control the
  isolation check is not shown to be able to fail.
- **What it would take:** `scripts/vm-run.sh --variant release --rounds 1 fsuite`, and the same
  line in the regression's list; the three checks in `flows.pool_create_delete` (P-03 (b)),
  `flows.host_io` (P-29) and a case with an allocation storm and a snapshot (P-30), with
  `blobstore/spdk/test/lvol/dnv/bsinspect.py`.
- **Where:** `scripts/regression.sh`, `scripts/vm-run.sh`; `blobstore/README.md` (the F-suite);
  `lab/dnvlab/flows.py`; `docs/fullstack/PARITY.md` P-03, P-29, P-30; feature rows R2, R12, R13
  (`docs/fullstack/FEATURE_MAP.md`).

### C9. The store's metadata region does not grow

- **Today:** A slice store's metadata region has a fixed size, set at its creation: `md_size` is
  concat member 0's size, sized at ratio 10 for the largest cluster count the slice may grow to
  (`lab/dnvlab/sizes.py`, `MD_RATIO`); growth appends data groups only (R19). The lab warns when a
  store's `used_md_pages` reach 80 % of `total_md_pages` (`cn.growth_plan`, `lab.auto_grow`) and
  grows nothing for it. At ratio 10 the region also bounds the snapshots a volume can have
  (R22): in the worst case, in a pool whose slice may grow to 512 GiB (53,226 pages), about 408
  snapshots of a 64 GiB volume if the snapshots are never written and 205 if they are written
  across their range, 50 and 25 for a 512 GiB volume. `main` appends a meta group when the thin
  pool's used metadata passes its mark (feature row R20, not built; difference (4)). A dirty load
  is kept short by the batched scan, with the region fixed in size; growable metadata is not
  taken (`docs/DECISIONS.md` rows 15 and 137).
- **Why it matters:** A slice whose metadata pages run out fails every operation that needs a
  page (a snapshot, a volume, a first write into a 512 MiB range of a blob that no extent page
  maps yet) with no space, and the pool needs a new slice.
- **What it would take:** a fork change that lets a store's metadata region grow, and in the
  stack a design that exists in outline only: a reserved virtual metadata range in the concat.
- **Where:** feature rows R20, R22, R12, R19; difference (4); `docs/DECISIONS.md` rows 15 and
  137; `lab/dnvlab/sizes.py`, `lab/dnvlab/cn.py` (`growth_plan`),
  `lab/dnvlab/snapshots.py` (`md_room_problem`).

### C10. A pool's lease is fixed at its creation: a requirement, not built

- **Today:** The pool record holds the pool's lease (`lease_ms`, `lab/dnvlab/model.py`), which
  the CN agent passes at every mirror create and start. A new primary waits by the record's lease
  (the CN agent's step 13: the last fence confirmation plus the record's `lease_ms` plus the
  margin), while a running stack keeps the lease it was started with. The lab never changes a
  pool's lease: the record has no call for it.
- **Why it matters:** If a live pool's lease were lowered, the old primary would still run with
  the longer lease while a new primary waits only the shorter one, and could open while the old
  one still answers. The first term after such a change must wait the larger value.
- **What it would take:** in the product's agent, the lease fixed when the pool is created (the
  requirement), or, if a change is ever allowed, the first term after it waiting the larger of the
  old and the new lease.
- **Where:** `docs/fullstack/FEATURE_MAP.md` section 1 ("A pool's lease is fixed when the pool
  is created"); `docs/DECISIONS.md` row 141; `lab/dnvlab/model.py`; `lab/dnvlab/cn.py` (step 13).

### C11. Requirements of a product build and of the product's agents, recorded only

- **Today:** Three requirements are recorded for the product; the prototype's own code meets
  only part of them:
  - **An explicit module list.** The product's `dnv_tgt` links an explicit list of SPDK's bdev
    modules, so that SPDK's raid module stays out (no stock raid1: `docs/DECISIONS.md` row 4).
    The prototype's `dnv_tgt` links every bdev module SPDK built (`spdk_bdev.pc` requires
    `spdk_bdev_modules`; `nm` finds the six `bdev_raid_*` RPC registrations and
    `raid1_submit_rw_request` in both variants): the kit's case `stock_forklvol` runs stock raid1
    inside it, and the kit's raw stack, `perf/unclean_load.py` and the `blk4k` lane suite use
    `bdev_split`.
  - **A store-load wait by metadata size.** A dirty load reads the whole metadata region, used
    pages or not, so the CN agent waits for a store load at least 60 s plus 1 ms per metadata
    page, not an agent client's usual 60 s (`lab/dnvlab/cn.py`: `store_load_timeout`,
    `STORE_LOAD_BASE_S`, `STORE_LOAD_PAGE_S`). The rates it rests on, 0.11 to 0.14 ms a page on
    the AWS drives, are the serial scan's; for the batched scan they are an upper bound. The
    lab's CN agent meets it; the DN side's store loads keep 60 s (A10).
  - **A DN drive acceptance check.** A product's DN takes a whole drive with SPDK's userspace
    NVMe driver only after an acceptance check: a 4096-byte LBA format, or the adapter
    `dnv_blk4k` over 512-byte blocks with a stated promise that a 4 KiB write is atomic; no
    volatile write cache; native Write Zeroes, strongly preferred (the AWS drives lack it, and
    their first writes ran up to ten times slower with zero-on-allocate on than off). The lab's
    DN checks the block size only.
- **Why it matters:** The prototype's results assume all three. Without the load wait a takeover
  of a large slice fails its converge on the client's timeout (with the serial scan a dirty load
  of 528,332 pages took about 70 s); without the acceptance check a DN can take a drive whose
  completed writes are not durable or whose 4 KiB writes are not atomic.
- **What it would take:** the product's build and agents implement them; the lab's
  `store_load_timeout` is the model for the wait.
- **Where:** `docs/fullstack/FEATURE_MAP.md` section 2 ("A requirement of a product build"), R12
  (the store step of a slice's bring-up), R1 ("The drive of a product's DN");
  `docs/DECISIONS.md` rows 4, 64, 99 and 132; `lab/dnvlab/cn.py`, `lab/dnvlab/dn.py`.

### C12. Not examined: noticing a dead primary, and the wait at a first bring-up or a restart

- **Today:**
  - The kit and the lab promote the standby right after they kill the primary. The time a worker
    needs to notice a dead primary is in no figure and is not examined.
  - The lease wait is skipped only on evidence (the CN agent's step 13, `start_evidence`): a
    pool's first bring-up (its mirrors are created, not started), a takeover by a restarted
    primary (its starts are unclean) and a forced start keep the full wait, one lease plus the
    margin, 7 s. Whether a first bring-up or a restarted primary could skip it safely is not
    examined.
- **Why it matters:** The detection time adds to every takeover's pause. The wait delays a new
  pool's first IO, and a restarted primary's return to service, by 7 s.
- **What it would take:** for detection, the worker's failure detector (outside this folder) and a
  measurement of its time to the promotion; for a skip, a rule that proves no earlier primary can
  still answer, and a part of the hazard case for each (`x_stale_read`, `lab/dnvlab/hazard.py`),
  as part 2 tests the handover's skip.
- **Where:** `docs/DECISIONS.md` row 139; `lab/dnvlab/cn.py` (step 13, `start_evidence`);
  `lab/dnvlab/hazard.py`; feature row R28.

### C13. The fork's base: SPDK 27.01 and the rebase

- **Today:** The fork is SPDK v26.09 with 66 changes on top (`blobstore/README.md`, the change
  table; `scripts/fork-diff.sh` prints the difference), among them six carried upstream reviews
  (Gerrit 29522, 29555, 29556, 29523, 29524 and 29525). v26.09 is not a long-term-support
  release; the fence calls the design relies on arrived in 26.05, so the long-term-support
  release before it, 26.01, lacks them. The facts the design documents cite were read on v26.09,
  and they cite it by file and line (checked by `mirror/design/tools/check_citations.py`).
  SPDK's master, read on 2026-12-16, was 27.01-pre (`docs/upstream/README.md`).
- **Why it matters:** `docs/DECISIONS.md` row 101 pins SPDK 27.01 when it is released and rebases
  the fork onto it. The SPDK facts the design rests on are checked for v26.09 only.
- **What it would take:** the procedure of `blobstore/README.md`, "How to move to a new SPDK
  version": export the fork's changes, import the new release's files pristine, re-apply each
  change (a change upstream made unnecessary is dropped, with a note), pin the version
  (`scripts/bootstrap.sh`, `mk/dnv.mk`), run the unit tests, `make check`, every VM suite and the
  stock baseline; then check again the design documents' SPDK citations and the facts the design
  rests on, the fence calls among them.
- **Where:** `docs/DECISIONS.md` row 101; `blobstore/README.md`; `scripts/fork-diff.sh`,
  `scripts/bootstrap.sh`, `mk/dnv.mk`; `mirror/design/tools/check_citations.py`.

### C14. Gaps in the upstream report drafts

- **Today:** `docs/upstream/` holds 21 ready-to-post drafts of stock SPDK defects, none posted;
  posting is a decision (A15). Gaps:
  - Not drafted: the stock defects that the fork's own changes among 1 to 30 fix (the other four
    of those are carried upstream reviews); whether master still has each is not checked.
  - Open reviews on SPDK's Gerrit and existing GitHub issues are not searched for duplicates.
  - Draft 15 (`docs/upstream/15-bdev-nvme-detach-then-stop-assert.md`; A17): its notes hold the
    caught stack, which names the caller (`rpc_bdev_nvme_get_io_paths` arriving after
    `bdev_nvme`'s fini), but its text to post still describes a stop right after a detach; it is
    to be rewritten around the RPC that arrives during the stop, and reproduced on a stock
    `spdk_tgt`, before it is posted.
  - Draft 16 (`docs/upstream/16-bdev-nvme-enabled-during-reconnect.md`:
    `bdev_nvme_get_controllers` reads `enabled` during a delayed reconnect) is not a bug report:
    master reports that window as `reconnect_is_delayed`.
- **Why it matters:** A duplicate, or a report without a cause, costs upstream's maintainers time
  and is less likely to be acted on; the stock defects the fork fixes reach nobody upstream
  without their own reports.
- **What it would take:** drafts for the stock defects fixed by the fork's changes among 1 to 30,
  each checked against master; a search of Gerrit and GitHub before each post; draft 15's text
  rewritten around the RPC during the stop, with the stack in its notes, and a reproduction with a
  stock `spdk_tgt` and a client polling `bdev_nvme_get_io_paths` while it stops (A17).
- **Where:** `docs/upstream/README.md` ("Known, not drafted"), the drafts;
  `blobstore/README.md` (the change table).

## D. Product design questions

Questions about the product that the prototype answers only for itself, or not at all. **Today**
is the prototype's answer; the product's is still to be chosen.

### D1. Which hosts dnv supports, and whether dnv manages them

- **Today:** dnv sets nothing on a host: its path policy, retries, IO scheduler, IO timeout and
  connect options are the host's own. The prototype keeps a host waiting, not failing, while
  every path of a namespace is ANA Inaccessible and its controllers stay live: during a planned
  handover, at the teardown levels `no_thinpool` down to `no_side`, and on a single path to a
  deposed primary (differences (16) and (17) of `docs/fullstack/FEATURE_MAP.md` section 4). What a
  host does in that state depends on its NVMe stack:
  - Linux 7.0 queues the IO without limit, and Linux 7.3 has the same rule; mainline at 7.4-rc5,
    read on 2026-12-04, fails the IO at once. Which release first carries the new rule is not
    known. The cases that watch a Linux host through a planned handover, `lab.planned_handover`
    and the kit's `x_failover`, require it to fail no IO; they run on the lane's kernel and on the
    AWS box's 7.0.0-1021-aws.
  - An SPDK-based host (`bdev_nvme`) fails IO once every path of a namespace has been ANA
    Inaccessible for the target's ANA transition time, 10 s (`ANA_TRANSITION_TIME_IN_SEC`,
    `spdk-26.09/lib/nvmf/ctrlr.c:35`, a constant); Linux applies that time to the ANA change state
    only. Any phase that keeps every path inaccessible longer than 10 s therefore fails an
    SPDK-based host's IO in its last seconds: a pool held at `no_thinpool`, a forced start's pool
    while it stays unserved, a single path to a deposed primary. A planned handover that skips the
    lease wait pauses for the bring-up alone; one that waits, and a takeover by a restarted
    primary, stay below 10 s at today's timers by arithmetic, not by a measurement. On a path that
    goes silent an SPDK-based host has a second problem (D6).
  - The timer rule assumes the host's IO timeout is Linux's default, `nvme_core.io_timeout` 30 s:
    the lease plus the gate's hold on an error, and the gate's age cap of 20 s, must stay below it
    (`docs/DECISIONS.md` row 27); the kit sets the kernel host's IO timeout to 30 s before a run
    (row 143). The lab's kernel host has native NVMe multipath and a path to every cntlr, and
    connects with `--ctrl-loss-tmo=600 --reconnect-delay=1` (`lab/dnvlab/host.py`,
    `connect_args`); Linux's default multipath policy, `numa`, sends a namespace's IO down its one
    optimized path, and Linux retries a command up to `nvme_core.max_retries`, 5 by default. The
    lab's SPDK host process retries a path error on another path only because it is started with
    `bdev_retry_count` 3.

  No host kernel is named as supported until a host on a Linux 7.4 kernel has been tested
  (`docs/DECISIONS.md` row 100; the test: C4).
- **Why it matters:** that a failover never reaches a host's applications rests on kernel rules
  and host settings dnv does not control. A host with the 7.4-rc5 rule gets IO errors at every
  planned handover; an SPDK-based host gets them in any phase longer than 10 s; a host whose IO
  timeout is shorter than the timer rule assumes can time out IO that the gate still holds.
- **Options:**
  - Leave hosts as they are, and publish the supported kernels and the host settings the
    prototype rests on (native multipath with a path to every cntlr, an IO timeout of at least
    30 s).
  - Manage hosts: a dnv component on each host sets the path policy, the retries, the IO
    scheduler, the IO timeout and the connect options.
  - Make hosts with the new rule wait from the target's side: report the ANA state "change"
    during a handover (a small change to SPDK's target, the conditional change of
    `docs/DECISIONS.md` row 6), or remove the hosts from the cntlr being demoted so that their
    controllers are reconnecting. Neither was tried.
- **Where:** `docs/DECISIONS.md` rows 6, 27, 100 and 143; `docs/fullstack/FEATURE_MAP.md` section 1
  (the timer rule), section 4 (differences (16) and (17)), R16 (host export and ANA), R17 (host
  cut), R28; `lab/dnvlab/host.py` (`connect_args`); `lab/dnvlab/failover.py` (`IO_TIMEOUT_MS`,
  `timer_problems`); `lab/dnvlab/hostcheck.py` (`anatt_explains`); the cases
  `lab.planned_handover`, `lab.single_path`, `lab.deposed_primary` (e).

### D2. The product's timers: lease, leg deadline, margin and holds

- **Today:** the agents pass a lease L of 4 s and a leg deadline D of 2 s to every mirror's create
  and start, and the CN agent opens a new primary a margin M of 3 s after one lease from its last
  fence confirmation; the gate holds IO on an error from below for 10 s (at most 19 s), a gate
  suspend has a deadline of 10 s (at most 20 s), a release's suspend 5 s, and the gate fails any IO
  it has held for 20 s, its age cap (`lab/dnvlab/model.py`: `LEASE_MS`, `DEADLINE_MS`, `HOLD_MS`;
  `lab/dnvlab/cn.py`: `LEASE_MARGIN_S`, `RELEASE_DEADLINE_MS`; `docs/DECISIONS.md` rows 19, 27 and
  140). These are the lab's and the kit's defaults; the mirror module's own fallback, for a call
  that gives none, is a lease of 10 s and a deadline of 3 s. Every failover case checks the timer
  rule before it starts (`lab/dnvlab/failover.py`, `timer_problems`): D < L; D + 0.1 s < 11 L / 16;
  M >= D; M >= L / 16 + 0.5 s; the hold at most 19 s; every suspend deadline at most 20 s; L plus
  the hold, and the age cap, below the host's IO timeout of 30 s. What the values set:
  - A takeover, and a handover without the evidence of clean starts, waits L + M after the last
    fence confirmation: 7 s (13 s at the module's fallback).
  - A leg IO past D is reset and its leg failed; a healthy leg with no IO for a quarter lease is
    probed with a read of its superblock slots (`mirror/design/DESIGN.md` 5.7 and 11.1).
  - A deposed primary's lease flag is set by T + L + P + J: T its last processed leg completion,
    P = max(L/16, 10 ms) the lease poll's period, J that poller's lateness, which the code does not
    bound. The wait tolerates a stall of the old primary of up to M - P: 2.75 s at 4, 2 and 3 s
    (`docs/fullstack/FEATURE_MAP.md` section 1; `mirror/docs/DESIGN_ISSUES.md` 21); the two
    limits that remain at any timers: B12.

  A pool keeps the lease and the deadline it was made with (its record).
- **Why it matters:** the values are chosen for the prototype; the product's are not. L + M
  bounds the pause of every takeover. A short D fails legs on short network stalls: on loopback a
  1 s cut stalled leg IO 1.51 s through TCP's retransmits at 0.2, 0.6 and 1.4 s, about 0.5 s below
  today's D (A6), and a real network retransmits on its own schedule. A short L
  means more probe reads of idle legs, whose cost at many pools is not measured. A takeover's
  inaccessible paths must stay below an SPDK-based host's 10 s (D1). The failover times at today's
  values are arithmetic, not a measurement on real hardware (C1).
- **Options:**
  - Take the prototype's values (lease 4 s, leg deadline 2 s, margin 3 s, a hold of 10 s) as the
    product's defaults, and make the mirror module's fallback agree with them.
  - Choose them per deployment within the timer rule, from the network's measured stalls and the
    time a worker needs to notice a dead primary (C12); a pool's lease is then
    fixed at its creation (C10).
- **Where:** `lab/dnvlab/model.py`, `lab/dnvlab/cn.py`, `lab/dnvlab/failover.py` (`timer_problems`,
  `check_timers`); `docs/fullstack/FEATURE_MAP.md` section 1; `mirror/design/DESIGN.md` 5.7 and 11;
  `gate/design/DESIGN.md`; `mirror/docs/DESIGN_ISSUES.md` 21; `docs/DECISIONS.md` rows 19, 27, 103,
  140 and 141.

### D3. The product's sizes: cluster, metadata ratio, mirror region

- **Today:** sizes are parameters, with these defaults (`docs/DECISIONS.md` rows 19 and 138;
  `lab/dnvlab/sizes.py`): an lvol cluster of 1 MiB in every store; a mirror region of 8 MiB, always
  larger than the cluster; a concat alignment of 8 MiB; metadata ratio 10 for a slice's store
  (metadata pages per 100 clusters of the largest size the slice may grow to) and SPDK's 100 for a
  DN's own store; a stripe unit of 1 MiB, unit times slices at most 4 MiB; 3 legs in the
  redundancy tests. A store's cluster size is fixed when it is made, and a slice store's metadata
  region, concat member 0, does not grow (row 15; C9). What each sets:
  - The cluster: the cost of a first write (zero-on-allocate zeroes the whole cluster) and of the
    copy-on-write after a snapshot, the number of metadata pages, and the store's memory, which
    grows with its number of clusters. On the AWS box (`docs/MEASURED_VALUES.md`), 4 KiB first
    writes at queue depth 1 ran at 1921 IOPS with 1 MiB clusters and 567.0 with 4 MiB clusters
    (`dnv_cluster4m`, SPDK's default size); 4 KiB random writes at queue depth 32 right after a
    snapshot at 1358 and 958.7.
  - The metadata ratio: how much a dirty load reads (a slice store of at most four 128 GiB data
    groups has 53,226 metadata pages at ratio 10, 528,332 at 100), and how many snapshots fit in a
    region that does not grow: at ratio 10 a volume as large as its pool's maximum holds 25 to 50
    snapshots in the worst case, a 64 GiB volume in a 512 GiB pool 205 to 408 (row 138;
    FEATURE_MAP R22).
  - The region: the unit of the mirror's missed maps, catch-ups, resync and scrub (a catch-up
    copies whole regions; a resync after an unclean start compares every region that holds data),
    the boundary at which the mirror splits IO, and the size of its bitmaps (N/8 bytes each for N
    regions) (`mirror/design/DESIGN.md` sections 4, 5.1 and 8).
- **Why it matters:** row 19 gives defaults for the prototype only. The sizes trade a first
  write's cost against the number of metadata pages, a dirty load's length against the snapshot
  ceiling, and the region's copy unit against its bitmaps; a store keeps its cluster size and
  metadata region for life.
- **Options:**
  - Keep the prototype's defaults.
  - SPDK's default cluster of 4 MiB: a quarter of the clusters, so a quarter of the metadata pages
    at the same ratio, at the cost of slower first writes and copy-on-write.
  - Another metadata ratio for slice stores; the sweep of 10, 25 and 100 of `perf/unclean_load.py`
    measures its dirty load.
  - Another region size, larger than the cluster, with every concat member a whole number of both.
- **Where:** `lab/dnvlab/sizes.py` (`CLUSTER_SIZE`, `REGION_SIZE`, `MD_RATIO`, the stripe's units);
  `docs/fullstack/FEATURE_MAP.md` section 1 and R22; `docs/DECISIONS.md` rows 15, 19 and 138;
  `docs/MEASURED_VALUES.md`; `perf/unclean_load.py`; `mirror/design/DESIGN.md`.

### D4. The number of connections, controllers and fence calls at scale

- **Today:** the term is per pool (`docs/DECISIONS.md` row 97). On a DN each leg is a subsystem of
  its own with one namespace, whose allowed list holds only the current term's primary host; the
  fence is the stored term plus host removal, per leg subsystem (row 17; FEATURE_MAP R3). On a CN
  each leg is a `bdev_nvme` controller of its own, attached with the cntlr's host NQN, one per
  cntlr and the same in every term (R4). In SPDK 26.09 a controller has an admin queue and one IO
  queue per SPDK thread that uses it, each a TCP connection; a leg controller is used on every
  poll-group thread and, under an lvol store, on the app thread, and a copy thread adds one more.
  L controllers and T threads therefore give up to L x (T + 1) connections. For a CN with 8
  poll-group threads serving 256 volumes of 4 slices with 3 legs each (3,072 legs), that is 3,072
  controllers, up to 30,720 TCP connections, 3,072 admin queues polled every 10 ms on the app
  thread (which also sends the keep-alives and runs the resets) and 3,072 fence calls when a whole
  node fails over. From structure sizes at default queue sizes, a queue pair takes about 0.65 to
  0.9 MiB: about 8 to 9 GiB on the CN and 20 to 27 GiB across the DNs, an estimate, not a
  measurement. A DN's target holds at most 1,024 subsystems by default (`nvmf_set_max_subsystems`,
  a start-up option), which bounds the legs one DN serves at one subsystem per leg. Every healthy
  idle leg is also read as a lease probe every quarter lease. The largest lab case holds three
  pools of four slices on one CN (72 leg controllers: `lab.takeover` (d) at four slices); the AWS
  run served one pool.
- **Why it matters:** the CN's memory, its app thread's load and a whole-node takeover's time grow
  with the number of legs, and nothing measures them past a few pools: the app thread's load with
  thousands of controllers, the cost of the lease probes at 256 pools, and CPU and hugepages at
  dnv's limits are not measured (`docs/MEASURED_VALUES.md`). With one slice per volume by default
  (row 98) the example has a quarter of those legs.
- **Options:**
  - Keep one controller per leg and bound it: fewer legs per CN, smaller queues, and the
    connection counts written into the product's limits.
  - One controller per pair of CN and DN (about 10 connections per DN in the example), with a fence
    that acts per leg another way, for example namespace masking. Its wait has no timeout and
    stalls every admin command of the subsystem; one controller reset then fails the IO of every
    leg on that DN; and the duplicate-host policy, which refuses a leg's reconnect while its old
    connection drains, acts on every leg of that DN at once. This reverses row 17.

  A count of connections, memory and poller CPU on a CN, and of the takeover time, as pools are
  added, with the roles on separate machines, would inform either (C3).
- **Where:** `docs/DECISIONS.md` rows 17, 97 and 98; `docs/fullstack/FEATURE_MAP.md` R3, R4 and
  R28; parity item P-64 (one CN holding many primaries); `lab/dnvlab/cn.py` (`NVME_CTRLR_OPTS`),
  `lab/dnvlab/dn.py`; `mirror/design/DESIGN.md` 11.1 (the probes); `docs/MEASURED_VALUES.md`.

### D5. Socket zero copy on a real network

- **Today:** SPDK's posix sockets send with `MSG_ZEROCOPY` on the target's side
  (`enable_zerocopy_send_server` is on by default) unless the socket's own address is assigned to a
  loopback interface (`spdk_net_is_loopback`, `spdk-26.09/lib/util/net.c:73`). The lab's option
  `--addrs` gives each process a loopback address of its own (127.0.0.11, .12, .21 to .23), routed
  to `lo` but not assigned to it, so SPDK counts them as not loopback. With zero copy on, every
  read at queue depth 1 from a CN to a DN took 44.0 ms on the lane while the DN's disk answered in
  0.5 ms,
  and a dirty load of 2,044 metadata pages took 90.6 and 92.7 s; with zero copy off, the same loads
  took 0.75 to 1.8 s. The lab therefore starts every process with zero copy off, for the server
  and the client, whenever it uses `--addrs` (`lab/dnvlab/world.py`, `SOCK_NO_ZCOPY`, a start-up
  `sock_impl_set_options`). Every other lab World and every kit layout puts its processes on
  127.0.0.1 (`perf/dnvperf/layout.py`, a process's `addr`), where SPDK keeps zero copy off by
  itself: no measured figure, the AWS ones included, ran with zero copy on. The kernel mechanism
  behind the 44 ms is not established (40 ms is Linux's least delayed-ACK time).
- **Why it matters:** over a real NIC SPDK turns zero copy on by design. If reads at queue depth 1
  stall the same way there, every metadata read of a store load and every queue-depth-1 read pays
  tens of milliseconds, and a takeover's dirty load grows from about a second to about 90 s, as on
  the lane.
- **Options:**
  - Keep SPDK's default: zero copy on, on a real NIC.
  - Start every product `dnv_tgt` with zero copy off, as the lab does with `--addrs`.
  - Choose after a dirty load and reads at queue depth 1 across a real NIC with zero copy on and
    off (C3).
- **Where:** `lab/dnvlab/world.py` (`SOCK_NO_ZCOPY`, the option `--addrs`); `lab/README.md` (the
  processes' addresses); `docs/fullstack/FEATURE_MAP.md` section 2 (process start) and section 6
  (the finding "Socket zero copy on the lab's own loopback addresses"); `perf/dnvperf/layout.py`.

### D6. An SPDK initiator on a path that goes silent

- **Today:** SPDK's `bdev_nvme` sends a keep-alive every half of its 10 s timeout but acts on no
  missing answer, and SPDK sets no TCP keep-alive on its sockets, so IO in flight on a path whose
  packets are dropped waits until TCP gives up (minutes). A command times out only with
  `bdev_nvme_set_options` `timeout_us` (`timeout_admin_us`), and the timeout's action, a controller
  reset, aborts the IO in flight with DNR set: the IO fails instead of moving to another path.
  Linux recovers the path at its keep-alive timeout and requeues the IO. Each SPDK initiator of
  the prototype has an answer of its own:
  - A CN's leg controllers run with no command timeout (`timeout_us` 0, `action_on_timeout` none):
    the mirror's leg deadline resets a leg IO that hangs and fails the leg (FEATURE_MAP R4;
    `mirror/design/DESIGN.md` 5.7).
  - A clone's source reader on a CN: the agent's hydrate call is the keep-alive probe. A call with
    no answer in 10 s (`clones.SRC_KATO_S`, SPDK's keep-alive timeout) and nothing of its range
    mapped meanwhile makes the agent reset the CN's connections to every path of the source and
    retry; the destination's gate holds the host reads that fail meanwhile. No SPDK change
    (`docs/DECISIONS.md` row 73; the gap while no hydrate call runs: B17).
  - The lab's SPDK host process: in `lab.takeover` (d) the lab resets its connections to the cut
    CN at its keep-alive timeout, 10 s after the cut (`faults.reset_process_conns`, `ss -K` on the
    lab's own machine), so that its IO is aborted without DNR, waits, and goes to the new primary
    once that is optimized; once the drops end, it also resets the connects still held by the
    kernel's SYN backoff.

  Any other SPDK-based reader of a dnv namespace, a customer's SPDK-based host among them, has no
  answer.
- **Why it matters:** a primary that is cut off but alive leaves such a reader hung for minutes,
  or, with a command timeout, failing its IO in flight; it never moves the IO to the new primary by
  itself. The prototype detects a silent path of its own host only by resetting sockets on the
  lab's machine; over a real network that is not tried (C3).
- **Options:**
  - An SPDK change: `bdev_nvme` acts on a missed keep-alive, as Linux does.
  - A command timeout in the reader, and a reader that tolerates failed reads.
  - `bdev_nvme`'s `transport_ack_timeout`, which sets the kernel's `TCP_USER_TIMEOUT`: a connection
    whose sent data stays unacknowledged for 2^N ms is closed (its effect is not measured).
  - The lab's approach: something outside the initiator resets its connections at the keep-alive
    timeout; for a host, a dnv component on it (D1).
- **Where:** `docs/fullstack/FEATURE_MAP.md` section 5 ("SPDK's initiator on a silent path"),
  section 6 (the finding "SPDK's initiator and a path that goes silent"), R4, R23 step 5a and R28;
  `docs/DECISIONS.md` row 73; `lab/dnvlab/clones.py` (`SRC_KATO_S`); `lab/dnvlab/faults.py`
  (`reset_process_conns`); the cases `lab.takeover` (d) and `lab.clone_source` (c).

### D7. SPDK processes and agents on a machine with several disks

- **Today:** a node runs one `dnv_tgt` per role and never both roles in one process:
  zero-on-allocate is one switch per process, on in a CN and off in a DN
  (`docs/fullstack/FEATURE_MAP.md` section 2). Every DN process of the lab and the kit has one
  disk, its own lvol store on it, a thick lvol per side and one NVMe-oF subsystem per leg,
  configured by one DN agent (`lab/dnvlab/dn.py`; `perf/dnvperf/layout.py`, a DN's `disk`). One
  SPDK process holds every pool of its node, so its restart or crash stops all of that node's IO
  and fails over every pool on it (difference (12)); a data-plane process is upgraded by a rolling
  handover (`docs/DECISIONS.md` row 103). `main` runs one DN agent per disk.
- **Why it matters:** a product DN machine has several drives. In SPDK 26.09 a CN needs at least
  one core polling all the time (`bdev_nvme` over TCP has no interrupt mode), while the TCP target
  supports interrupt mode, so a DN could sleep when idle (no upstream test runs a DN's whole stack
  that way); an SPDK process needs about 0.5 to 1 GiB of hugepages at default pool sizes, and more
  with every connection (an estimate). One polling process per disk pays a core and that memory per
  disk; one process for many disks stops all of them when it crashes, and its agents need a rule
  for who owns which bdev and subsystem.
- **Options:**
  - One SPDK process per machine for every disk, with a DN agent per disk and a rule of ownership
    of bdevs and subsystems.
  - One SPDK process and one agent per machine, for all its disks.
  - One SPDK process per disk, each with its own agent, as `main` runs one agent per disk.
- **Where:** `docs/fullstack/FEATURE_MAP.md` section 2, section 4 (difference (12)) and R1;
  `docs/DECISIONS.md` rows 17 and 103; `lab/dnvlab/dn.py`, `lab/dnvlab/world.py`;
  `perf/dnvperf/layout.py`.

### D8. Several active cntlrs for one volume (multi-active)

- **Today:** one active cntlr per pool: the primary serves the pool's volumes, and a standby holds
  parked gates with no base until it takes over (`docs/DECISIONS.md` rows 1 and 14;
  `docs/fullstack/FEATURE_MAP.md` R28 and R29). Several cntlrs serving one volume at once are set
  aside, and with them the ticket spec, a scheme against stale writes in which an admission node
  numbers the writes it accepts and the targets refuse a write whose number is out of date.
  Multi-active stays parked while no measurement points at a need (row 102).
- **Why it matters:** by a reading of SPDK 26.09's and Linux 7.0's code, not by a measurement:
  - It adds no availability: every volume uses every slice, so the loss of any slice's CN pauses
    the whole pool.
  - It can add throughput for one volume with a deep queue, about twice one node's by a cost model,
    while two of three IOs take one more network hop, synchronous writes get slower, and the same
    nodes with one primary per volume carry more in total.
  - Stale writes: neither Linux nor SPDK has the NVMe standard's cure. With one active cntlr the
    fence and the lease prevent them without tickets, while an amended ticket design still admits
    nine known schedules that lose data, corrupt it or return old data.
  - Stock SPDK cannot serve it with a stock stripe: the raid module and the NVMe-oF target each
    take an exclusive claim on a bdev, so in one process a slice's lvol cannot be a stripe member
    and an export at once. Several target processes must report one identity (the subsystem NQN, the
    serial number, each namespace's UUID, NGUID and ANA group, controller-ID ranges that never
    overlap), passed by the control plane and checked by nothing; no upstream test runs several
    target processes under one subsystem NQN.
- **Options:**
  - Keep it parked: one active cntlr per pool.
  - Take it up for one volume's throughput, with its own defence against stale writes and the
    identity rules above.
- **Recommendation:** keep it parked until a measurement shows a volume that needs more throughput
  than one CN gives: one volume's throughput is the only gain multi-active offers.
- **Where:** `docs/DECISIONS.md` rows 1, 14 and 102; `docs/fullstack/FEATURE_MAP.md` R28 and R29.

### D9. One pool per volume, or pools shared by many volumes

- **Today:** the prototype makes one pool per volume, as CSI does with dnv today: each pool has its
  own mirrors, slice stores, legs, fence and lease group, and a volume's clone is a clone of its
  pool's lvol (`docs/fullstack/FEATURE_MAP.md` R23, R24; one slice per volume by default,
  `docs/DECISIONS.md` row 98).
- **Why it matters:** pools shared by many volumes would cut the number of lvol stores about
  30-fold (32 stores for 1,024 volumes) and make a CSI clone a blobstore clone inside one store, at
  the price of a shared fate: a fault, a fence or a failover of the pool touches every volume in
  it. Each slice of a pool multiplies mirrors, stores, legs and fences either way.
- **Options:**
  - One pool per volume (today).
  - Pools shared by many volumes, with the CSI driver mapping volumes into them.
- **Where:** `docs/DECISIONS.md` rows 3 and 98; `docs/fullstack/FEATURE_MAP.md` R18, R23, R24;
  `docs/background/dnv_main_digest.md` (the CSI model of `main`).
